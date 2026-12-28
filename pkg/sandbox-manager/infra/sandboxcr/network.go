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
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/network"
)

// E2B global fallback policies must use a priority greater than this value.
// TrafficPolicy priorities are evaluated in ascending order.
const e2bPerSandboxTrafficPolicyPriority int32 = 100

var errLegacyNetworkHeadersWithProfile = managererrors.WrapError(managererrors.ErrorBadRequest, infra.ErrNetworkHeadersWithInlineProfile,
	"%s", infra.ErrNetworkHeadersWithInlineProfile)

// sandboxOwnerRef returns an OwnerReference that points to the given Sandbox CR.
// Setting this on TrafficPolicy CRs ensures they are garbage-collected
// when the owning Sandbox is deleted (including timeout-driven deletion by the controller).
func sandboxOwnerRef(owner *agentsv1alpha1.Sandbox) metav1.OwnerReference {
	controller := true
	blockOwnerDeletion := false
	return metav1.OwnerReference{
		APIVersion:         agentsv1alpha1.GroupVersion.String(),
		Kind:               "Sandbox",
		Name:               owner.Name,
		UID:                owner.UID,
		Controller:         &controller,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}
}

// trafficPolicySelectorForPod decides which identity label a sandbox's
// TrafficPolicy selects its pod by. LabelSandboxUID wins whenever the pod
// carries it: a UID is always 36 characters of [0-9a-f-] and therefore always
// a valid label value. Pods generated before the controller stamped that label
// carry only LabelSandboxName, so the name is the fallback — and it is also
// what a missing pod resolves to, because the name matches pods built by either
// version while the UID only matches new ones. A sandbox name is not bounded by
// the 63-character label-value limit, so the UID is the only expressible
// identity once the name is too long.
func trafficPolicySelectorForPod(sandbox *agentsv1alpha1.Sandbox, pod *corev1.Pod) metav1.LabelSelector {
	byUID := metav1.LabelSelector{MatchLabels: map[string]string{
		agentsv1alpha1.LabelSandboxUID: string(sandbox.UID),
	}}
	if pod != nil {
		// A stale same-name Pod can still carry its old UID. Select only
		// the authorized Sandbox UID, never the value observed on that Pod.
		if _, ok := pod.Labels[agentsv1alpha1.LabelSandboxUID]; ok {
			return byUID
		}
	}
	if len(validation.IsValidLabelValue(sandbox.Name)) == 0 {
		return metav1.LabelSelector{MatchLabels: map[string]string{
			agentsv1alpha1.LabelSandboxName: sandbox.Name,
		}}
	}
	return byUID
}

// trafficPolicySelector resolves the pod selector for this sandbox's
// TrafficPolicy. The selector is enforced out of tree, so a valid selector that
// matches nothing silently leaves egress unenforced: which label to select on
// has to be read off the pod rather than assumed from the Sandbox CR.
func (s *Sandbox) trafficPolicySelector(ctx context.Context, c client.Client) (metav1.LabelSelector, error) {
	pod := &corev1.Pod{}
	podName := agentsv1alpha1.PodNameFor(s.Sandbox)
	err := c.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: podName}, pod)
	switch {
	case err == nil:
		// Only the name-based fallback needs a matching Pod owner. A UID
		// selector cannot match an older instance with a different UID.
		if _, byUID := pod.Labels[agentsv1alpha1.LabelSandboxUID]; !byUID && !utils.IsPodOwnedBySandbox(pod, s.Sandbox) {
			return metav1.LabelSelector{}, fmt.Errorf("pod %s/%s: %w", s.Namespace, podName, claim.ErrSandboxIdentityChanged)
		}
	case apierrors.IsNotFound(err):
		pod = nil
	default:
		return metav1.LabelSelector{}, fmt.Errorf("failed to get pod %s/%s: %w", s.Namespace, podName, err)
	}
	return trafficPolicySelectorForPod(s.Sandbox, pod), nil
}

// buildTrafficPolicy builds a TrafficPolicy CR that encodes both CIDR/IP and
// domain rules. Domain entries use the FQDN peer field
func buildTrafficPolicy(allowOutCIDRs, allowOutDomains, denyOut []string, namespace, sandboxID string, sandbox *agentsv1alpha1.Sandbox, selector metav1.LabelSelector) *agentsv1alpha1.TrafficPolicy {
	if len(allowOutCIDRs) == 0 && len(allowOutDomains) == 0 && len(denyOut) == 0 {
		return nil
	}

	hasAllowOut := len(allowOutCIDRs) > 0 || len(allowOutDomains) > 0
	rules := make([]agentsv1alpha1.TrafficPolicyRule, 0, 2)

	if hasAllowOut {
		// Whitelist mode: allow CIDR/IP and FQDN entries, then explicit deny
		allowPeers := make([]agentsv1alpha1.TrafficPolicyPeer, 0, len(allowOutCIDRs)+len(allowOutDomains))
		for _, cidr := range allowOutCIDRs {
			allowPeers = append(allowPeers, agentsv1alpha1.TrafficPolicyPeer{CIDR: cidr})
		}
		for _, fqdn := range allowOutDomains {
			allowPeers = append(allowPeers, agentsv1alpha1.TrafficPolicyPeer{FQDN: fqdn})
		}
		rules = append(rules, agentsv1alpha1.TrafficPolicyRule{
			Action: agentsv1alpha1.RuleActionAllow,
			To:     allowPeers,
		})
		// Explicit deny rules (preserved for round-trip fidelity)
		if len(denyOut) > 0 {
			denyPeers := make([]agentsv1alpha1.TrafficPolicyPeer, 0, len(denyOut))
			for _, entry := range denyOut {
				denyPeers = append(denyPeers, agentsv1alpha1.TrafficPolicyPeer{CIDR: network.NormalizeToCIDR(entry)})
			}
			rules = append(rules, agentsv1alpha1.TrafficPolicyRule{
				Action: agentsv1alpha1.RuleActionReject,
				To:     denyPeers,
			})
		}
	} else {
		// Blacklist mode: reject denyOut entries only
		denyPeers := make([]agentsv1alpha1.TrafficPolicyPeer, 0, len(denyOut))
		for _, entry := range denyOut {
			denyPeers = append(denyPeers, agentsv1alpha1.TrafficPolicyPeer{CIDR: network.NormalizeToCIDR(entry)})
		}
		rules = append(rules, agentsv1alpha1.TrafficPolicyRule{
			Action: agentsv1alpha1.RuleActionReject,
			To:     denyPeers,
		})
	}

	return &agentsv1alpha1.TrafficPolicy{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "tp-",
			Namespace:    namespace,
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationSandboxID: sandboxID,
			},
			OwnerReferences: []metav1.OwnerReference{sandboxOwnerRef(sandbox)},
		},
		Spec: agentsv1alpha1.TrafficPolicySpec{
			Priority: e2bPerSandboxTrafficPolicyPriority,
			Selector: selector,
			Egress: &agentsv1alpha1.TrafficPolicyDirection{
				Rules: rules,
			},
		},
	}
}

func validateTrafficPolicyAllowOut(allowOut []string) error {
	for _, destination := range allowOut {
		if strings.Contains(destination, "*") {
			return managererrors.WrapError(managererrors.ErrorBadRequest, infra.ErrInvalidNetworkAllowOut,
				"wildcard domains are not supported in this mode. Use a concrete domain instead of %q.", destination)
		}
	}
	return nil
}

// verifyNetworkBackendUnchanged rejects a write when the recorded network
// backend changed for the same Sandbox instance.
func verifyNetworkBackendUnchanged(original, current *agentsv1alpha1.Sandbox) error {
	_, annotated := original.Annotations[agentsv1alpha1.AnnotationE2BNetwork]
	_, stillAnnotated := current.Annotations[agentsv1alpha1.AnnotationE2BNetwork]
	if annotated != stillAnnotated {
		return fmt.Errorf("sandbox network backend changed")
	}
	return nil
}

// Only updates require a live instance. Initial installation can run before
// readiness, and Describe can read the policy while provisioning.
func checkNetworkUpdateState(sbx *agentsv1alpha1.Sandbox) error {
	// A failed delivery can be retained while the runtime is still ready.
	if sandboxobservation.IsReservedFailedSandbox(sbx.Labels) {
		return infra.ErrSandboxNotFound
	}
	state, _ := utils.GetSandboxState(sbx)
	switch state {
	case sandboxstate.Running, sandboxstate.Paused:
		return nil
	case sandboxstate.Provisioning:
		return managererrors.NewError(managererrors.ErrorConflict, "sandbox is provisioning")
	default:
		return infra.ErrSandboxNotFound
	}
}

// Legacy TrafficPolicy installation runs once after delivery, outside the retry loop.
func (s *Sandbox) installNetworkPolicy(ctx context.Context, opts infra.CreateSandboxOptions) error {
	if opts.Network == nil {
		return nil
	}
	err := s.createNetworkPolicy(ctx, *opts.Network)
	if err == nil {
		return nil
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claim.DefaultCleanupTimeout)
	defer cancel()
	cleanupErr := claim.Kill(cleanupCtx, s.Cache, s.Sandbox)
	if cleanupErr != nil {
		klog.FromContext(ctx).Error(cleanupErr, "failed to delete sandbox after network policy installation failed", "sandboxID", s.GetSandboxID())
	} else if s.GetOwner() == opts.User {
		claim.ReleaseAdmission(cleanupCtx, opts.Admission, s.GetQuotaAllocationID())
	}
	return &managererrors.SandboxNetworkInstallError{
		Namespace: s.GetNamespace(),
		Name:      s.GetName(),
		Err:       managererrors.WrapError(managererrors.ErrorInternal, err, "failed to create network policy: %v; clean up sandbox: %v", err, cleanupErr == nil),
	}
}

// createNetworkPolicy installs the policy for a sandbox using the legacy backend.
// Annotation-backed policies are already persisted when the sandbox is delivered.
func (s *Sandbox) createNetworkPolicy(ctx context.Context, netConfig infra.SandboxNetworkConfig) error {
	if _, annotated := s.GetAnnotations()[agentsv1alpha1.AnnotationE2BNetwork]; annotated {
		return nil
	}
	if err := validateTrafficPolicyAllowOut(netConfig.AllowOut); err != nil {
		return err
	}
	if len(netConfig.AllowOut) == 0 && len(netConfig.DenyOut) == 0 {
		return nil
	}
	return s.applyTrafficPolicy(ctx, netConfig, nil, false)
}

// secretPlaceholdersEnabled reports whether this process delivers
// annotation-backed network policies, which is what lets the data plane resolve
// secret references. A handle not obtained through GetSandbox has no Infra and
// is treated as not enabled.
func (s *Sandbox) secretPlaceholdersEnabled() bool {
	return s.boundInfra != nil && s.boundInfra.networkPolicyAnnotations
}

// UpdateNetworkPolicy uses the backend recorded on the sandbox at delivery.
func (s *Sandbox) UpdateNetworkPolicy(ctx context.Context, netConfig infra.SandboxNetworkConfig) error {
	annotations := s.GetAnnotations()
	if _, annotated := annotations[agentsv1alpha1.AnnotationE2BNetwork]; annotated {
		return wrapNetworkUpdateError(s.updateNetworkPolicyAnnotation(ctx, netConfig), "Failed to update network")
	}
	// A sandbox without the annotation is served by the legacy backend, where
	// nothing substitutes secret references. With the annotation backend
	// disabled, recreating the sandbox would not add the annotation either, so
	// the message points at the switch instead.
	if netConfig.ReferencesSecrets() {
		if !s.secretPlaceholdersEnabled() {
			return errSecretPlaceholderRequiresAnnotation
		}
		return errSecretPlaceholderRequiresRecreation
	}
	if err := validateTrafficPolicyAllowOut(netConfig.AllowOut); err != nil {
		return err
	}
	var rulesJSON string
	if len(netConfig.HeaderRules) > 0 {
		if annotations[agentsv1alpha1.AnnotationSecurityProfile] != "" {
			return errLegacyNetworkHeadersWithProfile
		}
		var err error
		rulesJSON, err = encodeHeaderRules(netConfig.HeaderRules)
		if err != nil {
			return managererrors.WrapError(managererrors.ErrorBadRequest, err, "%s", err)
		}
	}
	policies, err := s.listOwnedTrafficPolicies(ctx)
	if err != nil {
		return wrapNetworkUpdateError(err, "Failed to list traffic policies")
	}
	if netConfig.HeaderRules != nil {
		// Persist the new header rules before widening destination access.
		if err := s.updateSecurityRules(ctx, rulesJSON); err != nil {
			return wrapNetworkUpdateError(err, "Failed to update security rules")
		}
	}
	return wrapNetworkUpdateError(s.applyTrafficPolicy(ctx, netConfig, policies, true), "Failed to update network")
}

func wrapNetworkUpdateError(err error, message string) error {
	if err == nil || managererrors.GetErrCode(err) != managererrors.ErrorUnknown {
		return err
	}
	// Preserve the write error mapping for TrafficPolicy version conflicts.
	return managererrors.WrapError(managererrors.ErrorInternal, err, "%s: %v", message, err)
}

// The public ID is a lookup index, not proof of ownership. Verify every
// match before selecting a policy or removing duplicates.
func (s *Sandbox) listOwnedTrafficPolicies(ctx context.Context) ([]agentsv1alpha1.TrafficPolicy, error) {
	tpList := &agentsv1alpha1.TrafficPolicyList{}
	if err := s.Cache.GetClient().List(ctx, tpList,
		client.InNamespace(s.Namespace),
		client.MatchingFields{cache.IndexTrafficPolicySandboxID: s.GetSandboxID()},
	); err != nil {
		return nil, fmt.Errorf("failed to list TrafficPolicies: %w", err)
	}
	for i := range tpList.Items {
		tp := &tpList.Items[i]
		if !metav1.IsControlledBy(tp, s.Sandbox) {
			return nil, fmt.Errorf("TrafficPolicy %s: %w", tp.Name, claim.ErrSandboxIdentityChanged)
		}
	}
	return tpList.Items, nil
}

// TrafficPolicy writes cannot use the Sandbox version as a precondition.
// Recheck the original instance without rolling back a newer header update.
func (s *Sandbox) refreshForTrafficPolicy(ctx context.Context) error {
	latest := &agentsv1alpha1.Sandbox{}
	if err := s.Cache.GetClient().Get(ctx, client.ObjectKeyFromObject(s.Sandbox), latest); err != nil {
		return mapSandboxInstanceError(err)
	}
	if err := claim.VerifySandboxIdentity(s.Sandbox, latest); err != nil {
		return mapSandboxInstanceError(err)
	}
	if !expectations.IsResourceVersionStrictlyNewer(s.ResourceVersion, latest.ResourceVersion) {
		return nil
	}
	if err := verifyNetworkBackendUnchanged(s.Sandbox, latest); err != nil {
		return err
	}
	s.Sandbox = latest
	return nil
}

func (s *Sandbox) applyTrafficPolicy(ctx context.Context, netConfig infra.SandboxNetworkConfig, policies []agentsv1alpha1.TrafficPolicy, updating bool) error {
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(s))
	k8sClient := s.Cache.GetClient()
	if err := s.refreshForTrafficPolicy(ctx); err != nil {
		return err
	}
	if updating {
		if err := checkNetworkUpdateState(s.Sandbox); err != nil {
			return err
		}
	} else if s.DeletionTimestamp != nil {
		return infra.ErrSandboxNotFound
	}
	allowCIDRs, allowDomains := network.SplitAllowOut(netConfig.AllowOut)
	newTP := buildTrafficPolicy(allowCIDRs, allowDomains, netConfig.DenyOut, s.Namespace, s.GetSandboxID(), s.Sandbox, metav1.LabelSelector{})
	if newTP != nil {
		// Resolve the selector only for writes: a Pod read error must not
		// block deletion when all destination rules were cleared.
		selector, err := s.trafficPolicySelector(ctx, k8sClient)
		if err != nil {
			return err
		}
		newTP.Spec.Selector = selector
		if len(policies) == 0 {
			if err := k8sClient.Create(ctx, newTP); err != nil {
				return fmt.Errorf("failed to create TrafficPolicy: %w", err)
			}
			log.Info("TrafficPolicy created", "name", newTP.Name)
			return nil
		}

		// Unsafe cache lists share nested fields. Change only the spec and
		// return conflicts to the caller instead of replaying a stale policy.
		original := policies[0]
		updated := original.DeepCopy()
		updated.Spec = newTP.Spec
		// Omit UID only from the comparison copy so the merge patch carries
		// the original UID as well as the resource version precondition.
		original.UID = ""
		patch := client.MergeFromWithOptions(&original, client.MergeFromWithOptimisticLock{})
		if err := k8sClient.Patch(ctx, updated, patch); err != nil {
			return fmt.Errorf("failed to update TrafficPolicy %s: %w", updated.Name, err)
		}
		log.Info("TrafficPolicy updated", "name", updated.Name)
		policies = policies[1:]
	}
	// Remove duplicates, or all policies when destinations were cleared.
	for i := range policies {
		tp := &policies[i]
		preconditions := client.Preconditions{UID: &tp.UID, ResourceVersion: &tp.ResourceVersion}
		if err := client.IgnoreNotFound(k8sClient.Delete(ctx, tp, preconditions)); err != nil {
			return fmt.Errorf("failed to delete TrafficPolicy %s: %w", tp.Name, err)
		}
		log.Info("TrafficPolicy deleted", "name", tp.Name)
	}

	log.Info("network CRs reconciled")
	return nil
}

// updateSecurityRules replaces the sandbox's normalized inline security-rules
// annotation. An empty value removes the annotation. The write goes through
// retryUpdate so a concurrent controller write cannot drop it.
func (s *Sandbox) updateSecurityRules(ctx context.Context, rulesJSON string) error {
	err := s.updateNetworkAnnotationValue(ctx, agentsv1alpha1.AnnotationSecurityRules, func(annotations map[string]string) (string, error) {
		if rulesJSON != "" && annotations[agentsv1alpha1.AnnotationSecurityProfile] != "" {
			return "", errLegacyNetworkHeadersWithProfile
		}
		return rulesJSON, nil
	})
	if err != nil {
		return fmt.Errorf("failed to update security-rules annotation: %w", err)
	}
	return nil
}

// updateNetworkAnnotationValue computes the new value from the sandbox's annotations on each attempt.
func (s *Sandbox) updateNetworkAnnotationValue(ctx context.Context, key string, edit func(annotations map[string]string) (string, error)) error {
	_, err := s.retryUpdate(ctx, func(sbx *agentsv1alpha1.Sandbox) (bool, error) {
		if err := verifyNetworkBackendUnchanged(s.Sandbox, sbx); err != nil {
			return false, err
		}
		if err := checkNetworkUpdateState(sbx); err != nil {
			return false, err
		}
		current, exists := sbx.Annotations[key]
		next, err := edit(sbx.Annotations)
		if err != nil {
			return false, err
		}
		if next == "" {
			delete(sbx.Annotations, key)
			return exists, nil
		}
		if next == current {
			return false, nil
		}
		if sbx.Annotations == nil {
			sbx.Annotations = make(map[string]string)
		}
		sbx.Annotations[key] = next
		return true, nil
	})
	return mapSandboxInstanceError(err)
}

// SelectNetworkPolicy reads outbound destinations from the sandbox's recorded backend.
func (s *Sandbox) SelectNetworkPolicy(ctx context.Context) (*infra.SandboxNetworkConfig, error) {
	if raw, annotated := s.GetAnnotations()[agentsv1alpha1.AnnotationE2BNetwork]; annotated {
		var policy networkPolicyAnnotation
		if err := json.Unmarshal([]byte(raw), &policy); err != nil {
			return nil, fmt.Errorf("decode sandbox network policy: %w", err)
		}
		if len(policy.Network.AllowOut) == 0 && len(policy.Network.DenyOut) == 0 {
			return nil, nil
		}
		return &infra.SandboxNetworkConfig{AllowOut: policy.Network.AllowOut, DenyOut: policy.Network.DenyOut}, nil
	}
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(s))
	config := &infra.SandboxNetworkConfig{}

	// Read TrafficPolicy to extract allowOut (CIDRs + FQDNs) and denyOut (CIDRs)
	policies, err := s.listOwnedTrafficPolicies(ctx)
	if err != nil {
		return nil, err
	}
	if len(policies) == 0 || policies[0].Spec.Egress == nil {
		log.Info("no network CRs found for sandbox")
		return nil, nil
	}
	for _, rule := range policies[0].Spec.Egress.Rules {
		switch rule.Action {
		case agentsv1alpha1.RuleActionAllow:
			for _, peer := range rule.To {
				if peer.CIDR != "" {
					config.AllowOut = append(config.AllowOut, peer.CIDR)
				}
				if peer.FQDN != "" {
					config.AllowOut = append(config.AllowOut, peer.FQDN)
				}
			}
		case agentsv1alpha1.RuleActionReject:
			for _, peer := range rule.To {
				if peer.CIDR != "" {
					config.DenyOut = append(config.DenyOut, peer.CIDR)
				}
			}
		}
	}

	if len(config.AllowOut) == 0 && len(config.DenyOut) == 0 {
		log.Info("no network CRs found for sandbox")
		return nil, nil
	}

	return config, nil
}
