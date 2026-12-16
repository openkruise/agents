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
	"fmt"

	"github.com/google/uuid"
	"k8s.io/klog/v2"

	"k8s.io/apimachinery/pkg/util/wait"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalgate"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
)

// cloneWaitExternalApproval gates a checkpoint clone delivery on the external
// adapter's synchronous approval when the clone carries a gate trigger. The
// sandbox-manager clone flow is separate from the claim engine, so it runs
// this gate itself before tokens are delivered and CSI volumes mount; a nil
// registry on a triggered clone fails closed instead of bypassing the gate.
func cloneWaitExternalApproval(ctx context.Context, log klog.Logger, gate *externalgate.Registry, sbx *agentsv1alpha1.Sandbox) error {
	adapterName, armed := externalgate.ResolveTrigger(
		agentsv1alpha1.AnnotationExternalSandboxWebhook, agentsv1alpha1.AnnotationExternalCallout,
		sbx.Annotations, sbx.Labels)
	if !armed {
		return nil
	}
	if gate == nil {
		return fmt.Errorf("%w (%q): sandbox arms the external webhook but no callout registry is configured",
			externalgate.ErrRegistryNotConfigured, adapterName)
	}
	requestID := uuid.NewString()
	log.Info("waiting for external webhook approval", "adapter", adapterName, "sandbox", sbx.Name, "requestId", requestID)
	if err := gate.Invoke(ctx, adapterName, externalgate.Request{
		Name:       sbx.Name,
		ID:         string(sbx.UID),
		Namespace:  sbx.Namespace,
		RequestID:  requestID,
		Parameters: externalgate.ParametersFrom(sbx.Annotations, sbx.Labels, agentsv1alpha1.NetworkAnnotationPrefix),
	}); err != nil {
		return fmt.Errorf("external webhook did not approve sandbox: %w", err)
	}
	log.Info("external webhook approved", "adapter", adapterName, "sandbox", sbx.Name, "requestId", requestID)
	return nil
}

// gateCloneDelivery wraps cloneWaitExternalApproval with the clone flow's
// error classification: configuration errors (missing registry, unknown
// adapter) and context interruption stay as-is, other approval failures are
// retriable.
func gateCloneDelivery(ctx context.Context, log klog.Logger, gate *externalgate.Registry, sbx *agentsv1alpha1.Sandbox) error {
	err := cloneWaitExternalApproval(ctx, log, gate, sbx)
	if err == nil {
		return nil
	}
	if errors.Is(err, externalgate.ErrRegistryNotConfigured) ||
		errors.Is(err, externalgate.ErrAdapterNotFound) ||
		wait.Interrupted(err) {
		return err
	}
	return claim.RetriableError{Message: fmt.Sprintf("external callout failed: %s", err)}
}
