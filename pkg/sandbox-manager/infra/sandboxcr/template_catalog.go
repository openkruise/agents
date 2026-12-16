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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

func (i *Infra) ListTemplateBuilds(ctx context.Context, namespace, name string) ([]infra.TemplateBuild, error) {
	if i.outsideBuildCache(namespace) {
		return nil, nil
	}
	var versions []v1alpha1.SandboxTemplate
	var err error
	if name == "" {
		versions, err = i.listBuildVersions(ctx, namespace, client.HasLabels{v1alpha1.LabelTemplateName})
	} else {
		versions, err = i.listTemplateBuilds(ctx, namespace, name)
	}
	if err != nil {
		return nil, err
	}
	builds := make([]infra.TemplateBuild, 0, len(versions))
	for index := range versions {
		if version := &versions[index]; sandboxtemplate.IsBuildVersion(version) {
			builds = append(builds, templateBuildFromVersion(version))
		}
	}
	return builds, nil
}

// DeleteTemplateBuild requests foreground deletion of the selected Version.
// Delivered Sandboxes and external SandboxSets are not owned by this Version.
func (i *Infra) DeleteTemplateBuild(ctx context.Context, build infra.TemplateBuild) error {
	c := i.Cache.GetClient()
	return retryBuildMutation(ctx, templateCacheBackoff, "delete", build.BuildID, func(ctx context.Context) error {
		version := &v1alpha1.SandboxTemplate{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID}, version); err != nil {
			return client.IgnoreNotFound(err)
		}
		if string(version.UID) != build.UID {
			return managererrors.NewError(managererrors.ErrorConflict, "template build %s was replaced", build.BuildID)
		}
		if version.DeletionTimestamp != nil {
			return nil
		}
		return requestBuildDeletion(ctx, c, version, "delete")
	})
}

// retryBuildMutation retries Kubernetes optimistic-lock conflicts, not business
// conflicts. The caller owns identity, lifecycle and NotFound handling.
func retryBuildMutation(ctx context.Context, backoff wait.Backoff, operation, buildID string, mutate func(context.Context) error) error {
	err := retryBuildConflict(ctx, backoff, mutate)
	if err != nil {
		return templateError(err, "%s template build %s", operation, buildID)
	}
	return nil
}

// requestBuildDeletion submits the same UID/RV-fenced foreground deletion for
// both explicit deletion and supersession. The caller revalidates eligibility.
func requestBuildDeletion(ctx context.Context, c client.Client, version *v1alpha1.SandboxTemplate, operation string) error {
	uid, rv := version.UID, version.ResourceVersion
	if err := c.Delete(ctx, version, client.Preconditions{UID: &uid, ResourceVersion: &rv}, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		return client.IgnoreNotFound(err)
	}
	klog.FromContext(ctx).Info("template build deletion accepted", "operation", operation, "namespace", version.Namespace, "template", version.Labels[v1alpha1.LabelTemplateName], "buildID", version.Name)
	return nil
}

func retryBuildConflict(ctx context.Context, backoff wait.Backoff, mutate func(context.Context) error) error {
	var lastConflict error
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		err := mutate(ctx)
		if apierrors.IsConflict(err) {
			lastConflict = err
			return false, nil
		}
		return err == nil, err
	})
	if lastConflict != nil && ctx.Err() == nil && wait.Interrupted(err) {
		return managererrors.WrapError(managererrors.ErrorUnavailable, errors.Join(err, lastConflict), "template build conflict retries exhausted: %v", lastConflict)
	}
	return err
}

// patchBuild preserves the resourceVersion precondition even for a no-op.
func patchBuild(ctx context.Context, c client.Client, before, desired client.Object) error {
	return c.Patch(ctx, desired, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}
