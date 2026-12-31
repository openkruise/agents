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

package sessionservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientrecord "k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	agents "github.com/openkruise/agents/api/v1alpha1"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

func indexedClientBuilder(scheme *runtime.Scheme) *fake.ClientBuilder {
	return fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agents.Sandbox{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID)
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{agents.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func serving(replicas int32) *agents.SessionService {
	return &agents.SessionService{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "test",
			Name:       "serving",
			UID:        "serving-uid",
			Generation: 1,
		},
		Spec: agents.SessionServiceSpec{
			Replicas: &replicas,
			SandboxTemplateSpec: agents.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "test"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: "app:v1"}},
				},
			},
			},
			Ports:         []int32{8080},
			SessionPolicy: agents.SessionServiceSessionPolicy{Affinity: bestEffortAffinity},
		},
	}
}

func member(parent *agents.SessionService, name string) *agents.Sandbox {
	data, err := json.Marshal(parent.Spec.SandboxTemplateSpec)
	if err != nil {
		panic(err)
	}
	return &agents.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       parent.Namespace,
			Name:            name,
			UID:             types.UID(name + "-uid"),
			ResourceVersion: "1",
			Labels: map[string]string{
				sessionbinding.SessionServiceUIDLabel:      string(parent.UID),
				sessionbinding.SessionServiceRevisionLabel: provisionRevisionName(parent, data),
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, controllerKind)},
			Finalizers:      []string{sessionbinding.SessionRetentionFinalizer},
		},
	}
}

func populatedTemplate() *agents.SandboxTemplateSpec {
	template := serving(0).Spec.SandboxTemplateSpec.DeepCopy()
	template.StartupMode = agents.StartupModeDeferred
	template.Backend = "k8s"
	template.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
	template.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Labels: map[string]string{"storage": "test"}},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}}
	template.PersistentContents = []string{"filesystem"}
	template.Runtimes = []agents.RuntimeConfig{{Name: "agent-runtime"}}
	template.PauseStrategy = &agents.PauseStrategy{Type: agents.PauseStrategyStop}
	template.Probes = []agents.Probe{{Name: "idle", Probe: corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"check-idle"}}}}}}
	template.AutoPausePolicy = &agents.AutoPausePolicy{Pause: &agents.PausePolicy{WhenProbedIdleState: &agents.ProbedIdleStateRule{
		Probe: "idle", MessageRegex: "^idle$", ThresholdDuration: &metav1.Duration{Duration: time.Minute},
	}}}
	template.Lifecycle = &agents.SandboxLifecycle{
		PrePause:   &agents.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"flush"}}, TimeoutSeconds: 1},
		PostResume: &agents.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"restore"}}, TimeoutSeconds: 60},
	}
	return template
}

func reconcile(t *testing.T, r *Reconciler, parent *agents.SessionService) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSessionServiceAccessTokenLifecycle(t *testing.T) {
	parent := serving(0)
	parent.Annotations = map[string]string{"example.org/note": "keep"}
	c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
	r := NewReconciler(c)
	reconcileRolling(t, r, parent)
	token := parent.Annotations[sessionbinding.AccessTokenAnnotation]
	require.NoError(t, uuid.Validate(token))
	require.Equal(t, "keep", parent.Annotations["example.org/note"])
	for _, replicas := range []int32{1, 0} {
		parent.Spec.Replicas = &replicas
		parent.Spec.Template.Spec.Containers[0].Image += "-new"
		require.NoError(t, c.Update(t.Context(), parent))
		reconcileRolling(t, r, parent)
		require.Equal(t, token, parent.Annotations[sessionbinding.AccessTokenAnnotation])
	}
	require.NoError(t, c.Delete(t.Context(), parent))
	recreated := serving(0)
	recreated.UID = "new-service"
	require.NoError(t, c.Create(t.Context(), recreated))
	reconcileRolling(t, r, recreated)
	require.NoError(t, uuid.Validate(recreated.Annotations[sessionbinding.AccessTokenAnnotation]))
	require.NotEqual(t, token, recreated.Annotations[sessionbinding.AccessTokenAnnotation])
}

func TestSessionServiceAccessTokenWarning(t *testing.T) {
	for _, tt := range []struct {
		name        string
		token       string
		wantWarning bool
	}{
		{name: "valid", token: uuid.NewString()},
		{name: "missing hyphens", token: strings.ReplaceAll(uuid.NewString(), "-", ""), wantWarning: true},
		{name: "invalid UUID", token: strings.Repeat("x", 36), wantWarning: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := serving(1)
			parent.Annotations = map[string]string{sessionbinding.AccessTokenAnnotation: tt.token}
			c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
			r := NewReconciler(c)
			recorder := clientrecord.NewFakeRecorder(10)
			r.recorder = recorder
			reconcileRolling(t, r, parent)
			require.Equal(t, tt.token, parent.Annotations[sessionbinding.AccessTokenAnnotation])
			var members agents.SandboxList
			require.NoError(t, c.List(t.Context(), &members))
			require.Len(t, members.Items, 1)
			if !tt.wantWarning {
				require.Empty(t, recorder.Events)
				return
			}
			require.Len(t, recorder.Events, 1)
			warning := <-recorder.Events
			require.Contains(t, warning, "Warning InvalidAccessToken")
			require.Contains(t, warning, sessionbinding.AccessTokenAnnotation)
			require.NotContains(t, warning, tt.token)
		})
	}
}

func TestEffectiveMembers(t *testing.T) {
	parent := serving(0)
	for _, tt := range []struct {
		name       string
		phase      agents.SandboxPhase
		deleting   bool
		wrongOwner bool
		wrongLabel bool
		want       bool
	}{
		{name: "creating", want: true}, {name: "pending", phase: agents.SandboxPending, want: true},
		{name: "running", phase: agents.SandboxRunning, want: true},
		{name: "paused", phase: agents.SandboxPaused, want: true}, {name: "resuming", phase: agents.SandboxResuming, want: true},
		{name: "failed", phase: agents.SandboxFailed}, {name: "succeeded", phase: agents.SandboxSucceeded},
		{name: "deleting", deleting: true},
		{name: "wrong owner", wrongOwner: true}, {name: "wrong UID label", wrongLabel: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sbx := member(parent, "member")
			sbx.Status.Phase = tt.phase
			if tt.deleting {
				now := metav1.Now()
				sbx.DeletionTimestamp = &now
			}
			if tt.wrongOwner {
				sbx.OwnerReferences[0].UID = "old-serving"
			}
			if tt.wrongLabel {
				sbx.Labels[sessionbinding.SessionServiceUIDLabel] = "old-serving"
			}
			if got := effectiveMember(parent, sbx); got != tt.want {
				t.Fatalf("effective=%v want=%v", got, tt.want)
			}
		})
	}
}

func TestCreateExpectationsSurviveCacheDelayAndParentReplacement(t *testing.T) {
	parent := serving(2)
	s := testScheme(t)
	hide := true
	creates := 0
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if sandboxes, ok := list.(*agents.SandboxList); ok && hide {
				sandboxes.Items = nil
			}
			return nil
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*agents.Sandbox); ok {
				creates++
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	r := NewReconciler(c)
	reconcile(t, r, parent)
	reconcile(t, r, parent)
	if creates != 2 {
		t.Fatalf("cache lag duplicated creation: %d", creates)
	}
	hide = false
	reconcile(t, r, parent)
	if ok, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); !ok {
		t.Fatal("cache observation did not release expectations")
	}
	r.Expectations.ExpectScale(expectationKey(parent), expectations.Create, "old-pending")
	oldParent := parent.DeepCopy()
	parent.UID = "new-serving-uid"
	r.parentExpectationCleanup().Update(event.UpdateEvent{ObjectOld: oldParent, ObjectNew: parent})
	if ok, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); !ok {
		t.Fatal("new SessionService inherited old expectations")
	}
}

func ptr(value string) *string { return &value }

func TestObservedCountsAndReplacement(t *testing.T) {
	parent := serving(5)
	s := testScheme(t)
	objects := []client.Object{parent}
	for index, phase := range []agents.SandboxPhase{agents.SandboxPending, agents.SandboxRunning, agents.SandboxPaused, agents.SandboxResuming, agents.SandboxRunning, agents.SandboxFailed, agents.SandboxSucceeded} {
		sbx := member(parent, fmt.Sprintf("member-%d", index))
		sbx.Status.Phase = phase
		if index == 1 || index == 2 {
			sbx.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
		}
		objects = append(objects, sbx)
	}
	deleting := member(parent, "deleting")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test/finalizer"}
	objects = append(objects, deleting)
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(objects...).Build()
	r := NewReconciler(c)
	reconcile(t, r, parent)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
		t.Fatal(err)
	}
	if parent.Status.Replicas != 5 || parent.Status.ReadyReplicas != 1 || parent.Status.ObservedGeneration != 1 {
		t.Fatalf("incorrect observed counts: %+v", parent.Status)
	}
	var members agents.SandboxList
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Items) != 8 {
		t.Fatalf("counted paused/notready as absent: %d", len(members.Items))
	}
	// Unbound terminal members are deleted. A higher target is still filled.
	*parent.Spec.Replicas = 6
	if err := c.Update(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, parent)
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	live := 0
	for i := range members.Items {
		if effectiveMember(parent, &members.Items[i]) {
			live++
		}
	}
	if live != 6 || len(members.Items) != 7 {
		t.Fatalf("want 6 live members and 1 deleting, got live=%d total=%d", live, len(members.Items))
	}
}

func TestRevisionConflictDoesNotBlockBindingMaintenance(t *testing.T) {
	for _, mode := range []string{"expiry", "migration"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(1)
			source := member(parent, "source")
			const id = "000000000000000session"
			createdAt := time.Now().UTC().Format(time.RFC3339)
			record := sessionbinding.Record{CreatedAt: createdAt}
			objects := []client.Object{parent, source}
			if mode == "expiry" {
				parent.Spec.SessionPolicy.Affinity = "Strict"
				parent.Spec.SessionPolicy.ExpireAfterCreation = time.Hour.String()
				record.CreatedAt = time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
			} else {
				target := member(parent, "target")
				target.Status.Phase = agents.SandboxRunning
				target.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
				target.Status.PodInfo.PodIP = "10.0.0.2"
				record.Phase = sessionbinding.Moving
				record.TargetSandboxUID = string(target.UID)
				objects = append(objects, target)
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			if err != nil {
				t.Fatal(err)
			}
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(objects...).Build()
			r := NewReconciler(c)
			name, err := r.ensureRevision(t.Context(), parent)
			if err != nil {
				t.Fatal(err)
			}
			var revision appsv1.ControllerRevision
			if err := c.Get(t.Context(), client.ObjectKey{Namespace: parent.Namespace, Name: name}, &revision); err != nil {
				t.Fatal(err)
			}
			revision.OwnerReferences[0].UID = "other-service"
			if err := c.Update(t.Context(), &revision); err != nil {
				t.Fatal(err)
			}

			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			require.ErrorContains(t, err, "owned")
			require.Zero(t, result.RequeueAfter)
			_, revisionErr := r.ensureRevision(t.Context(), parent)
			require.ErrorContains(t, revisionErr, "owned")
			var current agents.Sandbox
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &current); err != nil {
				t.Fatal(err)
			}
			records, err := sessionbinding.Decode(current.Annotations)
			if err != nil || len(records) != 0 {
				t.Fatalf("Revision conflict blocked %s cleanup: records=%v err=%v", mode, records, err)
			}
		})
	}
}

func TestConcurrentSessionServiceIsolation(t *testing.T) {
	s := testScheme(t)
	parents := make([]*agents.SessionService, 8)
	objects := make([]client.Object, 8)
	for i := range parents {
		parent := serving(2)
		parent.Name = fmt.Sprintf("serving-%d", i)
		parent.UID = types.UID(parent.Name)
		parents[i] = parent
		objects[i] = parent
	}
	c := indexedClientBuilder(s).WithStatusSubresource(&agents.SessionService{}).WithObjects(objects...).Build()
	r := NewReconciler(c)
	var wg sync.WaitGroup
	errors := make(chan error, len(parents))
	for _, parent := range parents {
		wg.Go(func() {
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			errors <- err
		})
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	var members agents.SandboxList
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Items) != 16 {
		t.Fatalf("wrong concurrent member count: %d", len(members.Items))
	}
	for _, sbx := range members.Items {
		owner := metav1.GetControllerOf(&sbx)
		if owner == nil || sbx.Labels[sessionbinding.SessionServiceUIDLabel] != string(owner.UID) {
			t.Fatalf("cross-SessionService identity: %+v", sbx.ObjectMeta)
		}
	}
}

func TestLostCreateResponseConvergesWithoutNameReplay(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, bindings := range []string{"{}", `{"000000000000000000000s":{"createdAt":"2026-11-03T10:00:00Z"}}`, "invalid"} {
			t.Run(fmt.Sprintf("restart=%t/bindings=%s", restart, bindings), func(t *testing.T) {
				parent := serving(1)
				hide, attempts := true, 0
				c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						if members, ok := list.(*agents.SandboxList); ok && hide {
							members.Items = nil
						}
						return nil
					},
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						err := c.Create(ctx, obj, opts...)
						if _, ok := obj.(*agents.Sandbox); ok {
							attempts++
							if attempts == 1 && err == nil {
								return fmt.Errorf("response lost after commit")
							}
						}
						return err
					},
				}).Build()
				r := NewReconciler(c)
				if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}); err == nil {
					t.Fatal("expected lost response")
				}
				if restart {
					r = NewReconciler(c)
				}
				reconcile(t, r, parent)
				hide = false
				var members agents.SandboxList
				if err := c.List(t.Context(), &members); err != nil {
					t.Fatal(err)
				}
				if len(members.Items) != 2 || members.Items[0].Name == members.Items[1].Name {
					t.Fatalf("expected two independently generated members: %+v", members.Items)
				}
				for i := range members.Items {
					// Give each member a distinct Session; duplicate repair is tested separately.
					members.Items[i].Annotations[sessionbinding.BindingsAnnotation] = strings.ReplaceAll(bindings, "000000000000000000000s", fmt.Sprintf("%022d", i))
					readyRetentionMember(&members.Items[i])
					if err := c.Update(t.Context(), &members.Items[i]); err != nil {
						t.Fatal(err)
					}
				}
				for range 6 {
					_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
					if bindings == "invalid" && err != nil {
						require.Regexp(t, "decode retiring member ("+members.Items[0].Name+"|"+members.Items[1].Name+") bindings", err.Error())
					} else {
						require.NoError(t, err)
					}
				}
				if err := c.List(t.Context(), &members); err != nil {
					t.Fatal(err)
				}

				want := 1
				if bindings == "invalid" {
					want = 2
				}
				if len(members.Items) != want {
					t.Fatalf("surplus retention mismatch: got %d, want %d", len(members.Items), want)
				}
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent); err != nil {
					t.Fatal(err)
				}

			})
		}
	}
}

func immediateExpectationTimeout(t *testing.T) {
	t.Helper()
	previous := expectations.ExpectationTimeout
	expectations.ExpectationTimeout = 0
	t.Cleanup(func() { expectations.ExpectationTimeout = previous })
}

func TestExpiredCreateWaitUsesLatestDesiredState(t *testing.T) {
	immediateExpectationTimeout(t)
	for _, desired := range []int32{0, 1, 2} {
		t.Run(fmt.Sprint(desired), func(t *testing.T) {
			parent := serving(1)
			store := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
			hide := false
			c := interceptor.NewClient(store, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				if members, ok := list.(*agents.SandboxList); ok && hide {
					members.Items = nil
				}
				return nil
			}})
			r := NewReconciler(c)
			reconcile(t, r, parent)
			var members agents.SandboxList
			if err := store.List(t.Context(), &members); err != nil {
				t.Fatal(err)
			}
			original := members.Items[0]
			original.Finalizers = nil
			if err := store.Update(t.Context(), &original); err != nil {
				t.Fatal(err)
			}
			if err := store.Delete(t.Context(), &original); err != nil {
				t.Fatal(err)
			}
			if err := store.Get(t.Context(), client.ObjectKeyFromObject(parent), parent); err != nil {
				t.Fatal(err)
			}
			*parent.Spec.Replicas = desired
			parent.Spec.Template.Spec.Containers[0].Image = "app:latest"
			if err := store.Update(t.Context(), parent); err != nil {
				t.Fatal(err)
			}
			hide = true
			reconcile(t, r, parent) // Expire the old wait without writing any members.
			if err := store.List(t.Context(), &members); err != nil {
				t.Fatal(err)
			}
			if len(members.Items) != 0 {
				t.Fatal("expiration replayed an old create")
			}
			reconcile(t, r, parent)
			hide = false
			if err := store.List(t.Context(), &members); err != nil {
				t.Fatal(err)
			}
			if len(members.Items) != int(desired) {
				t.Fatalf("members=%d desired=%d", len(members.Items), desired)
			}
			for _, sbx := range members.Items {
				if sbx.Name == original.Name || sbx.Spec.Template.Spec.Containers[0].Image != "app:latest" || sbx.Labels[sessionbinding.SessionServiceRevisionLabel] == original.Labels[sessionbinding.SessionServiceRevisionLabel] {
					t.Fatalf("old name or Revision replayed: %+v", sbx)
				}
			}
		})
	}
}

func TestPartialCacheCanTemporarilyOvercreate(t *testing.T) {
	immediateExpectationTimeout(t)
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint(restart), func(t *testing.T) {
			parent := serving(2)
			store := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
			hidden := ""
			c := interceptor.NewClient(store, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				if members, ok := list.(*agents.SandboxList); ok {
					items := members.Items[:0]
					for _, sbx := range members.Items {
						if sbx.Name != hidden {
							items = append(items, sbx)
						}
					}
					members.Items = items
				}
				return nil
			}})
			r := NewReconciler(c)
			reconcile(t, r, parent)
			var members agents.SandboxList
			if err := store.List(t.Context(), &members); err != nil {
				t.Fatal(err)
			}
			hidden = members.Items[0].Name
			if restart {
				r = NewReconciler(c)
			} else {
				reconcile(t, r, parent)
			}
			reconcile(t, r, parent)
			if err := store.List(t.Context(), &members); err != nil {
				t.Fatal(err)
			}
			if len(members.Items) != 3 {
				t.Fatalf("partial cache should permit one extra member: %d", len(members.Items))
			}
			hidden = ""
			for range 4 {
				reconcile(t, r, parent)
			}
			if err := store.List(t.Context(), &members); err != nil {
				t.Fatal(err)
			}
			if len(members.Items) != 2 {
				t.Fatalf("complete observation did not converge: %d", len(members.Items))
			}
		})
	}
}

func TestTransferredMemberIsNotModified(t *testing.T) {
	immediateExpectationTimeout(t)
	parent := serving(1)
	s := testScheme(t)
	hide := true
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if err := c.List(ctx, list, opts...); err != nil {
			return err
		}
		if members, ok := list.(*agents.SandboxList); ok && hide {
			members.Items = nil
		}
		return nil
	}}).Build()
	r := NewReconciler(c)
	reconcile(t, r, parent)
	hide = false
	var initial agents.SandboxList
	if err := c.List(context.Background(), &initial); err != nil {
		t.Fatal(err)
	}
	if len(initial.Items) != 1 {
		t.Fatalf("initial members=%d", len(initial.Items))
	}
	sbx := initial.Items[0]
	sbx.OwnerReferences[0].UID = "other-serving"
	sbx.Labels[sessionbinding.SessionServiceUIDLabel] = "other-serving"
	if err := c.Update(context.Background(), &sbx); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, parent)
	var members agents.SandboxList
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, parent)
	if err := c.List(t.Context(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Items) != 2 {
		t.Fatalf("expected a new owned member without modifying the transferred member: %+v", members.Items)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(&sbx), &sbx); err != nil || sbx.OwnerReferences[0].UID != "other-serving" {
		t.Fatalf("changed foreign object: %v %+v", err, sbx)
	}
}

func TestDeleteExpectationReplacementWaitsForTimeout(t *testing.T) {
	parent := serving(1)
	s := testScheme(t)
	old, other := member(parent, "a"), member(parent, "b")
	old.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining}
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent, old, other).Build()
	r := NewReconciler(c)
	reconcile(t, r, parent)
	var deleting agents.Sandbox
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(old), &deleting); err != nil {
		t.Fatal(err)
	}
	deleting.Finalizers = nil
	if err := c.Update(t.Context(), &deleting); err != nil {
		t.Fatal(err)
	}
	replacement := member(parent, "a")
	replacement.UID = "new-member-uid"
	replacement.ResourceVersion = ""
	replacement.Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-03T10:00:00Z"}}`}
	if err := c.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, parent)
	if ok, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); ok {
		t.Fatal("same-name replacement should wait for observation timeout")
	}
	immediateExpectationTimeout(t)
	reconcile(t, r, parent)
	if ok, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); !ok {
		t.Fatal("expired deletion wait was not released")
	}
	// A fresh decision retires the empty member, preserving the same-name replacement.
	for range 4 {
		reconcile(t, r, parent)
	}
	if ok, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); !ok {
		t.Fatal("observing the completed empty-member deletion must settle its expectation")
	}
	var members agents.SandboxList
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Items) != 1 || members.Items[0].UID != replacement.UID {
		t.Fatalf("fresh binding preference was not applied after expectation timeout: %+v", members.Items)
	}
}

func TestDeleteExpectationTimeoutRejudgesCachedSnapshot(t *testing.T) {
	immediateExpectationTimeout(t)
	parent := serving(0)
	sbx := member(parent, "old")
	sbx.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining}
	s := testScheme(t)
	stale := true
	deletes := 0
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent, sbx).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if members, ok := list.(*agents.SandboxList); ok && stale {
				members.Items = []agents.Sandbox{*sbx.DeepCopy()}
			}
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*agents.Sandbox); ok {
				deletes++
				options := &client.DeleteOptions{}
				options.ApplyOptions(opts)
				if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != sbx.UID {
					t.Fatal("delete recovery lost UID precondition")
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	r := NewReconciler(c)
	reconcile(t, r, parent)
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
	require.True(t, apierrors.IsConflict(err), "stale conditional deletion must return its conflict: %v", err)
	if deletes != 2 {
		t.Fatalf("expired delete did not rejudge and retry the cached snapshot: %d", deletes)
	}
	stale = false
	reconcile(t, r, parent)
	if ok, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); !ok {
		t.Fatal("cache observation did not settle delete retry")
	}
}

func TestExpectationBookkeepingCleanup(t *testing.T) {
	for _, operation := range []string{"deleted", "deleting", "delete-event", "recreated"} {
		t.Run(operation, func(t *testing.T) {
			parent := serving(0)
			sbx := member(parent, "old")
			s := testScheme(t)
			c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent, sbx).Build()
			r := NewReconciler(c)
			reconcile(t, r, parent)
			oldKey := expectationKey(parent)
			r.Expectations.ExpectScale(oldKey, expectations.Create, "unobserved")
			r.Expectations.ExpectScale(oldKey, drainAction, "unobserved-member-uid")
			if operation == "recreated" {
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
					t.Fatal(err)
				}
				oldParent := parent.DeepCopy()
				parent.UID = "new-serving-uid"
				r.parentExpectationCleanup().Update(event.UpdateEvent{ObjectOld: oldParent, ObjectNew: parent})
				if err := c.Update(context.Background(), parent); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
					t.Fatal(err)
				}
				parent.Finalizers = nil
				if operation == "deleting" {
					parent.Finalizers = []string{"test/hold"}
				}
				if err := c.Update(context.Background(), parent); err != nil {
					t.Fatal(err)
				}
				if err := c.Delete(context.Background(), parent); err != nil {
					t.Fatal(err)
				}
				if operation == "delete-event" {
					r.parentExpectationCleanup().Delete(event.DeleteEvent{Object: parent, DeleteStateUnknown: true})
					if ok, _, _ := r.Expectations.SatisfiedExpectations(oldKey); !ok {
						t.Fatal("delete event retained expectations")
					}
				}
			}
			reconcile(t, r, parent)
			if ok, _, _ := r.Expectations.SatisfiedExpectations(oldKey); !ok {
				t.Fatal("old SessionService kept pending expectations")
			}

		})
	}
}

func TestSessionServiceMembersUseGarbageCollection(t *testing.T) {
	for _, affinity := range []string{"", "BestEffort", "Strict"} {
		t.Run(affinity, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.Affinity = affinity
			createdWithRetention := false
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if box, ok := obj.(*agents.Sandbox); ok {
					createdWithRetention = hasSessionRetention(box)
				}
				return c.Create(ctx, obj, opts...)
			}}).Build()
			reconcile(t, NewReconciler(c), parent)
			if !createdWithRetention {
				t.Fatal("Create request omitted the Session retention finalizer")
			}
			var current agents.SessionService
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(parent), &current); err != nil {
				t.Fatal(err)
			}
			if len(current.Finalizers) != 0 {
				t.Fatalf("SessionService unexpectedly added finalizers: %v", current.Finalizers)
			}
			var members agents.SandboxList
			if err := c.List(t.Context(), &members); err != nil {
				t.Fatal(err)
			}
			if len(members.Items) != 1 {
				t.Fatalf("members=%d", len(members.Items))
			}
			box := &members.Items[0]
			owner := metav1.GetControllerOf(box)
			if owner == nil || owner.UID != parent.UID || owner.Kind != "SessionService" || owner.APIVersion != agents.GroupVersion.String() {
				t.Fatalf("member lacks SessionService GC ownership: %+v", owner)
			}
			if !hasSessionRetention(box) {
				t.Fatalf("member lacks Session retention: %v", box.Finalizers)
			}
		})
	}
}

func TestDeletingSessionServiceLeavesMembersToGarbageCollector(t *testing.T) {
	parent := serving(1)
	now := metav1.Now()
	parent.DeletionTimestamp = &now
	parent.Finalizers = []string{"test/keep"}
	box := member(parent, "bound")
	box.Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-03T10:00:00Z"}}`}
	c := indexedClientBuilder(testScheme(t)).WithObjects(parent, box).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Fatal("created during SessionService deletion")
			return nil
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			t.Fatal("controller bypassed garbage collection")
			return nil
		},
	}).Build()
	result := reconcile(t, NewReconciler(c), parent)
	if result.Requeue || result.RequeueAfter != 0 {
		t.Fatalf("deleting SessionService did not delegate to garbage collection: %+v", result)
	}
	var current agents.Sandbox
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &current); err != nil {
		t.Fatal(err)
	}
	if !current.DeletionTimestamp.IsZero() || current.Annotations[sessionbinding.BindingsAnnotation] != box.Annotations[sessionbinding.BindingsAnnotation] || !hasSessionRetention(&current) {
		t.Fatal("controller modified a member instead of delegating deletion to garbage collection")
	}
}

func rollingFixture(t *testing.T, count int32) (*agents.SessionService, client.Client, *Reconciler, []agents.Sandbox) {
	t.Helper()
	parent := serving(count)
	c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
	r := NewReconciler(c)
	reconcileRolling(t, r, parent)
	var members agents.SandboxList
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	for i := range members.Items {
		sbx := &members.Items[i]
		sbx.Status.Phase = agents.SandboxRunning
		sbx.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
		// Session retention behavior has dedicated coverage; this fixture isolates
		// replica, revision and Ready budgets using empty members.
		if err := c.Update(context.Background(), sbx); err != nil {
			t.Fatal(err)
		}
	}
	reconcileRolling(t, r, parent)
	parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:v2"
	if err := c.Update(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	return parent, c, r, members.Items
}

func reconcileRolling(t *testing.T, r *Reconciler, parent *agents.SessionService) {
	t.Helper()
	reconcile(t, r, parent)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
		t.Fatal(err)
	}
}

func TestInitialStatusUpdateIncludesRequiredCounts(t *testing.T) {
	for _, tt := range []struct {
		name   string
		legacy metav1.ConditionStatus
	}{
		{name: "initial"},
		{name: "legacy blocked", legacy: metav1.ConditionTrue},
		{name: "legacy not blocked", legacy: metav1.ConditionFalse},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := serving(0)
			other := metav1.Condition{Type: "External", Status: metav1.ConditionTrue, Reason: "Unchanged", LastTransitionTime: metav1.NewTime(time.Now().UTC().Truncate(time.Second))}
			parent.Status.Conditions = []metav1.Condition{other}
			if tt.legacy != "" {
				parent.Status.Conditions = append(parent.Status.Conditions, metav1.Condition{Type: "DrainBlocked", Status: tt.legacy, Reason: "Legacy", LastTransitionTime: metav1.Now()})
			}
			updates := 0
			store := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
			c := interceptor.NewClient(store, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				data, err := json.Marshal(obj)
				if err != nil {
					return err
				}
				var payload map[string]interface{}
				if err := json.Unmarshal(data, &payload); err != nil {
					return err
				}
				status := payload["status"].(map[string]interface{})
				for _, key := range []string{"replicas", "readyReplicas"} {
					if value, exists := status[key]; !exists || value != float64(0) {
						t.Fatalf("required initial status %s missing or nonzero: %v", key, value)
					}
				}
				conditions := obj.(*agents.SessionService).Status.Conditions
				if meta.FindStatusCondition(conditions, "DrainBlocked") != nil {
					t.Fatal("obsolete DrainBlocked condition survived reconciliation")
				}
				if got := meta.FindStatusCondition(conditions, other.Type); got == nil || !apiequality.Semantic.DeepEqual(*got, other) {
					t.Fatalf("unrelated condition changed: %+v", got)
				}
				updates++
				return c.SubResource(name).Update(ctx, obj, opts...)
			}})
			r := NewReconciler(c)
			reconcile(t, r, parent)
			reconcile(t, r, parent)
			if updates != 1 {
				t.Fatalf("unchanged initial status updated %d times", updates)
			}
		})
	}
}

func TestCalculateStatusSnapshot(t *testing.T) {
	for _, tt := range []struct {
		name         string
		phase        agents.SandboxPhase
		ready        bool
		draining     bool
		deleting     bool
		owned        bool
		wantReplicas int32
		wantReady    int32
		wantOccupied int32
	}{
		{name: "ready", phase: agents.SandboxRunning, ready: true, owned: true, wantReplicas: 1, wantReady: 1, wantOccupied: 1},
		{name: "pending", phase: agents.SandboxPending, owned: true, wantReplicas: 1, wantOccupied: 1},
		{name: "unready", phase: agents.SandboxRunning, owned: true, wantReplicas: 1, wantOccupied: 1},
		{name: "failed", phase: agents.SandboxFailed, owned: true},
		{name: "foreign", phase: agents.SandboxRunning, ready: true},
		{name: "draining ready", phase: agents.SandboxRunning, ready: true, owned: true, draining: true, wantReplicas: 1, wantReady: 1, wantOccupied: 1},
		{name: "draining not ready", phase: agents.SandboxRunning, owned: true, draining: true, wantReplicas: 1, wantOccupied: 1},
		{name: "draining failed", phase: agents.SandboxFailed, owned: true, draining: true, wantOccupied: 1},
		{name: "draining succeeded", phase: agents.SandboxSucceeded, owned: true, draining: true, wantOccupied: 1},
		{name: "deleting", phase: agents.SandboxRunning, ready: true, owned: true, deleting: true},
		{name: "deleting draining", phase: agents.SandboxRunning, ready: true, owned: true, draining: true, deleting: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := serving(1)
			sbx := member(parent, "member")
			sbx.Status.Phase = tt.phase
			if tt.ready {
				sbx.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			}
			if tt.draining {
				sbx.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining}
			}
			if tt.deleting {
				now := metav1.Now()
				sbx.DeletionTimestamp = &now
			}
			if !tt.owned {
				sbx.OwnerReferences[0].UID = "foreign"
			}
			snapshot := []agents.Sandbox{*sbx}
			before := sbx.DeepCopy()
			parentBefore := parent.DeepCopy()
			status := calculateStatus(parent, snapshot)
			if status.Replicas != tt.wantReplicas || status.ReadyReplicas != tt.wantReady {
				t.Fatalf("status=%+v", status)
			}
			if status.Selector != sessionbinding.SessionServiceUIDLabel+"="+string(parent.UID) {
				t.Fatalf("unexpected scale selector: %q", status.Selector)
			}
			members := observeMemberRevisions(parent, sbx.Labels[sessionbinding.SessionServiceRevisionLabel], snapshot)
			require.Equal(t, tt.wantOccupied, members.occupied, "deleting releases capacity; non-deleting draining still occupies it")
			if tt.draining {
				require.Empty(t, members.old, "draining must not be an old-version deletion candidate")
				require.Empty(t, members.updated, "draining must not satisfy the replacement count")
			}
			status.Conditions = append(status.Conditions, metav1.Condition{Type: "Test"})
			if !reflect.DeepEqual(&snapshot[0], before) || !reflect.DeepEqual(parent, parentBefore) {
				t.Fatal("status computation mutated cached input")
			}
		})
	}
}

func TestStatusUpdatePreservesRVConflictAndInputs(t *testing.T) {
	parent := serving(0)
	s := testScheme(t)
	store := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent).Build()
	if err := store.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
		t.Fatal(err)
	}
	previous := agents.SessionServiceStatus{CurrentRevision: "gone", UpdateRevision: "gone", Selector: "old=value"}
	desired := &agents.SessionServiceStatus{}
	parent.Status = previous
	if err := store.Status().Update(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	stale := &agents.SessionService{}
	if err := store.Get(context.Background(), client.ObjectKeyFromObject(parent), stale); err != nil {
		t.Fatal(err)
	}
	staleBefore := stale.DeepCopy()
	parent.Spec.Ports = []int32{8081}
	if err := store.Update(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	r := NewReconciler(store)
	err := r.updateStatus(context.Background(), stale, desired)
	if !apierrors.IsConflict(err) {
		t.Fatalf("stale status RV was not rejected as Conflict: %v", err)
	}
	if err := store.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
		t.Fatal(err)
	}
	before := previous.DeepCopy()
	desiredBefore := desired.DeepCopy()
	fresh := &agents.SessionService{}
	if err := store.Get(context.Background(), client.ObjectKeyFromObject(parent), fresh); err != nil {
		t.Fatal(err)
	}
	freshBefore := fresh.DeepCopy()
	if err := r.updateStatus(context.Background(), fresh, desired); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stale, staleBefore) || !reflect.DeepEqual(fresh, freshBefore) {
		t.Fatal("status update mutated cached snapshots")
	}
	if previous.Selector != before.Selector || previous.CurrentRevision != before.CurrentRevision || desired.CurrentRevision != desiredBefore.CurrentRevision {
		t.Fatal("status update mutated its input snapshots")
	}
	if err := store.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
		t.Fatal(err)
	}
	if parent.Status.CurrentRevision != "" || parent.Status.UpdateRevision != "" || parent.Status.Selector != "" {
		t.Fatalf("omitted status fields survived: %+v", parent.Status)
	}
}

func TestReconcileUsesReadOnlyMemberSnapshot(t *testing.T) {
	parent := serving(0)
	sbx := member(parent, "member")
	snapshot := []agents.Sandbox{*sbx}
	before := sbx.DeepCopy()
	unsafeRead := false
	c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent, sbx).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if members, ok := list.(*agents.SandboxList); ok {
				options := &client.ListOptions{}
				options.ApplyOptions(opts)
				require.Equal(t, parent.Namespace, options.Namespace)
				require.NotNil(t, options.FieldSelector)
				uid, indexed := options.FieldSelector.RequiresExactMatch(fieldindex.IndexNameForOwnerRefUID)
				require.True(t, indexed)
				require.Equal(t, string(parent.UID), uid)
				unsafeRead = options.UnsafeDisableDeepCopy != nil && *options.UnsafeDisableDeepCopy
				members.Items = snapshot
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	reconcile(t, NewReconciler(c), parent)
	if !unsafeRead {
		t.Fatal("member list did not disable DeepCopy")
	}
	if !reflect.DeepEqual(&snapshot[0], before) {
		t.Fatal("reconciliation mutated cached member")
	}
}

func TestMemberWritesRelyOnWatchReconciliation(t *testing.T) {
	parent := serving(1)
	hide := true
	c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if members, ok := list.(*agents.SandboxList); ok && hide {
				members.Items = nil
			}
			return nil
		},
	}).Build()
	r := NewReconciler(c)
	if result := reconcile(t, r, parent); result.RequeueAfter != 0 {
		t.Fatalf("member write added trailing timer: %+v", result)
	}
	if satisfied, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); satisfied {
		t.Fatal("creation did not register expectation")
	}
	if result := reconcile(t, r, parent); result.RequeueAfter != fastObservationDelay {
		t.Fatalf("pending expectation lost initial wait: %+v", result)
	}
	hide = false
	reconcile(t, r, parent)
	if satisfied, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); !satisfied {
		t.Fatal("watch-triggered snapshot did not satisfy expectation")
	}
}

func TestBindingMaintenanceAndMemberDeletion(t *testing.T) {
	for _, mode := range []string{"rebinding success", "unknown source", "unknown target", "unknown committed target", "rejected source", "conflicting source", "missing source", "mark failure", "corrupt source", "expiry success", "expiry unknown", "rollout success", "rollout unknown target"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(0)
			source, target, spare := member(parent, "a-source"), member(parent, "b-target"), member(parent, "z-spare")
			target.Status.Phase = agents.SandboxRunning
			target.Status.PodInfo.PodIP = "10.0.0.2"
			target.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			const id = "000000000000000session"
			record := sessionbinding.Record{CreatedAt: time.Now().UTC().Format(time.RFC3339), Phase: sessionbinding.Moving, TargetSandboxUID: string(target.UID)}
			if mode == "mark failure" {
				now := metav1.Now()
				source.DeletionTimestamp = &now
				record.Phase = ""
				record.TargetSandboxUID = ""
			}
			if strings.HasPrefix(mode, "expiry") {
				parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
				record.CreatedAt = time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "corrupt source" {
				parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
				source.Annotations[sessionbinding.BindingsAnnotation] = "invalid"
			}
			unknownName := ""
			if mode == "unknown source" || mode == "expiry unknown" {
				unknownName = source.Name
			} else if mode == "unknown target" || mode == "unknown committed target" || mode == "rollout unknown target" {
				unknownName = target.Name
			}
			if strings.HasPrefix(mode, "rollout") {
				*parent.Spec.Replicas = 1
				parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:v2"
			}
			lostResponse := errors.New("binding response lost")
			inject := true
			var deletes []string
			c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent, source, target, spare).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if inject && obj.GetName() == unknownName {
						if mode == "unknown committed target" {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
						}
						return lostResponse
					}
					if inject && mode == "rejected source" && obj.GetName() == source.Name {
						return apierrors.NewForbidden(agents.Resource("sandboxes"), obj.GetName(), errors.New("denied"))
					}
					if inject && obj.GetName() == source.Name {
						switch mode {
						case "conflicting source":
							return apierrors.NewConflict(agents.Resource("sandboxes"), obj.GetName(), errors.New("concurrent write"))
						case "missing source":
							return apierrors.NewNotFound(agents.Resource("sandboxes"), obj.GetName())
						case "mark failure":
							return lostResponse
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*agents.Sandbox); !ok {
						return c.Delete(ctx, obj, opts...)
					}
					deletes = append(deletes, obj.GetName())
					if inject && obj.GetName() == unknownName {
						t.Fatal("attempted deletion after an unknown binding write")
					}
					options := &client.DeleteOptions{}
					options.ApplyOptions(opts)
					var current agents.Sandbox
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
						return err
					}
					if options.Preconditions == nil || options.Preconditions.UID == nil || options.Preconditions.ResourceVersion == nil {
						t.Fatal("missing snapshot DELETE conditions")
					}
					if current.UID != *options.Preconditions.UID || current.ResourceVersion != *options.Preconditions.ResourceVersion {
						return apierrors.NewConflict(agents.Resource("sandboxes"), obj.GetName(), errors.New("binding changed"))
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			r := NewReconciler(c)
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			bindingFailed := unknownName != "" || mode == "rejected source" || mode == "conflicting source" || mode == "missing source" || mode == "mark failure"
			// Successful migration changes the RV used by later conditional deletions.
			wantErr := bindingFailed || mode == "rebinding success"
			if wantErr {
				require.Error(t, err)
				require.Zero(t, result.RequeueAfter)
			} else {
				require.NoError(t, err)
			}
			if unknownName != "" {
				require.ErrorIs(t, err, lostResponse)
			}
			var deletingSpare agents.Sandbox
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(spare), &deletingSpare))
			require.Empty(t, deletes, "the replica stage only publishes retirement intent")
			require.True(t, deletingSpare.DeletionTimestamp.IsZero())
			require.Equal(t, stateDraining, deletingSpare.Annotations[sessionbinding.StateAnnotation], "member-local Session errors must not block independent retirement intent")
			if mode == "rejected source" || mode == "corrupt source" {
				var deletingSource agents.Sandbox
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &deletingSource); err != nil || !hasSessionRetention(&deletingSource) {
					t.Fatalf("deleting source lost its binding protection: %v", err)
				}
			}
			if unknownName != "" {
				key := client.ObjectKey{Namespace: parent.Namespace, Name: unknownName}
				if err := c.Get(t.Context(), key, &agents.Sandbox{}); err != nil {
					t.Fatalf("unknown member not retained: %v", err)
				}
				if strings.HasPrefix(mode, "rollout") {
					return
				}
				inject = false
				// A surviving Session may block zero-scale indefinitely. Explicitly
				// invalidate it to verify reconciliation resumes after the error.
				var retained agents.SandboxList
				if err := c.List(t.Context(), &retained); err != nil {
					t.Fatal(err)
				}
				for i := range retained.Items {
					if retained.Items[i].Annotations == nil {
						retained.Items[i].Annotations = map[string]string{}
					}
					retained.Items[i].Annotations[sessionbinding.BindingsAnnotation] = "{}"
					if err := c.Update(t.Context(), &retained.Items[i]); err != nil {
						t.Fatal(err)
					}
				}
				for round := 0; round < 5; round++ {
					reconcile(t, r, parent)
				}
				if err := c.Get(t.Context(), key, &agents.Sandbox{}); !apierrors.IsNotFound(err) {
					t.Fatalf("member retained after recovery: %v", err)
				}
			}
		})
	}
}

func TestBindingErrorsDoNotBlockCapacityChangesAndPreserveStatus(t *testing.T) {
	for _, desired := range []int32{0, 5} {
		t.Run(fmt.Sprint(desired), func(t *testing.T) {
			parent := serving(desired)
			target, spare := member(parent, "target"), member(parent, "spare")
			target.Status.Phase = agents.SandboxRunning
			target.Status.PodInfo.PodIP = "10.0.0.2"
			target.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			objects := []client.Object{parent, target, spare}
			lost := map[string]error{}
			for i := 0; i < 2; i++ {
				source := member(parent, fmt.Sprintf("source-%d", i))
				var err error
				source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{fmt.Sprintf("%022d", i): {
					CreatedAt: time.Now().UTC().Format(time.RFC3339), Phase: sessionbinding.Moving, TargetSandboxUID: string(target.UID),
				}})
				if err != nil {
					t.Fatal(err)
				}
				objects = append(objects, source)
				lost[source.Name] = fmt.Errorf("response lost for %s", source.Name)
			}
			c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err, unknown := lost[obj.GetName()]; unknown {
						return err
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, unknown := lost[obj.GetName()]; unknown {
						t.Fatal("unknown binding member was deleted")
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			result, err := NewReconciler(c).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			require.Error(t, err)
			require.Zero(t, result.RequeueAfter)
			var list agents.SandboxList
			if err := c.List(t.Context(), &list); err != nil {
				t.Fatal(err)
			}
			want := 4
			if desired == 5 {
				want = 5 // Independent replica refill continues despite Session worker errors.
			}
			if len(list.Items) != want {
				t.Fatalf("member count=%d want=%d", len(list.Items), want)
			}
			var current agents.SessionService
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(parent), &current); err != nil {
				t.Fatal(err)
			}
			blocked := meta.FindStatusCondition(current.Status.Conditions, "DrainBlocked")
			require.NotNil(t, blocked)
			require.Contains(t, blocked.Message, lost["source-0"].Error())
			require.Contains(t, blocked.Message, "2 failures total")
			for _, cause := range lost {
				require.ErrorIs(t, err, cause, "the returned error must preserve every failure")
			}
			if current.Status.Replicas != 4 {
				t.Fatalf("unknown members were excluded from observed capacity: %+v", current.Status)
			}
		})
	}
}

func readyRetentionMember(box *agents.Sandbox) {
	box.Status.Phase = agents.SandboxRunning
	box.Status.PodInfo.PodIP = "10.0.0.2"
	box.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
}

func TestScheduledSessionErrorsRespectCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.Affinity = strictAffinity
			parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
			source := member(parent, "source")
			now := time.Now().UTC()
			var err error
			source.Annotations, err = sessionbinding.Encode(map[string]string{sessionbinding.StateAnnotation: stateDraining}, sessionbinding.Bindings{
				"000000000000000expired": {CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)},
				"0000000000000000future": {CreatedAt: now.Format(time.RFC3339)},
			})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent, source).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if obj.GetName() == source.Name {
						if canceled {
							cancel()
						}
						return context.DeadlineExceeded
					}
					return c.Patch(ctx, obj, patch, opts...)
				}}).Build()
			result, err := NewReconciler(c).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			if canceled {
				require.ErrorIs(t, err, context.Canceled, "cancellation must remain an error even when an expiry timer exists")
			} else {
				require.ErrorIs(t, err, context.DeadlineExceeded, "a distant expiry allows rate-limited retries")
				require.Zero(t, result.RequeueAfter)
			}
		})
	}
}

func TestMalformedMemberDoesNotDiscardStrictExpirySchedule(t *testing.T) {
	parent := serving(1)
	parent.Spec.SessionPolicy.Affinity = strictAffinity
	parent.Spec.SessionPolicy.ExpireAfterCreation = "20s"
	broken, expiring := member(parent, "a-malformed"), member(parent, "b-expiring")
	broken.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining, sessionbinding.BindingsAnnotation: "{"}
	const id = "000000000000000000000s"
	var err error
	expiring.Annotations, err = sessionbinding.Encode(map[string]string{sessionbinding.StateAnnotation: stateDraining}, sessionbinding.Bindings{id: {
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}})
	require.NoError(t, err)
	c := indexedClientBuilder(testScheme(t)).
		WithStatusSubresource(parent).WithObjects(parent, broken, expiring).Build()
	r := NewReconciler(c)
	for range 2 {
		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
		// controller-runtime ignores RequeueAfter when err != nil; preserve an effective bounded timer.
		require.NoError(t, err, "a persistent malformed member must not discard another member's expiry timer")
		require.Positive(t, result.RequeueAfter)
		require.LessOrEqual(t, result.RequeueAfter, 20*time.Second)
		require.Greater(t, result.RequeueAfter, 10*time.Second)
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	blocked := meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked")
	require.NotNil(t, blocked)
	require.Contains(t, blocked.Message, broken.Name)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(expiring), expiring))
	expiring.Annotations, err = sessionbinding.Encode(expiring.Annotations, sessionbinding.Bindings{id: {
		CreatedAt: time.Now().Add(-3 * time.Minute).UTC().Format(time.RFC3339),
	}})
	require.NoError(t, err)
	require.NoError(t, c.Update(t.Context(), expiring))
	for range 2 {
		_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
		require.ErrorContains(t, err, broken.Name)
	}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(expiring), &agents.Sandbox{})))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(broken), broken))
	require.Equal(t, "{", broken.Annotations[sessionbinding.BindingsAnnotation])
	require.True(t, hasSessionRetention(broken), "malformed bindings remain protected while independent expiry progresses")
}

func TestInvalidDrainDoesNotBlockReplicaRefill(t *testing.T) {
	for _, affinity := range []string{bestEffortAffinity, strictAffinity} {
		t.Run(affinity, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.Affinity = affinity
			source := member(parent, "broken-source")
			source.Annotations = map[string]string{
				sessionbinding.StateAnnotation:    stateDraining,
				sessionbinding.BindingsAnnotation: "invalid-bindings",
			}
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent, source).Build()
			r := NewReconciler(c)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
			_, err := r.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, source.Name)
			var retained agents.Sandbox
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), &retained))
			require.True(t, retained.DeletionTimestamp.IsZero(), "invalid drain must never authorize DELETE")
			require.Equal(t, source.Annotations, retained.Annotations)
			var members agents.SandboxList
			require.NoError(t, c.List(t.Context(), &members))
			require.Len(t, members.Items, 2, "a broken retiring member must not prevent creating its replacement")
			require.NoError(t, c.Get(t.Context(), req.NamespacedName, parent))
			condition := meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked")
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionTrue, condition.Status)
			require.Contains(t, condition.Message, source.Name)

			retained.Annotations[sessionbinding.BindingsAnnotation] = "{}"
			require.NoError(t, c.Update(t.Context(), &retained))
			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), req.NamespacedName, parent))
			require.Nil(t, meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked"), "repair must clear the blocked condition")
		})
	}
}

func TestDuplicateRepairDoesNotBlockEmptyDrainDeletion(t *testing.T) {
	parent := serving(2)
	empty := member(parent, "empty-drain")
	empty.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining}
	winner, duplicate := member(parent, "a-winner"), member(parent, "b-duplicate")
	const id = "000000000000000000000s"
	record := sessionbinding.Record{CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	for _, box := range []*agents.Sandbox{winner, duplicate} {
		readyRetentionMember(box)
		var err error
		box.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
		require.NoError(t, err)
	}
	c := indexedClientBuilder(testScheme(t)).
		WithStatusSubresource(parent).WithObjects(parent, empty, winner, duplicate).Build()
	r := NewReconciler(c)
	// An unrelated drain is not yet visible, so replica decisions must wait.
	r.Expectations.ExpectScale(expectationKey(parent), drainAction, string(winner.UID))
	require.Equal(t, fastObservationDelay, reconcile(t, r, parent).RequeueAfter)
	require.True(t, r.Expectations.GetExpectations(expectationKey(parent))[drainAction].Has(string(winner.UID)), "pending drain observation must not block the Session stage")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(empty), empty))
	require.False(t, empty.DeletionTimestamp.IsZero(), "pending duplicate observation must not block an independent empty drain")
	for _, box := range []*agents.Sandbox{winner, duplicate} {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
		records, err := sessionbinding.Decode(box.Annotations)
		require.NoError(t, err)
		if box == winner {
			require.Equal(t, sessionbinding.Bindings{id: record}, records)
		} else {
			require.Empty(t, records)
		}
	}
}

func TestParentDeletionAfterUnknownMemberCreate(t *testing.T) {
	parent := serving(1)
	base := indexedClientBuilder(testScheme(t)).
		WithStatusSubresource(parent).WithObjects(parent).Build()
	lost := errors.New("member create response unknown")
	var childKey client.ObjectKey
	c := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			if box, ok := obj.(*agents.Sandbox); ok {
				childKey = client.ObjectKeyFromObject(box)
				return lost
			}
			return nil
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if boxes, ok := list.(*agents.SandboxList); ok {
				boxes.Items = nil
			}
			return nil
		},
	})
	r := NewReconciler(c)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	_, err := r.Reconcile(t.Context(), req)
	require.ErrorIs(t, err, lost)

	var child agents.Sandbox
	require.NoError(t, base.Get(t.Context(), childKey, &child))
	require.True(t, hasSessionRetention(&child), "the unknown committed Create must already be protected")

	require.NoError(t, base.Delete(t.Context(), parent))
	// SessionService has no parent finalizer: its owner reference delegates
	// collection to Kubernetes even when a just-created child is still hidden.
	require.True(t, apierrors.IsNotFound(base.Get(t.Context(), req.NamespacedName, &agents.SessionService{})))
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.NoError(t, base.Get(t.Context(), childKey, &child))
	require.True(t, hasSessionRetention(&child))
}
