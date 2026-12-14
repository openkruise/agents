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

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalgate"
)

// waitExternalCallout gates the claim on the sandbox's external callout
// adapter, armed by AnnotationExternalCallout alone (mounts or not).
// Sandboxes without the annotation skip the gate entirely, so legacy claims
// stay byte-for-byte. The annotation names the adapter (registered by the
// operator at startup via the template); an unknown name or a nil registry
// fails the claim fast so the misconfiguration surfaces instead of silently
// bypassing the gate.
//
// This mirrors pkg/controller/sandbox/core.waitExternalCallout: the claim
// engine performs the first mount, the sandbox controller performs the
// post-recreation re-mounts, and both must pass the same gate.
func waitExternalCallout(ctx context.Context, sbx *v1alpha1.Sandbox, reg *externalgate.Registry) error {
	adapterName := sbx.Annotations[v1alpha1.AnnotationExternalCallout]
	if adapterName == "" {
		return nil
	}
	if reg == nil {
		return fmt.Errorf("%w (%q): no callout registry is configured", externalgate.ErrRegistryNotConfigured, adapterName)
	}
	if err := reg.Invoke(ctx, adapterName, externalgate.Request{
		Name:       sbx.Name,
		ID:         string(sbx.UID),
		Namespace:  sbx.Namespace,
		Parameters: externalgate.ParametersFrom(sbx.Annotations, sbx.Labels, v1alpha1.NetworkAnnotationPrefix),
	}); err != nil {
		return fmt.Errorf("external callout %q did not approve sandbox: %w", adapterName, err)
	}
	return nil
}
