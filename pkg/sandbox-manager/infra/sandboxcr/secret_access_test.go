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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestCheckSecretWriteAccess(t *testing.T) {
	apiErr := errors.New("api server unavailable")
	cases := []struct {
		name string
		// denied lists the verbs the API Server answers with Allowed=false.
		denied []string
		// apiErr fails every review before an answer is returned.
		apiErr error
		// wantReason expects the denial reason of the API Server in the message.
		wantReason   bool
		wantErr      string
		wantRequests []string
	}{
		{name: "all verbs allowed", wantRequests: []string{"create", "update", "delete"}},
		{
			name:         "first denied verb stops the check",
			denied:       []string{"update"},
			wantReason:   true,
			wantErr:      `not allowed to "update" Secret objects in namespace "e2b-secrets"`,
			wantRequests: []string{"create", "update"},
		},
		{
			name:         "api error is wrapped",
			apiErr:       apiErr,
			wantErr:      `failed to check the "create" permission on Secret objects in namespace "e2b-secrets": api server unavailable`,
			wantRequests: []string{"create"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requested []string
			clientset := kubefake.NewSimpleClientset()
			clientset.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
				verb := review.Spec.ResourceAttributes.Verb
				requested = append(requested, verb)
				if tc.apiErr != nil {
					return true, nil, tc.apiErr
				}
				review.Status.Allowed = true
				for _, denied := range tc.denied {
					if denied == verb {
						review.Status.Allowed = false
						review.Status.Reason = "RBAC: access denied"
					}
				}
				return true, review, nil
			})

			err := CheckSecretWriteAccess(context.Background(), clientset, "e2b-secrets")

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				if tc.apiErr != nil {
					assert.ErrorIs(t, err, tc.apiErr)
				} else {
					// Only a denial is fixed by deploying the manifest objects.
					assert.Contains(t, err.Error(), "sandbox-manager-e2b-secrets", "the message must name the objects to deploy")
				}
				if tc.wantReason {
					assert.Contains(t, err.Error(), "RBAC: access denied")
				}
			}
			assert.Equal(t, tc.wantRequests, requested)
		})
	}
}
