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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agents "github.com/openkruise/agents/api/v1alpha1"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

func TestScaleDownBindingPolicy(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		valid     bool
	}{
		{name: "absent", valid: true}, {name: "empty", raw: "{}", valid: true},
		{name: "bound", raw: `{"000000000000000000000s":{"createdAt":"2026-11-03T10:00:00Z"}}`, valid: true},
		{name: "malformed", raw: `{`},
		{name: "invalid activity", raw: `{"000000000000000000000s":{"createdAt":"invalid"}}`},
	} {
		for _, affinity := range []string{bestEffortAffinity, strictAffinity} {
			t.Run(tt.name+"/"+affinity, func(t *testing.T) {
				parent := serving(0)
				parent.Spec.SessionPolicy.Affinity = affinity
				boxes := []*agents.Sandbox{member(parent, "member"), member(parent, "second")}
				for i, box := range boxes {
					if tt.raw != "" {
						box.Annotations = map[string]string{sessionbinding.BindingsAnnotation: strings.ReplaceAll(tt.raw, "000000000000000000000s", fmt.Sprintf("%022d", i))}
					}
				}
				deleted := 0
				c := indexedClientBuilder(testScheme(t)).
					WithStatusSubresource(parent).WithObjects(parent, boxes[0], boxes[1]).
					WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deleted++
						options := &client.DeleteOptions{}
						options.ApplyOptions(opts)
						require.NotNil(t, options.Preconditions)
						require.Equal(t, obj.GetUID(), *options.Preconditions.UID)
						require.Equal(t, obj.GetResourceVersion(), *options.Preconditions.ResourceVersion)
						return c.Delete(ctx, obj, opts...)
					}}).Build()
				r := NewReconciler(c)
				recorder := record.NewFakeRecorder(32)
				r.recorder = recorder
				reconcile(t, r, parent)
				require.Len(t, recorder.Events, 2)
				for _, box := range boxes {
					require.Equal(t, fmt.Sprintf("Normal DrainStarted Started draining Sandbox %s (UID %s)", box.Name, box.UID), <-recorder.Events)
				}
				require.Zero(t, deleted, "replica decisions only mark draining, including scale-to-zero")
				for _, box := range boxes {
					var current agents.Sandbox
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), &current))
					require.Equal(t, stateDraining, current.Annotations[sessionbinding.StateAnnotation])
					require.Equal(t, box.Annotations[sessionbinding.BindingsAnnotation], current.Annotations[sessionbinding.BindingsAnnotation], "replica decisions must never mutate bindings")
					require.True(t, current.DeletionTimestamp.IsZero())
					require.True(t, hasSessionRetention(&current))
				}
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
				if !tt.valid {
					require.Error(t, err)
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
					require.True(t, meta.IsStatusConditionTrue(parent.Status.Conditions, "DrainBlocked"))
				} else {
					require.NoError(t, err)
				}
				for _, box := range boxes {
					var current agents.Sandbox
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), &current))
					empty := tt.name == "absent" || tt.name == "empty"
					require.Equal(t, empty, !current.DeletionTimestamp.IsZero(), "only the Session stage may delete an empty member")
					if tt.name == "bound" {
						records, err := sessionbinding.Decode(current.Annotations)
						require.NoError(t, err)
						for _, record := range records {
							wantPhase := ""
							if affinity == bestEffortAffinity {
								wantPhase = sessionbinding.Moving
							}
							require.Equal(t, wantPhase, record.Phase)
						}
					}
				}
			})
		}
	}
}

func TestInitialRevisionAndTemplateCopy(t *testing.T) {
	parent := serving(2)
	s := testScheme(t)
	parent.Spec.SandboxTemplateSpec = *populatedTemplate()
	templateAnnotations := map[string]string{"example.com/fixture": "preserved"}
	parent.Spec.SandboxTemplateSpec.Template.Annotations = maps.Clone(templateAnnotations)
	memberAnnotations := maps.Clone(templateAnnotations)
	memberAnnotations[sessionbinding.BindingsAnnotation] = "{}"
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent).Build()
	r := NewReconciler(c)
	reconcile(t, r, parent)
	var members agents.SandboxList
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Items) != 2 {
		t.Fatalf("created %d members", len(members.Items))
	}
	var previousToken string
	for _, sbx := range members.Items {
		token := sbx.Annotations[agents.AnnotationRuntimeAccessToken]
		require.NoError(t, uuid.Validate(token))
		require.NotEqual(t, previousToken, token)
		previousToken = token
		memberAnnotations[agents.AnnotationRuntimeAccessToken] = token
		require.Equal(t, memberAnnotations, sbx.Annotations)
		require.Equal(t, templateAnnotations, sbx.Spec.Template.Annotations)
		if sbx.Spec.Template.Labels[sessionbinding.SessionServiceUIDLabel] != string(parent.UID) || sbx.Labels[sessionbinding.SessionServiceRevisionLabel] == "" || sbx.Spec.StartupMode != parent.Spec.StartupMode || sbx.Spec.PauseStrategy.Type != agents.PauseStrategyStop || len(sbx.Spec.Runtimes) != 1 || len(sbx.Spec.PersistentContents) != 1 {
			t.Fatalf("bad member: %+v", sbx)
		}
		template := parent.Spec.SandboxTemplateSpec
		if !reflect.DeepEqual(sbx.Spec.VolumeClaimTemplates, template.VolumeClaimTemplates) || !reflect.DeepEqual(sbx.Spec.Probes, template.Probes) || !reflect.DeepEqual(sbx.Spec.AutoPausePolicy, template.AutoPausePolicy) || !reflect.DeepEqual(sbx.Spec.Lifecycle, template.Lifecycle) {
			t.Fatalf("creation fields not copied: %+v", sbx.Spec)
		}
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
		t.Fatal(err)
	}
	initial := parent.Status.CurrentRevision
	if initial == "" || parent.Spec.SandboxTemplateSpec.Template.Labels[sessionbinding.SessionServiceUIDLabel] != "" {
		t.Fatalf("revision/input mutation: %+v", parent)
	}
	parent.Spec.Ports = []int32{8081}
	parent.Spec.SessionPolicy.Affinity = "Strict"
	*parent.Spec.Replicas = 3
	if err := c.Update(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r, parent)
	var revisions appsv1.ControllerRevisionList
	if err := c.List(context.Background(), &revisions); err != nil {
		t.Fatal(err)
	}
	if len(revisions.Items) != 1 || revisions.Items[0].Name != initial {
		t.Fatalf("mutable policy created a revision: %+v", revisions.Items)
	}
	var payload agents.SandboxTemplateSpec
	if err := json.Unmarshal(revisions.Items[0].Data.Raw, &payload); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(payload, parent.Spec.SandboxTemplateSpec) {
		t.Fatalf("Revision omitted or changed creation input: %+v", payload)
	}
	// Restart with status missing must recover the same deterministic initial revision.
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
		t.Fatal(err)
	}
	parent.Status = agents.SessionServiceStatus{}
	if err := c.Status().Update(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	reconcile(t, NewReconciler(c), parent)
	if err := c.List(context.Background(), &revisions); err != nil {
		t.Fatal(err)
	}
	if len(revisions.Items) != 1 {
		t.Fatalf("restart duplicated revision: %d", len(revisions.Items))
	}
	for _, tt := range []struct {
		name   string
		mutate func(*agents.Sandbox)
	}{
		{name: "template metadata", mutate: func(s *agents.Sandbox) { s.Spec.Template.Labels["app"] = "changed" }},
		{name: "template containers", mutate: func(s *agents.Sandbox) { s.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPath = "/changed" }},
		{name: "PVC metadata", mutate: func(s *agents.Sandbox) { s.Spec.VolumeClaimTemplates[0].Labels["storage"] = "changed" }},
		{name: "PVC resources", mutate: func(s *agents.Sandbox) {
			s.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("2Gi")
		}},
		{name: "persistent contents", mutate: func(s *agents.Sandbox) { s.Spec.PersistentContents[0] = "memory" }},
		{name: "runtimes", mutate: func(s *agents.Sandbox) { s.Spec.Runtimes[0].Name = "changed" }},
		{name: "pause strategy", mutate: func(s *agents.Sandbox) { s.Spec.PauseStrategy.Type = agents.PauseStrategyHibernate }},
		{name: "probes", mutate: func(s *agents.Sandbox) { s.Spec.Probes[0].Exec.Command[0] = "changed" }},
		{name: "auto pause policy", mutate: func(s *agents.Sandbox) {
			s.Spec.AutoPausePolicy.Pause.WhenProbedIdleState.ThresholdDuration.Duration = 0
		}},
		{name: "lifecycle", mutate: func(s *agents.Sandbox) { s.Spec.Lifecycle.PrePause.Exec.Command[0] = "changed" }},
	} {
		t.Run(tt.name+" does not alias", func(t *testing.T) {
			before := parent.Spec.SandboxTemplateSpec.DeepCopy()
			tt.mutate(newMember(parent, initial))
			if !reflect.DeepEqual(before, &parent.Spec.SandboxTemplateSpec) {
				t.Fatal("member mutation changed SessionService creation input")
			}
		})
	}
}

func TestMemberCredentialsFromTemplate(t *testing.T) {
	for _, tt := range []struct {
		name        string
		withRuntime bool
		malformed   bool
	}{
		{name: "business only"},
		{name: "agent-runtime without exposed runtime port", withRuntime: true},
		{name: "malformed init request is preserved", withRuntime: true, malformed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := serving(1)
			parent.Annotations = map[string]string{sessionbinding.AccessTokenAnnotation: "parent-token"}
			parent.Spec.Template.Annotations = map[string]string{
				sessionbinding.AccessTokenAnnotation: "template-token",
				agents.AnnotationRuntimeAccessToken:  "shared-token",
				agents.AnnotationEnvdAccessToken:     "legacy-token",
				agents.AnnotationRuntimeURL:          "http://old.example.org",
				agents.AnnotationEnvdURL:             "http://legacy.example.org",
				agents.AnnotationRuntimeTLSPort:      "",
				agents.AnnotationInitRuntimeRequest:  `{"accessToken":"shared-token","envVars":{"APP_MODE":"test"}}`,
			}
			if tt.withRuntime {
				parent.Spec.Runtimes = []agents.RuntimeConfig{{Name: agents.RuntimeConfigForInjectAgentRuntime}}
			}
			if tt.malformed {
				parent.Spec.Template.Annotations[agents.AnnotationInitRuntimeRequest] = "{"
			}
			before := parent.DeepCopy()
			sbx := newMember(parent, "revision")
			require.Equal(t, before, parent)
			require.Equal(t, parent.Spec.Runtimes, sbx.Spec.Runtimes)
			require.Equal(t, parent.Spec.Template.Annotations, sbx.Spec.Template.Annotations)
			token := sbx.Annotations[agents.AnnotationRuntimeAccessToken]
			require.NoError(t, uuid.Validate(token))
			require.NotEqual(t, parent.Spec.Template.Annotations[agents.AnnotationRuntimeAccessToken], token)
			want := maps.Clone(parent.Spec.Template.Annotations)
			want[sessionbinding.BindingsAnnotation] = "{}"
			want[agents.AnnotationRuntimeAccessToken] = token
			require.Equal(t, want, sbx.Annotations)
		})
	}
}

func TestMemberOwnershipAndScaleDownOrdering(t *testing.T) {
	parent := serving(0)
	for _, tt := range []struct {
		name   string
		mutate func(*agents.Sandbox)
	}{
		{name: "wrong owner UID", mutate: func(s *agents.Sandbox) { s.OwnerReferences[0].UID = "old" }},
		{name: "wrong owner kind", mutate: func(s *agents.Sandbox) { s.OwnerReferences[0].Kind = "SandboxSet" }},
		{name: "wrong owner API", mutate: func(s *agents.Sandbox) { s.OwnerReferences[0].APIVersion = "other/v1" }},
		{name: "wrong SessionService UID label", mutate: func(s *agents.Sandbox) { s.Labels[sessionbinding.SessionServiceUIDLabel] = "old" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sbx := member(parent, "same-name")
			tt.mutate(sbx)
			if effectiveMember(parent, sbx) {
				t.Fatal("member with incorrect ownership was counted")
			}
		})
	}
	parent = serving(1)
	first, second := member(parent, "a"), member(parent, "b")
	s := testScheme(t)
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent, first, second).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if members, ok := list.(*agents.SandboxList); ok {
				slices.Reverse(members.Items)
			}
			return nil
		},
	}).Build()
	reconcile(t, NewReconciler(c), parent)
	var deleting agents.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(first), &deleting))
	require.Equal(t, stateDraining, deleting.Annotations[sessionbinding.StateAnnotation], "first eligible member by name must be selected")
	require.True(t, deleting.DeletionTimestamp.IsZero())
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(second), &agents.Sandbox{}); err != nil {
		t.Fatalf("later member by name deleted: %v", err)
	}
}

func TestRevisionCollisionsAndSupportedTemplateMutation(t *testing.T) {
	for _, tt := range []struct {
		name          string
		mutate        func(*agents.SessionService, *appsv1.ControllerRevision)
		extraRevision bool
	}{
		{name: "extra owned Revision", mutate: func(*agents.SessionService, *appsv1.ControllerRevision) {}, extraRevision: true},
		{name: "wrong Revision owner", mutate: func(_ *agents.SessionService, r *appsv1.ControllerRevision) { r.OwnerReferences[0].UID = "other" }},
		{name: "wrong Revision content", mutate: func(_ *agents.SessionService, r *appsv1.ControllerRevision) { r.Data.Raw = []byte(`{"other":true}`) }},

		{name: "PVC mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.VolumeClaimTemplates = populatedTemplate().VolumeClaimTemplates
			p.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].VolumeMounts = populatedTemplate().Template.Spec.Containers[0].VolumeMounts
		}},
		{name: "persistent contents mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.PersistentContents = []string{"filesystem"}
		}},
		{name: "runtime mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.Runtimes = populatedTemplate().Runtimes
		}},
		{name: "pause strategy mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.PauseStrategy = populatedTemplate().PauseStrategy
		}},
		{name: "probe mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.Probes = populatedTemplate().Probes
		}},
		{name: "auto pause policy mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.AutoPausePolicy = &agents.AutoPausePolicy{Resume: &agents.ResumePolicy{OnIngressTraffic: &agents.IngressTrafficRule{}}}
		}},
		{name: "lifecycle mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.Lifecycle = populatedTemplate().Lifecycle
		}},
		{name: "backend is not normalized out of Revision", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.Backend = "k8s"
		}},
		{name: "template mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:v2"
		}},
		{name: "template metadata mutation", mutate: func(p *agents.SessionService, _ *appsv1.ControllerRevision) {
			p.Spec.SandboxTemplateSpec.Template.Labels["app"] = "changed"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := serving(0)
			sbx := member(parent, "keep")
			s := testScheme(t)
			c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent, sbx).Build()
			r := NewReconciler(c)
			name, err := r.ensureRevision(context.Background(), parent)
			if err != nil {
				t.Fatalf("initial Revision: %v", err)
			}
			var revision appsv1.ControllerRevision
			if err := c.Get(context.Background(), client.ObjectKey{Namespace: parent.Namespace, Name: name}, &revision); err != nil {
				t.Fatal(err)
			}
			tt.mutate(parent, &revision)
			if err := c.Update(context.Background(), &revision); err != nil {
				t.Fatal(err)
			}
			if err := c.Update(context.Background(), parent); err != nil {
				t.Fatal(err)
			}
			if tt.extraRevision {
				extra := revision.DeepCopy()
				extra.Name = "zz-extra-revision"
				extra.ResourceVersion = ""
				extra.UID = ""
				if err := c.Create(context.Background(), extra); err != nil {
					t.Fatal(err)
				}
			}
			_, reconcileErr := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			conflict := tt.name == "wrong Revision owner" || tt.name == "wrong Revision content"
			if conflict {
				if reconcileErr == nil {
					t.Fatal("Revision conflict did not return a runtime error")
				}
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(sbx), &agents.Sandbox{}); err != nil {
					t.Fatalf("Revision conflict deleted member: %v", err)
				}
				return
			}
			if reconcileErr != nil {
				t.Fatal(reconcileErr)
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(parent), parent); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(parent.Spec.SandboxTemplateSpec)
			if err != nil {
				t.Fatal(err)
			}
			if parent.Status.UpdateRevision != provisionRevisionName(parent, data) {
				t.Fatalf("template mutation did not select its Revision: %+v", parent.Status)
			}
		})
	}
}

func TestFailedCreatesReleaseExpectationsAndUseGenerateName(t *testing.T) {
	parent := serving(1)
	s := testScheme(t)
	var names []string
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*agents.Sandbox); ok {
			if obj.GetName() != "" || obj.GetGenerateName() != memberPrefix(parent) {
				t.Fatalf("create must use generateName: %+v", obj.GetObjectKind())
			}
			names = append(names, obj.GetGenerateName())
			return fmt.Errorf("create failed")
		}
		return c.Create(ctx, obj, opts...)
	}}).Build()
	r := NewReconciler(c)
	for i := 0; i < 2; i++ {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
		if err == nil {
			t.Fatal("ignored create failure")
		}
		if ok, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); !ok {
			t.Fatal("failed creation retained expectation")
		}
	}
	if len(names) != 2 || names[0] != names[1] {
		t.Fatalf("failed attempts did not use the same generateName prefix: %v", names)
	}
}

func TestPartialCreateBatchWaitsForSuccessfulMembers(t *testing.T) {
	parent := serving(3)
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
			if _, ok := obj.(*agents.Sandbox); ok {
				attempts++
				if attempts == 2 {
					return fmt.Errorf("second create failed")
				}
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	r := NewReconciler(c)
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}); err == nil {
		t.Fatal("expected partial batch failure")
	}
	if pending := r.Expectations.GetExpectations(expectationKey(parent))[expectations.Create]; pending.Len() != 1 {
		t.Fatalf("expected one successful create to wait for: %v", pending)
	}
	reconcile(t, r, parent)
	if attempts != 2 {
		t.Fatal("continued creating before the successful member was observed")
	}
	hide = false
	reconcile(t, r, parent)
	var members agents.SandboxList
	if err := c.List(t.Context(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Items) != 3 || attempts != 4 {
		t.Fatalf("partial batch did not converge: members=%d attempts=%d", len(members.Items), attempts)
	}
}

func TestRollingReplacementRequiresReady(t *testing.T) {
	for _, phase := range []agents.SandboxPhase{agents.SandboxPending, agents.SandboxFailed, agents.SandboxRunning} {
		t.Run(string(phase), func(t *testing.T) {
			parent, c, r, old := rollingFixture(t, 1)
			initial := parent.Status.CurrentRevision
			const id = "000000000000000000000s"
			record := sessionbinding.Record{CreatedAt: "2026-11-14T00:00:00Z"}
			old[0].UID = "source-uid"
			var err error
			old[0].Annotations, err = sessionbinding.Encode(old[0].Annotations, sessionbinding.Bindings{id: record})
			require.NoError(t, err)
			require.NoError(t, c.Update(t.Context(), &old[0]))
			reconcileRolling(t, r, parent)
			var members agents.SandboxList
			require.NoError(t, c.List(t.Context(), &members))
			require.Len(t, members.Items, 2, "rollout must create the replacement first")
			require.Equal(t, initial, parent.Status.CurrentRevision)
			require.NotEqual(t, initial, parent.Status.UpdateRevision)
			var targetKey client.ObjectKey
			for i := range members.Items {
				sbx := &members.Items[i]
				if sbx.Name == old[0].Name {
					continue
				}
				sbx.UID = "replacement-uid"
				sbx.Status.PodInfo.PodIP = "10.0.0.2"
				sbx.Status.Phase = phase
				if phase == agents.SandboxRunning {
					sbx.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
				}
				require.NoError(t, c.Update(t.Context(), sbx))
				targetKey = client.ObjectKeyFromObject(sbx)
			}
			reconcileRolling(t, r, parent)
			var source agents.Sandbox
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(&old[0]), &source))
			records, err := sessionbinding.Decode(source.Annotations)
			require.NoError(t, err)
			require.True(t, source.DeletionTimestamp.IsZero(), "drain must precede DELETE")
			if phase != agents.SandboxRunning {
				require.Empty(t, source.Annotations[sessionbinding.StateAnnotation], "unready replacements cannot authorize draining")
				require.Equal(t, record, records[id])
				return
			}
			require.Equal(t, stateDraining, source.Annotations[sessionbinding.StateAnnotation])
			require.Equal(t, record, records[id], "replica stage must leave binding ownership to the Session stage")
			reconcileRolling(t, r, parent)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(&source), &source))
			records, err = sessionbinding.Decode(source.Annotations)
			require.NoError(t, err)
			require.Empty(t, records, "source cleanup must finish before DELETE")
			var target agents.Sandbox
			require.NoError(t, c.Get(t.Context(), targetKey, &target))
			records, err = sessionbinding.Decode(target.Annotations)
			require.NoError(t, err)
			require.Equal(t, record, records[id], "migration must preserve the original binding")
			// The next observation of the empty source issues DELETE immediately.
			reconcileRolling(t, r, parent)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(&source), &source))
			require.False(t, source.DeletionTimestamp.IsZero())
			require.Equal(t, stateDraining, source.Annotations[sessionbinding.StateAnnotation])
			for range 2 {
				reconcileRolling(t, r, parent)
			}
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(&source), &agents.Sandbox{})))
			require.Equal(t, parent.Status.UpdateRevision, parent.Status.CurrentRevision)
		})
	}
}

func TestRollingReadyBudgetCannotBeReused(t *testing.T) {
	parent, c, r, _ := rollingFixture(t, 3)
	reconcileRolling(t, r, parent)
	var members agents.SandboxList
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Items) != 4 {
		t.Fatalf("25 percent did not round up: %d", len(members.Items))
	}
	for i := range members.Items {
		sbx := &members.Items[i]
		if sbx.Labels[sessionbinding.SessionServiceRevisionLabel] != parent.Status.UpdateRevision {
			continue
		}
		sbx.Status.Phase = agents.SandboxRunning
		sbx.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
		if err := c.Update(context.Background(), sbx); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		reconcileRolling(t, r, parent)
	}
	if err := c.List(context.Background(), &members); err != nil {
		t.Fatal(err)
	}
	ready := 0
	for _, sbx := range members.Items {
		if sbx.Status.Phase == agents.SandboxRunning {
			ready++
		}
	}
	if ready < 3 {
		t.Fatalf("reused one replacement's Ready budget: ready=%d", ready)
	}
}

func TestScaleDownDoesNotReuseDrainingReadyBudget(t *testing.T) {
	parent := serving(2)
	draining, old := member(parent, "draining"), member(parent, "old")
	updated, pending := member(parent, "updated"), member(parent, "pending")
	for _, box := range []*agents.Sandbox{draining, old, updated} {
		readyRetentionMember(box)
	}
	draining.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining}
	updated.Labels[sessionbinding.SessionServiceRevisionLabel] = "new-revision"
	pending.Labels[sessionbinding.SessionServiceRevisionLabel] = "new-revision"
	snapshot := []agents.Sandbox{*draining, *old, *updated, *pending}
	status := calculateStatus(parent, snapshot)
	require.EqualValues(t, 4, status.Replicas)
	require.EqualValues(t, 3, status.ReadyReplicas, "draining still contributes to public Ready status")
	members := observeMemberRevisions(parent, "new-revision", snapshot)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, draining, old, updated, pending).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				t.Fatal("a retiring Ready member must not authorize retiring another Ready member")
				return nil
			},
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				t.Fatal("draining members and desired replacements must not be deleted by scaleDown")
				return nil
			},
		}).Build()
	_, err := NewReconciler(c).scaleDown(t.Context(), parent, "new-revision", members, 2, 0, nil)
	require.NoError(t, err)
}

func TestRollingDrainWaitsForInformerObservation(t *testing.T) {
	for _, reordered := range []bool{false, true} {
		for _, observed := range []string{"draining", "deleting", "absent", "recreated", "transferred"} {
			t.Run(fmt.Sprintf("reordered=%t/%s", reordered, observed), func(t *testing.T) {
				parent := serving(2)
				a, b, replacement := member(parent, "a-old"), member(parent, "b-old"), member(parent, "replacement")
				for _, box := range []*agents.Sandbox{a, b, replacement} {
					readyRetentionMember(box)
				}
				a.Labels[sessionbinding.SessionServiceRevisionLabel] = "old"
				b.Labels[sessionbinding.SessionServiceRevisionLabel] = "old"
				var patches []string
				c := indexedClientBuilder(testScheme(t)).
					WithObjects(parent, a, b, replacement).
					WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						patches = append(patches, obj.GetName())
						return c.Patch(ctx, obj, patch, opts...)
					}}).Build()
				r := NewReconciler(c)
				var cached agents.SandboxList
				require.NoError(t, c.List(t.Context(), &cached))
				first := cached.DeepCopy()
				_, err := r.reconcileReplicas(t.Context(), parent, first.Items, calculateStatus(parent, first.Items))
				require.NoError(t, err)
				require.Equal(t, []string{a.Name}, patches)
				require.Empty(t, cached.Items[0].Annotations[sessionbinding.StateAnnotation], "successful writes advance only the private view")

				stale := cached.DeepCopy()
				if reordered {
					// A stale binding change puts B ahead of A in the empty-binding preference.
					stale.Items[0].Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-18T10:00:00Z"}}`}
				}
				for _, expired := range []bool{false, true} {
					if expired {
						immediateExpectationTimeout(t)
					}
					next := stale.DeepCopy()
					after, err := r.reconcileReplicas(t.Context(), parent, next.Items, calculateStatus(parent, next.Items))
					require.NoError(t, err)
					require.Equal(t, fastObservationDelay, after)
					require.Equal(t, []string{a.Name}, patches, "an unobserved drain must not reuse its Ready budget, even after timeout")
				}
				require.True(t, r.Expectations.GetExpectations(expectationKey(parent))[drainAction].Has(string(a.UID)))

				fresh := cached.DeepCopy()
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(a), &fresh.Items[0]))
				switch observed {
				case "deleting":
					now := metav1.Now()
					fresh.Items[0].DeletionTimestamp = &now
					delete(fresh.Items[0].Annotations, sessionbinding.StateAnnotation)
				case "absent":
					fresh.Items = fresh.Items[1:]
				case "recreated":
					fresh.Items[0].UID = "replacement-uid"
					delete(fresh.Items[0].Annotations, sessionbinding.StateAnnotation)
				case "transferred":
					fresh.Items[0].OwnerReferences[0].UID = "another-parent"
					delete(fresh.Items[0].Annotations, sessionbinding.StateAnnotation)
				}
				r.observeExpectations(t.Context(), parent, fresh.Items)
				require.Empty(t, r.Expectations.GetExpectations(expectationKey(parent))[drainAction], "only a matching informer observation releases retirement intent")
				members := observeMemberRevisions(parent, replacement.Labels[sessionbinding.SessionServiceRevisionLabel], fresh.Items)
				wantOccupied := int32(2)
				if observed == "draining" || observed == "recreated" {
					wantOccupied = 3
				}
				require.Equal(t, wantOccupied, members.occupied, "observing draining alone must not release update capacity")
				if observed == "draining" {
					_, err := r.reconcileReplicas(t.Context(), parent, fresh.Items, calculateStatus(parent, fresh.Items))
					require.NoError(t, err)
					require.Equal(t, []string{a.Name}, patches, "an observed draining source still occupies its update slot")
				}
			})
		}
	}
}

func TestRollingDrainUnknownWritePreservesReadyBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed bool
		failure   error
	}{
		{"uncommitted transport timeout", false, context.DeadlineExceeded},
		{"committed transport timeout", true, context.DeadlineExceeded},
		{"committed API server timeout", true, apierrors.NewTimeoutError("request timed out", 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := serving(2)
			a, b, replacement := member(parent, "a-old"), member(parent, "b-old"), member(parent, "replacement")
			for _, box := range []*agents.Sandbox{a, b, replacement} {
				readyRetentionMember(box)
			}
			a.Labels[sessionbinding.SessionServiceRevisionLabel] = "old"
			b.Labels[sessionbinding.SessionServiceRevisionLabel] = "old"
			unknown := true
			rejectRetry := true
			c := indexedClientBuilder(testScheme(t)).
				WithObjects(parent, a, b, replacement).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if unknown && obj.GetName() == a.Name {
						unknown = false
						if tc.committed {
							require.NoError(t, c.Patch(ctx, obj, patch, opts...))
						}
						return tc.failure
					}
					if rejectRetry && obj.GetName() == a.Name {
						rejectRetry = false
						return apierrors.NewRequestEntityTooLargeError("retry rejected")
					}
					return c.Patch(ctx, obj, patch, opts...)
				}}).Build()
			r := NewReconciler(c)
			var cached agents.SandboxList
			require.NoError(t, c.List(t.Context(), &cached))
			first := cached.DeepCopy()
			_, err := r.reconcileReplicas(t.Context(), parent, first.Items, calculateStatus(parent, first.Items))
			require.ErrorIs(t, err, tc.failure)
			require.True(t, r.uncertainDrains.GetExpectations(expectationKey(parent))[drainAction].Has(string(a.UID)), "an uncertain write must retain the original member UID")
			immediateExpectationTimeout(t)
			// The pinned member's RV is unchanged when only the replacement loses readiness.
			unready := cached.DeepCopy()
			for i := range unready.Items {
				if unready.Items[i].UID == replacement.UID {
					unready.Items[i].Status.Conditions = nil
				}
			}
			r.observeExpectations(t.Context(), parent, unready.Items)
			_, err = r.reconcileReplicas(t.Context(), parent, unready.Items, calculateStatus(parent, unready.Items))
			require.NoError(t, err)
			require.True(t, rejectRetry, "the retry must wait for replacement readiness")
			require.True(t, r.uncertainDrains.GetExpectations(expectationKey(parent))[drainAction].Has(string(a.UID)))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(b), b))
			require.Empty(t, b.Annotations[sessionbinding.StateAnnotation])
			// Rejecting this attempt cannot resolve the previous request.
			after, err := r.reconcileReplicas(t.Context(), parent, first.Items, calculateStatus(parent, first.Items))
			require.True(t, apierrors.IsRequestEntityTooLargeError(err))
			require.Zero(t, after, "persistent rejection must use queue backoff")
			require.True(t, r.uncertainDrains.GetExpectations(expectationKey(parent))[drainAction].Has(string(a.UID)))
			// The next stale observation would put B first, even if A's write committed.
			stale := cached.DeepCopy()
			stale.Items[0].Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-18T10:00:00Z"}}`}
			for range 2 {
				next := stale.DeepCopy()
				_, err := r.reconcileReplicas(t.Context(), parent, next.Items, calculateStatus(parent, next.Items))
				if err != nil {
					require.True(t, apierrors.IsConflict(err) || errors.Is(err, context.DeadlineExceeded), "retrying uncertain A must preserve the original write outcome: %v", err)
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(b), b))
				require.Empty(t, b.Annotations[sessionbinding.StateAnnotation], "an uncertain drain must not authorize retiring B from the same Ready budget")
			}
			// Fresh observations must resolve either outcome without a permanent barrier.
			for range 3 {
				var fresh agents.SandboxList
				require.NoError(t, c.List(t.Context(), &fresh))
				r.observeExpectations(t.Context(), parent, fresh.Items)
				_, err := r.reconcileReplicas(t.Context(), parent, fresh.Items, calculateStatus(parent, fresh.Items))
				require.NoError(t, err)
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(a), a))
			require.Equal(t, stateDraining, a.Annotations[sessionbinding.StateAnnotation], "an uncommitted timeout must remain safely retryable")
			require.Empty(t, r.Expectations.GetExpectations(expectationKey(parent))[drainAction], "an observed drain must release its uncertainty barrier")
			require.Empty(t, r.uncertainDrains.GetExpectations(expectationKey(parent))[drainAction])
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(b), b))
			require.Empty(t, b.Annotations[sessionbinding.StateAnnotation])
		})
	}
}

func TestUnknownDrainAllowsReplicaRefill(t *testing.T) {
	parent := serving(2)
	box := member(parent, "pinned")
	readyRetentionMember(box)
	c := indexedClientBuilder(testScheme(t)).WithObjects(parent, box).Build()
	r := NewReconciler(c)
	key := expectationKey(parent)
	r.uncertainDrains.ExpectScale(key, drainAction, string(box.UID))
	// A second member disappeared while the original drain result was unknown.
	for range 2 {
		snapshot := []agents.Sandbox{*box.DeepCopy()}
		_, err := r.reconcileReplicas(t.Context(), parent, snapshot, calculateStatus(parent, snapshot))
		require.NoError(t, err)
	}
	var members agents.SandboxList
	require.NoError(t, c.List(t.Context(), &members))
	require.Len(t, members.Items, 2, "refill once and wait for the new member to be observed")
	require.True(t, r.uncertainDrains.GetExpectations(key)[drainAction].Has(string(box.UID)))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
	require.Empty(t, box.Annotations[sessionbinding.StateAnnotation])
	// A create lost before informer delivery must not leave both refill
	// and the unknown drain waiting for each other indefinitely.
	immediateExpectationTimeout(t)
	_, err := r.reconcileReplicas(t.Context(), parent, []agents.Sandbox{*box}, &parent.Status)
	require.NoError(t, err)
	require.Empty(t, r.Expectations.GetExpectations(key)[expectations.Create])
	require.True(t, r.uncertainDrains.GetExpectations(key)[drainAction].Has(string(box.UID)))

}

func TestRollingDrainNotFoundWaitsForObservedAbsence(t *testing.T) {
	for _, reordered := range []bool{false, true} {
		t.Run(fmt.Sprintf("reordered=%t", reordered), func(t *testing.T) {
			parent := serving(2)
			a, b, replacement := member(parent, "a-old"), member(parent, "b-old"), member(parent, "replacement")
			for _, box := range []*agents.Sandbox{a, b, replacement} {
				readyRetentionMember(box)
			}
			a.Labels[sessionbinding.SessionServiceRevisionLabel] = "old"
			b.Labels[sessionbinding.SessionServiceRevisionLabel] = "old"
			// A is absent from storage but still contributes Ready in the stale cache.
			c := indexedClientBuilder(testScheme(t)).
				WithObjects(parent, b, replacement).Build()
			r := NewReconciler(c)
			cached := &agents.SandboxList{Items: []agents.Sandbox{*a, *b, *replacement}}
			first := cached.DeepCopy()
			_, err := r.reconcileReplicas(t.Context(), parent, first.Items, calculateStatus(parent, first.Items))
			require.True(t, apierrors.IsNotFound(err))
			stale := cached.DeepCopy()
			if reordered {
				stale.Items[0].Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-18T10:00:00Z"}}`}
			}
			_, err = r.reconcileReplicas(t.Context(), parent, stale.Items, calculateStatus(parent, stale.Items))
			if err != nil {
				require.True(t, apierrors.IsNotFound(err))
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(b), b))
			require.Empty(t, b.Annotations[sessionbinding.StateAnnotation], "unobserved absence cannot authorize retiring B")
			var fresh agents.SandboxList
			require.NoError(t, c.List(t.Context(), &fresh))
			r.observeExpectations(t.Context(), parent, fresh.Items)
			require.Empty(t, r.Expectations.GetExpectations(expectationKey(parent))[drainAction])
			_, err = r.reconcileReplicas(t.Context(), parent, fresh.Items, calculateStatus(parent, fresh.Items))
			require.NoError(t, err)
			require.NoError(t, c.List(t.Context(), &fresh))
			require.Len(t, fresh.Items, 3, "observed absence releases capacity for a Ready replacement")
		})
	}
}

func TestDrainDefinitiveRejectionDoesNotPinOtherCandidates(t *testing.T) {
	for _, rejected := range []error{
		apierrors.NewForbidden(agents.Resource("sandboxes"), "a-old", fmt.Errorf("denied")),
		apierrors.NewRequestEntityTooLargeError("too large"),
		&apierrors.StatusError{ErrStatus: metav1.Status{Code: 408, Message: "request timed out"}},
		&apierrors.StatusError{ErrStatus: metav1.Status{Code: 415, Message: "unsupported media type"}},
		apierrors.NewInvalid(agents.GroupVersion.WithKind("Sandbox").GroupKind(), "a-old", nil),
	} {
		t.Run(rejected.Error(), func(t *testing.T) {
			parent := serving(2)
			a, b, replacement := member(parent, "a-old"), member(parent, "b-old"), member(parent, "replacement")
			for _, box := range []*agents.Sandbox{a, b, replacement} {
				readyRetentionMember(box)
			}
			a.Labels[sessionbinding.SessionServiceRevisionLabel] = "old"
			b.Labels[sessionbinding.SessionServiceRevisionLabel] = "old"
			c := indexedClientBuilder(testScheme(t)).
				WithObjects(parent, a, b, replacement).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if obj.GetName() == a.Name {
						return rejected
					}
					return c.Patch(ctx, obj, patch, opts...)
				}}).Build()
			r := NewReconciler(c)
			var cached agents.SandboxList
			require.NoError(t, c.List(t.Context(), &cached))
			first := cached.DeepCopy()
			_, err := r.reconcileReplicas(t.Context(), parent, first.Items, calculateStatus(parent, first.Items))
			require.ErrorIs(t, err, rejected)
			cached.Items[0].Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-18T10:00:00Z"}}`}
			_, err = r.reconcileReplicas(t.Context(), parent, cached.Items, calculateStatus(parent, cached.Items))
			require.NoError(t, err, "a definitive rejection must not leave an uncertainty barrier")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(a), a))
			require.Empty(t, a.Annotations[sessionbinding.StateAnnotation])
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(b), b))
			require.Equal(t, stateDraining, b.Annotations[sessionbinding.StateAnnotation])
		})
	}
}

func TestDrainExpectationsProtectOtherObservationWaits(t *testing.T) {
	for _, action := range []expectations.ScaleAction{expectations.Create, expectations.Delete} {
		t.Run(string(action), func(t *testing.T) {
			immediateExpectationTimeout(t)
			parent := serving(0)
			box := member(parent, "awaiting-drain")
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, box).Build()
			r := NewReconciler(c)
			key := expectationKey(parent)
			name := box.Name
			if action == expectations.Create {
				name = "unobserved-create"
			}
			r.Expectations.ExpectScale(key, drainAction, string(box.UID))
			r.Expectations.ExpectScale(key, action, name)
			_, err := r.reconcileReplicas(t.Context(), parent, nil, parent.Status.DeepCopy())
			require.NoError(t, err)
			require.True(t, r.Expectations.GetExpectations(key)[drainAction].Has(string(box.UID)))
			require.True(t, r.Expectations.GetExpectations(key)[action].Has(name), "an unobserved drain must protect coexisting observation waits from timeout cleanup")
			box.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining}
			r.observeExpectations(t.Context(), parent, []agents.Sandbox{*box})
			require.Empty(t, r.Expectations.GetExpectations(key)[drainAction])
			require.True(t, r.Expectations.GetExpectations(key)[action].Has(name))
			_, err = r.reconcileReplicas(t.Context(), parent, nil, parent.Status.DeepCopy())
			require.NoError(t, err)
			satisfied, _, _ := r.Expectations.SatisfiedExpectations(key)
			require.True(t, satisfied, "normal create/delete timeout cleanup resumes after drain observation")
		})
	}
}

func TestScaleDownConflictStopsRetiringOtherCandidates(t *testing.T) {
	parent := serving(1)
	a, b := member(parent, "a"), member(parent, "b")
	readyRetentionMember(a)
	readyRetentionMember(b)
	var patched []string
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(a, b).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
			patched = append(patched, obj.GetName())
			return apierrors.NewConflict(agents.Resource("sandboxes"), obj.GetName(), fmt.Errorf("stale Ready budget"))
		}}).Build()
	r := NewReconciler(c)
	members := memberRevisions{old: []*agents.Sandbox{a, b}, ready: 2, occupied: 2}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	changed, err := r.scaleDown(ctx, parent, "new-revision", members, 1, 0, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, changed)
	require.Empty(t, patched)
	require.Empty(t, r.uncertainDrains.GetExpectations(expectationKey(parent))[drainAction])
	changed, err = r.scaleDown(t.Context(), parent, "new-revision", members, 1, 0, nil)
	require.True(t, apierrors.IsConflict(err))
	require.False(t, changed)
	require.Equal(t, []string{a.Name}, patched, "a conflict invalidates this round's Ready budget")
	require.Empty(t, r.Expectations.GetExpectations(expectationKey(parent))[drainAction], "failed writes must not leave drain expectations")
	require.Empty(t, r.uncertainDrains.GetExpectations(expectationKey(parent))[drainAction], "a conflict is a definitive rejection")
}

func TestRollingRejectsInvalidSurge(t *testing.T) {
	for _, value := range []intstr.IntOrString{intstr.FromInt32(0), intstr.FromString("00%"), intstr.FromString("-1%"), intstr.FromString("2.5%"), intstr.FromString("1")} {
		parent := serving(1)
		parent.Spec.UpdateStrategy.MaxSurge = &value
		c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
		if _, err := NewReconciler(c).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}); err == nil {
			t.Fatalf("invalid surge did not return an error: %v", value)
		}
		var members agents.SandboxList
		if err := c.List(context.Background(), &members); err != nil {
			t.Fatal(err)
		}
		if len(members.Items) != 0 {
			t.Fatalf("invalid surge created members: %v", value)
		}
	}
}

func TestRollingChurnAndSurgeSlots(t *testing.T) {
	for _, mode := range []string{"obsolete pending", "terminating", "replicas reduced", "rollback", "terminal history"} {
		t.Run(mode, func(t *testing.T) {
			parent, c, r, old := rollingFixture(t, 1)
			reconcileRolling(t, r, parent)
			var members agents.SandboxList
			if err := c.List(context.Background(), &members); err != nil {
				t.Fatal(err)
			}
			var surge *agents.Sandbox
			for i := range members.Items {
				if members.Items[i].Name != old[0].Name {
					surge = &members.Items[i]
				}
			}
			if surge == nil {
				t.Fatal("no surge")
			}
			switch mode {
			case "terminating":
				surge.Finalizers = []string{"test/hold"}
				if err := c.Update(context.Background(), surge); err != nil {
					t.Fatal(err)
				}
				if err := c.Delete(context.Background(), surge); err != nil {
					t.Fatal(err)
				}
			case "replicas reduced":
				*parent.Spec.Replicas = 0
			case "terminal history":
				for i, phase := range []agents.SandboxPhase{agents.SandboxFailed, agents.SandboxSucceeded} {
					history := member(parent, fmt.Sprintf("history-%d", i))
					history.Status.Phase = phase
					history.ResourceVersion = ""
					if err := c.Create(context.Background(), history); err != nil {
						t.Fatal(err)
					}
				}
				parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:v3"
			case "rollback":
				parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:v1"
			default:
				parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:v3"
			}
			if err := c.Update(context.Background(), parent); err != nil {
				t.Fatal(err)
			}
			// Deleting terminal history takes one extra round to observe.
			for range 4 {
				reconcileRolling(t, r, parent)
			}
			if err := c.List(context.Background(), &members); err != nil {
				t.Fatal(err)
			}
			occupied := 0
			for i := range members.Items {
				box := &members.Items[i]
				if box.DeletionTimestamp.IsZero() && box.Status.Phase != agents.SandboxSucceeded && box.Status.Phase != agents.SandboxFailed {
					occupied++
				}
			}
			if occupied > 2 {
				t.Fatalf("non-deleting members exceeded surge budget: %d", occupied)
			}
			if mode != "replicas reduced" {
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(&old[0]), &agents.Sandbox{}); err != nil {
					t.Fatalf("Ready current member removed without replacement capacity: %v", err)
				}
			}
			if mode == "obsolete pending" || mode == "terminal history" {
				found := false
				for _, sbx := range members.Items {
					if sbx.Spec.Template != nil && sbx.Spec.Template.Spec.Containers[0].Image == "app:v3" {
						found = true
					}
				}
				if !found {
					t.Fatal("obsolete pending surge blocked latest target")
				}
			}
			if mode == "terminating" && parent.Status.CurrentRevision == parent.Status.UpdateRevision {
				t.Fatal("completed before the replacement became Ready")
			}
			if mode == "replicas reduced" && len(members.Items) != 0 {
				t.Fatalf("empty zero-scale did not converge: members=%d status=%+v", len(members.Items), parent.Status)
			}
		})
	}
}

func TestScaleUpAfterScaleToZero(t *testing.T) {
	for _, affinity := range []string{bestEffortAffinity, strictAffinity} {
		for _, updateTemplate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/updateTemplate=%t", affinity, updateTemplate), func(t *testing.T) {
				parent := serving(2)
				parent.Spec.SessionPolicy.Affinity = affinity
				capacity := int32(2)
				parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &capacity
				sources := []*agents.Sandbox{member(parent, "source-a"), member(parent, "source-b")}
				record := sessionbinding.Record{CreatedAt: "2026-12-08T06:00:00Z"}
				for i, source := range sources {
					readyRetentionMember(source)
					var err error
					source.Annotations, err = sessionbinding.Encode(source.Annotations, sessionbinding.Bindings{fmt.Sprintf("%022d", i): record})
					require.NoError(t, err)
				}
				c := indexedClientBuilder(testScheme(t)).
					WithStatusSubresource(parent).WithObjects(parent, sources[0], sources[1]).Build()
				r := NewReconciler(c)
				reconcileRolling(t, r, parent)
				*parent.Spec.Replicas = 0
				require.NoError(t, c.Update(t.Context(), parent))
				for range 3 {
					reconcileRolling(t, r, parent)
				}
				for i, source := range sources {
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
					require.Equal(t, stateDraining, source.Annotations[sessionbinding.StateAnnotation])
					require.True(t, source.DeletionTimestamp.IsZero())
					records, err := sessionbinding.Decode(source.Annotations)
					require.NoError(t, err)
					want := record
					if affinity == bestEffortAffinity {
						want.Phase = sessionbinding.Moving
					}
					require.Equal(t, sessionbinding.Bindings{fmt.Sprintf("%022d", i): want}, records)
				}

				*parent.Spec.Replicas = 1
				if updateTemplate {
					parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:v2"
				}
				require.NoError(t, c.Update(t.Context(), parent))
				for range 5 {
					reconcileRolling(t, r, parent)
				}
				var members agents.SandboxList
				require.NoError(t, c.List(t.Context(), &members))
				require.Len(t, members.Items, 3, "restore one normal member without waiting for draining sources; count it before Ready")
				var target *agents.Sandbox
				for i := range members.Items {
					box := &members.Items[i]
					if isRetiring(box) {
						records, err := sessionbinding.Decode(box.Annotations)
						require.NoError(t, err)
						require.Len(t, records, 1, "sources must retain Sessions while the target is not Ready")
						require.True(t, box.DeletionTimestamp.IsZero())
						continue
					}
					target = box
				}
				require.NotNil(t, target)
				require.Equal(t, parent.Status.UpdateRevision, target.Labels[sessionbinding.SessionServiceRevisionLabel])
				require.Equal(t, parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image, target.Spec.Template.Spec.Containers[0].Image)
				target.UID = "replacement-uid"
				readyRetentionMember(target)
				require.NoError(t, c.Update(t.Context(), target))
				for range 5 {
					reconcileRolling(t, r, parent)
				}
				require.NoError(t, c.List(t.Context(), &members))
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
				records, err := sessionbinding.Decode(target.Annotations)
				require.NoError(t, err)
				if affinity == strictAffinity {
					require.Len(t, members.Items, 3, "Strict sources wait for expiry or explicit release")
					require.Empty(t, records)
				} else {
					require.Len(t, members.Items, 1, "BestEffort sources finish retirement after migration")
					require.Equal(t, sessionbinding.Bindings{fmt.Sprintf("%022d", 0): record, fmt.Sprintf("%022d", 1): record}, records)
				}
			})
		}
	}
}

func TestRollingDeletionReleasesUpdateCapacity(t *testing.T) {
	for _, draining := range []bool{false, true} {
		t.Run(fmt.Sprintf("draining=%t", draining), func(t *testing.T) {
			parent, c, r, old := rollingFixture(t, 2)
			limit := int32(1)
			parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &limit
			require.NoError(t, c.Update(t.Context(), parent))
			reconcileRolling(t, r, parent)
			const sourceID = "000000000000000000000s"
			const existingID = "000000000000000000000t"
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z"}
			for i := range old {
				box := &old[i]
				box.UID = types.UID(fmt.Sprintf("source-%d", i))
				// Keep deleting CRs observable after retention has completed.
				box.Finalizers = append(box.Finalizers, "test/hold")
				if i == 0 {
					sourceRecord := record
					if draining {
						box.Annotations[sessionbinding.StateAnnotation] = stateDraining
						sourceRecord.Phase = sessionbinding.Moving
					}
					var err error
					box.Annotations, err = sessionbinding.Encode(box.Annotations, sessionbinding.Bindings{sourceID: sourceRecord})
					require.NoError(t, err)
				}
				require.NoError(t, c.Update(t.Context(), box))
				require.NoError(t, c.Delete(t.Context(), box))
			}
			var members agents.SandboxList
			require.NoError(t, c.List(t.Context(), &members))
			for i := range members.Items {
				box := &members.Items[i]
				if !box.DeletionTimestamp.IsZero() {
					continue
				}
				box.UID = "existing-target"
				readyRetentionMember(box)
				var err error
				box.Annotations, err = sessionbinding.Encode(box.Annotations, sessionbinding.Bindings{existingID: record})
				require.NoError(t, err)
				require.NoError(t, c.Update(t.Context(), box))
			}
			// The existing target is full. Retained deleting members must not block
			// creating another target, even when the CR count reaches desired+surge.
			for range 4 {
				reconcileRolling(t, r, parent)
			}
			require.NoError(t, c.List(t.Context(), &members))
			require.Len(t, members.Items, 4, "two deleting CRs must release capacity for two live replacements")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(&old[0]), &old[0]))
			sourceRecords, err := sessionbinding.Decode(old[0].Annotations)
			require.NoError(t, err)
			require.Equal(t, sessionbinding.Moving, sourceRecords[sourceID].Phase)
			require.True(t, hasSessionRetention(&old[0]), "source stays protected while its new target is not Ready")
			for i := range members.Items {
				box := &members.Items[i]
				if box.DeletionTimestamp.IsZero() && !readyMember(box) {
					box.UID = "new-target"
					readyRetentionMember(box)
					require.NoError(t, c.Update(t.Context(), box))
				}
			}
			for range 5 {
				reconcileRolling(t, r, parent)
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(&old[0]), &old[0]))
			sourceRecords, err = sessionbinding.Decode(old[0].Annotations)
			require.NoError(t, err)
			require.Empty(t, sourceRecords)
			require.False(t, hasSessionRetention(&old[0]))
			require.NoError(t, c.List(t.Context(), &members))
			var migrated sessionbinding.Bindings
			for i := range members.Items {
				box := &members.Items[i]
				if box.UID == "new-target" {
					migrated, err = sessionbinding.Decode(box.Annotations)
					require.NoError(t, err)
				}
			}
			require.Equal(t, sessionbinding.Bindings{sourceID: record}, migrated)
			require.Equal(t, parent.Status.UpdateRevision, parent.Status.CurrentRevision, "retained deleting CRs must not block rollout completion")
		})
	}
}

func TestRollingUnknownCreateUsesLatestSnapshot(t *testing.T) {
	parent := serving(1)
	parent.Spec.SandboxTemplateSpec.Template.Annotations = map[string]string{"snapshot": "original"}
	var attempted []*agents.Sandbox
	fail := true
	c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if sbx, ok := obj.(*agents.Sandbox); ok {
			attempted = append(attempted, sbx.DeepCopy())
			if fail {
				return fmt.Errorf("unknown create result")
			}
		}
		return c.Create(ctx, obj, opts...)
	}}).Build()
	r := NewReconciler(c)
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
	if err == nil {
		t.Fatal("expected create failure")
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	parent.Spec.SandboxTemplateSpec.Template.Annotations = map[string]string{"latest": "new"}
	parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:v2"
	if err := c.Update(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	fail = false
	reconcileRolling(t, r, parent)
	if len(attempted) != 2 {
		t.Fatalf("attempts=%d", len(attempted))
	}
	first, retry := attempted[0], attempted[1]
	if first.Name != "" || retry.Name != "" || first.GenerateName == "" || retry.GenerateName == "" || first.Labels[sessionbinding.SessionServiceRevisionLabel] == retry.Labels[sessionbinding.SessionServiceRevisionLabel] || retry.Spec.Template.Spec.Containers[0].Image != "app:v2" || retry.Spec.Template.Annotations["snapshot"] != "" || retry.Spec.Template.Annotations["latest"] != "new" {
		t.Fatalf("unknown create result pinned the old Revision")
	}
}

func TestRollingReplicaReductionBlocksNewCreates(t *testing.T) {
	t.Run("create before delete when surge has space", func(t *testing.T) {
		parent, c, r, _ := rollingFixture(t, 2)
		*parent.Spec.Replicas = 1
		surge := intstr.FromInt32(2)
		parent.Spec.UpdateStrategy.MaxSurge = &surge
		if err := c.Update(t.Context(), parent); err != nil {
			t.Fatal(err)
		}
		reconcileRolling(t, r, parent)
		var members agents.SandboxList
		if err := c.List(t.Context(), &members); err != nil {
			t.Fatal(err)
		}
		ready := 0
		for i := range members.Items {
			if readyMember(&members.Items[i]) {
				ready++
			}
		}
		if len(members.Items) != 3 || ready != 2 {
			t.Fatalf("one reconcile must create without deleting old members: total=%d ready=%d", len(members.Items), ready)
		}
	})

	t.Run("over-capacity keeps Ready old members", func(t *testing.T) {
		parent := serving(2)
		parent.Status.CurrentRevision = "old-revision"
		surge := intstr.FromInt32(1)
		parent.Spec.UpdateStrategy.MaxSurge = &surge
		c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
		r := NewReconciler(c)
		revision, err := r.ensureRevision(t.Context(), parent)
		if err != nil {
			t.Fatalf("revision: %v", err)
		}
		for _, name := range []string{"a-old", "b-old", "y-target", "z-target"} {
			sbx := member(parent, name)
			sbx.ResourceVersion = ""
			if name == "a-old" || name == "b-old" {
				sbx.Labels[sessionbinding.SessionServiceRevisionLabel] = "old-revision"
				sbx.Status.Phase = agents.SandboxRunning
				sbx.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			} else {
				sbx.Labels[sessionbinding.SessionServiceRevisionLabel] = revision
				sbx.Status.Phase = agents.SandboxPending
			}
			if err := c.Create(t.Context(), sbx); err != nil {
				t.Fatal(err)
			}
		}
		for range 4 {
			reconcileRolling(t, r, parent)
		}
		var members agents.SandboxList
		if err := c.List(t.Context(), &members); err != nil {
			t.Fatal(err)
		}
		ready, targets := 0, 0
		for _, sbx := range members.Items {
			if readyMember(&sbx) {
				ready++
			}
			if sbx.Labels[sessionbinding.SessionServiceRevisionLabel] == revision {
				targets++
			}
		}
		if len(members.Items) != 3 || ready != 2 || targets != 1 {
			t.Fatalf("capacity reclaim must preserve Ready members: total=%d ready=%d targets=%d", len(members.Items), ready, targets)
		}
	})

	t.Run("Ready old surplus at surge limit", func(t *testing.T) {
		parent, c, r, _ := rollingFixture(t, 2)
		*parent.Spec.Replicas = 1
		surge := intstr.FromInt32(1)
		parent.Spec.UpdateStrategy.MaxSurge = &surge
		if err := c.Update(t.Context(), parent); err != nil {
			t.Fatal(err)
		}
		for range 6 {
			reconcileRolling(t, r, parent)
		}
		var members agents.SandboxList
		if err := c.List(t.Context(), &members); err != nil {
			t.Fatal(err)
		}
		ready, target := 0, 0
		for _, sbx := range members.Items {
			if readyMember(&sbx) {
				ready++
			}
			if sbx.Labels[sessionbinding.SessionServiceRevisionLabel] == parent.Status.UpdateRevision {
				target++
			}
		}
		if len(members.Items) != 2 || ready != 1 || target != 1 {
			t.Fatalf("Ready surplus blocked new revision: total=%d ready=%d target=%d", len(members.Items), ready, target)
		}
	})

	t.Run("over-cap old members", func(t *testing.T) {
		parent, c, r, _ := rollingFixture(t, 3)
		reconcileRolling(t, r, parent)
		*parent.Spec.Replicas = 1
		if err := c.Update(context.Background(), parent); err != nil {
			t.Fatal(err)
		}
		// Name ordering can reclaim the Pending target first; allow recreation and observation.
		for range 8 {
			reconcileRolling(t, r, parent)
		}
		var members agents.SandboxList
		if err := c.List(context.Background(), &members); err != nil {
			t.Fatal(err)
		}

		if len(members.Items) != 2 {
			t.Fatalf("reduced rollout did not converge to one old and one pending target: %d", len(members.Items))
		}
		ready, target := 0, 0
		for _, sbx := range members.Items {
			if readyMember(&sbx) {
				ready++
			}
			if sbx.Labels[sessionbinding.SessionServiceRevisionLabel] == parent.Status.UpdateRevision {
				target++
			}
		}
		if ready != 1 || target != 1 {
			t.Fatalf("binding-independent shrink lost rollout readiness budget: ready=%d target=%d status=%+v", ready, target, parent.Status)
		}

	})
	for _, tt := range []struct {
		name       string
		bindings   string
		oldPresent bool
	}{
		{name: "empty target surplus", bindings: "{}"},
		{name: "bound target surplus", bindings: `{"000000000000000000000s":{"createdAt":"2026-11-14T00:00:00Z"}}`},
		{name: "invalid target bindings", bindings: "{"},
		{name: "bound pending targets with Ready old", bindings: `{"000000000000000000000s":{"createdAt":"2026-11-14T00:00:00Z"}}`, oldPresent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent, c, r, old := rollingFixture(t, 2)
			initial := parent.Status.CurrentRevision
			surge := intstr.FromInt32(2)
			parent.Spec.UpdateStrategy.MaxSurge = &surge
			if err := c.Update(context.Background(), parent); err != nil {
				t.Fatal(err)
			}
			reconcileRolling(t, r, parent)
			var members agents.SandboxList
			if err := c.List(context.Background(), &members); err != nil {
				t.Fatal(err)
			}
			for i := range members.Items {
				sbx := &members.Items[i]
				if sbx.Labels[sessionbinding.SessionServiceRevisionLabel] != parent.Status.UpdateRevision {
					continue
				}
				sbx.Status.Phase = agents.SandboxRunning
				sbx.Status.PodInfo.PodIP = "10.0.0.2"
				sbx.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
				if err := c.Update(context.Background(), sbx); err != nil {
					t.Fatal(err)
				}
			}
			// Complete the old members' migration and protected deletion,
			// stopping before the next observation advances CurrentRevision.
			for range 12 {
				reconcileRolling(t, r, parent)
				if err := c.List(context.Background(), &members); err != nil {
					t.Fatal(err)
				}
				if len(members.Items) == 2 {
					break
				}
			}
			if len(members.Items) != 2 || parent.Status.UpdateRevision == initial {
				t.Fatalf("did not establish pre-completion cut: members=%d status=%+v", len(members.Items), parent.Status)
			}
			for i := range members.Items {
				sbx := &members.Items[i]
				sbx.Annotations[sessionbinding.BindingsAnnotation] = strings.ReplaceAll(tt.bindings, "000000000000000000000s", fmt.Sprintf("%022d", i))
				if err := c.Update(context.Background(), sbx); err != nil {
					t.Fatal(err)
				}
			}
			if tt.oldPresent {
				for i := range members.Items {
					sbx := &members.Items[i]
					sbx.Status.Phase = agents.SandboxPending
					sbx.Status.Conditions = nil
					if err := c.Update(context.Background(), sbx); err != nil {
						t.Fatal(err)
					}
				}
				restored := old[0].DeepCopy()
				restored.Name = memberPrefix(parent) + "-old"
				restored.ResourceVersion = ""
				restored.Status.PodInfo.PodIP = "10.0.0.3"
				restored.Annotations[sessionbinding.BindingsAnnotation] = "{}"
				if err := c.Create(context.Background(), restored); err != nil {
					t.Fatal(err)
				}
				old[0] = *restored
			}
			*parent.Spec.Replicas = 1
			surge = intstr.FromInt32(1)
			parent.Spec.UpdateStrategy.MaxSurge = &surge
			if err := c.Update(context.Background(), parent); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
				if tt.bindings == "{" && err != nil {
					require.Regexp(t, "decode retiring member ("+members.Items[0].Name+"|"+members.Items[1].Name+") bindings", err.Error())
				} else {
					require.NoError(t, err)
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			}
			if err := c.List(context.Background(), &members); err != nil {
				t.Fatal(err)
			}

			want := 1
			if tt.oldPresent {
				want = 2
			} else if tt.bindings == "{" {
				want = 2
			}
			if len(members.Items) != want {
				t.Fatalf("surplus shrink must respect bindings: members=%d status=%+v", len(members.Items), parent.Status)
			}
			if tt.oldPresent {
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(&old[0]), &agents.Sandbox{}); err != nil {
					t.Fatalf("pending targets authorized deleting Ready old: %v", err)
				}
			} else if tt.bindings != "{" && parent.Status.CurrentRevision != parent.Status.UpdateRevision {
				t.Fatalf("Ready target revision did not converge: %+v", parent.Status)
			}

		})
	}
}

func TestRollingRejectedCreateUsesCorrectedTemplate(t *testing.T) {
	for _, reason := range []metav1.StatusReason{metav1.StatusReasonInvalid, metav1.StatusReasonForbidden, metav1.StatusReasonBadRequest, metav1.StatusReasonUnauthorized} {
		t.Run(string(reason), func(t *testing.T) {
			parent := serving(1)
			var attempts []*agents.Sandbox
			c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if sbx, ok := obj.(*agents.Sandbox); ok {
					attempts = append(attempts, sbx.DeepCopy())
					if len(attempts) == 1 {
						return &apierrors.StatusError{ErrStatus: metav1.Status{Reason: reason}}
					}
				}
				return c.Create(ctx, obj, opts...)
			}}).Build()
			r := NewReconciler(c)
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}); err == nil {
				t.Fatal("expected explicit create rejection")
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			parent.Spec.SandboxTemplateSpec.Template.Spec.Containers[0].Image = "app:corrected"
			if err := c.Update(context.Background(), parent); err != nil {
				t.Fatal(err)
			}
			reconcileRolling(t, r, parent)
			if len(attempts) != 2 || attempts[1].Spec.Template.Spec.Containers[0].Image != "app:corrected" || attempts[0].Labels[sessionbinding.SessionServiceRevisionLabel] == attempts[1].Labels[sessionbinding.SessionServiceRevisionLabel] {
				t.Fatal("explicit rejection pinned the old rejected template")
			}
		})
	}
}

func TestRollingRollbackReusesRevisionSnapshot(t *testing.T) {
	parent, c, r, old := rollingFixture(t, 1)
	originalRevision := old[0].Labels[sessionbinding.SessionServiceRevisionLabel]
	var before appsv1.ControllerRevision
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: parent.Namespace, Name: originalRevision}, &before); err != nil {
		t.Fatal(err)
	}
	reconcileRolling(t, r, parent) // Create a pending v2 replacement.
	parent.Spec.Template.Spec.Containers[0].Image = "app:v1"
	if err := c.Update(t.Context(), parent); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		reconcileRolling(t, r, parent)
	}
	var members agents.SandboxList
	if err := c.List(t.Context(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Items) != 1 || members.Items[0].Labels[sessionbinding.SessionServiceRevisionLabel] != originalRevision || parent.Status.CurrentRevision != originalRevision || parent.Status.UpdateRevision != originalRevision {
		t.Fatalf("rollback failed to converge on original Revision: members=%+v status=%+v", members.Items, parent.Status)
	}
	var after appsv1.ControllerRevision
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(&before), &after); err != nil {
		t.Fatal(err)
	}
	if before.UID != after.UID || !bytes.Equal(before.Data.Raw, after.Data.Raw) {
		t.Fatal("rollback replaced or mutated the immutable Revision")
	}
	var revisions appsv1.ControllerRevisionList
	if err := c.List(t.Context(), &revisions); err != nil {
		t.Fatal(err)
	}
	if len(revisions.Items) != 2 {
		t.Fatalf("expected v1 and v2 snapshots, got %d", len(revisions.Items))
	}
}

func TestPruneRevisions(t *testing.T) {
	const total = revisionHistoryLimit + 5
	name := func(i int) string { return fmt.Sprintf("rev-%02d", i) }
	names := func(from, to int) []string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, name(i))
		}
		return out
	}
	failure := errors.New("delete failed")
	for _, tt := range []struct {
		name            string
		count           int
		current, update int
		setup           func(parent *agents.SessionService, r *Reconciler, revisions []*appsv1.ControllerRevision) []agents.Sandbox
		deleteErr       error
		want            []string
	}{
		{name: "within limit", count: revisionHistoryLimit + 1, current: revisionHistoryLimit + 1, update: revisionHistoryLimit + 1, want: names(1, revisionHistoryLimit+1)},
		{name: "oldest pruned", count: total, current: total, update: total, want: names(5, total)},
		{name: "status revisions kept", count: total, current: 1, update: 2, want: append(names(1, 2), names(6, total)...)},
		{name: "deleting member revision kept", count: total, current: total, update: total,
			setup: func(parent *agents.SessionService, _ *Reconciler, _ []*appsv1.ControllerRevision) []agents.Sandbox {
				box := member(parent, "deleting")
				now := metav1.Now()
				box.DeletionTimestamp = &now
				box.Labels[sessionbinding.SessionServiceRevisionLabel] = name(1)
				return []agents.Sandbox{*box}
			}, want: append(names(1, 1), names(5, total)...)},
		{name: "foreign revision ignored", count: total, current: total, update: total,
			setup: func(_ *agents.SessionService, _ *Reconciler, revisions []*appsv1.ControllerRevision) []agents.Sandbox {
				revisions[0].OwnerReferences[0].UID = "other"
				return nil
			}, want: append(names(1, 1), names(5, total)...)},
		{name: "pending expectations", count: total, current: total, update: total,
			setup: func(parent *agents.SessionService, r *Reconciler, _ []*appsv1.ControllerRevision) []agents.Sandbox {
				r.Expectations.ExpectScale(expectationKey(parent), expectations.Create, "pending")
				return nil
			}, want: names(1, total)},
		{name: "already deleted", count: total, current: total, update: total, deleteErr: apierrors.NewNotFound(appsv1.Resource("controllerrevisions"), "gone"), want: names(1, total)},
		{name: "delete failure", count: total, current: total, update: total, deleteErr: failure, want: names(1, total)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := serving(1)
			r := NewReconciler(nil)
			var revisions []*appsv1.ControllerRevision
			for i := 1; i <= tt.count; i++ {
				revisions = append(revisions, &appsv1.ControllerRevision{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: parent.Namespace, Name: name(i), UID: types.UID(name(i)),
						Labels:          map[string]string{sessionbinding.SessionServiceUIDLabel: string(parent.UID)},
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, controllerKind)},
					},
					Revision: int64(i),
				})
			}
			var snapshot []agents.Sandbox
			if tt.setup != nil {
				snapshot = tt.setup(parent, r, revisions)
			}
			builder := indexedClientBuilder(testScheme(t))
			for _, revision := range revisions {
				builder.WithObjects(revision)
			}
			deletes := 0
			r.Client = interceptor.NewClient(builder.Build(), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deletes++
				options := (&client.DeleteOptions{}).ApplyOptions(opts)
				require.NotNil(t, options.Preconditions)
				require.Equal(t, obj.GetUID(), *options.Preconditions.UID)
				if tt.deleteErr != nil {
					return tt.deleteErr
				}
				return c.Delete(ctx, obj, opts...)
			}})
			status := &agents.SessionServiceStatus{CurrentRevision: name(tt.current), UpdateRevision: name(tt.update)}
			err := r.pruneRevisions(t.Context(), parent, snapshot, status)
			if tt.deleteErr != nil && !apierrors.IsNotFound(tt.deleteErr) {
				require.ErrorIs(t, err, tt.deleteErr)
			} else {
				require.NoError(t, err)
			}
			if tt.deleteErr != nil {
				require.Equal(t, total-1-revisionHistoryLimit, deletes, "one failure must not stop the others")
			}
			var left appsv1.ControllerRevisionList
			require.NoError(t, r.List(t.Context(), &left))
			var got []string
			for i := range left.Items {
				got = append(got, left.Items[i].Name)
			}
			require.ElementsMatch(t, tt.want, got)
		})
	}
}

func TestReconcilePrunesAfterStatusUpdate(t *testing.T) {
	failure := errors.New("write failed")
	for _, tt := range []struct {
		name                 string
		statusErr, deleteErr error
		wantDeletes          int
	}{
		{name: "status update fails", statusErr: failure},
		{name: "delete fails", deleteErr: failure, wantDeletes: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := serving(0)
			builder := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent)
			for i := 1; i <= revisionHistoryLimit+1; i++ {
				builder.WithObjects(&appsv1.ControllerRevision{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: parent.Namespace, Name: fmt.Sprintf("rev-%02d", i),
						Labels:          map[string]string{sessionbinding.SessionServiceUIDLabel: string(parent.UID)},
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, controllerKind)},
					},
					Revision: int64(i),
				})
			}
			deletes := 0
			c := interceptor.NewClient(builder.Build(), interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if tt.statusErr != nil {
						return tt.statusErr
					}
					return c.SubResource(name).Update(ctx, obj, opts...)
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					deletes++
					return tt.deleteErr
				},
			})
			_, err := NewReconciler(c).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			require.ErrorIs(t, err, failure)
			require.Equal(t, tt.wantDeletes, deletes)
		})
	}
}

func TestRolloutsBoundRevisionHistory(t *testing.T) {
	parent, c, r, _ := rollingFixture(t, 1)
	const rollouts = revisionHistoryLimit + 5
	for i := 2; i <= rollouts; i++ {
		parent.Spec.Template.Spec.Containers[0].Image = fmt.Sprintf("app:v%d", i)
		require.NoError(t, c.Update(t.Context(), parent))
		previous := parent.Status.CurrentRevision
		for range 10 {
			reconcileRolling(t, r, parent)
			var members agents.SandboxList
			require.NoError(t, c.List(t.Context(), &members))
			for j := range members.Items {
				box := &members.Items[j]
				if box.Status.Phase == "" {
					box.Status.Phase = agents.SandboxRunning
					box.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
					require.NoError(t, c.Update(t.Context(), box))
				}
			}
		}
		require.NotEqual(t, previous, parent.Status.CurrentRevision, "rollout %d did not finish", i)
		require.Equal(t, parent.Status.UpdateRevision, parent.Status.CurrentRevision)
	}
	var revisions appsv1.ControllerRevisionList
	require.NoError(t, c.List(t.Context(), &revisions))
	require.Len(t, revisions.Items, revisionHistoryLimit+1)
}

func TestMemberNamePrefixAndRevisionIdentity(t *testing.T) {
	for _, name := range []string{"service", strings.Repeat("a", 39) + ".long-name"} {
		parent := serving(1)
		parent.Name = name
		prefix := memberPrefix(parent)
		expected := strings.TrimRight(name[:min(len(name), 40)], "-.") + "-"
		if prefix != expected {
			t.Fatalf("prefix=%q want=%q", prefix, expected)
		}
		first := provisionRevisionName(parent, []byte("template"))
		parent.UID = "replacement-uid"
		if memberPrefix(parent) != prefix {
			t.Fatal("member name prefix depends on parent UID")
		}
		if provisionRevisionName(parent, []byte("template")) == first {
			t.Fatal("revision identity lost parent UID isolation")
		}
	}
}

func TestDeletionPrefersEmptyBindingsWithinBudgets(t *testing.T) {
	for _, tt := range []struct {
		name, annotation       string
		emptyReady, boundReady bool
		emptyUpdated           bool
		want                   string
	}{
		{name: "bound before empty by name", annotation: `{"000000000000000000000s":{"createdAt":"2026-11-03T10:00:00Z"}}`, emptyReady: true, boundReady: true, want: "z-empty"},
		{name: "malformed is not empty", annotation: `{`, emptyReady: true, boundReady: true, want: "z-empty"},
		{name: "NotReady malformed member can enter drain", annotation: `{`, emptyReady: true, boundReady: false, want: "a-bound"},
		{name: "target revision protected", annotation: `{`, emptyReady: true, boundReady: true, emptyUpdated: true, want: "a-bound"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := serving(1)
			bound, empty := member(parent, "a-bound"), member(parent, "z-empty")
			bound.Annotations = map[string]string{sessionbinding.BindingsAnnotation: tt.annotation}
			ready := int32(0)
			for sbx, yes := range map[*agents.Sandbox]bool{bound: tt.boundReady, empty: tt.emptyReady} {
				sbx.Status.Phase = agents.SandboxPending
				if yes {
					sbx.Status.Phase = agents.SandboxRunning
					sbx.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
					ready++
				}
			}
			c := indexedClientBuilder(testScheme(t)).WithObjects(parent, bound, empty).Build()
			r := NewReconciler(c)
			members := memberRevisions{old: []*agents.Sandbox{bound, empty}, occupied: 2, ready: ready}
			if tt.emptyUpdated {
				empty.Labels[sessionbinding.SessionServiceRevisionLabel] = "new-revision"
				members.old = []*agents.Sandbox{bound}
				members.updated = []*agents.Sandbox{empty}
				members.updatedReady = 1
			}
			pending, err := r.scaleDown(t.Context(), parent, "new-revision", members, 1, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			require.True(t, pending, "a successful retirement intent needs observation")
			for _, sbx := range []*agents.Sandbox{bound, empty} {
				var actual agents.Sandbox
				err := c.Get(t.Context(), client.ObjectKeyFromObject(sbx), &actual)
				if sbx.Name == tt.want {
					require.NoError(t, err)
					require.Equal(t, stateDraining, actual.Annotations[sessionbinding.StateAnnotation])
					require.True(t, actual.DeletionTimestamp.IsZero(), "quantity decisions must never DELETE")
					require.True(t, hasSessionRetention(&actual))
				} else if err != nil {
					t.Fatalf("kept member missing: %v", err)
				}
			}
		})
	}
}

func TestRevisionUIDCacheIndex(t *testing.T) {
	objects := []client.Object{}
	for _, tt := range []struct{ name, namespace, uid string }{
		{"matching", "ns", "parent"}, {"other-parent", "ns", "other"}, {"unlabeled", "ns", ""}, {"other-namespace", "other", "parent"},
	} {
		objects = append(objects, &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: tt.name, Namespace: tt.namespace, Labels: map[string]string{sessionbinding.SessionServiceUIDLabel: tt.uid}}, Revision: 1})
	}
	c := indexedClientBuilder(testScheme(t)).WithObjects(objects...).Build()
	var revisions appsv1.ControllerRevisionList
	if err := c.List(t.Context(), &revisions, client.InNamespace("ns"), client.MatchingFields{revisionUIDIndex: "parent"}); err != nil {
		t.Fatal(err)
	}
	if len(revisions.Items) != 1 || revisions.Items[0].Name != "matching" {
		t.Fatalf("unexpected revisions: %+v", revisions.Items)
	}
	if keys := revisionUID(&appsv1.ControllerRevision{}); len(keys) != 0 {
		t.Fatalf("unlabeled indexed: %v", keys)
	}
}

func TestStartDrainFencesConcurrentAllocation(t *testing.T) {
	for _, affinity := range []string{bestEffortAffinity, strictAffinity} {
		t.Run(affinity, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.Affinity = affinity
			source := member(parent, "source")
			const id = "000000000000000000000s"
			const lateID = "000000000000000000000t"
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z"}
			var err error
			source.Annotations, err = sessionbinding.Encode(map[string]string{"example.com/keep": "yes"}, sessionbinding.Bindings{id: record})
			require.NoError(t, err)
			inject := true
			patches := 0
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, source).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					data, err := patch.Data(obj)
					require.NoError(t, err)
					var payload struct {
						Metadata struct {
							UID             string            `json:"uid"`
							ResourceVersion string            `json:"resourceVersion"`
							Annotations     map[string]string `json:"annotations"`
						} `json:"metadata"`
					}
					require.NoError(t, json.Unmarshal(data, &payload))
					require.Equal(t, string(source.UID), payload.Metadata.UID)
					require.NotEmpty(t, payload.Metadata.ResourceVersion, "drain must fence a stale allocation snapshot")
					require.Equal(t, stateDraining, payload.Metadata.Annotations[sessionbinding.StateAnnotation])
					require.NotContains(t, payload.Metadata.Annotations, sessionbinding.BindingsAnnotation, "replica decisions own only state; the Session stage owns bindings")
					if inject {
						inject = false
						var current agents.Sandbox
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), &current))
						current.Annotations, err = sessionbinding.Encode(current.Annotations, sessionbinding.Bindings{id: record, lateID: record})
						require.NoError(t, err)
						require.NoError(t, c.Update(ctx, &current))
					}
					return c.Patch(ctx, obj, patch, opts...)
				}}).Build()
			r := NewReconciler(c)
			require.True(t, apierrors.IsConflict(r.startDrain(t.Context(), source)))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
			require.Empty(t, source.Annotations[sessionbinding.StateAnnotation], "a rejected write must not partially start drain")
			records, err := sessionbinding.Decode(source.Annotations)
			require.NoError(t, err)
			require.Equal(t, sessionbinding.Bindings{id: record, lateID: record}, records)
			previousRV := source.ResourceVersion
			require.NoError(t, r.startDrain(t.Context(), source))
			require.NotEqual(t, previousRV, source.ResourceVersion, "successful state PATCH must advance the private snapshot")
			require.Equal(t, stateDraining, source.Annotations[sessionbinding.StateAnnotation])
			require.Equal(t, 2, patches, "each attempt must use one atomic PATCH")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
			records, err = sessionbinding.Decode(source.Annotations)
			require.NoError(t, err)
			require.Equal(t, sessionbinding.Bindings{id: record, lateID: record}, records, "state-only fencing must retain both existing and concurrent bindings")
			require.Equal(t, "yes", source.Annotations["example.com/keep"])
			require.True(t, source.DeletionTimestamp.IsZero())
		})
	}
}
