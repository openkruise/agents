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
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/openkruise/agents/api/v1alpha1"
)

func modelFixtures() *api.SandboxTemplate {
	resources := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")}
	version := &api.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "st-abcdefghijklmnopqrst", Namespace: "default", UID: "version-uid", Generation: 1, CreationTimestamp: metav1.Now(), Labels: map[string]string{api.LabelTemplateName: "python-agent"}},
		Spec: api.SandboxTemplateSpec{Backend: api.SandboxTemplateBackendKubernetes, Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "business", Resources: corev1.ResourceRequirements{Requests: resources.DeepCopy(), Limits: resources.DeepCopy()}}},
		}}, Runtimes: []api.RuntimeConfig{{Name: "agent-runtime"}}},
	}
	return version
}

func modelReconciler(t *testing.T, objects ...client.Object) *Reconciler {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, api.AddToScheme(s))
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).
		WithStatusSubresource(&api.SandboxTemplate{}, &api.Sandbox{}, &corev1.Pod{}, &api.Checkpoint{}).Build()
	return &Reconciler{Client: c, Options: Options{Timeout: time.Minute}, Recorder: record.NewFakeRecorder(64)}
}

func TestParseExecutionIdentity(t *testing.T) {
	for _, tt := range []struct {
		name     string
		raw      string
		identity executionIdentity
		valid    bool
	}{
		{name: "absent annotation", valid: true},
		{name: "empty object", raw: "{}", valid: true},
		{name: "execution identity", raw: `{"sandboxUID":"box-1","podUID":"pod-1","containerID":"container-1"}`, identity: executionIdentity{SandboxUID: "box-1", PodUID: "pod-1", ContainerID: "container-1"}, valid: true},
		{name: "malformed JSON", raw: "{"},
		{name: "null is not an identity object", raw: "null"},
		{name: "array is not an identity object", raw: "[]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			identity, err := parseExecutionIdentity(tt.raw)
			if !tt.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.identity, identity)
		})
	}
}

func TestStaticReadyReleasesBuildSandbox(t *testing.T) {
	version := modelFixtures()
	version.Spec.Template.Spec.Containers[0].Image = "test/image"
	box := &api.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: version.Name, Namespace: version.Namespace, UID: "box-uid", OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "SandboxTemplate", Name: version.Name, UID: version.UID, Controller: ptr.To(true)}}}}
	r := modelReconciler(t, version, box)
	_, err := r.ReconcileVersion(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)})
	require.NoError(t, err)
	current := &api.SandboxTemplate{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(version), current))
	require.Equal(t, api.SandboxTemplatePhaseReady, current.Status.Phase)
	// The Ready write chains the cleanup of the sandbox materialized
	// during the Draft phase into the same reconcile.
	require.True(t, apierrors.IsNotFound(r.Get(t.Context(), client.ObjectKeyFromObject(box), &api.Sandbox{})))
}

func TestVersionPhases(t *testing.T) {
	for _, tt := range []struct {
		name      string
		mutate    func(*api.SandboxTemplate)
		phase     api.SandboxTemplateBuildPhase
		age       time.Duration
		timeout   time.Duration
		expired   bool
		condition string
		// createErr refuses the build Sandbox create, as a quota or an
		// admission webhook does.
		createErr error
	}{
		{name: "Draft waits", phase: api.SandboxTemplatePhasePending},
		{name: "Draft default timeout waits", age: 20 * time.Minute, phase: api.SandboxTemplatePhasePending},
		{name: "Draft default timeout expires", age: 40 * time.Minute, expired: true},
		{name: "Draft shorter timeout waits", age: 2 * time.Minute, timeout: 5 * time.Minute, phase: api.SandboxTemplatePhasePending},
		{name: "Draft shorter timeout expires", age: 10 * time.Minute, timeout: 5 * time.Minute, expired: true},
		{name: "Draft longer timeout waits", age: 90 * time.Minute, timeout: 2 * time.Hour, phase: api.SandboxTemplatePhasePending},
		{name: "Draft longer timeout expires", age: 3 * time.Hour, timeout: 2 * time.Hour, expired: true},
		{name: "Draft expires while its build sandbox cannot be created", age: 40 * time.Minute, createErr: errors.New("quota exceeded"), expired: true},
		{name: "unsubmitted Ready record is retained", age: 2 * time.Hour, phase: api.SandboxTemplatePhaseReady, mutate: func(v *api.SandboxTemplate) {
			v.Status.Phase, v.Status.ObservedGeneration = api.SandboxTemplatePhaseReady, v.Generation
		}},
		{name: "stale terminal result does not skip Draft handling", phase: api.SandboxTemplatePhasePending, mutate: func(v *api.SandboxTemplate) {
			v.Status.Phase, v.Status.ObservedGeneration = api.SandboxTemplatePhaseFailed, v.Generation-1
		}},
		{name: "static definition Ready", phase: api.SandboxTemplatePhaseReady, mutate: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = "test/image"
		}},
		{name: "commands never fake Ready", phase: api.SandboxTemplatePhaseFailed, condition: buildReasonTimeout, timeout: 200 * time.Millisecond, age: time.Second, mutate: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = "test/image"
			v.Spec.BuildOptions = &api.SandboxTemplateBuildOptions{Steps: []api.TemplateBuildStep{{Command: &api.TemplateBuildCommand{Command: "echo build"}}}}
			v.Spec.Checkpoint = &api.CheckpointStrategy{Enable: true}
		}},
		{name: "capture without steps enters execution", phase: api.SandboxTemplatePhaseFailed, condition: buildReasonTimeout, timeout: 200 * time.Millisecond, age: time.Second, mutate: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = "test/image"
			v.Spec.BuildOptions = &api.SandboxTemplateBuildOptions{}
			v.Spec.Checkpoint = &api.CheckpointStrategy{Enable: true}
		}},
		{name: "capture without buildOptions enters execution", phase: api.SandboxTemplatePhaseFailed, condition: buildReasonTimeout, timeout: 200 * time.Millisecond, age: time.Second, mutate: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = "test/image"
			v.Spec.Checkpoint = &api.CheckpointStrategy{Enable: true}
		}},
		{name: "gate requeues a fresh build without a sandbox", phase: "", condition: "", timeout: time.Minute, mutate: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = "test/image"
			v.Spec.BuildOptions = &api.SandboxTemplateBuildOptions{Steps: []api.TemplateBuildStep{{Command: &api.TemplateBuildCommand{Command: "echo build"}}}}
			v.Spec.Checkpoint = &api.CheckpointStrategy{Enable: true}
		}},
		{name: "unmanaged template untouched", mutate: func(v *api.SandboxTemplate) { v.Labels = nil }},
		{name: "empty logical name blocks processing", mutate: func(v *api.SandboxTemplate) { v.Labels[api.LabelTemplateName] = "" }},
		{name: "unrelated label does not manage template", mutate: func(v *api.SandboxTemplate) { v.Labels = map[string]string{"editor": "metadata"} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			version := modelFixtures()
			version.CreationTimestamp = metav1.NewTime(time.Now().Add(-tt.age))
			if tt.mutate != nil {
				tt.mutate(version)
			}
			r := modelReconciler(t, version)
			if tt.createErr != nil {
				withPlaceholderImage(t)
				r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return tt.createErr
				}})
			}
			r.Options.Timeout = DefaultBuildTimeout
			if tt.timeout > 0 {
				r.Options.Timeout = tt.timeout
			}
			result, err := r.ReconcileVersion(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)})
			if tt.condition != "" {
				require.ErrorContains(t, err, tt.condition)
			} else {
				require.NoError(t, err)
			}
			current := &api.SandboxTemplate{}
			getErr := r.Get(t.Context(), client.ObjectKeyFromObject(version), current)
			if tt.expired {
				require.True(t, apierrors.IsNotFound(getErr), "%v", getErr)
				select {
				case event := <-r.Recorder.(*record.FakeRecorder).Events:
					require.Contains(t, event, "Normal")
					require.Contains(t, event, eventDraftExpired)
					require.Contains(t, event, "not submitted within the Version lifetime")
				default:
					t.Fatal("expected a draft-expired event on the Version")
				}
				return
			}
			require.NoError(t, getErr)
			require.Equal(t, tt.phase, current.Status.Phase)
			if tt.condition == "" {
				require.Empty(t, current.Status.Conditions)
			} else {
				condition := meta.FindStatusCondition(current.Status.Conditions, buildReadyCondition)
				require.NotNil(t, condition)
				require.Equal(t, tt.condition, condition.Reason)
			}
			if tt.phase == api.SandboxTemplatePhasePending {
				require.Greater(t, result.RequeueAfter, time.Duration(0))
				require.LessOrEqual(t, result.RequeueAfter, r.Options.Timeout)
			}
		})
	}
}

func TestLogicalNameRetainsIndependentVersions(t *testing.T) {
	for _, count := range []int{0, 2, 5000} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			first := modelFixtures()
			objects := []client.Object{}
			expected := map[string]*api.SandboxTemplate{}
			key := client.ObjectKey{Namespace: first.Namespace, Name: "st-00000000000000000000"}
			for i := 0; i < count; i++ {
				version := first.DeepCopy()
				version.Name = fmt.Sprintf("st-%020d", i)
				version.UID = types.UID(fmt.Sprintf("version-%d", i))
				if i == 0 {
					version.Spec.Template.Spec.Containers[0].Image = "test/image"
				}
				objects = append(objects, version)
				expected[version.Name] = version.DeepCopy()
			}
			r := modelReconciler(t, objects...)
			_, err := r.ReconcileVersion(t.Context(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			versions := &api.SandboxTemplateList{}
			require.NoError(t, r.List(t.Context(), versions, client.InNamespace(first.Namespace)))
			require.Len(t, versions.Items, count)
			for _, current := range versions.Items {
				original := expected[current.Name]
				require.NotNil(t, original)
				require.Equal(t, original.UID, current.UID)
				require.Equal(t, original.Spec, current.Spec)
				require.Equal(t, map[string]string{api.LabelTemplateName: "python-agent"}, current.Labels)
				require.Empty(t, current.OwnerReferences)
				require.Nil(t, current.DeletionTimestamp)
				require.Empty(t, current.Annotations)
				if current.Name == key.Name {
					require.Equal(t, api.SandboxTemplateStatus{Phase: api.SandboxTemplatePhaseReady, ObservedGeneration: 1}, current.Status)
				} else {
					require.Equal(t, original.Status, current.Status)
				}
			}
		})
	}
}

func TestDraftExpiryIsolatedFromSibling(t *testing.T) {
	version := modelFixtures()
	version.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Hour))
	sibling := version.DeepCopy()
	sibling.Name, sibling.UID = "st-bcdefghijklmnopqrstu0", "sibling-uid"
	sibling.Spec.Template.Spec.Containers[0].Image = "test/image"
	sibling.Status = api.SandboxTemplateStatus{Phase: api.SandboxTemplatePhaseReady, ObservedGeneration: 1}
	owner := []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "SandboxTemplate", Name: version.Name, UID: version.UID, Controller: ptr.To(true)}}
	box := &api.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: version.Name, Namespace: version.Namespace, UID: "box-uid", OwnerReferences: owner}}
	checkpoint := &api.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: version.Name + "-checkpoint", Namespace: version.Namespace, UID: "checkpoint-uid", OwnerReferences: owner}}
	siblingBox := box.DeepCopy()
	siblingBox.Name, siblingBox.UID = sibling.Name, "sibling-box-uid"
	siblingBox.OwnerReferences[0].Name, siblingBox.OwnerReferences[0].UID = sibling.Name, sibling.UID
	siblingCheckpoint := checkpoint.DeepCopy()
	siblingCheckpoint.Name, siblingCheckpoint.UID = sibling.Name+"-checkpoint", "sibling-checkpoint-uid"
	siblingCheckpoint.OwnerReferences[0].Name, siblingCheckpoint.OwnerReferences[0].UID = sibling.Name, sibling.UID
	r := modelReconciler(t, version, sibling, box, checkpoint, siblingBox, siblingCheckpoint)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)}
	_, err := r.ReconcileVersion(t.Context(), req)
	require.NoError(t, err)
	// The expired draft is deleted; the apiserver's ownerReference garbage
	// collection releases its Sandbox and Checkpoint, which the fake client
	// does not model, so only the sibling's resources are asserted here.
	require.True(t, apierrors.IsNotFound(r.Get(t.Context(), req.NamespacedName, &api.SandboxTemplate{})))
	currentSibling := &api.SandboxTemplate{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sibling), currentSibling))
	require.Equal(t, sibling.Status, currentSibling.Status)
	require.Equal(t, sibling.Labels, currentSibling.Labels)
	require.Nil(t, currentSibling.DeletionTimestamp)
	require.Empty(t, currentSibling.OwnerReferences)
	currentSiblingBox := &api.Sandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(siblingBox), currentSiblingBox))
	require.Equal(t, siblingBox.UID, currentSiblingBox.UID)
	require.Nil(t, currentSiblingBox.DeletionTimestamp)
	currentSiblingCheckpoint := &api.Checkpoint{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(siblingCheckpoint), currentSiblingCheckpoint))
	require.Equal(t, siblingCheckpoint.UID, currentSiblingCheckpoint.UID)
	require.Nil(t, currentSiblingCheckpoint.DeletionTimestamp)
}

func TestSubmissionWinningExpiryKeepsBuildSandbox(t *testing.T) {
	version := modelFixtures()
	version.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Hour))
	box := &api.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: version.Name, Namespace: version.Namespace, UID: "box-uid", OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "SandboxTemplate", Name: version.Name, UID: version.UID, Controller: ptr.To(true)}}}}
	r := modelReconciler(t, version, box)
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if _, ok := obj.(*api.SandboxTemplate); ok {
			current := &api.SandboxTemplate{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
			current.Spec.Template.Spec.Containers[0].Image = "test/image"
			require.NoError(t, c.Update(ctx, current))
		}
		return c.Delete(ctx, obj, opts...)
	}})
	_, err := r.ReconcileVersion(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)})
	require.True(t, apierrors.IsConflict(err), "%v", err)
	current := &api.SandboxTemplate{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(version), current))
	require.Nil(t, current.DeletionTimestamp)
	require.NotEmpty(t, current.Spec.Template.Spec.Containers[0].Image)
	currentBox := &api.Sandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(box), currentBox))
	require.Nil(t, currentBox.DeletionTimestamp)
}

func TestDeletingVersionIgnoresRestoredSandboxReferences(t *testing.T) {
	version := modelFixtures()
	version.DeletionTimestamp = ptr.To(metav1.Now())
	version.Finalizers = []string{"test/retain"}
	version.Spec.Template.Spec.Containers[0].Image = "test/image"
	consumer := &api.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "consumer", Namespace: version.Namespace, UID: "consumer-uid", Annotations: map[string]string{api.AnnotationRestoreFrom: "backend-artifact"}}}
	r := modelReconciler(t, version, consumer)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)}
	_, err := r.ReconcileVersion(t.Context(), req)
	require.NoError(t, err)
	// A delivered sandbox is a snapshot, not a live reference: deleting the
	// Version never blocks on or touches it; owned resources are released by
	// ownerReference garbage collection.
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(consumer), &api.Sandbox{}))
}

func TestRequestDeletionBoundaries(t *testing.T) {
	t.Run("already deleting reports pending", func(t *testing.T) {
		version := modelFixtures()
		version.DeletionTimestamp = ptr.To(metav1.Now())
		version.Finalizers = []string{"test/retain"}
		r := modelReconciler(t, version)
		pending, err := r.requestDeletion(t.Context(), version, metav1.DeletePropagationForeground)
		require.NoError(t, err)
		require.True(t, pending)
	})
	t.Run("missing object reports done", func(t *testing.T) {
		version := modelFixtures()
		r := modelReconciler(t)
		pending, err := r.requestDeletion(t.Context(), version, metav1.DeletePropagationForeground)
		require.NoError(t, err)
		require.False(t, pending)
	})
}

func TestBuildCleanupBoundaries(t *testing.T) {
	t.Run("Sandbox read failure", func(t *testing.T) {
		r, version, _, _ := executionFixture(t)
		version.Status = api.SandboxTemplateStatus{Phase: api.SandboxTemplatePhaseReady, ObservedGeneration: version.Generation}
		require.NoError(t, r.Status().Update(t.Context(), version))
		failure := errors.New("sandbox read unavailable")
		r.Client = interceptor.NewClient(r.Client.(client.WithWatch), failGetFor(&api.Sandbox{}, failure))
		_, err := r.cleanupBuild(t.Context(), version)
		require.ErrorIs(t, err, failure)
	})
	t.Run("Checkpoint read failure", func(t *testing.T) {
		r, version, box, _ := executionFixture(t)
		version.Status = api.SandboxTemplateStatus{Phase: api.SandboxTemplatePhaseFailed, ObservedGeneration: version.Generation}
		require.NoError(t, r.Status().Update(t.Context(), version))
		require.NoError(t, r.Delete(t.Context(), box))
		failure := errors.New("checkpoint read unavailable")
		r.Client = interceptor.NewClient(r.Client.(client.WithWatch), failGetFor(&api.Checkpoint{}, failure))
		_, err := r.cleanupBuild(t.Context(), version)
		require.ErrorIs(t, err, failure)
	})
	t.Run("foreign Checkpoint at the deterministic key is skipped", func(t *testing.T) {
		r, version, box, _ := executionFixture(t)
		version.Status = api.SandboxTemplateStatus{Phase: api.SandboxTemplatePhaseFailed, ObservedGeneration: version.Generation}
		require.NoError(t, r.Status().Update(t.Context(), version))
		require.NoError(t, r.Delete(t.Context(), box))
		foreign := &api.Checkpoint{ObjectMeta: metav1.ObjectMeta{
			Namespace: version.Namespace, Name: version.Name + "-checkpoint", UID: "foreign-uid",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "SandboxTemplate", Name: version.Name, UID: "replacement-version-uid", Controller: ptr.To(true)}},
		}}
		require.NoError(t, r.Create(t.Context(), foreign))
		_, err := r.cleanupBuild(t.Context(), version)
		require.NoError(t, err)
		current := &api.Checkpoint{}
		require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(foreign), current))
		require.Nil(t, current.DeletionTimestamp)
	})
}

func TestSetPhaseIsIdempotent(t *testing.T) {
	version := modelFixtures()
	r := modelReconciler(t, version)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)}
	_, err := r.ReconcileVersion(t.Context(), req)
	require.NoError(t, err)
	first := &api.SandboxTemplate{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, first))
	require.Equal(t, api.SandboxTemplatePhasePending, first.Status.Phase)
	_, err = r.ReconcileVersion(t.Context(), req)
	require.NoError(t, err)
	second := &api.SandboxTemplate{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, second))
	require.Equal(t, first.ResourceVersion, second.ResourceVersion)
}

func TestManagedVersionEvents(t *testing.T) {
	version := func(mutate ...func(*api.SandboxTemplate)) *api.SandboxTemplate {
		v := modelFixtures()
		for _, m := range mutate {
			if m != nil {
				m(v)
			}
		}
		return v
	}
	unmanaged := func(v *api.SandboxTemplate) { v.Labels = nil }
	submitted := func(v *api.SandboxTemplate) {
		v.Spec.Template.Spec.Containers[0].Image = "test/image"
		v.Generation++
	}
	pred := managedVersionEvents()
	for _, tt := range []struct {
		name   string
		kind   string                     // create, update, delete, generic
		mutate func(*api.SandboxTemplate) // applied to the new object
		old    func(*api.SandboxTemplate) // nil keeps the managed baseline
		want   bool
	}{
		{name: "creating a build version enqueues", kind: "create", want: true},
		{name: "creating an unmanaged template does not enqueue", kind: "create", mutate: unmanaged},
		{name: "deleting a build version enqueues", kind: "delete", want: true},
		{name: "deleting an unmanaged template does not enqueue", kind: "delete", mutate: unmanaged},
		{name: "generic events on a build version enqueue", kind: "generic", want: true},
		{name: "submission enqueues through the spec", kind: "update", mutate: submitted, want: true},
		{name: "self-written status changes do not enqueue", kind: "update", mutate: func(v *api.SandboxTemplate) {
			v.Status.Phase = api.SandboxTemplatePhaseInitializing
		}},
		{name: "deletion timestamp appearance enqueues", kind: "update", mutate: func(v *api.SandboxTemplate) {
			v.DeletionTimestamp = ptr.To(metav1.Now())
		}, want: true},
		{name: "removing the template-name label enqueues", kind: "update", mutate: unmanaged, want: true},
		{name: "adding the template-name label enqueues", kind: "update", old: unmanaged, want: true},
		{name: "tag and editor label edits do not enqueue", kind: "update", mutate: func(v *api.SandboxTemplate) {
			v.Labels["editor"] = "metadata"
		}},
		{name: "the recorded execution identity does not enqueue", kind: "update", mutate: func(v *api.SandboxTemplate) {
			v.Annotations = map[string]string{executionIdentityAnnotation: `{"sandboxUID":"box-1","podUID":"pod-1"}`}
		}},
		{name: "finalizer churn does not enqueue", kind: "update", mutate: func(v *api.SandboxTemplate) {
			v.Finalizers = []string{"test/retain"}
		}},
		{name: "unmanaged spec edits do not enqueue", kind: "update", mutate: func(v *api.SandboxTemplate) {
			unmanaged(v)
			submitted(v)
		}, old: unmanaged},
	} {
		t.Run(tt.name, func(t *testing.T) {
			newVersion := version(tt.mutate)
			oldVersion := version()
			if tt.old != nil {
				tt.old(oldVersion)
			}
			var got bool
			switch tt.kind {
			case "create":
				got = pred.Create(event.CreateEvent{Object: newVersion})
			case "delete":
				got = pred.Delete(event.DeleteEvent{Object: newVersion})
			case "generic":
				got = pred.Generic(event.GenericEvent{Object: newVersion})
			default:
				got = pred.Update(event.UpdateEvent{ObjectOld: oldVersion, ObjectNew: newVersion})
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestManagedSandboxEvents(t *testing.T) {
	sandbox := func(mutate ...func(*api.Sandbox)) *api.Sandbox {
		box := &api.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "st-abcdefghijklmnopqrst", Generation: 1},
			Status: api.SandboxStatus{
				Phase:              api.SandboxRunning,
				PodInfo:            api.PodInfo{PodIP: "10.0.0.1", PodUID: "pod-uid"},
				UpdateRevision:     "rev-1",
				ObservedGeneration: 1,
				Conditions:         []metav1.Condition{{Type: string(api.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: api.SandboxReadyReasonInplaceUpdating}},
			},
		}
		for _, m := range mutate {
			if m != nil {
				m(box)
			}
		}
		return box
	}
	pred := managedSandboxEvents()
	for _, tt := range []struct {
		name   string
		mutate func(*api.Sandbox)
		want   bool
	}{
		{name: "spec change enqueues", mutate: func(b *api.Sandbox) { b.Generation++ }, want: true},
		{name: "deletion timestamp enqueues", mutate: func(b *api.Sandbox) { b.DeletionTimestamp = ptr.To(metav1.Now()) }, want: true},
		{name: "runtime annotations enqueues", mutate: func(b *api.Sandbox) {
			b.Annotations = map[string]string{api.AnnotationRuntimeURL: "http://127.0.0.1:19999"}
		}, want: true},
		{name: "phase change enqueues", mutate: func(b *api.Sandbox) { b.Status.Phase = api.SandboxFailed }, want: true},
		{name: "pod info change enqueues", mutate: func(b *api.Sandbox) { b.Status.PodInfo.PodUID = "replacement-uid" }, want: true},
		{name: "update revision enqueues", mutate: func(b *api.Sandbox) { b.Status.UpdateRevision = "rev-2" }, want: true},
		{name: "observed generation enqueues", mutate: func(b *api.Sandbox) { b.Status.ObservedGeneration = 2 }, want: true},
		{name: "ready condition flip enqueues", mutate: func(b *api.Sandbox) {
			b.Status.Conditions[0].Status = metav1.ConditionTrue
		}, want: true},
		{name: "update rejected while still unready enqueues", mutate: func(b *api.Sandbox) {
			b.Status.Conditions[0].Reason = api.SandboxReadyReasonInplaceUpdateRejected
		}, want: true},
		{name: "ready condition removal enqueues", mutate: func(b *api.Sandbox) { b.Status.Conditions = nil }, want: true},
		{name: "inplace update completion enqueues", mutate: func(b *api.Sandbox) {
			b.Status.Conditions = append(b.Status.Conditions, metav1.Condition{Type: string(api.SandboxConditionInplaceUpdate), Status: metav1.ConditionTrue, Reason: api.SandboxInplaceUpdateReasonSucceeded})
		}, want: true},
		{name: "message-only edits do not enqueue", mutate: func(b *api.Sandbox) { b.Status.Message = "progressing" }},
		{name: "node fields do not enqueue", mutate: func(b *api.Sandbox) {
			b.Status.NodeName, b.Status.SandboxIp = "node-1", "10.0.0.2"
		}},
		{name: "transient ready reason edits do not enqueue", mutate: func(b *api.Sandbox) {
			b.Status.Conditions[0].Reason, b.Status.Conditions[0].Message = api.SandboxReadyReasonUnschedulable, "waiting"
		}},
		{name: "unrelated conditions do not enqueue", mutate: func(b *api.Sandbox) {
			b.Status.Conditions = append(b.Status.Conditions, metav1.Condition{Type: "Unrelated", Status: metav1.ConditionTrue})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, pred.Update(event.UpdateEvent{ObjectOld: sandbox(), ObjectNew: sandbox(tt.mutate)}))
		})
	}
	// Non-update events pass through; the owner handler gates admission.
	require.True(t, pred.Create(event.CreateEvent{Object: sandbox()}))
	require.True(t, pred.Delete(event.DeleteEvent{Object: sandbox()}))
}

func TestManagedCheckpointEvents(t *testing.T) {
	checkpoint := func(mutate ...func(*api.Checkpoint)) *api.Checkpoint {
		cp := &api.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "st-abcdefghijklmnopqrst-checkpoint", Generation: 1},
			Status:     api.CheckpointStatus{Phase: api.CheckpointCreating, ObservedGeneration: 1},
		}
		for _, m := range mutate {
			if m != nil {
				m(cp)
			}
		}
		return cp
	}
	pred := managedCheckpointEvents()
	for _, tt := range []struct {
		name   string
		mutate func(*api.Checkpoint)
		want   bool
	}{
		{name: "spec change enqueues", mutate: func(c *api.Checkpoint) { c.Generation++ }, want: true},
		{name: "deletion timestamp enqueues", mutate: func(c *api.Checkpoint) { c.DeletionTimestamp = ptr.To(metav1.Now()) }, want: true},
		{name: "init annotations enqueues", mutate: func(c *api.Checkpoint) {
			c.Annotations = map[string]string{api.AnnotationInitRuntimeRequest: `{"accessToken":"token"}`}
		}, want: true},
		{name: "phase completion enqueues", mutate: func(c *api.Checkpoint) { c.Status.Phase = api.CheckpointSucceeded }, want: true},
		{name: "phase failure enqueues", mutate: func(c *api.Checkpoint) { c.Status.Phase = api.CheckpointFailed }, want: true},
		{name: "failure message enqueues", mutate: func(c *api.Checkpoint) { c.Status.Message = "capture denied" }, want: true},
		{name: "backend ID enqueues", mutate: func(c *api.Checkpoint) { c.Status.CheckpointId = "backend-id" }, want: true},
		{name: "observed generation enqueues", mutate: func(c *api.Checkpoint) { c.Status.ObservedGeneration = 2 }, want: true},
		{name: "artifact location does not enqueue", mutate: func(c *api.Checkpoint) {
			c.Status.CheckpointLocation = &api.CheckpointSource{Type: api.CheckpointSourceType("Remote")}
		}},
		{name: "completion time does not enqueue", mutate: func(c *api.Checkpoint) {
			c.Status.CompletionTime = ptr.To(metav1.Now())
		}},
		{name: "pod template delta does not enqueue", mutate: func(c *api.Checkpoint) {
			c.Status.PodTemplateDelta = runtime.RawExtension{Raw: []byte(`{}`)}
		}},
		{name: "conditions do not enqueue", mutate: func(c *api.Checkpoint) {
			c.Status.Conditions = []metav1.Condition{{Type: "Progressing", Status: metav1.ConditionTrue}}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, pred.Update(event.UpdateEvent{ObjectOld: checkpoint(), ObjectNew: checkpoint(tt.mutate)}))
		})
	}
	// Non-update events pass through; the owner handler gates admission.
	require.True(t, pred.Create(event.CreateEvent{Object: checkpoint()}))
	require.True(t, pred.Delete(event.DeleteEvent{Object: checkpoint()}))
}
