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
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/sandboxobservation"
)

type invalidMetadataApprover struct {
	err error
}

func (a invalidMetadataApprover) Approve(context.Context, *agentsv1alpha1.Sandbox) error {
	return a.err
}

func TestDefaultSandboxInitializer_ExternalWebhookInvalidMetadata(t *testing.T) {
	externalhook.Register(invalidMetadataApprover{err: fmt.Errorf("%w: too many parameters", externalhook.ErrInvalidMetadata)})
	t.Cleanup(func() { externalhook.Register(nil) })

	testScheme := runtime.NewScheme()
	require.NoError(t, agentsv1alpha1.AddToScheme(testScheme))
	fc := fake.NewClientBuilder().WithScheme(testScheme).Build()
	initializer := &defaultSandboxInitializer{
		client:          fc,
		apiReader:       fc,
		storageRegistry: storages.NewStorageProvider(),
		recorder:        record.NewFakeRecorder(10),
	}
	box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name:        "test-sandbox-webhook-invalid-metadata",
		Namespace:   "default",
		Annotations: map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "true"},
	}}
	newStatus := &agentsv1alpha1.SandboxStatus{}
	err := initializer.Initialize(t.Context(), box, newStatus)
	require.Error(t, err)
	assert.ErrorIs(t, err, externalhook.ErrInvalidMetadata)
	initCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
	require.NotNil(t, initCond)
	assert.Equal(t, metav1.ConditionFalse, initCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata, initCond.Reason)
}

type recordingInitializer struct {
	called int
	err    error
}

func (r *recordingInitializer) Initialize(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.SandboxStatus) error {
	r.called++
	return r.err
}

func TestInitializeRuntimeUnlessRejected_TreatsInvalidMetadataAsTerminal(t *testing.T) {
	t.Run("existing terminal condition skips initializer", func(t *testing.T) {
		initializer := &recordingInitializer{}
		status := &agentsv1alpha1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:   string(agentsv1alpha1.RuntimeInitialized),
			Status: metav1.ConditionFalse,
			Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata,
		}}}
		stopped, err := initializeRuntimeUnlessRejected(t.Context(), initializer, &agentsv1alpha1.Sandbox{}, status)
		require.NoError(t, err)
		assert.True(t, stopped)
		assert.Zero(t, initializer.called)
	})

	t.Run("returned invalid metadata stops upgrade and resume paths", func(t *testing.T) {
		initializer := &recordingInitializer{err: fmt.Errorf("%w: bad parameters", externalhook.ErrInvalidMetadata)}
		stopped, err := initializeRuntimeUnlessRejected(t.Context(), initializer, &agentsv1alpha1.Sandbox{}, &agentsv1alpha1.SandboxStatus{})
		require.NoError(t, err)
		assert.True(t, stopped)
		assert.Equal(t, 1, initializer.called)
	})
}
