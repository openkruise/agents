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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

const (
	ossManifestName           = ".agent-manifest.json"
	ossPartSize               = int64(32 << 20)
	maxManifestBytes          = 4 << 20
	DefaultTransferTimeout    = 20 * time.Minute
	DefaultMaxCheckpointBytes = int64(64 << 30)
)

// OSSOptions preserves local storage behavior when Bucket is empty.
// Endpoint, Bucket, and Prefix are deployment settings, never Pod or Checkpoint annotations.
type OSSOptions struct {
	Endpoint           string
	Region             string
	Bucket             string
	Prefix             string
	CredentialsFile    string
	TransferTimeout    time.Duration
	MaxCheckpointBytes int64
}

type ossStore struct {
	opts OSSOptions
	// A custom client may supply a private CA; nil uses the SDK's default HTTPS verification.
	httpClient *http.Client
}

type artifactManifest struct {
	Version int            `json:"version"`
	UID     string         `json:"uid"`
	Files   []artifactFile `json:"files"`
}

type artifactFile struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Mode      uint32 `json:"mode"`
	SHA256    string `json:"sha256"`
	Directory bool   `json:"directory,omitempty"`
}

func newOSSStore(opts OSSOptions) (*ossStore, error) {
	if opts.Bucket == "" {
		if opts.Endpoint != "" || opts.Region != "" || opts.CredentialsFile != "" || opts.Prefix != "" {
			return nil, fmt.Errorf("OSS bucket is required when OSS is configured")
		}
		return nil, nil
	}
	u, err := url.Parse(opts.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("OSS endpoint must be an HTTPS origin")
	}
	if err := oss.CheckBucketName(opts.Bucket); err != nil {
		return nil, err
	}
	if opts.Region == "" {
		return nil, fmt.Errorf("OSS region is required")
	}
	opts.Prefix = strings.Trim(opts.Prefix, "/")
	if opts.Prefix != "" && !safeArtifactPath(opts.Prefix) {
		return nil, fmt.Errorf("invalid OSS prefix")
	}
	if opts.TransferTimeout <= 0 {
		opts.TransferTimeout = DefaultTransferTimeout
	}
	if opts.MaxCheckpointBytes <= 0 {
		opts.MaxCheckpointBytes = DefaultMaxCheckpointBytes
	}
	return &ossStore{opts: opts}, nil
}

// Reload the mounted credentials for each transfer to support AK/STS rotation without restarting the agent.
func (s *ossStore) bucket() (*oss.Bucket, error) {
	creds := struct {
		ID     string `json:"accessKeyId"`
		Secret string `json:"accessKeySecret"`
		Token  string `json:"securityToken"`
	}{ID: os.Getenv("ALIBABA_CLOUD_ACCESS_KEY_ID"), Secret: os.Getenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET"), Token: os.Getenv("ALIBABA_CLOUD_SECURITY_TOKEN")}
	if s.opts.CredentialsFile != "" {
		data, err := os.ReadFile(s.opts.CredentialsFile)
		if err != nil {
			return nil, fmt.Errorf("read OSS credentials: %w", err)
		}
		creds.ID, creds.Secret, creds.Token = "", "", ""
		if err := json.Unmarshal(data, &creds); err != nil {
			return nil, fmt.Errorf("invalid OSS credentials JSON")
		}
	}
	if creds.ID == "" || creds.Secret == "" {
		return nil, fmt.Errorf("OSS credentials are missing")
	}
	options := []oss.ClientOption{oss.SecurityToken(creds.Token), oss.AuthVersion(oss.AuthV4), oss.Region(s.opts.Region), oss.Timeout(10, 120)}
	if s.httpClient != nil {
		options = append(options, oss.HTTPClient(s.httpClient))
	}
	cli, err := oss.New(s.opts.Endpoint, creds.ID, creds.Secret, options...)
	if err != nil {
		return nil, fmt.Errorf("create OSS client: %w", err)
	}
	return cli.Bucket(s.opts.Bucket)
}

func (s *ossStore) location(cp *agentsv1alpha1.Checkpoint) *agentsv1alpha1.RemoteCheckpointSource {
	return &agentsv1alpha1.RemoteCheckpointSource{Endpoint: "oss://" + s.opts.Bucket, Path: path.Join(s.opts.Prefix, cp.Namespace, checkpointIDFor(cp))}
}

func (s *ossStore) validateLocation(cp *agentsv1alpha1.Checkpoint, loc *agentsv1alpha1.RemoteCheckpointSource) error {
	want := s.location(cp)
	if cp.UID == "" || cp.Status.CheckpointId != checkpointIDFor(cp) || loc == nil || loc.Endpoint != want.Endpoint || loc.Path != want.Path {
		return fmt.Errorf("checkpoint OSS location is outside this agent's configured scope")
	}
	return nil
}

func safeArtifactPath(p string) bool {
	return p != "" && p != "." && p != ".." && !strings.HasPrefix(p, "/") && path.Clean(p) == p && !strings.HasPrefix(p, "../") && !strings.ContainsAny(p, "\\\x00")
}

func digestBytes(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func buildArtifactManifest(ctx context.Context, root, uid string, limit int64) (*artifactManifest, error) {
	manifest := &artifactManifest{Version: 1, UID: uid}
	var total int64
	err := filepath.WalkDir(root, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if filename == root {
			if !entry.IsDir() {
				return fmt.Errorf("artifact root is not a directory")
			}
			return nil
		}
		rel, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !safeArtifactPath(rel) || rel == ossManifestName {
			return fmt.Errorf("invalid artifact path %q", rel)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return fmt.Errorf("unsupported checkpoint artifact %q: symlinks and special files are not portable", rel)
		}
		file := artifactFile{Path: rel, Mode: uint32(info.Mode().Perm()), Directory: info.IsDir()}
		if !file.Directory {
			file.Size = info.Size()
			if file.Size > limit-total {
				return fmt.Errorf("checkpoint exceeds configured size limit")
			}
			total += file.Size
			f, err := os.Open(filename)
			if err != nil {
				return err
			}
			h := sha256.New()
			copied, copyErr := io.Copy(h, contextReader{ctx, f})
			if err := errors.Join(copyErr, f.Close()); err != nil {
				return err
			}
			if copied != file.Size {
				return fmt.Errorf("checkpoint artifact changed while hashing %q", rel)
			}
			file.SHA256 = hex.EncodeToString(h.Sum(nil))
		}
		manifest.Files = append(manifest.Files, file)
		if len(manifest.Files) > 10000 {
			return fmt.Errorf("too many checkpoint artifacts")
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("build checkpoint manifest: %w", err)
	}
	if len(manifest.Files) == 0 {
		return nil, fmt.Errorf("checkpoint artifact directory is empty")
	}
	return manifest, nil
}

func (s *ossStore) upload(ctx context.Context, cp *agentsv1alpha1.Checkpoint, root string) (*agentsv1alpha1.RemoteCheckpointSource, error) {
	ctx, cancel := context.WithTimeout(ctx, s.opts.TransferTimeout)
	defer cancel()
	loc := s.location(cp)
	if err := s.validateLocation(cp, loc); err != nil {
		return nil, err
	}
	manifest, err := buildArtifactManifest(ctx, root, string(cp.UID), s.opts.MaxCheckpointBytes)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestBytes {
		return nil, fmt.Errorf("checkpoint manifest is too large")
	}
	bucket, err := s.bucket()
	if err != nil {
		return nil, err
	}
	for _, file := range manifest.Files {
		if file.Directory {
			continue
		}
		if err := putArtifact(ctx, bucket, path.Join(loc.Path, file.Path), filepath.Join(root, filepath.FromSlash(file.Path)), file.Size); err != nil {
			return nil, fmt.Errorf("upload checkpoint artifact %q: %w", file.Path, err)
		}
	}
	// Publish the manifest last; the Checkpoint can succeed only after every object is uploaded.
	if err := bucket.PutObject(path.Join(loc.Path, ossManifestName), bytes.NewReader(data), oss.WithContext(ctx)); err != nil {
		return nil, fmt.Errorf("publish checkpoint manifest: %w", err)
	}
	loc.SHA256 = digestBytes(data)
	return loc, nil
}

func putArtifact(ctx context.Context, bucket *oss.Bucket, key, filename string, size int64) (err error) {
	if size < ossPartSize {
		return bucket.PutObjectFromFile(key, filename, oss.WithContext(ctx))
	}
	upload, err := bucket.InitiateMultipartUpload(key, oss.WithContext(ctx))
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, bucket.AbortMultipartUpload(upload, oss.WithContext(cleanupCtx)))
	}()
	var parts []oss.UploadPart
	partSize := max(ossPartSize, (size+9999)/10000)
	for offset := int64(0); offset < size; offset += partSize {
		if err = ctx.Err(); err != nil {
			return err
		}
		part, partErr := bucket.UploadPartFromFile(upload, filename, offset, min(partSize, size-offset), len(parts)+1, oss.WithContext(ctx))
		if partErr != nil {
			return partErr
		}
		parts = append(parts, part)
	}
	_, err = bucket.CompleteMultipartUpload(upload, parts, oss.WithContext(ctx))
	return err
}

func (s *ossStore) download(ctx context.Context, cp *agentsv1alpha1.Checkpoint, root string) (err error) {
	if cp.Status.CheckpointLocation == nil {
		return fmt.Errorf("checkpoint has no remote location")
	}
	loc := cp.Status.CheckpointLocation.Remote
	if err := s.validateLocation(cp, loc); err != nil {
		return err
	}
	if len(loc.SHA256) != 64 {
		return fmt.Errorf("OSS checkpoint has no manifest SHA256")
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.TransferTimeout)
	defer cancel()
	bucket, err := s.bucket()
	if err != nil {
		return err
	}
	body, err := bucket.GetObject(path.Join(loc.Path, ossManifestName), oss.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("download manifest: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(body, maxManifestBytes+1))
	if err := errors.Join(readErr, body.Close()); err != nil {
		return err
	}
	if len(data) > maxManifestBytes || digestBytes(data) != loc.SHA256 {
		return fmt.Errorf("checkpoint manifest checksum mismatch")
	}
	var manifest artifactManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("decode checkpoint manifest: %w", err)
	}
	if err := validateArtifactManifest(&manifest, string(cp.UID), s.opts.MaxCheckpointBytes); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(root), ".download-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(staging)) }()
	for _, file := range manifest.Files {
		filename := filepath.Join(staging, filepath.FromSlash(file.Path))
		if file.Directory {
			if err := os.MkdirAll(filename, 0o700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
			return err
		}
		body, err := bucket.GetObject(path.Join(loc.Path, file.Path), oss.WithContext(ctx))
		if err != nil {
			return fmt.Errorf("download artifact %q: %w", file.Path, err)
		}
		writeErr := writeArtifact(ctx, filename, body, file)
		if err := errors.Join(writeErr, body.Close()); err != nil {
			return fmt.Errorf("restore artifact %q: %w", file.Path, err)
		}
	}
	// The private temporary directory disallows symlinks; set directory permissions after writing children.
	for i := len(manifest.Files) - 1; i >= 0; i-- {
		file := manifest.Files[i]
		if file.Directory {
			dir := filepath.Join(staging, filepath.FromSlash(file.Path))
			if err := os.Chmod(dir, os.FileMode(file.Mode)); err != nil {
				return err
			}
			if err := syncDirectory(dir); err != nil {
				return err
			}
		}
	}
	if err := syncDirectory(staging); err != nil {
		return err
	}
	if err := os.Rename(staging, root); err != nil {
		return fmt.Errorf("publish downloaded checkpoint: %w", err)
	}
	return syncDirectory(filepath.Dir(root))
}

func validateArtifactManifest(m *artifactManifest, uid string, limit int64) error {
	if m.Version != 1 || m.UID != uid || len(m.Files) == 0 || len(m.Files) > 10000 {
		return fmt.Errorf("invalid checkpoint manifest identity or version")
	}
	seen := make(map[string]bool)
	directories := make(map[string]bool)
	var total int64
	for _, file := range m.Files {
		if !safeArtifactPath(file.Path) || file.Path == ossManifestName || seen[file.Path] || file.Mode > 0o777 || file.Size < 0 || file.Size > limit-total {
			return fmt.Errorf("invalid checkpoint manifest entry %q", file.Path)
		}
		parent := path.Dir(file.Path)
		if parent != "." && !directories[parent] {
			return fmt.Errorf("artifact parent directory is missing: %q", file.Path)
		}
		seen[file.Path] = true
		if file.Directory {
			if file.Size != 0 || file.SHA256 != "" {
				return fmt.Errorf("invalid directory metadata: %q", file.Path)
			}
			directories[file.Path] = true
		}
		if !file.Directory {
			if hash, err := hex.DecodeString(file.SHA256); err != nil || len(hash) != sha256.Size {
				return fmt.Errorf("invalid artifact checksum")
			}
			total += file.Size
		}
	}
	return nil
}

func writeArtifact(ctx context.Context, filename string, body io.Reader, file artifactFile) (err error) {
	f, err := os.OpenFile(filename, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	h := sha256.New()
	reader := io.TeeReader(io.LimitReader(contextReader{ctx, body}, file.Size+1), h)
	// Seek over all-zero blocks to preserve sparse images without exhausting local disk space.
	buffer := make([]byte, 1<<20)
	zeros := make([]byte, len(buffer))
	var written int64
	for {
		n, readErr := io.ReadFull(reader, buffer)
		if n > 0 {
			written += int64(n)
			if written > file.Size {
				return fmt.Errorf("artifact exceeds manifest size")
			}
			if bytes.Equal(buffer[:n], zeros[:n]) {
				_, err = f.Seek(int64(n), io.SeekCurrent)
			} else {
				_, err = f.Write(buffer[:n])
			}
			if err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if written != file.Size || hex.EncodeToString(h.Sum(nil)) != file.SHA256 {
		return fmt.Errorf("artifact size or SHA256 mismatch")
	}
	if err := f.Truncate(file.Size); err != nil {
		return err
	}
	if err := f.Chmod(os.FileMode(file.Mode)); err != nil {
		return err
	}
	return f.Sync()
}

func (s *ossStore) remove(ctx context.Context, cp *agentsv1alpha1.Checkpoint) error {
	loc := s.location(cp)
	if cp.Status.CheckpointLocation != nil && cp.Status.CheckpointLocation.Type == agentsv1alpha1.CheckpointSourceTypeRemote {
		loc = cp.Status.CheckpointLocation.Remote
	}
	if err := s.validateLocation(cp, loc); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.TransferTimeout)
	defer cancel()
	bucket, err := s.bucket()
	if err != nil {
		return err
	}
	prefix := loc.Path + "/"
	marker := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		listed, err := bucket.ListObjects(oss.Prefix(prefix), oss.Marker(marker), oss.MaxKeys(1000), oss.WithContext(ctx))
		if err != nil {
			return err
		}
		for _, object := range listed.Objects {
			if !strings.HasPrefix(object.Key, prefix) {
				return fmt.Errorf("OSS returned object outside checkpoint prefix")
			}
			if err := bucket.DeleteObject(object.Key, oss.WithContext(ctx)); err != nil {
				return err
			}
		}
		if !listed.IsTruncated {
			return nil
		}
		if listed.NextMarker == "" || listed.NextMarker == marker {
			return fmt.Errorf("OSS listing did not advance")
		}
		marker = listed.NextMarker
	}
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
