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

package sandboxtemplate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/openkruise/agents/api/v1alpha1"
)

const testPlaceholderImage = "test/pause:1"

func withPlaceholderImage(t *testing.T) {
	t.Helper()
	saved := buildSandboxImage
	buildSandboxImage = testPlaceholderImage
	t.Cleanup(func() { buildSandboxImage = saved })
}

func TestEnsureBuildSandbox(t *testing.T) {
	existingBox := func(v *api.SandboxTemplate) *api.Sandbox {
		return &api.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: v.Name, Namespace: v.Namespace, UID: "box-uid"}}
	}
	for _, tt := range []struct {
		name      string
		image     string
		mutate    func(*api.SandboxTemplate)
		objects   func(*api.SandboxTemplate) []client.Object
		intercept func(*Reconciler, *api.SandboxTemplate)
		want      int
		present   bool
	}{
		{name: "materializes the sandbox", image: testPlaceholderImage, want: 1, present: true},
		{name: "empty image leaves materialization to the manager", present: false},
		{name: "no business container skips materialization", image: testPlaceholderImage, mutate: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers = nil
		}},
		{name: "existing sandbox is left alone", image: testPlaceholderImage, want: 1, present: true, objects: func(v *api.SandboxTemplate) []client.Object {
			return []client.Object{existingBox(v)}
		}},
		{name: "recorded identity is never recreated", image: testPlaceholderImage, present: false, mutate: func(v *api.SandboxTemplate) {
			v.Annotations = map[string]string{executionIdentityAnnotation: `{"sandboxUID":"box-1","podUID":"pod-1"}`}
		}},
		{name: "AlreadyExists from a cache race is tolerated", image: testPlaceholderImage, want: 1, present: true, objects: func(v *api.SandboxTemplate) []client.Object {
			return []client.Object{existingBox(v)}
		}, intercept: func(r *Reconciler, v *api.SandboxTemplate) {
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), failGetFor(&api.Sandbox{}, apierrors.NewNotFound(api.GroupVersion.WithResource("sandboxes").GroupResource(), v.Name)))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withPlaceholderImage(t)
			version := modelFixtures()
			if tt.mutate != nil {
				tt.mutate(version)
			}
			objects := []client.Object{version}
			if tt.objects != nil {
				objects = append(objects, tt.objects(version)...)
			}
			r := modelReconciler(t, objects...)
			if tt.intercept != nil {
				tt.intercept(r, version)
			}
			if tt.image == "" {
				buildSandboxImage = ""
			}
			present, err := r.ensureBuildSandbox(t.Context(), version)
			require.NoError(t, err)
			require.Equal(t, tt.present, present)
			created := &api.SandboxList{}
			require.NoError(t, r.List(t.Context(), created))
			require.Len(t, created.Items, tt.want)
			if tt.objects != nil && len(created.Items) == 1 {
				// A pre-existing sandbox keeps its identity: ensure never replaces.
				require.Equal(t, "box-uid", string(created.Items[0].UID))
			}
		})
	}
}

func TestBuildSandboxEnvelope(t *testing.T) {
	withPlaceholderImage(t)
	version := modelFixtures()
	r := modelReconciler(t, version)
	present, err := r.ensureBuildSandbox(t.Context(), version)
	require.NoError(t, err)
	require.True(t, present)
	box := &api.Sandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(version), box))
	require.Equal(t, version.Namespace, box.Namespace)
	require.Equal(t, version.Name, box.Name)
	require.Empty(t, box.Labels[api.LabelTemplateName])
	owner := metav1.GetControllerOfNoCopy(box)
	require.NotNil(t, owner)
	require.Equal(t, api.SandboxTemplateControllerKind.Kind, owner.Kind)
	require.Equal(t, version.Name, owner.Name)
	require.Equal(t, version.UID, owner.UID)
	require.True(t, *owner.Controller)
	require.Equal(t, version.Spec.Runtimes, box.Spec.Runtimes)
	require.NotNil(t, box.Spec.Template)
	pod := box.Spec.Template.Spec
	require.Equal(t, corev1.RestartPolicyNever, pod.RestartPolicy)
	require.False(t, *pod.AutomountServiceAccountToken)
	require.Len(t, pod.Containers, 1)
	container := pod.Containers[0]
	require.Equal(t, "business", container.Name)
	require.Equal(t, testPlaceholderImage, container.Image)
	require.Equal(t, version.Spec.Template.Spec.Containers[0].Resources, container.Resources)
	require.Equal(t, []corev1.VolumeMount{{Name: "blobs", MountPath: "/blobs"}}, container.VolumeMounts)
	require.Equal(t, []corev1.Volume{{Name: "blobs", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}, pod.Volumes)
}

func TestDraftReconcileMaterializesSandbox(t *testing.T) {
	withPlaceholderImage(t)
	version := modelFixtures()
	r := modelReconciler(t, version)
	_, err := r.ReconcileVersion(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)})
	require.NoError(t, err)
	current := &api.SandboxTemplate{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(version), current))
	require.Equal(t, api.SandboxTemplatePhaseInitializing, current.Status.Phase)
	created := &api.SandboxList{}
	require.NoError(t, r.List(t.Context(), created))
	require.Len(t, created.Items, 1)
	// A second reconcile keeps the single materialized sandbox.
	_, err = r.ReconcileVersion(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)})
	require.NoError(t, err)
	again := &api.SandboxList{}
	require.NoError(t, r.List(t.Context(), again))
	require.Len(t, again.Items, 1)
	require.Equal(t, created.Items[0].UID, again.Items[0].UID)
}

func TestDraftPhaseReflectsManagerCreatedSandbox(t *testing.T) {
	// Empty controller flag, manager-side creation: the phase still reports
	// the materialized sandbox as Initializing.
	version := modelFixtures()
	box := &api.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: version.Name, Namespace: version.Namespace, UID: "box-uid"}}
	r := modelReconciler(t, version, box)
	_, err := r.ReconcileVersion(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)})
	require.NoError(t, err)
	current := &api.SandboxTemplate{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(version), current))
	require.Equal(t, api.SandboxTemplatePhaseInitializing, current.Status.Phase)
}

func TestBindSelfHealsMissingSandbox(t *testing.T) {
	withPlaceholderImage(t)
	version := modelFixtures()
	version.Spec.Template.Spec.Containers[0].Image = "test/image"
	r := modelReconciler(t, version)
	session := &executionSession{versionName: version.Name, namespace: version.Namespace}
	require.NoError(t, r.bindExecutionSandbox(t.Context(), session))
	box := &api.Sandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(version), box))
	require.Equal(t, box.UID, session.sandboxUID)
	current := &api.SandboxTemplate{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(version), current))
	identity, err := parseExecutionIdentity(current.Annotations[executionIdentityAnnotation])
	require.NoError(t, err)
	require.Equal(t, executionIdentity{SandboxUID: box.UID}, identity)
}

func TestBindNeverRecreatesRecordedSandbox(t *testing.T) {
	withPlaceholderImage(t)
	version := modelFixtures()
	version.Spec.Template.Spec.Containers[0].Image = "test/image"
	version.Annotations = map[string]string{executionIdentityAnnotation: `{"sandboxUID":"box-1","podUID":"pod-1"}`}
	r := modelReconciler(t, version)
	session := &executionSession{versionName: version.Name, namespace: version.Namespace}
	err := r.bindExecutionSandbox(t.Context(), session)
	require.ErrorIs(t, err, errExecutionInterrupted)
	require.True(t, apierrors.IsNotFound(r.Get(t.Context(), client.ObjectKeyFromObject(version), &api.Sandbox{})))
}

func TestValidateBuildSandboxImage(t *testing.T) {
	require.NoError(t, validateBuildSandboxImage(""))
	require.NoError(t, validateBuildSandboxImage(testPlaceholderImage))
	require.NoError(t, validateBuildSandboxImage("registry.example.com/app/pause@sha256:"+strings.Repeat("a", 64)))
	require.Error(t, validateBuildSandboxImage("UPPERCASE::invalid"))
}

func TestBuildSandboxCreateFailureEmitsEvent(t *testing.T) {
	withPlaceholderImage(t)
	version := modelFixtures()
	r := modelReconciler(t, version)
	recorder := record.NewFakeRecorder(4)
	r.Recorder = recorder
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*api.Sandbox); ok {
			return errors.New("quota exceeded")
		}
		return c.Create(ctx, obj, opts...)
	}})
	present, err := r.ensureBuildSandbox(t.Context(), version)
	require.False(t, present)
	require.ErrorContains(t, err, "create build sandbox")
	require.ErrorContains(t, err, "quota exceeded")
	select {
	case event := <-recorder.Events:
		require.Contains(t, event, "Warning")
		require.Contains(t, event, eventCreateBuildSandboxFailed)
		require.Contains(t, event, "Failed to create the build sandbox")
		require.Contains(t, event, "quota exceeded")
	default:
		t.Fatal("expected a creation-failure event on the Version")
	}
}
