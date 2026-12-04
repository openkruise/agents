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

package agentidentity

import (
	"context"
	"errors"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	agenttoken "github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/identity/jwtissuer"
)

const sandboxUIDIndex = "metadata.uid"

var errInactiveWorkload = errors.New("sandbox identity is no longer active")

func indexSandboxUID(obj client.Object) []string {
	if uid := obj.GetUID(); uid != "" {
		return []string{string(uid)}
	}
	return nil
}

// validateActiveWorkload rechecks the binding without using workload readiness
// probes, which may themselves depend on access to credentials.
func validateActiveWorkload(ctx context.Context, reader client.Reader, binding jwtissuer.AgentBinding) (*agentsv1alpha1.Sandbox, error) {
	var sandboxes agentsv1alpha1.SandboxList
	if err := reader.List(ctx, &sandboxes, client.InNamespace(binding.Namespace),
		client.MatchingFields{sandboxUIDIndex: binding.SandboxUID}); err != nil {
		return nil, err
	}
	if len(sandboxes.Items) != 1 {
		return nil, errInactiveWorkload
	}
	sbx := &sandboxes.Items[0]
	if !isLiveWorkload(sbx) || sbx.Spec.Paused || sbx.Status.Phase != agentsv1alpha1.SandboxRunning ||
		sbx.Annotations[agenttoken.AnnotationAgentName] != binding.AgentIdentityName {
		return nil, errInactiveWorkload
	}
	return sbx, nil
}

func isLiveWorkload(sbx *agentsv1alpha1.Sandbox) bool {
	return sbx.DeletionTimestamp.IsZero() && sbx.Labels[agentsv1alpha1.LabelSandboxIsClaimed] != agentsv1alpha1.False &&
		sbx.Labels[agentsv1alpha1.LabelSandboxReservedFailed] != agentsv1alpha1.True &&
		(sbx.Spec.ShutdownTime == nil || time.Now().Before(sbx.Spec.ShutdownTime.Time))
}
