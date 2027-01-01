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

package agentidentitymanager

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
)

const indexBindingDependency = "agentRoleBindingDependency"

// AddRoleReadiness registers the reporting controllers. Authorization does not read their status.
func AddRoleReadiness(mgr ctrl.Manager) error {
	mapper := mgr.GetRESTMapper()
	gv := securityv1alpha1.GroupVersion
	if _, err := mapper.RESTMapping(gv.WithKind("AgentRole").GroupKind(), gv.Version); err != nil {
		if apiMeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("discover AgentRole: %w", err)
	}
	if err := ctrl.NewControllerManagedBy(mgr).For(&securityv1alpha1.AgentRole{}).
		Complete(reconcile.Func(func(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
			return reconcileAgentRole(ctx, mgr.GetClient(), req)
		})); err != nil {
		return err
	}
	for _, kind := range []string{"AgentRoleBinding", "AgentIdentity"} {
		if _, err := mapper.RESTMapping(gv.WithKind(kind).GroupKind(), gv.Version); err != nil {
			if apiMeta.IsNoMatchError(err) {
				return nil
			}
			return fmt.Errorf("discover %s: %w", kind, err)
		}
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &securityv1alpha1.AgentRoleBinding{}, indexBindingDependency, func(obj client.Object) []string {
		binding := obj.(*securityv1alpha1.AgentRoleBinding)
		return []string{"role/" + binding.Spec.AgentRoleRef.Name, "identity/" + binding.Spec.AgentIdentityRef.Name}
	}); err != nil {
		return fmt.Errorf("index AgentRoleBinding by referenced resources: %w", err)
	}
	r := &roleBindingReconciler{Client: mgr.GetClient()}
	return ctrl.NewControllerManagedBy(mgr).
		For(&securityv1alpha1.AgentRoleBinding{}).
		Watches(&securityv1alpha1.AgentRole{}, handler.EnqueueRequestsFromMapFunc(r.bindingsForDependency("role/"))).
		Watches(&securityv1alpha1.AgentIdentity{}, handler.EnqueueRequestsFromMapFunc(r.bindingsForDependency("identity/"))).
		Complete(r)
}

func reconcileAgentRole(ctx context.Context, c client.Client, req ctrl.Request) (ctrl.Result, error) {
	role := &securityv1alpha1.AgentRole{}
	if err := c.Get(ctx, req.NamespacedName, role); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !role.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	// The CRD validates rule syntax; roles have no runtime references to resolve.
	condition := metav1.Condition{
		Type: securityv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonValidated,
		ObservedGeneration: role.Generation, Message: "Role rules admitted for this generation",
	}
	if len(role.Spec.Rules) == 0 {
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, "NoRules", "Role has no rules"
	}
	original := role.DeepCopy()
	changed := apiMeta.SetStatusCondition(&role.Status.Conditions, condition)
	if !changed && role.Status.ObservedGeneration == role.Generation {
		return ctrl.Result{}, nil
	}
	role.Status.ObservedGeneration = role.Generation
	return ctrl.Result{}, client.IgnoreNotFound(c.Status().Patch(ctx, role, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})))
}

type roleBindingReconciler struct {
	client.Client
}

func (r *roleBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	binding := &securityv1alpha1.AgentRoleBinding{}
	if err := r.Get(ctx, req.NamespacedName, binding); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !binding.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	status, reason, message, err := r.bindingReadiness(ctx, binding)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Periodic reconciliation covers a dependency event dropped by the mapper.
	result := ctrl.Result{RequeueAfter: resyncInterval}
	original := binding.DeepCopy()
	changed := apiMeta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
		Type: securityv1alpha1.ConditionReady, Status: status, Reason: reason,
		ObservedGeneration: binding.Generation, Message: message,
	})
	if !changed && binding.Status.ObservedGeneration == binding.Generation {
		return result, nil
	}
	binding.Status.ObservedGeneration = binding.Generation
	return result, client.IgnoreNotFound(r.Status().Patch(ctx, binding, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})))
}

func (r *roleBindingReconciler) bindingReadiness(ctx context.Context, binding *securityv1alpha1.AgentRoleBinding) (metav1.ConditionStatus, string, string, error) {
	ref := binding.Spec.AgentRoleRef
	if ref.APIGroup != securityv1alpha1.GroupVersion.Group || ref.Kind != "AgentRole" || ref.Name == "" || binding.Spec.AgentIdentityRef.Name == "" {
		return metav1.ConditionFalse, "InvalidReference", "Binding must name an AgentRole and an AgentIdentity", nil
	}
	role := &securityv1alpha1.AgentRole{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: ref.Name}, role); err != nil {
		if apierrors.IsNotFound(err) {
			return metav1.ConditionFalse, "RoleNotFound", fmt.Sprintf("AgentRole %q not found in this namespace", ref.Name), nil
		}
		return metav1.ConditionUnknown, "", "", fmt.Errorf("get referenced AgentRole %q: %w", ref.Name, err)
	}
	ready := apiMeta.FindStatusCondition(role.Status.Conditions, securityv1alpha1.ConditionReady)
	if !role.DeletionTimestamp.IsZero() || role.Status.ObservedGeneration != role.Generation ||
		ready == nil || ready.ObservedGeneration != role.Generation || ready.Status != metav1.ConditionTrue {
		return metav1.ConditionFalse, "RoleNotReady", fmt.Sprintf("AgentRole %q is not Ready for its current generation", ref.Name), nil
	}
	name := binding.Spec.AgentIdentityRef.Name
	identity := &securityv1alpha1.AgentIdentity{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: name}, identity); err != nil {
		if apierrors.IsNotFound(err) {
			return metav1.ConditionFalse, "IdentityNotFound", fmt.Sprintf("AgentIdentity %q not found in this namespace", name), nil
		}
		return metav1.ConditionUnknown, "", "", fmt.Errorf("get referenced AgentIdentity %q: %w", name, err)
	}
	if !isAgentIdentityReady(identity) {
		return metav1.ConditionFalse, "IdentityNotReady", fmt.Sprintf("AgentIdentity %q is not Ready for its current generation", name), nil
	}
	return metav1.ConditionTrue, reasonValidated, "Referenced role and identity are Ready", nil
}

func (r *roleBindingReconciler) bindingsForDependency(prefix string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		var bindings securityv1alpha1.AgentRoleBindingList
		if err := r.List(ctx, &bindings, client.InNamespace(obj.GetNamespace()),
			client.MatchingFields{indexBindingDependency: prefix + obj.GetName()}); err != nil {
			log.FromContext(ctx).Error(err, "Failed to list bindings for dependency; bindings will converge on resync", "dependency", klog.KObj(obj))
			return nil
		}
		requests := make([]reconcile.Request, 0, len(bindings.Items))
		for i := range bindings.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&bindings.Items[i])})
		}
		return requests
	}
}
