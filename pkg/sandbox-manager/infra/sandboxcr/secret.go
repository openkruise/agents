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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// E2B secrets: one opaque Secret per secret, all in one namespace. The object
// name is derived from team and name so the apiserver enforces per-team name
// uniqueness; the public ID is derived from the object UID so a same-name
// re-creation yields a new ID.
const (
	e2bSecretObjectPrefix = "e2b-secret-"
	e2bSecretIDPrefix     = "sec_"
	// e2bSecretIDLength is the length of a UID without dashes.
	e2bSecretIDLength = 32
	// e2bSecretValueKey is the data key the data plane reads.
	e2bSecretValueKey = "apiKey"
	// secretWriteRetries bounds optimistic-lock retries on update and delete.
	secretWriteRetries = 5
	// secretRetryBaseDelay is the wait before the second attempt; it doubles
	// with each further attempt, so the loop waits at most 150ms in total.
	secretRetryBaseDelay = 10 * time.Millisecond
	// secretCacheSyncTimeout bounds how long a successful create or delete waits
	// for its own write to reach the cache.
	secretCacheSyncTimeout = 2 * time.Second
	// secretCacheSyncInterval is the pause between two cache reads.
	secretCacheSyncInterval = 20 * time.Millisecond
)

func e2bSecretObjectName(team, name string) string {
	sum := sha256.Sum256([]byte(team + "/" + name))
	return e2bSecretObjectPrefix + hex.EncodeToString(sum[:])[:40]
}

func e2bSecretID(uid types.UID) string {
	return e2bSecretIDPrefix + strings.ReplaceAll(string(uid), "-", "")
}

// isE2BSecretID reports whether id has the shape of a public secret ID.
func isE2BSecretID(id string) bool {
	return len(id) == len(e2bSecretIDPrefix)+e2bSecretIDLength && strings.HasPrefix(id, e2bSecretIDPrefix)
}

// secretTimestamp renders time as UTC, second-precision RFC 3339 so the string
// order matches the time order for pagination.
func secretTimestamp(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

func secretMetadataJSON(metadata map[string]string) (string, error) {
	if len(metadata) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return "", fmt.Errorf("encode secret metadata: %w", err)
	}
	return string(raw), nil
}

// secretStorageError keeps the backend error as the cause for logging without
// letting its text reach the response.
func secretStorageError(err error) error {
	return managererrors.WrapError(managererrors.ErrorInternal, errors.Join(managererrors.ErrSecretStorageFailed, err),
		"%s", managererrors.ErrSecretStorageFailed.Message)
}

// logSecretWriteFailure records a failed write. A Forbidden answer carries the
// remedy instead of the generic message: the grant is missing in the secrets
// namespace, or was revoked after the startup check.
func logSecretWriteFailure(log logr.Logger, err error, message, namespace string, kv ...any) {
	if apierrors.IsForbidden(err) {
		log.Error(err, "E2B secret write is not permitted; deploy the Role and RoleBinding sandbox-manager-e2b-secrets in the secrets namespace",
			append(kv, "namespace", namespace)...)
		return
	}
	log.Error(err, message, kv...)
}

// secretRetryBackoff waits before the next optimistic-lock attempt. Every
// attempt reads the informer cache, which only carries the new
// resourceVersion once the watch event has arrived, so retrying without a
// pause would spend all attempts on the same stale object. A canceled ctx
// ends the wait and is reported as a storage error rather than a bare
// context error, so the API layer does not log it as an unexpected failure.
func secretRetryBackoff(ctx context.Context, attempt int) error {
	timer := time.NewTimer(secretRetryBaseDelay << attempt)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return secretStorageError(ctx.Err())
	case <-timer.C:
		return nil
	}
}

// secretNotFound never echoes the requested ID: a caller may have put a
// randomized placeholder in its place.
func secretNotFound() error {
	return managererrors.WrapError(managererrors.ErrorNotFound, managererrors.ErrSecretNotFound, "%s", managererrors.ErrSecretNotFound)
}

func secretConflict(name string) error {
	return managererrors.WrapError(managererrors.ErrorConflict, managererrors.ErrSecretAlreadyExists,
		"%s: a secret named %q already exists in this team", managererrors.ErrSecretAlreadyExists, name)
}

// awaitSecretCacheSync polls the cache until it shows a write of this request:
// an object with the given UID after a create, or no such object after a
// delete. A failed read is no answer and keeps the wait. Reads and same-name
// creates that follow observe the write instead of the state before it. Only
// this process benefits, since each replica has its own cache. A write that
// stays invisible, or a canceled request, ends the wait without changing the
// outcome of the write.
func (i *Infra) awaitSecretCacheSync(ctx context.Context, key client.ObjectKey, uid types.UID, present bool) {
	deadline := time.Now().Add(secretCacheSyncTimeout)
	for {
		obj := &corev1.Secret{}
		err := i.Cache.GetClient().Get(ctx, key, obj)
		// An object without a UID is no answer either: only a different, real
		// UID proves that the deleted object is gone from the cache.
		visible := apierrors.IsNotFound(err) || (err == nil && obj.UID != "" && obj.UID != uid)
		if present {
			visible = err == nil && obj.UID == uid
		}
		if visible {
			return
		}
		if time.Now().After(deadline) {
			klog.FromContext(ctx).Info("Secret write is not visible in the cache yet", "name", key.Name, "namespace", key.Namespace)
			return
		}
		timer := time.NewTimer(secretCacheSyncInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// isTeamSecret reports whether the object is one of the team's E2B secrets.
func isTeamSecret(obj *corev1.Secret, team string) bool {
	annotations := obj.GetAnnotations()
	return annotations[agentsv1alpha1.AnnotationE2BSecretTeam] == team &&
		annotations[agentsv1alpha1.AnnotationE2BSecretName] != ""
}

// listTeamSecrets reads the team's secrets from the cache.
func (i *Infra) listTeamSecrets(ctx context.Context, namespace, team string) ([]corev1.Secret, error) {
	list := &corev1.SecretList{}
	if err := i.Cache.GetClient().List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list secrets in %s: %w", namespace, err)
	}
	owned := make([]corev1.Secret, 0, len(list.Items))
	for _, obj := range list.Items {
		if isTeamSecret(&obj, team) {
			owned = append(owned, obj)
		}
	}
	return owned, nil
}

// getTeamSecretByName reads the object that stores the team's secret of the
// given canonical name from the cache.
func (i *Infra) getTeamSecretByName(ctx context.Context, namespace, team, name string) (*corev1.Secret, error) {
	obj := &corev1.Secret{}
	key := client.ObjectKey{Namespace: namespace, Name: e2bSecretObjectName(team, name)}
	if err := i.Cache.GetClient().Get(ctx, key, obj); err != nil {
		return nil, err
	}
	if !isTeamSecret(obj, team) {
		return nil, apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
	}
	return obj, nil
}

// resolveSecret finds the team's secret that the public ID or canonical name
// refers to. The returned object fixes the UID that later writes must match.
func (i *Infra) resolveSecret(ctx context.Context, namespace, team, id string) (*corev1.Secret, error) {
	if id == "" {
		return nil, secretNotFound()
	}
	if !isE2BSecretID(id) {
		obj, err := i.getTeamSecretByName(ctx, namespace, team, id)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, secretNotFound()
			}
			return nil, secretStorageError(err)
		}
		return obj, nil
	}
	owned, err := i.listTeamSecrets(ctx, namespace, team)
	if err != nil {
		return nil, secretStorageError(err)
	}
	for idx := range owned {
		if e2bSecretID(owned[idx].UID) == id {
			return &owned[idx], nil
		}
	}
	return nil, secretNotFound()
}

func secretInfo(obj *corev1.Secret) (*infra.SecretInfo, error) {
	annotations := obj.GetAnnotations()
	version, err := strconv.ParseInt(annotations[agentsv1alpha1.AnnotationE2BSecretVersion], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("secret %s: invalid version annotation", obj.Name)
	}
	updatedAt, err := time.Parse(time.RFC3339, annotations[agentsv1alpha1.AnnotationE2BSecretUpdatedAt])
	if err != nil {
		return nil, fmt.Errorf("secret %s: invalid updated-at annotation", obj.Name)
	}
	var metadata map[string]string
	if raw := annotations[agentsv1alpha1.AnnotationE2BSecretMetadata]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
			return nil, fmt.Errorf("secret %s: invalid metadata annotation", obj.Name)
		}
	}
	if metadata == nil {
		metadata = map[string]string{}
	}
	return &infra.SecretInfo{
		ID:                    e2bSecretID(obj.UID),
		Team:                  annotations[agentsv1alpha1.AnnotationE2BSecretTeam],
		Name:                  annotations[agentsv1alpha1.AnnotationE2BSecretName],
		CurrentVersion:        version,
		Metadata:              metadata,
		CreatedAt:             obj.CreationTimestamp.Time,
		UpdatedAt:             updatedAt,
		RandomizedPlaceholder: annotations[agentsv1alpha1.AnnotationE2BSecretRandomizedPlaceholder],
	}, nil
}

// CreateSecret stores one secret. A cached same-name object yields a conflict
// before the count limit is checked; the limit itself is a soft one because the
// check is not serialized with the create.
func (i *Infra) CreateSecret(ctx context.Context, opts infra.CreateSecretOptions) (*infra.SecretInfo, error) {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("create secret", "team", opts.Team, "name", opts.Name, "namespace", opts.Namespace)

	owned, err := i.listTeamSecrets(ctx, opts.Namespace, opts.Team)
	if err != nil {
		log.Error(err, "Failed to list secrets before create", "team", opts.Team, "namespace", opts.Namespace)
		return nil, secretStorageError(err)
	}
	for idx := range owned {
		if owned[idx].GetAnnotations()[agentsv1alpha1.AnnotationE2BSecretName] == opts.Name {
			return nil, secretConflict(opts.Name)
		}
	}
	if opts.MaxSecrets > 0 && len(owned) >= opts.MaxSecrets {
		return nil, managererrors.WrapError(managererrors.ErrorQuotaExceeded, managererrors.ErrSecretLimitExceeded,
			"%s: the team already holds %d secrets and the limit is %d", managererrors.ErrSecretLimitExceeded.Message, len(owned), opts.MaxSecrets)
	}

	now := time.Now().UTC().Truncate(time.Second)
	annotations := map[string]string{
		agentsv1alpha1.AnnotationE2BSecretTeam:      opts.Team,
		agentsv1alpha1.AnnotationE2BSecretName:      opts.Name,
		agentsv1alpha1.AnnotationE2BSecretVersion:   "1",
		agentsv1alpha1.AnnotationE2BSecretUpdatedAt: secretTimestamp(now),
	}
	if raw, err := secretMetadataJSON(opts.Metadata); err != nil {
		log.Error(err, "Failed to encode secret metadata", "team", opts.Team, "name", opts.Name)
		return nil, secretStorageError(err)
	} else if raw != "" {
		annotations[agentsv1alpha1.AnnotationE2BSecretMetadata] = raw
	}
	if opts.RandomizedPlaceholder != "" {
		annotations[agentsv1alpha1.AnnotationE2BSecretRandomizedPlaceholder] = opts.RandomizedPlaceholder
	}
	obj := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        e2bSecretObjectName(opts.Team, opts.Name),
			Namespace:   opts.Namespace,
			Annotations: annotations,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{e2bSecretValueKey: []byte(opts.Value)},
	}
	if err := i.Cache.GetClient().Create(ctx, obj); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, secretConflict(opts.Name)
		}
		logSecretWriteFailure(log, err, "Failed to create secret", opts.Namespace, "team", opts.Team, "name", opts.Name)
		return nil, secretStorageError(err)
	}
	i.awaitSecretCacheSync(ctx, client.ObjectKeyFromObject(obj), obj.UID, true)
	info, err := secretInfo(obj)
	if err != nil {
		log.Error(err, "Failed to read the created secret", "team", opts.Team, "name", opts.Name)
		return nil, secretStorageError(err)
	}
	log.Info("Secret created", "secretID", info.ID, "name", info.Name, "team", info.Team)
	return info, nil
}

// ListSecrets returns the team's secrets from the cache in no particular order.
func (i *Infra) ListSecrets(ctx context.Context, opts infra.ListSecretsOptions) ([]*infra.SecretInfo, error) {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("list secrets", "team", opts.Team, "namespace", opts.Namespace)

	owned, err := i.listTeamSecrets(ctx, opts.Namespace, opts.Team)
	if err != nil {
		log.Error(err, "Failed to list secrets", "team", opts.Team, "namespace", opts.Namespace)
		return nil, secretStorageError(err)
	}
	infos := make([]*infra.SecretInfo, 0, len(owned))
	for idx := range owned {
		info, err := secretInfo(&owned[idx])
		if err != nil {
			log.Error(err, "Failed to read secret", "team", opts.Team, "name", owned[idx].GetAnnotations()[agentsv1alpha1.AnnotationE2BSecretName])
			return nil, secretStorageError(err)
		}
		infos = append(infos, info)
	}
	return infos, nil
}

// GetSecret resolves the team's secret by ID or canonical name. A secret of
// another team is reported as missing so its existence is not disclosed.
func (i *Infra) GetSecret(ctx context.Context, opts infra.GetSecretOptions) (*infra.SecretInfo, error) {
	obj, err := i.resolveSecret(ctx, opts.Namespace, opts.Team, opts.SecretID)
	if err != nil {
		if managererrors.GetErrCode(err) == managererrors.ErrorNotFound {
			return nil, err
		}
		klog.FromContext(ctx).Error(err, "Failed to get secret", "team", opts.Team)
		return nil, err
	}
	info, err := secretInfo(obj)
	if err != nil {
		klog.FromContext(ctx).Error(err, "Failed to read secret", "team", opts.Team)
		return nil, secretStorageError(err)
	}
	return info, nil
}

// UpdateSecret replaces the value and/or metadata. Every attempt re-reads the
// object by name and checks that it is still the one the caller addressed, so
// a same-name re-creation during a conflict is reported as not found and the
// new object is left untouched. Any successful update refreshes updatedAt.
func (i *Infra) UpdateSecret(ctx context.Context, opts infra.UpdateSecretOptions) (*infra.SecretInfo, error) {
	log := klog.FromContext(ctx)
	// The request-supplied ID is not logged: a caller may have put a randomized
	// placeholder in its place.
	log.V(logs.DebugLogLevel).Info("update secret", "team", opts.Team, "namespace", opts.Namespace)

	target, err := i.resolveSecret(ctx, opts.Namespace, opts.Team, opts.SecretID)
	if err != nil {
		if managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
			log.Error(err, "Failed to resolve secret for update", "team", opts.Team)
		}
		return nil, err
	}
	objectName := target.Name

	for attempt := 0; attempt < secretWriteRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, secretStorageError(err)
		}
		current, err := i.getTeamSecretByName(ctx, opts.Namespace, opts.Team, target.GetAnnotations()[agentsv1alpha1.AnnotationE2BSecretName])
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, secretNotFound()
			}
			log.Error(err, "Failed to read secret for update", "team", opts.Team, "name", objectName)
			return nil, secretStorageError(err)
		}
		// current was read by objectName, so only the UID tells a replacement apart.
		if current.UID != target.UID {
			return nil, secretNotFound()
		}
		next := current.DeepCopy()
		annotations := next.GetAnnotations()
		if opts.Value != nil {
			version, err := strconv.ParseInt(annotations[agentsv1alpha1.AnnotationE2BSecretVersion], 10, 64)
			if err != nil {
				return nil, secretStorageError(fmt.Errorf("secret %s: invalid version annotation", objectName))
			}
			// An object created outside this API may carry the annotations
			// without data.
			if next.Data == nil {
				next.Data = map[string][]byte{}
			}
			next.Data[e2bSecretValueKey] = []byte(*opts.Value)
			annotations[agentsv1alpha1.AnnotationE2BSecretVersion] = strconv.FormatInt(version+1, 10)
		}
		if opts.Metadata != nil {
			raw, err := secretMetadataJSON(opts.Metadata)
			if err != nil {
				log.Error(err, "Failed to encode secret metadata", "team", opts.Team, "name", objectName)
				return nil, secretStorageError(err)
			}
			if raw != "" {
				annotations[agentsv1alpha1.AnnotationE2BSecretMetadata] = raw
			} else {
				delete(annotations, agentsv1alpha1.AnnotationE2BSecretMetadata)
			}
		}
		annotations[agentsv1alpha1.AnnotationE2BSecretUpdatedAt] = secretTimestamp(time.Now())

		err = i.Cache.GetClient().Update(ctx, next)
		if err == nil {
			info, err := secretInfo(next)
			if err != nil {
				return nil, secretStorageError(err)
			}
			log.Info("Secret updated", "secretID", info.ID, "name", info.Name, "team", info.Team, "version", info.CurrentVersion)
			return info, nil
		}
		switch {
		case apierrors.IsConflict(err):
			log.V(logs.DebugLogLevel).Info("Secret update conflicted, retrying", "team", opts.Team, "name", objectName, "attempt", attempt)
			// The last attempt has no retry left to wait for.
			if attempt < secretWriteRetries-1 {
				if waitErr := secretRetryBackoff(ctx, attempt); waitErr != nil {
					return nil, waitErr
				}
			}
		case apierrors.IsNotFound(err):
			return nil, secretNotFound()
		default:
			logSecretWriteFailure(log, err, "Failed to update secret", opts.Namespace, "team", opts.Team, "name", objectName)
			return nil, secretStorageError(err)
		}
	}
	log.Error(nil, "Secret update retries exhausted", "team", opts.Team, "name", objectName)
	return nil, managererrors.WrapError(managererrors.ErrorInternal, managererrors.ErrSecretUpdateConflict, "%s", managererrors.ErrSecretUpdateConflict.Message)
}

// DeleteSecret deletes the addressed secret with UID and resourceVersion
// preconditions and the same re-identification as UpdateSecret. A target that
// disappeared before the delete reached the API server is reported as not
// found, the same as one missing from the cache.
func (i *Infra) DeleteSecret(ctx context.Context, opts infra.DeleteSecretOptions) error {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("delete secret", "team", opts.Team, "namespace", opts.Namespace)

	target, err := i.resolveSecret(ctx, opts.Namespace, opts.Team, opts.SecretID)
	if err != nil {
		if managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
			log.Error(err, "Failed to resolve secret for deletion", "team", opts.Team)
		}
		return err
	}
	name := target.GetAnnotations()[agentsv1alpha1.AnnotationE2BSecretName]

	for attempt := 0; attempt < secretWriteRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return secretStorageError(err)
		}
		current, err := i.getTeamSecretByName(ctx, opts.Namespace, opts.Team, name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return secretNotFound()
			}
			log.Error(err, "Failed to read secret for deletion", "team", opts.Team, "name", target.Name)
			return secretStorageError(err)
		}
		if current.UID != target.UID {
			return secretNotFound()
		}
		uid, resourceVersion := current.UID, current.ResourceVersion
		err = i.Cache.GetClient().Delete(ctx, current, client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion})
		switch {
		case err == nil:
			i.awaitSecretCacheSync(ctx, client.ObjectKeyFromObject(current), uid, false)
			log.Info("Secret deleted", "secretID", e2bSecretID(target.UID), "name", name, "team", opts.Team)
			return nil
		case apierrors.IsNotFound(err):
			return secretNotFound()
		case apierrors.IsConflict(err):
			log.V(logs.DebugLogLevel).Info("Secret delete conflicted, retrying", "team", opts.Team, "name", name, "attempt", attempt)
			// The last attempt has no retry left to wait for.
			if attempt < secretWriteRetries-1 {
				if waitErr := secretRetryBackoff(ctx, attempt); waitErr != nil {
					return waitErr
				}
			}
		default:
			logSecretWriteFailure(log, err, "Failed to delete secret", opts.Namespace, "team", opts.Team, "name", name)
			return secretStorageError(err)
		}
	}
	log.Error(nil, "Secret delete retries exhausted", "team", opts.Team, "name", name)
	return managererrors.WrapError(managererrors.ErrorInternal, managererrors.ErrSecretUpdateConflict, "%s", managererrors.ErrSecretUpdateConflict.Message)
}
