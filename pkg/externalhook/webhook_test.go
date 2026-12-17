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

package externalhook

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openkruise/agents/api/v1alpha1"
)

type fakeApprover struct {
	called bool
	err    error
	got    Request
}

func (f *fakeApprover) Approve(_ context.Context, req Request) error {
	f.called = true
	f.got = req
	return f.err
}

func newSbx(annotations, labels map[string]string) *v1alpha1.Sandbox {
	return &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name: "sbx-1", Namespace: "default", UID: types.UID("uid-1"),
		Annotations: annotations, Labels: labels,
	}}
}

func TestEnabled(t *testing.T) {
	assert.False(t, Enabled(nil, nil))
	assert.True(t, Enabled(map[string]string{v1alpha1.AnnotationExternalSandboxWebhook: "true"}, nil))
	assert.True(t, Enabled(nil, map[string]string{v1alpha1.AnnotationExternalSandboxWebhook: "TRUE"}))
	assert.False(t, Enabled(map[string]string{v1alpha1.AnnotationExternalSandboxWebhook: "false"}, nil))
	assert.True(t, Enabled(map[string]string{v1alpha1.AnnotationExternalCallout: "adapter"}, nil))
}

func TestWaitForApproval(t *testing.T) {
	RegisterApprover(nil)
	t.Cleanup(func() { RegisterApprover(nil) })

	t.Run("unarmed skips the gate", func(t *testing.T) {
		require.NoError(t, WaitForApproval(t.Context(), newSbx(nil, nil)))
	})

	t.Run("armed without approver fails closed", func(t *testing.T) {
		err := WaitForApproval(t.Context(), newSbx(map[string]string{
			v1alpha1.AnnotationExternalSandboxWebhook: "true",
		}, nil))
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMisconfigured))
	})

	t.Run("registered approver is invoked with identity and metadata", func(t *testing.T) {
		fa := &fakeApprover{}
		RegisterApprover(fa)
		box := newSbx(map[string]string{v1alpha1.AnnotationExternalSandboxWebhook: "true", "k": "v"}, map[string]string{"l": "x"})
		require.NoError(t, WaitForApproval(t.Context(), box))
		require.True(t, fa.called)
		assert.Equal(t, Request{
			Name: "sbx-1", ID: "uid-1", Namespace: "default",
			Annotations: box.Annotations, Labels: box.Labels,
		}, fa.got)
	})

	t.Run("approver error blocks the operation", func(t *testing.T) {
		want := errors.New("declined")
		RegisterApprover(&fakeApprover{err: want})
		err := WaitForApproval(t.Context(), newSbx(map[string]string{
			v1alpha1.AnnotationExternalSandboxWebhook: "true",
		}, nil))
		require.Error(t, err)
		assert.True(t, errors.Is(err, want))
	})
}
