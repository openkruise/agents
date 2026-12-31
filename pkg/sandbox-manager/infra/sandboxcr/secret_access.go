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
	"fmt"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// secretWriteVerbs lists the verbs the secrets management API issues against
// Secret objects. Reads are served from the informer cache and need no check.
var secretWriteVerbs = []string{"create", "update", "delete"}

// CheckSecretWriteAccess asks the API Server whether the identity of this
// process may write Secret objects in namespace. The grant is namespaced in the
// manifests, so a namespace that differs from the one the Role and RoleBinding
// are installed in is otherwise found only by the first write.
func CheckSecretWriteAccess(ctx context.Context, clientset kubernetes.Interface, namespace string) error {
	for _, verb := range secretWriteVerbs {
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: namespace,
					Verb:      verb,
					Resource:  "secrets",
				},
			},
		}
		result, err := clientset.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to check the %q permission on Secret objects in namespace %q: %w", verb, namespace, err)
		}
		if !result.Status.Allowed {
			denied := fmt.Errorf("this process is not allowed to %q Secret objects in namespace %q", verb, namespace)
			if reason := result.Status.Reason; reason != "" {
				denied = fmt.Errorf("%w: %s", denied, reason)
			}
			return fmt.Errorf("%w; deploy the Role and RoleBinding sandbox-manager-e2b-secrets from config/sandbox-manager/rbac.yaml in that namespace", denied)
		}
	}
	return nil
}
