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
	"time"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	k8sresource "github.com/openkruise/agents/pkg/sandboxresource/kubernetes"
	annotationutils "github.com/openkruise/agents/pkg/utils/annotations"
)

func (s *Sandbox) Describe() infra.SandboxInfo {
	state, reason := s.GetState()
	timeout := s.GetTimeout()
	claimedAt, err := s.GetClaimTime()
	if err != nil {
		claimedAt = time.Time{}
	}

	// Public metadata keeps the legacy response projection: user labels and
	// annotations are merged with annotations taking precedence, and keys
	// with internal prefixes are omitted.
	metadata := make(map[string]string, len(s.Labels)+len(s.Annotations))
	for _, values := range []map[string]string{s.Labels, s.Annotations} {
		for key, value := range values {
			if !annotationutils.HasBlackListedPrefix(key) {
				metadata[key] = value
			}
		}
	}

	return infra.SandboxInfo{
		ID:              s.GetSandboxID(),
		Namespace:       s.GetNamespace(),
		Name:            s.Name,
		State:           state,
		Reason:          reason,
		IP:              s.GetIP(),
		Template:        s.GetTemplate(),
		Resources:       k8sresource.ResourceUnits(s.Spec.Template),
		ShutdownTime:    timeout.ShutdownTime,
		PauseTime:       timeout.PauseTime,
		ClaimTime:       claimedAt,
		Metadata:        metadata,
		PausedRetention: s.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration],
		OpenKruise: &infra.OpenKruiseSandboxInfo{
			ReturnSandboxIP: s.Annotations[agentsv1alpha1.AnnotationReturnSandboxIP] == agentsv1alpha1.True,
			ClaimMethod:     s.Labels[agentsv1alpha1.LabelSandboxClaimMethod],
		},
	}
}

func (s *Sandbox) Credentials() infra.SandboxCredentials {
	return infra.SandboxCredentials{
		RuntimeAccessToken:           sandboxobservation.AccessToken(s.Sandbox),
		TrafficAccessToken:           s.GetTrafficAccessToken(),
		TrafficAccessTokenExpiration: s.GetTrafficAccessTokenExpiration(),
	}
}

// ClaimTimeKey preserves the original sort key even if it cannot be parsed.
func (s *Sandbox) ClaimTimeKey() string {
	return s.Annotations[agentsv1alpha1.AnnotationClaimTime]
}

// MatchesMetadata preserves the legacy list compatibility filter: it checks
// annotations only, treats a missing key as an empty value, and rejects
// internal-prefixed keys. It intentionally differs from Describe's merged
// public metadata projection.
func (s *Sandbox) MatchesMetadata(filter map[string]string) bool {
	for key, want := range filter {
		if annotationutils.HasBlackListedPrefix(key) || s.Annotations[key] != want {
			return false
		}
	}
	return true
}

func (s *Sandbox) RequiresTrafficAccessToken() bool {
	return identity.IsAccessTokenRequested(s.Sandbox)
}
