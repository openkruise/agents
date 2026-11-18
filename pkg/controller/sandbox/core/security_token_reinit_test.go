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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/identity"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

// fakeReinitProvider is a test IdentityProvider that records issue/propagate
// calls and returns canned responses / errors so the security-token
// reinitialization logic can be exercised without a real provider backend.
type fakeReinitProvider struct {
	issueCalls     int
	propagateCalls int
	gotPropSbx     *agentsv1alpha1.Sandbox
	resp           *identity.TokenResponse
	issueErr       error
	propagateErr   error
}

func (f *fakeReinitProvider) IssueToken(_ context.Context, _ *agentsv1alpha1.Sandbox, _ identity.TokenOptions) (*identity.TokenResponse, error) {
	f.issueCalls++
	if f.issueErr != nil {
		return nil, f.issueErr
	}
	return f.resp, nil
}

func (f *fakeReinitProvider) PropagateSecurityToken(_ context.Context, sbx *agentsv1alpha1.Sandbox, _ *identity.TokenResponse,
	_ ...utilruntime.Option) error {
	f.propagateCalls++
	f.gotPropSbx = sbx
	return f.propagateErr
}

func newReinitScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(sch))
	require.NoError(t, agentsv1alpha1.AddToScheme(sch))
	return sch
}

func TestReinitSecurityToken(t *testing.T) {
	const expiration = "2030-01-01T00:00:00Z"

	tests := []struct {
		name             string
		agentName        string // sets the agent-name opt-in annotation when non-empty
		issueErr         error
		propagateErr     error
		expectError      string
		expectIssueCalls int
		expectPropCalls  int
		expectAnnotation bool // whether the token-status annotation should be persisted
	}{
		{
			name:      "identity provider not requested - no-op",
			agentName: "",
		},
		{
			name:             "issue and propagate success - annotation recorded",
			agentName:        "my-agent",
			expectIssueCalls: 1,
			expectPropCalls:  1,
			expectAnnotation: true,
		},
		{
			name:             "issue failure - no propagation and no annotation",
			agentName:        "my-agent",
			issueErr:         fmt.Errorf("issuer down"),
			expectError:      "failed to issue security token",
			expectIssueCalls: 1,
		},
		{
			name:             "propagate failure - annotation not recorded",
			agentName:        "my-agent",
			propagateErr:     fmt.Errorf("runtime unreachable"),
			expectError:      "failed to propagate security token",
			expectIssueCalls: 1,
			expectPropCalls:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := &fakeReinitProvider{
				resp: &identity.TokenResponse{
					AccessToken:           "tok",
					AccessTokenExpiration: expiration,
				},
				issueErr:     tt.issueErr,
				propagateErr: tt.propagateErr,
			}
			identity.RegisterProvider(fp)
			t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sbx",
					Namespace: "default",
				},
			}
			if tt.agentName != "" {
				box.Annotations = map[string]string{identity.AnnotationAgentName: tt.agentName}
			}
			sbxForInit := &agentsv1alpha1.Sandbox{ObjectMeta: box.ObjectMeta}

			sch := newReinitScheme(t)
			c := fakeclient.NewClientBuilder().WithScheme(sch).WithObjects(box.DeepCopy()).Build()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), sbxForInit))

			err := reinitSecurityToken(context.Background(), c, sbxForInit)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectIssueCalls, fp.issueCalls, "unexpected IssueToken call count")
			assert.Equal(t, tt.expectPropCalls, fp.propagateCalls, "unexpected PropagateSecurityToken call count")

			got := &agentsv1alpha1.Sandbox{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(box), got))
			raw, present := got.Annotations[identity.AgentKeyTokenRefreshStatus]
			assert.Equal(t, tt.expectAnnotation, present, "unexpected token-status annotation presence")
			if tt.expectAnnotation {
				assert.Contains(t, raw, expiration, "token-status annotation should carry the new expiration")
			}
		})
	}
}

func TestInitializeInvokesSecurityTokenReinit(t *testing.T) {
	const expiration = "2030-01-01T00:00:00Z"

	tests := []struct {
		name              string
		issueErr          error
		expectError       string
		expectIssue       int
		pauseBeforeRecord bool
		pauseAfterInit    bool
	}{
		{
			name:        "reinit success is propagated as nil",
			expectIssue: 1,
		},
		{
			name:        "reinit error aborts initialization",
			issueErr:    fmt.Errorf("issuer down"),
			expectError: "failed to issue security token",
			expectIssue: 1,
		},
		{
			name:              "pause during initialization rejects stale token metadata",
			pauseBeforeRecord: true,
			expectError:       "failed to record security token refresh status",
			expectIssue:       1,
		},
		{
			name:           "pause after initialization rejects recovery completion",
			pauseAfterInit: true,
			expectIssue:    1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := &fakeReinitProvider{
				resp: &identity.TokenResponse{
					AccessToken:           "tok",
					AccessTokenExpiration: expiration,
				},
				issueErr: tt.issueErr,
			}
			identity.RegisterProvider(fp)
			t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

			sch := newReinitScheme(t)
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "sbx",
					Namespace:   "default",
					Annotations: map[string]string{identity.AnnotationAgentName: "my-agent"},
				},
				Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecovering},
			}
			c := fakeclient.NewClientBuilder().WithScheme(sch).WithStatusSubresource(box).WithObjects(box.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if tt.pauseBeforeRecord {
						concurrent := &agentsv1alpha1.Sandbox{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), concurrent))
						concurrent.Spec.Paused = true
						require.NoError(t, c.Update(ctx, concurrent))
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
			originalVersion := box.ResourceVersion

			err := Initialize(context.Background(), box, &agentsv1alpha1.SandboxStatus{}, c, c, storages.NewStorageProvider())

			assert.Equal(t, tt.expectIssue, fp.issueCalls, "expected Initialize to trigger security-token reissue")
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				assert.Equal(t, originalVersion, box.ResourceVersion)
				if tt.pauseBeforeRecord {
					assert.True(t, apierrors.IsConflict(err))
				}
			} else {
				require.NoError(t, err)
				got := &agentsv1alpha1.Sandbox{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), got))
				assert.NotEqual(t, originalVersion, box.ResourceVersion)
				assert.Equal(t, got.ResourceVersion, box.ResourceVersion)
				if tt.pauseAfterInit {
					got.Spec.Paused = true
					require.NoError(t, c.Update(t.Context(), got))
				}
				// Recovery commits its status against the initialized object's version.
				updated := box.DeepCopy()
				updated.Status.Phase = agentsv1alpha1.SandboxRunning
				err = c.Status().Patch(t.Context(), updated, client.MergeFromWithOptions(box, client.MergeFromWithOptimisticLock{}))
				if tt.pauseAfterInit {
					assert.True(t, apierrors.IsConflict(err))
				} else {
					require.NoError(t, err)
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), got))
				if tt.pauseAfterInit {
					assert.True(t, got.Spec.Paused)
					assert.Equal(t, agentsv1alpha1.SandboxRecovering, got.Status.Phase)
				} else {
					assert.Equal(t, agentsv1alpha1.SandboxRunning, got.Status.Phase)
				}
			}
		})
	}
}
