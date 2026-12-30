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

package controllers

import (
	"sync"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func NewSandboxTemplate() *agentsv1alpha1.SandboxTemplate {
	return &agentsv1alpha1.SandboxTemplate{}
}

// AddSandboxTemplateWaitReconciler enables template visibility waits on the manager cache.
func AddSandboxTemplateWaitReconciler(mgr manager.Manager, waitHooks *sync.Map) error {
	r := &WaitReconciler[*agentsv1alpha1.SandboxTemplate]{
		Client:    mgr.GetClient(),
		Name:      "SandboxTemplateWait",
		waitHooks: waitHooks,
		NewObject: NewSandboxTemplate,
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(r.NewObject()).
		WithEventFilter(r.eventFilter()).
		Named("cache-sandboxtemplate-wait-controller").
		Complete(r)
}
