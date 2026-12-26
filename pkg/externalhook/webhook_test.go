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
	got    *v1alpha1.Sandbox
}

func (f *fakeApprover) Approve(_ context.Context, sbx *v1alpha1.Sandbox) error {
	f.called = true
	f.got = sbx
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
	assert.False(t, Enabled(map[string]string{"other": "x"}, nil))
}

func TestHasApprover(t *testing.T) {
	Register(nil)
	t.Cleanup(func() { Register(nil) })
	assert.False(t, HasApprover())

	Register(&fakeApprover{})
	assert.True(t, HasApprover())
}

func TestWaitForApproval(t *testing.T) {
	Register(nil)
	t.Cleanup(func() { Register(nil) })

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
		Register(fa)
		box := newSbx(map[string]string{v1alpha1.AnnotationExternalSandboxWebhook: "true", "k": "v"}, map[string]string{"l": "x"})
		require.NoError(t, WaitForApproval(t.Context(), box))
		require.True(t, fa.called)
		assert.Same(t, box, fa.got)
	})

	t.Run("approver error blocks the operation", func(t *testing.T) {
		want := errors.New("declined")
		Register(&fakeApprover{err: want})
		err := WaitForApproval(t.Context(), newSbx(map[string]string{
			v1alpha1.AnnotationExternalSandboxWebhook: "true",
		}, nil))
		require.Error(t, err)
		assert.True(t, errors.Is(err, want))
	})
}

type reservingApprover struct {
	fakeApprover
	reserveCtx context.Context
	released   int
	reserveErr error
}

func (r *reservingApprover) Reserve(ctx context.Context) (context.Context, func(), error) {
	if r.reserveErr != nil {
		return ctx, nil, r.reserveErr
	}
	r.reserveCtx = context.WithValue(ctx, "reserved", true)
	return r.reserveCtx, func() { r.released++ }, nil
}

func TestReserve(t *testing.T) {
	Register(nil)
	t.Cleanup(func() { Register(nil) })

	t.Run("non-reservist returns ctx and no-op release", func(t *testing.T) {
		Register(&fakeApprover{})
		ctx := t.Context()
		got, release, err := Reserve(ctx)
		require.NoError(t, err)
		assert.Equal(t, ctx, got)
		require.NotNil(t, release)
		release()
	})

	t.Run("reservist reserves context and returns release", func(t *testing.T) {
		ra := &reservingApprover{}
		Register(ra)
		got, release, err := Reserve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, true, got.Value("reserved"))
		release()
		assert.Equal(t, 1, ra.released)
	})

	t.Run("reservation error propagates", func(t *testing.T) {
		boom := errors.New("busy")
		Register(&reservingApprover{reserveErr: boom})
		_, release, err := Reserve(t.Context())
		require.ErrorIs(t, err, boom)
		assert.Nil(t, release)
	})
}

func TestMetadataValidator(t *testing.T) {
	RegisterMetadataValidator(nil)
	t.Cleanup(func() { RegisterMetadataValidator(nil) })
	assert.False(t, HasMetadataValidator())
	require.NoError(t, ValidateMetadata(map[string]string{"k": "v"}, nil))

	called := false
	RegisterMetadataValidator(func(annotations, labels map[string]string) error {
		called = true
		if annotations["bad"] != "" {
			return errors.New("invalid metadata")
		}
		return nil
	})
	assert.True(t, HasMetadataValidator())
	require.NoError(t, ValidateMetadata(nil, nil))
	require.True(t, called)
	err := ValidateMetadata(map[string]string{"bad": "x"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid metadata")
}
