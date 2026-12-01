/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package checkpointagent

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func newTestOSSStore(t *testing.T, handler http.HandlerFunc) *ossStore {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	credentials := filepath.Join(t.TempDir(), "credentials.json")
	require.NoError(t, os.WriteFile(credentials, []byte(`{"accessKeyId":"test-id","accessKeySecret":"test-secret","securityToken":"test-token"}`), 0o600))
	store, err := newOSSStore(OSSOptions{Endpoint: server.URL, Region: "cn-hangzhou", Bucket: "test-bucket", Prefix: "checkpoints", CredentialsFile: credentials})
	require.NoError(t, err)
	store.httpClient = server.Client()
	return store
}

// Use the real SDK over HTTPS; the server simulates only the OSS object protocol needed by these tests.
func newTestOSSObjects(t *testing.T, failPut *atomic.Bool) (*ossStore, *sync.Map) {
	t.Helper()
	objects := &sync.Map{}
	store := newTestOSSStore(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.Header.Get("Authorization"), "OSS4-HMAC-SHA256")
		assert.Equal(t, "test-token", r.Header.Get("x-oss-security-token"))
		key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
		switch r.Method {
		case http.MethodPut:
			if failPut != nil && failPut.Load() {
				http.Error(w, "upload unavailable", http.StatusServiceUnavailable)
				return
			}
			data, err := io.ReadAll(r.Body)
			if !assert.NoError(t, err) {
				http.Error(w, "body", 500)
				return
			}
			objects.Store(key, data)
			w.Header().Set("ETag", `"test-etag"`)
		case http.MethodGet:
			if r.URL.Query().Has("prefix") {
				result := oss.ListObjectsResult{}
				objects.Range(func(k, _ any) bool {
					if strings.HasPrefix(k.(string), r.URL.Query().Get("prefix")) {
						result.Objects = append(result.Objects, oss.ObjectProperties{Key: k.(string)})
					}
					return true
				})
				assert.NoError(t, xml.NewEncoder(w).Encode(result))
				return
			}
			data, ok := objects.Load(key)
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, err := w.Write(data.([]byte))
			assert.NoError(t, err)
		case http.MethodDelete:
			objects.Delete(key)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	})
	return store, objects
}

func TestOSSCredentialsReload(t *testing.T) {
	store, _ := newTestOSSObjects(t, nil)
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET", "environment-secret")
	for _, tt := range []struct {
		name, contents, wantID string
		wantErr                bool
	}{
		{"rotated credentials file", `{"accessKeyId":"rotated-id","accessKeySecret":"rotated-secret"}`, "rotated-id", false},
		{"missing fields must not fall back to environment variables", `{"accessKeyId":"rotated-id"}`, "", true},
		{"malformed JSON", `{`, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(store.opts.CredentialsFile, []byte(tt.contents), 0o600))
			bucket, err := store.bucket()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantID, bucket.Client.Config.AccessKeyID)
			assert.Empty(t, bucket.Client.Config.SecurityToken, "rotation must not retain the previous STS token")
		})
	}
}

func TestOSSOptions(t *testing.T) {
	for _, tt := range []struct {
		name    string
		opts    OSSOptions
		wantErr bool
	}{
		{"disabled", OSSOptions{}, false},
		{"missing bucket", OSSOptions{Endpoint: "https://oss.example"}, true},
		{"HTTP rejected", OSSOptions{Endpoint: "http://oss.example", Region: "region", Bucket: "test-bucket"}, true},
		{"URL credentials rejected", OSSOptions{Endpoint: "https://user@oss.example", Region: "region", Bucket: "test-bucket"}, true},
		{"URL path rejected", OSSOptions{Endpoint: "https://oss.example/path", Region: "region", Bucket: "test-bucket"}, true},
		{"missing region", OSSOptions{Endpoint: "https://oss.example", Bucket: "test-bucket"}, true},
		{"unsafe prefix", OSSOptions{Endpoint: "https://oss.example", Region: "region", Bucket: "test-bucket", Prefix: "../other"}, true},
		{"valid", OSSOptions{Endpoint: "https://oss.example", Region: "region", Bucket: "test-bucket", Prefix: "/checkpoints/"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, err := newOSSStore(tt.opts)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.opts.Bucket == "" {
				assert.Nil(t, store)
				return
			}
			assert.Equal(t, "checkpoints", store.opts.Prefix)
			assert.Equal(t, DefaultTransferTimeout, store.opts.TransferTimeout)
			assert.Equal(t, DefaultMaxCheckpointBytes, store.opts.MaxCheckpointBytes)
		})
	}
}

func TestValidateArtifactManifest(t *testing.T) {
	file := artifactFile{Path: "memory", Size: 3, Mode: 0o600, SHA256: digestBytes([]byte("vm!"))}
	for _, tt := range []struct {
		name    string
		mutate  func(*artifactManifest)
		wantErr bool
	}{
		{"valid", func(*artifactManifest) {}, false},
		{"wrong UID", func(m *artifactManifest) { m.UID = "other" }, true},
		{"wrong version", func(m *artifactManifest) { m.Version = 2 }, true},
		{"empty", func(m *artifactManifest) { m.Files = nil }, true},
		{"traversal", func(m *artifactManifest) { m.Files[0].Path = "../escape" }, true},
		{"absolute", func(m *artifactManifest) { m.Files[0].Path = "/escape" }, true},
		{"backslash", func(m *artifactManifest) { m.Files[0].Path = `a\b` }, true},
		{"reserved manifest", func(m *artifactManifest) { m.Files[0].Path = ossManifestName }, true},
		{"duplicate", func(m *artifactManifest) { m.Files = append(m.Files, file) }, true},
		{"missing parent", func(m *artifactManifest) { m.Files[0].Path = "dir/memory" }, true},
		{"file as parent", func(m *artifactManifest) {
			child := file
			child.Path = "memory/child"
			m.Files = append(m.Files, child)
		}, true},
		{"invalid mode", func(m *artifactManifest) { m.Files[0].Mode = 0o1777 }, true},
		{"negative size", func(m *artifactManifest) { m.Files[0].Size = -1 }, true},
		{"over limit", func(m *artifactManifest) { m.Files[0].Size = 11 }, true},
		{"total over limit", func(m *artifactManifest) {
			m.Files[0].Size = 6
			extra := file
			extra.Path = "extra"
			extra.Size = 6
			m.Files = append(m.Files, extra)
		}, true},
		{"bad checksum", func(m *artifactManifest) { m.Files[0].SHA256 = strings.Repeat("z", 64) }, true},
		{"directory with data", func(m *artifactManifest) { m.Files[0].Directory = true }, true},
		{"valid nested", func(m *artifactManifest) {
			m.Files[0].Path = "dir/memory"
			m.Files = append([]artifactFile{{Path: "dir", Directory: true, Mode: 0o700}}, m.Files...)
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := &artifactManifest{Version: 1, UID: "uid", Files: []artifactFile{file}}
			tt.mutate(m)
			err := validateArtifactManifest(m, "uid", 10)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestBuildArtifactManifest(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		empty, symlink, cancelled bool
		limit                     int64
		wantErr                   bool
	}{
		{"valid", false, false, false, 100, false},
		{"empty", true, false, false, 100, true},
		{"symlink", false, true, false, 100, true},
		{"size limit", false, false, false, 2, true},
		{"cancelled", false, false, true, 100, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if !tt.empty {
				require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(root, "dir", "memory"), []byte("vm!"), 0o600))
			}
			if tt.symlink {
				require.NoError(t, os.Symlink("dir/memory", filepath.Join(root, "link")))
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelled {
				cancel()
			}
			m, err := buildArtifactManifest(ctx, root, "uid", tt.limit)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, m.Files, 2)
			assert.Equal(t, "dir/memory", m.Files[1].Path)
			assert.Equal(t, digestBytes([]byte("vm!")), m.Files[1].SHA256)
			require.NoError(t, validateArtifactManifest(m, "uid", tt.limit))
		})
	}
}

func TestWriteArtifact(t *testing.T) {
	data := append(make([]byte, 2<<20), []byte("vm!")...)
	for _, tt := range []struct {
		name      string
		body      []byte
		digest    string
		cancelled bool
		wantErr   bool
	}{
		{"sparse", data, digestBytes(data), false, false},
		{"short", data[:10], digestBytes(data), false, true},
		{"long", append(bytes.Clone(data), 'x'), digestBytes(data), false, true},
		{"corrupt", data, strings.Repeat("a", 64), false, true},
		{"cancelled", data, digestBytes(data), true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "memory")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelled {
				cancel()
			}
			err := writeArtifact(ctx, filename, bytes.NewReader(tt.body), artifactFile{Size: int64(len(data)), Mode: 0o640, SHA256: tt.digest})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, err := os.ReadFile(filename)
			require.NoError(t, err)
			assert.Equal(t, data, got)
			info, err := os.Stat(filename)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
			assert.Equal(t, int64(len(data)), info.Size())
		})
	}
}

func TestOSSTransfer(t *testing.T) {
	for _, scenario := range []string{"roundtrip", "manifest corrupt", "artifact corrupt", "artifact missing", "outside scope"} {
		t.Run(scenario, func(t *testing.T) {
			store, objects := newTestOSSObjects(t, nil)
			cp := newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory)
			cp.Status.CheckpointId = checkpointIDFor(cp)
			source := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(source, "dir"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(source, "dir", "memory"), []byte("vm!"), 0o640))
			loc, err := store.upload(context.Background(), cp, source)
			require.NoError(t, err)
			require.Len(t, loc.SHA256, 64)
			cp.Status.CheckpointLocation = &agentsv1alpha1.CheckpointSource{Type: agentsv1alpha1.CheckpointSourceTypeRemote, Remote: loc}
			switch scenario {
			case "manifest corrupt":
				objects.Store(path.Join(loc.Path, ossManifestName), []byte("{}"))
			case "artifact corrupt":
				objects.Store(path.Join(loc.Path, "dir/memory"), []byte("bad"))
			case "artifact missing":
				objects.Delete(path.Join(loc.Path, "dir/memory"))
			case "outside scope":
				cp.Status.CheckpointLocation.Remote.Path = "another/default/checkpoint"
			}
			destination := filepath.Join(t.TempDir(), cp.Status.CheckpointId)
			err = store.download(context.Background(), cp, destination)
			if scenario != "roundtrip" {
				require.Error(t, err)
				_, statErr := os.Stat(destination)
				assert.ErrorIs(t, statErr, os.ErrNotExist)
				entries, readErr := os.ReadDir(filepath.Dir(destination))
				require.NoError(t, readErr)
				assert.Empty(t, entries, "failed downloads must not leave temporary or published directories")
				return
			}
			require.NoError(t, err)
			m, err := buildArtifactManifest(context.Background(), destination, string(cp.UID), store.opts.MaxCheckpointBytes)
			require.NoError(t, err)
			encoded, err := json.Marshal(m)
			require.NoError(t, err)
			assert.Equal(t, loc.SHA256, digestBytes(encoded))
			objects.Store(loc.Path+"-other/keep", []byte("keep"))
			require.NoError(t, store.remove(context.Background(), cp))
			_, exists := objects.Load(path.Join(loc.Path, ossManifestName))
			assert.False(t, exists)
			_, exists = objects.Load(loc.Path + "-other/keep")
			assert.True(t, exists)
		})
	}
}

func TestOSSMultipart(t *testing.T) {
	for _, scenario := range []string{"success", "failed part", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var mu sync.Mutex
			var parts int
			var completed, aborted bool
			store := newTestOSSStore(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
					_, err := io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>test-bucket</Bucket><Key>memory</Key><UploadId>upload-1</UploadId></InitiateMultipartUploadResult>`)
					assert.NoError(t, err)
				case r.Method == http.MethodPut && r.URL.Query().Has("partNumber"):
					parts++
					_, err := io.Copy(io.Discard, r.Body)
					assert.NoError(t, err)
					if scenario == "cancelled" {
						cancel()
						return
					}
					if scenario == "failed part" {
						http.Error(w, "failed part", http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("ETag", `"test-etag"`)
				case r.Method == http.MethodPost && r.URL.Query().Has("uploadId"):
					completed = true
					_, err := io.WriteString(w, `<CompleteMultipartUploadResult><ETag>test-etag</ETag></CompleteMultipartUploadResult>`)
					assert.NoError(t, err)
				case r.Method == http.MethodDelete && r.URL.Query().Has("uploadId"):
					aborted = true
					w.WriteHeader(http.StatusNoContent)
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			})
			filename := filepath.Join(t.TempDir(), "memory")
			f, err := os.Create(filename)
			require.NoError(t, err)
			require.NoError(t, f.Truncate(ossPartSize+1))
			require.NoError(t, f.Close())
			bucket, err := store.bucket()
			require.NoError(t, err)
			err = putArtifact(ctx, bucket, "memory", filename, ossPartSize+1)
			mu.Lock()
			defer mu.Unlock()
			if scenario != "success" {
				require.Error(t, err)
				assert.True(t, aborted)
				assert.False(t, completed)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 2, parts)
				assert.True(t, completed)
				assert.False(t, aborted)
			}
		})
	}
}
