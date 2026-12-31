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

package csiutils

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/utils"
)

const (
	volumeAttributePath          = "path"
	volumeAttributeAuthType      = "authType"
	volumeAttributeSandboxID     = "sandboxId"
	csiStorageAttributeKeyPrefix = "csi.storage.k8s.io/"
)

type CSIMountHandler struct {
	client          ctrlclient.Client
	apiReader       ctrlclient.Reader
	storageRegistry storages.VolumeMountProviderRegistry
	systemNamespace string
}

func NewCSIMountHandler(client ctrlclient.Client, apiReader ctrlclient.Reader, storageRegistry storages.VolumeMountProviderRegistry, systemNamespace string) *CSIMountHandler {
	return &CSIMountHandler{
		client:          client,
		apiReader:       apiReader,
		storageRegistry: storageRegistry,
		systemNamespace: systemNamespace,
	}
}

func (h *CSIMountHandler) GenerateNodePublishVolumeRequest(ctx context.Context, mountRequest v1alpha1.CSIMountConfig) (string, *csi.NodePublishVolumeRequest, error) {
	log := klog.FromContext(ctx)
	startTime := time.Now()
	if mountRequest.PvName == "" {
		return "", nil, fmt.Errorf("no found persistent volume name")
	}
	// There are potential scenarios, such as incomplete cache synchronization,
	// where implementing a resilience or fault-tolerance mechanism can help mitigate spurious errors and improve system robustness.
	persistentVolumeObj := &corev1.PersistentVolume{}
	err := h.client.Get(ctx, ctrlclient.ObjectKey{Name: mountRequest.PvName}, persistentVolumeObj)
	if err != nil {
		return "", nil, fmt.Errorf("failed to get persistent volume object by name: %s, err: %v", mountRequest.PvName, err)
	}
	if persistentVolumeObj.Spec.CSI == nil {
		return "", nil, fmt.Errorf("no found csi object in persistent volume by name: %s", mountRequest.PvName)
	}
	if err := validateMountAttributes(mountRequest.Attributes); err != nil {
		return "", nil, err
	}
	driverName := persistentVolumeObj.Spec.CSI.Driver
	if !h.storageRegistry.IsSupported(driverName) {
		return "", nil, fmt.Errorf("driver %s is not supported in current environment", driverName)
	}

	// to fetch storage provider
	storageProvider, exists := h.storageRegistry.GetProvider(driverName)
	if !exists {
		return "", nil, fmt.Errorf("no provider found for driver: %s", driverName)
	}

	// to fetch secret object
	// Skip secret lookup when the PV declares agent-identity authentication;
	// in this mode the CSI binary authenticates via an agent-identity token rather than a K8s Secret.
	isAgentIdentityAuth := persistentVolumeObj.Spec.CSI.VolumeAttributes[volumeAttributeAuthType] == "agent-identity"
	var secretObj *corev1.Secret
	if !isAgentIdentityAuth && persistentVolumeObj.Spec.CSI.NodePublishSecretRef != nil {
		nodePublishSecretRef := persistentVolumeObj.Spec.CSI.NodePublishSecretRef
		secretNamespace := nodePublishSecretRef.Namespace
		if secretNamespace == "" {
			secretNamespace = utils.DefaultSandboxDeployNamespace
		} else if secretNamespace != h.systemNamespace {
			return "", nil, fmt.Errorf("invalid node publish secret ref namespace: %s, expected: %s", secretNamespace, h.systemNamespace)
		}
		secretObj = &corev1.Secret{}
		err = utils.GetFromInformerOrApiServer(ctx, secretObj, ctrlclient.ObjectKey{Namespace: secretNamespace, Name: nodePublishSecretRef.Name}, h.client, h.apiReader)
		if err != nil {
			return "", nil, fmt.Errorf("failed to get secret object: %s/%s, err: %v", secretNamespace, nodePublishSecretRef.Name, err)
		}
	}

	// Deep copy the PV when we need to modify VolumeAttributes (Claim attribute
	// passthrough, sub-path merging, or hook enrichment) to avoid mutating the
	// informer-cached object.
	needsCopy := len(mountRequest.Attributes) > 0 || mountRequest.SubPath != "" || NodePublishVolumeEnricher != nil
	if needsCopy {
		persistentVolumeObj = persistentVolumeObj.DeepCopy()
		if persistentVolumeObj.Spec.CSI.VolumeAttributes == nil {
			persistentVolumeObj.Spec.CSI.VolumeAttributes = make(map[string]string)
		}
	}

	// Treat PV VolumeAttributes as defaults for this mount. Claim attributes are
	// request-scoped and override ordinary keys without changing the persisted PV.
	for key, value := range mountRequest.Attributes {
		persistentVolumeObj.Spec.CSI.VolumeAttributes[key] = value
	}

	// to add access point sub path
	if mountRequest.SubPath != "" {
		basePath, exist := persistentVolumeObj.Spec.CSI.VolumeAttributes[volumeAttributePath]
		if !exist {
			basePath = "/"
		}
		mergedPath, err := mergeAndValidatePaths(basePath, mountRequest.SubPath)
		if err != nil {
			return "", nil, fmt.Errorf("failed to merge and validate paths: base path=%s, sub path=%s, err: %v", basePath, mountRequest.SubPath, err)
		}
		persistentVolumeObj.Spec.CSI.VolumeAttributes[volumeAttributePath] = mergedPath
	}

	// Allow internal implementations to inject provider-specific VolumeAttributes
	// (e.g., sandboxCredentialProviderName for agent-identity authentication) via the hook.
	if NodePublishVolumeEnricher != nil {
		NodePublishVolumeEnricher(ctx, mountRequest, persistentVolumeObj.Spec.CSI.VolumeAttributes)
	}

	// to generate csi node publish volume request
	csiRequest, err := storageProvider.GenerateCSINodePublishVolumeRequest(ctx, mountRequest.MountPath, persistentVolumeObj, mountRequest.ReadOnly, secretObj)
	if err != nil {
		// Never hand a half-built request back alongside an error: it may already
		// carry the volume Secrets, and no caller has a use for it.
		return "", nil, err
	}
	log.Info("generate csi node publish volume request for sandbox", "mountCost", time.Since(startTime))
	return persistentVolumeObj.Spec.CSI.Driver, csiRequest, nil
}

// NodePublishVolumeEnricher is an optional hook that enriches PV VolumeAttributes
// before generating the CSI NodePublishVolume request. It is nil by default in
// community builds; enterprise deployments register an implementation via init()
// to inject provider-specific attributes (e.g., sandboxCredentialProviderName
// for agent-identity authentication, kmsKeyId and encrypted for KMS
// server-side encryption).
//
// The hook receives the mount request and the PV's VolumeAttributes map (already
// a deep copy). It may modify volumeAttributes in place.
var NodePublishVolumeEnricher func(ctx context.Context, mountRequest v1alpha1.CSIMountConfig, volumeAttributes map[string]string)

// BuildStorageAuthAnnotation is an optional hook that constructs storage
// authentication metadata from CSI mount configurations and returns the
// annotation key-value pair to inject on the sandbox. When nil, no storage-auth
// annotations are injected (community default behavior).
//
// Enterprise deployments register an implementation via init() to provide
// agent-identity storage authentication (credential metadata construction,
// enrichment, and serialization), including kms-key-id for KMS encryption.
//
// Returns:
//   - annotationKey: the annotation key to set on the sandbox (e.g., "security.agents.kruise.io/storage-auth")
//   - annotationValue: storage authorization metadata safe to expose to the sandbox owner
//   - err: any error encountered during construction
var BuildStorageAuthAnnotation func(ctx context.Context, client ctrlclient.Client, mounts []v1alpha1.CSIMountConfig) (annotationKey string, annotationValue string, err error)

// MergeStorageAuthAnnotation optionally combines request-supplied metadata with
// generated metadata. Hook implementations own the format and precedence;
// nil preserves the community behavior of using the generated value.
var MergeStorageAuthAnnotation func(explicit, generated string) (string, error)

// BuildRequestStorageAuthAnnotation applies the optional metadata hooks using
// only this request's annotations, never metadata inherited from another delivery.
// The annotations provide explicit authorization that mount-derived metadata must
// not silently replace when a request combines mounts with different providers.
// Only the key returned by the build hook is read. Each caller's existing
// metadata restrictions apply before merging. A reserved key can still be generated.
func BuildRequestStorageAuthAnnotation(ctx context.Context, client ctrlclient.Client, mounts []v1alpha1.CSIMountConfig, annotations map[string]string) (string, string, error) {
	if BuildStorageAuthAnnotation == nil {
		return "", "", nil
	}
	key, value, err := BuildStorageAuthAnnotation(ctx, client, mounts)
	if err != nil {
		return "", "", err
	}
	if key != "" && value != "" && annotations[key] != "" && MergeStorageAuthAnnotation != nil {
		value, err = MergeStorageAuthAnnotation(annotations[key], value)
		if err != nil {
			return "", "", fmt.Errorf("failed to merge storage auth annotation: %w", err)
		}
	}
	return key, value, nil
}

// validateMountAttributes prevents Claim-scoped values from replacing fields
// whose meaning and provenance are owned by the platform. All other keys are
// provider-specific and pass through without interpretation.
func validateMountAttributes(attributes map[string]string) error {
	for key := range attributes {
		// Some CSI plugins trim and case-fold identity keys. Reject aliases
		// before merging, without normalizing opaque client attributes.
		trimmedKey := strings.TrimSpace(key)
		if key == volumeAttributePath || strings.HasPrefix(key, csiStorageAttributeKeyPrefix) ||
			strings.EqualFold(trimmedKey, volumeAttributeAuthType) || strings.EqualFold(trimmedKey, volumeAttributeSandboxID) {
			return fmt.Errorf("attribute %q is reserved and cannot be set in dynamicVolumesMount.attributes", key)
		}
	}
	return nil
}

func mergeAndValidatePaths(basePath, subPath string) (string, error) {
	if basePath == "" {
		return "", fmt.Errorf("base path cannot be empty")
	}

	if !strings.HasPrefix(basePath, "/") {
		return "", fmt.Errorf("base path must be an absolute path starting with /, got: %s", basePath)
	}

	validatedSubPath, err := validateRelativePath(subPath)
	if err != nil {
		return "", fmt.Errorf("invalid sub path: %w", err)
	}

	mergedPath := path.Join(basePath, validatedSubPath)

	normalizedBasePath := strings.TrimRight(basePath, "/")
	if !strings.HasPrefix(mergedPath, normalizedBasePath+"/") && mergedPath != normalizedBasePath {
		return "", fmt.Errorf("merged path %s is not within base path %s", mergedPath, basePath)
	}

	return mergedPath, nil
}

func validateRelativePath(subPath string) (string, error) {
	if subPath == "" {
		return "", fmt.Errorf("sub path cannot be empty")
	}

	if strings.HasPrefix(subPath, "/") {
		subPath = strings.TrimLeft(subPath, "/")
	}

	if subPath == "" || subPath == "." || subPath == ".." {
		return "", fmt.Errorf("sub path cannot be . or ..")
	}

	cleanedPath := path.Clean(subPath)

	if strings.HasPrefix(cleanedPath, "..") {
		return "", fmt.Errorf("sub path must not traverse to parent directory, got: %s", subPath)
	}

	if strings.Contains(cleanedPath, "\x00") {
		return "", fmt.Errorf("sub path contains null byte")
	}

	return cleanedPath, nil
}
