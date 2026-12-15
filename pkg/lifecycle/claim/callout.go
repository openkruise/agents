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

package claim

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalgate"
)

// waitExternalCallout gates the claim on the sandbox's external callout
// adapter, armed by the external sandbox webhook alone (mounts or not).
// Sandboxes without any trigger skip the gate entirely, so legacy claims
// stay byte-for-byte. The deprecated external-callout trigger (its value
// names the adapter) keeps pre-existing templates working; a nil registry
// or an unknown adapter name fails with the corresponding sentinel error so
// callers can classify the misconfiguration instead of silently bypassing
// the gate.
//
// This mirrors pkg/controller/sandbox/core.waitExternalCallout: the claim
// engine performs the first mount, the sandbox controller performs the
// post-recreation re-mounts, and both must pass the same gate.
func waitExternalCallout(ctx context.Context, logger klog.Logger, sbx *v1alpha1.Sandbox, reg *externalgate.Registry) error {
	adapterName, armed := externalgate.ResolveTrigger(
		v1alpha1.AnnotationExternalSandboxWebhook, v1alpha1.AnnotationExternalCallout, sbx.Annotations, sbx.Labels)
	if !armed {
		return nil
	}
	if reg == nil {
		return fmt.Errorf("%w (%q): sandbox arms the external webhook but no callout registry is configured",
			externalgate.ErrRegistryNotConfigured, adapterName)
	}
	requestID := uuid.NewString()
	logger.Info("waiting for external webhook approval",
		"adapter", adapterName, "sandbox", sbx.Name, "requestId", requestID)
	if err := reg.Invoke(ctx, adapterName, externalgate.Request{
		Name:       sbx.Name,
		ID:         string(sbx.UID),
		Namespace:  sbx.Namespace,
		RequestID:  requestID,
		Parameters: externalgate.ParametersFrom(sbx.Annotations, sbx.Labels, v1alpha1.NetworkAnnotationPrefix),
	}); err != nil {
		return fmt.Errorf("external webhook did not approve sandbox: %w", err)
	}
	logger.Info("external webhook approved", "adapter", adapterName, "sandbox", sbx.Name, "requestId", requestID)
	return nil
}
