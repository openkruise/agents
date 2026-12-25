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

package core

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
)

func TestInitializeRuntimeUnlessTerminal(t *testing.T) {
	terminalStatus := func(reason string) *agentsv1alpha1.SandboxStatus {
		return &agentsv1alpha1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:   string(agentsv1alpha1.RuntimeInitialized),
			Status: metav1.ConditionFalse,
			Reason: reason,
		}}}
	}
	genericErr := errors.New("generic failure")
	tests := []struct {
		name           string
		status         *agentsv1alpha1.SandboxStatus
		initErr        error
		wantStopped    bool
		wantErr        error
		wantInitCalled int
	}{
		{
			name:           "existing ExternalWebhookRejected condition skips initializer",
			status:         terminalStatus(agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected),
			wantStopped:    true,
			wantInitCalled: 0,
		},
		{
			name:           "existing ExternalWebhookInvalidMetadata condition skips initializer",
			status:         terminalStatus(agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata),
			wantStopped:    true,
			wantInitCalled: 0,
		},
		{
			name:           "existing MountRejected condition skips initializer",
			status:         terminalStatus(agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected),
			wantStopped:    true,
			wantInitCalled: 0,
		},
		{
			name:           "returned terminal mount rejection stops",
			status:         &agentsv1alpha1.SandboxStatus{},
			initErr:        &terminalInitializationError{err: genericErr},
			wantStopped:    true,
			wantInitCalled: 1,
		},
		{
			name:           "returned ErrRejected stops",
			status:         &agentsv1alpha1.SandboxStatus{},
			initErr:        fmt.Errorf("%w: declined", externalhook.ErrRejected),
			wantStopped:    true,
			wantInitCalled: 1,
		},
		{
			name:           "returned ErrInvalidMetadata stops",
			status:         &agentsv1alpha1.SandboxStatus{},
			initErr:        fmt.Errorf("%w: bad parameters", externalhook.ErrInvalidMetadata),
			wantStopped:    true,
			wantInitCalled: 1,
		},
		{
			name:           "generic error propagates",
			status:         &agentsv1alpha1.SandboxStatus{},
			initErr:        genericErr,
			wantStopped:    false,
			wantErr:        genericErr,
			wantInitCalled: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initializer := &mockSandboxInitializer{err: tt.initErr}
			stopped, err := initializeRuntimeUnlessTerminal(t.Context(), initializer, &agentsv1alpha1.Sandbox{}, tt.status, false)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantStopped, stopped)
			assert.Equal(t, tt.wantInitCalled, initializer.called)
		})
	}
}
