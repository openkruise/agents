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

package sandboxcr

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/utils/logs/logstest"
)

const (
	secretTestNamespace = "sandbox-system"
	secretTestTeam      = "team-a"
	secretOtherTeam     = "team-b"
)

// newSecretTestInfra returns an Infra whose cache assigns the Secret UID and
// creation timestamp the fake client leaves empty.
func newSecretTestInfra(t *testing.T, objects ...client.Object) (*Infra, client.Client) {
	t.Helper()
	cache, fc, err := cachetest.NewTestCache(t, objects...)
	require.NoError(t, err)
	provider := cachetest.InterceptClient(cache, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if secret, ok := obj.(*corev1.Secret); ok && secret.UID == "" {
				secret.UID = uuid.NewUUID()
				// The apiserver stores creationTimestamp with second precision.
				secret.CreationTimestamp = metav1.Now().Rfc3339Copy()
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	return &Infra{Cache: provider}, fc
}

func createTestSecret(t *testing.T, i *Infra, team, name, value string) *infra.SecretInfo {
	t.Helper()
	info, err := i.CreateSecret(t.Context(), infra.CreateSecretOptions{
		Namespace: secretTestNamespace, Team: team, Name: name, Value: value,
	})
	require.NoError(t, err)
	return info
}

func getStoredSecret(t *testing.T, c client.Client, team, name string) *corev1.Secret {
	t.Helper()
	obj := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{
		Namespace: secretTestNamespace, Name: e2bSecretObjectName(team, name),
	}, obj))
	return obj
}

func requireSecretCode(t *testing.T, err error, code managererrors.ErrorCode, cause error) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, code, managererrors.GetErrCode(err))
	require.ErrorIs(t, err, cause)
}

// A Forbidden answer is the one storage failure with a known remedy, so it is
// logged with the Role to deploy. The remedy stays out of the response.
func TestSecretWriteForbiddenLogsRemedy(t *testing.T) {
	logs := logstest.New(t)
	i, _ := newSecretTestInfra(t)
	forbidden := apierrors.NewForbidden(corev1.Resource("secrets"), "e2b-secret-x", errors.New("access denied"))
	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return forbidden
		},
	})

	_, err := i.CreateSecret(t.Context(), infra.CreateSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, Name: "db", Value: "v",
	})

	requireSecretCode(t, err, managererrors.ErrorInternal, managererrors.ErrSecretStorageFailed)
	assert.ErrorIs(t, err, forbidden)
	logged := logs.String()
	assert.Contains(t, logged, "sandbox-manager-e2b-secrets")
	assert.Contains(t, logged, secretTestNamespace)
	assert.NotContains(t, err.Error(), "sandbox-manager-e2b-secrets")
}

func TestCreateSecret(t *testing.T) {
	randomized := "${e2b.secrets.v2." + strings.Repeat("a", 43) + "}"
	tests := []struct {
		name            string
		maxSecrets      int
		prepare         func(t *testing.T, i *Infra)
		opts            infra.CreateSecretOptions
		wantCode        managererrors.ErrorCode
		wantCause       error
		wantAnnotations map[string]string
	}{
		{
			name: "plain value",
			opts: infra.CreateSecretOptions{Team: secretTestTeam, Name: "db-password", Value: "s3cr3t"},
			wantAnnotations: map[string]string{
				agentsv1alpha1.AnnotationE2BSecretTeam:    secretTestTeam,
				agentsv1alpha1.AnnotationE2BSecretName:    "db-password",
				agentsv1alpha1.AnnotationE2BSecretVersion: "1",
			},
		},
		{
			name: "metadata and randomized placeholder",
			opts: infra.CreateSecretOptions{
				Team: secretTestTeam, Name: "token", Value: "v", Metadata: map[string]string{"env": "prod"},
				RandomizedPlaceholder: randomized,
			},
			wantAnnotations: map[string]string{
				agentsv1alpha1.AnnotationE2BSecretTeam:                  secretTestTeam,
				agentsv1alpha1.AnnotationE2BSecretName:                  "token",
				agentsv1alpha1.AnnotationE2BSecretVersion:               "1",
				agentsv1alpha1.AnnotationE2BSecretMetadata:              `{"env":"prod"}`,
				agentsv1alpha1.AnnotationE2BSecretRandomizedPlaceholder: randomized,
			},
		},
		{
			name:    "duplicate name in the team",
			prepare: func(t *testing.T, i *Infra) { createTestSecret(t, i, secretTestTeam, "dup", "old") },
			opts:    infra.CreateSecretOptions{Team: secretTestTeam, Name: "dup", Value: "new"},
			// The cached same-name object answers before the count limit.
			maxSecrets: 1,
			wantCode:   managererrors.ErrorConflict,
			wantCause:  managererrors.ErrSecretAlreadyExists,
		},
		{
			name:       "count limit reached",
			prepare:    func(t *testing.T, i *Infra) { createTestSecret(t, i, secretTestTeam, "first", "v") },
			opts:       infra.CreateSecretOptions{Team: secretTestTeam, Name: "second", Value: "v"},
			maxSecrets: 1,
			wantCode:   managererrors.ErrorQuotaExceeded,
			wantCause:  managererrors.ErrSecretLimitExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, fc := newSecretTestInfra(t)
			if tt.prepare != nil {
				tt.prepare(t, i)
			}
			tt.opts.Namespace = secretTestNamespace
			tt.opts.MaxSecrets = tt.maxSecrets

			info, err := i.CreateSecret(t.Context(), tt.opts)
			if tt.wantCode != "" {
				requireSecretCode(t, err, tt.wantCode, tt.wantCause)
				return
			}
			require.NoError(t, err)

			obj := getStoredSecret(t, fc, tt.opts.Team, tt.opts.Name)
			assert.True(t, strings.HasPrefix(obj.Name, "e2b-secret-"))
			assert.Equal(t, corev1.SecretTypeOpaque, obj.Type)
			assert.Equal(t, map[string][]byte{e2bSecretValueKey: []byte(tt.opts.Value)}, obj.Data)

			annotations := obj.GetAnnotations()
			updatedAt := annotations[agentsv1alpha1.AnnotationE2BSecretUpdatedAt]
			assert.Regexp(t, `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`, updatedAt)
			delete(annotations, agentsv1alpha1.AnnotationE2BSecretUpdatedAt)
			assert.Equal(t, tt.wantAnnotations, annotations)

			assert.Equal(t, e2bSecretID(obj.UID), info.ID)
			assert.Equal(t, "sec_"+strings.ReplaceAll(string(obj.UID), "-", ""), info.ID)
			assert.Equal(t, tt.opts.Team, info.Team)
			assert.Equal(t, tt.opts.Name, info.Name)
			assert.Equal(t, int64(1), info.CurrentVersion)
			assert.Equal(t, tt.opts.RandomizedPlaceholder, info.RandomizedPlaceholder)
			// Compare the instants: the stored object comes back through a JSON round
			// trip, which leaves its timestamp in the local zone, while the created
			// object carries UTC.
			assert.Equal(t, obj.CreationTimestamp.Time.UTC(), info.CreatedAt.UTC())
			assert.False(t, info.UpdatedAt.Before(info.CreatedAt))
			if tt.opts.Metadata == nil {
				assert.Equal(t, map[string]string{}, info.Metadata)
			} else {
				assert.Equal(t, tt.opts.Metadata, info.Metadata)
			}
		})
	}
}

func TestCreateSecretSameNameInDifferentTeams(t *testing.T) {
	i, fc := newSecretTestInfra(t)
	first := createTestSecret(t, i, secretTestTeam, "shared", "a")
	second, createErr := i.CreateSecret(t.Context(), infra.CreateSecretOptions{
		Namespace: secretTestNamespace, Team: secretOtherTeam, Name: "shared", Value: "b",
	})
	require.NoError(t, createErr)

	assert.NotEqual(t, first.ID, second.ID)
	assert.NotEqual(t, e2bSecretObjectName(secretTestTeam, "shared"), e2bSecretObjectName(secretOtherTeam, "shared"))
	assert.Equal(t, []byte("a"), getStoredSecret(t, fc, secretTestTeam, "shared").Data[e2bSecretValueKey])
	assert.Equal(t, []byte("b"), getStoredSecret(t, fc, secretOtherTeam, "shared").Data[e2bSecretValueKey])
}

func TestGetSecret(t *testing.T) {
	i, _ := newSecretTestInfra(t)
	owned := createTestSecret(t, i, secretTestTeam, "db", "a")
	foreign := createTestSecret(t, i, secretOtherTeam, "db", "b")

	tests := []struct {
		name     string
		team     string
		secretID string
		wantName string
		notFound bool
	}{
		{name: "by public ID", team: secretTestTeam, secretID: owned.ID, wantName: "db"},
		{name: "by canonical name", team: secretTestTeam, secretID: "db", wantName: "db"},
		{name: "public ID of another team", team: secretTestTeam, secretID: foreign.ID, notFound: true},
		{name: "another team resolves its own name", team: secretOtherTeam, secretID: "db", wantName: "db"},
		{name: "unknown name", team: secretTestTeam, secretID: "missing", notFound: true},
		{name: "non-canonical upper-case name", team: secretTestTeam, secretID: "DB", notFound: true},
		{name: "empty ID", team: secretTestTeam, secretID: "", notFound: true},
		{name: "well-formed unknown public ID", team: secretTestTeam, secretID: "sec_" + strings.Repeat("0", 32), notFound: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := i.GetSecret(t.Context(), infra.GetSecretOptions{
				Namespace: secretTestNamespace, Team: tt.team, SecretID: tt.secretID,
			})
			if tt.notFound {
				requireSecretCode(t, err, managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, info.Name)
			assert.Equal(t, tt.team, info.Team)
		})
	}
}

func TestListSecrets(t *testing.T) {
	i, fc := newSecretTestInfra(t)
	createTestSecret(t, i, secretTestTeam, "one", "1")
	createTestSecret(t, i, secretTestTeam, "two", "2")
	createTestSecret(t, i, secretOtherTeam, "three", "3")
	// A Secret without the team annotations is not an E2B secret.
	require.NoError(t, fc.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "unrelated", Namespace: secretTestNamespace,
	}}))

	infos, err := i.ListSecrets(t.Context(), infra.ListSecretsOptions{Namespace: secretTestNamespace, Team: secretTestTeam})
	require.NoError(t, err)
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		assert.Equal(t, secretTestTeam, info.Team)
		names = append(names, info.Name)
	}
	assert.ElementsMatch(t, []string{"one", "two"}, names)
}

func TestUpdateSecret(t *testing.T) {
	newValue := "v2"
	tests := []struct {
		name        string
		prepare     func(t *testing.T, i *Infra) string
		optsValue   *string
		optsMeta    map[string]string
		wantVersion int64
		wantValue   string
		wantMeta    map[string]string
		notFound    bool
	}{
		{
			name: "value change increments the version and keeps metadata",
			prepare: func(t *testing.T, i *Infra) string {
				return createTestSecret(t, i, secretTestTeam, "db", "v1").ID
			},
			optsValue: &newValue, optsMeta: map[string]string{"env": "dev"},
			wantVersion: 2, wantValue: "v2", wantMeta: map[string]string{"env": "dev"},
		},
		{
			name: "metadata only keeps the version and the value",
			prepare: func(t *testing.T, i *Infra) string {
				return createTestSecret(t, i, secretTestTeam, "db", "v1").ID
			},
			optsMeta: map[string]string{"env": "dev"}, wantVersion: 1, wantValue: "v1", wantMeta: map[string]string{"env": "dev"},
		},
		{
			name: "empty metadata clears it",
			prepare: func(t *testing.T, i *Infra) string {
				_, err := i.CreateSecret(t.Context(), infra.CreateSecretOptions{
					Namespace: secretTestNamespace, Team: secretTestTeam, Name: "db", Value: "v1",
					Metadata: map[string]string{"env": "dev"},
				})
				require.NoError(t, err)
				return "db"
			},
			optsMeta: map[string]string{}, wantVersion: 1, wantValue: "v1", wantMeta: map[string]string{},
		},
		{
			name: "addressed by canonical name",
			prepare: func(t *testing.T, i *Infra) string {
				createTestSecret(t, i, secretTestTeam, "db", "v1")
				return "db"
			},
			optsValue: &newValue, wantVersion: 2, wantValue: "v2", wantMeta: map[string]string{},
		},
		{
			name: "another team's secret is not found",
			prepare: func(t *testing.T, i *Infra) string {
				return createTestSecret(t, i, secretOtherTeam, "db", "v1").ID
			},
			optsValue: &newValue, notFound: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, fc := newSecretTestInfra(t)
			secretID := tt.prepare(t, i)

			info, err := i.UpdateSecret(t.Context(), infra.UpdateSecretOptions{
				Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: secretID,
				Value: tt.optsValue, Metadata: tt.optsMeta,
			})
			if tt.notFound {
				requireSecretCode(t, err, managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
				assert.Equal(t, []byte("v1"), getStoredSecret(t, fc, secretOtherTeam, "db").Data[e2bSecretValueKey])
				return
			}
			require.NoError(t, err)

			obj := getStoredSecret(t, fc, secretTestTeam, "db")
			assert.Equal(t, []byte(tt.wantValue), obj.Data[e2bSecretValueKey])
			annotations := obj.GetAnnotations()
			assert.Equal(t, tt.wantVersion, info.CurrentVersion)
			assert.Equal(t, tt.wantMeta, info.Metadata)
			assert.Equal(t, secretTestTeam, annotations[agentsv1alpha1.AnnotationE2BSecretTeam])
			_, hasMeta := annotations[agentsv1alpha1.AnnotationE2BSecretMetadata]
			assert.Equal(t, len(tt.wantMeta) > 0, hasMeta)
			assert.Equal(t, info.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"), annotations[agentsv1alpha1.AnnotationE2BSecretUpdatedAt])
			assert.False(t, info.UpdatedAt.Before(info.CreatedAt))
		})
	}
}

// A same-name re-creation during a conflict replaces the object: the old ID
// must then report not found and leave the new object untouched.
func TestUpdateSecretRejectsReplacedObject(t *testing.T) {
	i, fc := newSecretTestInfra(t)
	old := createTestSecret(t, i, secretTestTeam, "db", "old")
	require.NoError(t, i.DeleteSecret(t.Context(), infra.DeleteSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: old.ID,
	}))
	_ = createTestSecret(t, i, secretTestTeam, "db", "new")

	value := "overwritten"
	info, err := i.UpdateSecret(t.Context(), infra.UpdateSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: old.ID, Value: &value,
	})
	requireSecretCode(t, err, managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
	assert.Nil(t, info)
	assert.Equal(t, []byte("new"), getStoredSecret(t, fc, secretTestTeam, "db").Data[e2bSecretValueKey])

	err = i.DeleteSecret(t.Context(), infra.DeleteSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: old.ID,
	})
	requireSecretCode(t, err, managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
	assert.NotNil(t, getStoredSecret(t, fc, secretTestTeam, "db"))
}

// replaceStoredSecret deletes the object at key and re-creates it under the same
// name with a new UID and value, as another manager instance would after a
// client deleted and re-created the secret. It bypasses the intercepted client.
func replaceStoredSecret(ctx context.Context, c client.WithWatch, key client.ObjectKey) error {
	current := &corev1.Secret{}
	if err := c.Get(ctx, key, current); err != nil {
		return err
	}
	if err := c.Delete(ctx, current); err != nil {
		return err
	}
	replacement := current.DeepCopy()
	replacement.UID = uuid.NewUUID()
	replacement.ResourceVersion = ""
	replacement.Data[e2bSecretValueKey] = []byte("new")
	return c.Create(ctx, replacement)
}

// A same-name re-creation after the first lookup but before the re-read of a
// write is caught by the UID check in the retry loop: the write reports not
// found and the new object is left untouched, however the secret is addressed.
func TestUpdateSecretRejectsReplacedObjectOnRetry(t *testing.T) {
	for _, tt := range []struct {
		name    string
		address func(info *infra.SecretInfo) string
	}{
		{name: "by public ID", address: func(info *infra.SecretInfo) string { return info.ID }},
		{name: "by canonical name", address: func(info *infra.SecretInfo) string { return info.Name }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, fc := newSecretTestInfra(t)
			old := createTestSecret(t, i, secretTestTeam, "db", "old")
			key := client.ObjectKey{Namespace: secretTestNamespace, Name: e2bSecretObjectName(secretTestTeam, "db")}
			// The first lookup reads the original object; the re-read in the retry
			// loop happens after the replacement.
			var resolved atomic.Bool
			i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					err := c.List(ctx, list, opts...)
					resolved.Store(true)
					return err
				},
				Get: func(ctx context.Context, c client.WithWatch, gotKey client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if gotKey == key && resolved.Swap(true) {
						if err := replaceStoredSecret(ctx, c, key); err != nil {
							return err
						}
					}
					return c.Get(ctx, gotKey, obj, opts...)
				},
			})

			value := "overwritten"
			info, err := i.UpdateSecret(t.Context(), infra.UpdateSecretOptions{
				Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: tt.address(old), Value: &value,
			})
			requireSecretCode(t, err, managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
			assert.Nil(t, info)
			stored := getStoredSecret(t, fc, secretTestTeam, "db")
			assert.NotEqual(t, old.ID, e2bSecretID(stored.UID))
			assert.Equal(t, []byte("new"), stored.Data[e2bSecretValueKey])
			assert.Equal(t, "1", stored.Annotations[agentsv1alpha1.AnnotationE2BSecretVersion])
		})
	}
}

// A same-name re-creation between the first read and the DELETE makes the
// apiserver reject the stale preconditions; the re-read then finds another UID
// and the delete reports not found without touching the new object.
func TestDeleteSecretRejectsReplacedObjectOnRetry(t *testing.T) {
	i, fc := newSecretTestInfra(t)
	old := createTestSecret(t, i, secretTestTeam, "db", "old")

	var deletes atomic.Int32
	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if deletes.Add(1) == 1 {
				if err := replaceStoredSecret(ctx, c, client.ObjectKey{Namespace: secretTestNamespace, Name: obj.GetName()}); err != nil {
					return err
				}
				return apierrors.NewConflict(corev1.Resource("secrets"), obj.GetName(), errors.New("preconditions failed"))
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	requireSecretCode(t, i.DeleteSecret(t.Context(), infra.DeleteSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: old.ID,
	}), managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
	assert.EqualValues(t, 1, deletes.Load(), "the replaced object is not deleted on retry")
	stored := getStoredSecret(t, fc, secretTestTeam, "db")
	assert.NotEqual(t, old.ID, e2bSecretID(stored.UID))
	assert.Equal(t, []byte("new"), stored.Data[e2bSecretValueKey])
}

// TestDeleteSecretReportsVanishedTarget covers a target that is gone by the
// time the delete reaches the API server: it is reported as not found, the
// same as a target missing from the cache.
func TestDeleteSecretReportsVanishedTarget(t *testing.T) {
	i, _ := newSecretTestInfra(t)
	old := createTestSecret(t, i, secretTestTeam, "db", "old")

	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			return apierrors.NewNotFound(corev1.Resource("secrets"), obj.GetName())
		},
	})

	requireSecretCode(t, i.DeleteSecret(t.Context(), infra.DeleteSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: old.ID,
	}), managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
}

func TestUpdateSecretRetriesOnConflict(t *testing.T) {
	i, _ := newSecretTestInfra(t)
	created := createTestSecret(t, i, secretTestTeam, "db", "v1")

	var conflicts atomic.Int32
	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if conflicts.Add(1) == 1 {
				return apierrors.NewConflict(corev1.Resource("secrets"), obj.GetName(), errors.New("concurrent write"))
			}
			return c.Update(ctx, obj, opts...)
		},
	})

	value := "v2"
	info, err := i.UpdateSecret(t.Context(), infra.UpdateSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: created.ID, Value: &value,
	})
	require.NoError(t, err)
	assert.EqualValues(t, 2, conflicts.Load())
	// The failed attempt wrote nothing, so the version moves by exactly one.
	assert.Equal(t, int64(2), info.CurrentVersion)

	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		Update: func(ctx context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			return apierrors.NewConflict(corev1.Resource("secrets"), obj.GetName(), errors.New("concurrent write"))
		},
	})
	_, err = i.UpdateSecret(t.Context(), infra.UpdateSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: created.ID, Value: &value,
	})
	requireSecretCode(t, err, managererrors.ErrorInternal, managererrors.ErrSecretUpdateConflict)
	// The API layer returns the domain message as is, so it carries no error code prefix.
	var domainErr *managererrors.Error
	require.ErrorAs(t, err, &domainErr)
	assert.Equal(t, "secret was updated concurrently; retry the request", domainErr.Message)
}

// TestSecretWriteStopsWhenCanceled covers the wait between two attempts: a
// request canceled during it returns at once, as a storage error rather than a
// bare context error, and does not retry.
func TestSecretWriteStopsWhenCanceled(t *testing.T) {
	tests := []struct {
		name  string
		write func(ctx context.Context, i *Infra, created *infra.SecretInfo, value string) error
	}{
		{
			name: "update",
			write: func(ctx context.Context, i *Infra, created *infra.SecretInfo, value string) error {
				_, err := i.UpdateSecret(ctx, infra.UpdateSecretOptions{
					Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: created.ID, Value: &value,
				})
				return err
			},
		},
		{
			name: "delete",
			write: func(ctx context.Context, i *Infra, created *infra.SecretInfo, _ string) error {
				return i.DeleteSecret(ctx, infra.DeleteSecretOptions{
					Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: created.ID,
				})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, _ := newSecretTestInfra(t)
			created := createTestSecret(t, i, secretTestTeam, "db", "v1")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var writes atomic.Int32
			conflict := func(obj client.Object) error {
				writes.Add(1)
				cancel()
				return apierrors.NewConflict(corev1.Resource("secrets"), obj.GetName(), errors.New("concurrent write"))
			}
			i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					return conflict(obj)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					return conflict(obj)
				},
			})

			start := time.Now()
			err := tt.write(ctx, i, created, "v2")

			requireSecretCode(t, err, managererrors.ErrorInternal, managererrors.ErrSecretStorageFailed)
			assert.ErrorIs(t, err, context.Canceled)
			assert.EqualValues(t, 1, writes.Load(), "no further attempt after the cancel")
			// The one-write count above is the primary check; this bound only rules
			// out waiting for a backoff, with room for slow machines.
			assert.Less(t, time.Since(start), 5*secretRetryBaseDelay, "the wait ends with the request")
		})
	}
}

// TestUpdateSecretObjectWithoutData covers an object that carries the
// annotations but no data, as one created by hand would.
func TestUpdateSecretObjectWithoutData(t *testing.T) {
	i, _ := newSecretTestInfra(t)
	created := createTestSecret(t, i, secretTestTeam, "db", "v1")
	stored := getStoredSecret(t, i.Cache.GetClient(), secretTestTeam, "db")
	stored.Data = nil
	require.NoError(t, i.Cache.GetClient().Update(t.Context(), stored))
	require.Nil(t, getStoredSecret(t, i.Cache.GetClient(), secretTestTeam, "db").Data, "the cache must see the object without data")

	value := "v2"
	info, err := i.UpdateSecret(t.Context(), infra.UpdateSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: created.ID, Value: &value,
	})

	require.NoError(t, err)
	assert.Equal(t, int64(2), info.CurrentVersion)
	assert.Equal(t, []byte("v2"), getStoredSecret(t, i.Cache.GetClient(), secretTestTeam, "db").Data[e2bSecretValueKey])
}

// TestGetSecretRejectsUnreadableObject covers an object whose annotations do
// not parse: the failure is a storage error, not an unclassified one.
func TestGetSecretRejectsUnreadableObject(t *testing.T) {
	broken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: e2bSecretObjectName(secretTestTeam, "db"), Namespace: secretTestNamespace,
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationE2BSecretTeam:    secretTestTeam,
				agentsv1alpha1.AnnotationE2BSecretName:    "db",
				agentsv1alpha1.AnnotationE2BSecretVersion: "x",
			},
		},
	}
	i, _ := newSecretTestInfra(t, broken)

	_, err := i.GetSecret(t.Context(), infra.GetSecretOptions{
		Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: "db",
	})

	requireSecretCode(t, err, managererrors.ErrorInternal, managererrors.ErrSecretStorageFailed)
}

func TestDeleteSecret(t *testing.T) {
	i, fc := newSecretTestInfra(t)
	byID := createTestSecret(t, i, secretTestTeam, "by-id", "v")
	byName := createTestSecret(t, i, secretTestTeam, "by-name", "v")
	foreign := createTestSecret(t, i, secretOtherTeam, "foreign", "v")

	// Every DELETE carries the UID and resourceVersion of the object it read.
	preconditions := map[string]*metav1.Preconditions{}
	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			preconditions[obj.GetName()] = (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			return c.Delete(ctx, obj, opts...)
		},
	})

	tests := []struct {
		name     string
		team     string
		secretID string
		notFound bool
	}{
		{name: "by public ID", team: secretTestTeam, secretID: byID.ID},
		{name: "by canonical name", team: secretTestTeam, secretID: byName.Name},
		{name: "another team's secret", team: secretTestTeam, secretID: foreign.ID, notFound: true},
		{name: "unknown public ID", team: secretTestTeam, secretID: "sec_" + strings.Repeat("0", 32), notFound: true},
		{name: "empty ID", team: secretTestTeam, secretID: "", notFound: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := i.DeleteSecret(t.Context(), infra.DeleteSecretOptions{
				Namespace: secretTestNamespace, Team: tt.team, SecretID: tt.secretID,
			})
			if tt.notFound {
				requireSecretCode(t, err, managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
				return
			}
			require.NoError(t, err)
			_, err = i.GetSecret(t.Context(), infra.GetSecretOptions{
				Namespace: secretTestNamespace, Team: tt.team, SecretID: tt.secretID,
			})
			requireSecretCode(t, err, managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
		})
	}

	// The foreign secret survives the attempts above; its owner can delete it.
	assert.NotNil(t, getStoredSecret(t, fc, secretOtherTeam, "foreign"))
	require.NoError(t, i.DeleteSecret(t.Context(), infra.DeleteSecretOptions{
		Namespace: secretTestNamespace, Team: secretOtherTeam, SecretID: foreign.ID,
	}))
	for name, wantID := range map[string]string{
		e2bSecretObjectName(secretTestTeam, "by-id"):    byID.ID,
		e2bSecretObjectName(secretTestTeam, "by-name"):  byName.ID,
		e2bSecretObjectName(secretOtherTeam, "foreign"): foreign.ID,
	} {
		require.NotNil(t, preconditions[name], name)
		require.NotNil(t, preconditions[name].UID, name)
		require.NotNil(t, preconditions[name].ResourceVersion, name)
		assert.Equal(t, wantID, e2bSecretID(*preconditions[name].UID), name)
	}
	err := fc.Get(t.Context(), client.ObjectKey{
		Namespace: secretTestNamespace, Name: e2bSecretObjectName(secretOtherTeam, "foreign"),
	}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err), "the object must be removed: %v", err)

	// Deleting again reports not found.
	requireSecretCode(t, i.DeleteSecret(t.Context(), infra.DeleteSecretOptions{
		Namespace: secretTestNamespace, Team: secretOtherTeam, SecretID: foreign.ID,
	}), managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
}

// The cache shows a write only once its watch event arrives, so a write must
// not return while the cache still holds the state before it.
func TestSecretWriteWaitsForCache(t *testing.T) {
	tests := []struct {
		name         string
		delete       bool
		failedReads  int32 // leading cache reads after the write that fail without an answer
		uidlessReads int32 // following reads that return the name without a UID
		staleReads   int32 // following cache reads that return the state before the write
		cancelWait   bool
	}{
		{name: "create visible on the second read", staleReads: 1},
		{name: "delete visible on the second read", delete: true, staleReads: 1},
		{name: "delete keeps waiting after a failed read", delete: true, failedReads: 1, staleReads: 1},
		{name: "delete keeps waiting while the cache shows an object without a UID", delete: true, uidlessReads: 1, staleReads: 1},
		{name: "canceled request keeps the successful delete", delete: true, staleReads: 1, cancelWait: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, fc := newSecretTestInfra(t)
			var created *infra.SecretInfo
			var stale *corev1.Secret
			if tt.delete {
				created = createTestSecret(t, i, secretTestTeam, "db", "v")
				stale = getStoredSecret(t, fc, secretTestTeam, "db").DeepCopy()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var written atomic.Bool
			var reads atomic.Int32
			simulated := tt.failedReads + tt.uidlessReads + tt.staleReads
			i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					err := c.Create(ctx, obj, opts...)
					written.Store(true)
					return err
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					err := c.Delete(ctx, obj, opts...)
					written.Store(true)
					return err
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name != e2bSecretObjectName(secretTestTeam, "db") || !written.Load() || reads.Load() >= simulated {
						return c.Get(ctx, key, obj, opts...)
					}
					if reads.Add(1) <= tt.failedReads {
						return apierrors.NewServiceUnavailable("cache is not answering")
					}
					if tt.cancelWait {
						cancel()
					}
					if reads.Load() <= tt.failedReads+tt.uidlessReads {
						*obj.(*corev1.Secret) = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
						return nil
					}
					if stale != nil {
						*obj.(*corev1.Secret) = *stale
						return nil
					}
					return apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
				},
			})

			start := time.Now()
			var err error
			if tt.delete {
				err = i.DeleteSecret(ctx, infra.DeleteSecretOptions{
					Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: created.ID,
				})
			} else {
				created, err = i.CreateSecret(ctx, infra.CreateSecretOptions{
					Namespace: secretTestNamespace, Team: secretTestTeam, Name: "db", Value: "v",
				})
			}

			require.NoError(t, err)
			assert.EqualValues(t, simulated, reads.Load(), "the write keeps reading the cache while it has no answer")
			assert.Less(t, time.Since(start), secretCacheSyncTimeout/2, "the wait ends with the request")
			_, err = i.GetSecret(t.Context(), infra.GetSecretOptions{
				Namespace: secretTestNamespace, Team: secretTestTeam, SecretID: created.ID,
			})
			if tt.delete {
				requireSecretCode(t, err, managererrors.ErrorNotFound, managererrors.ErrSecretNotFound)
				return
			}
			require.NoError(t, err)
		})
	}
}
