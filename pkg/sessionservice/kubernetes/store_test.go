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

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	agents "github.com/openkruise/agents/api/v1alpha1"
	session "github.com/openkruise/agents/pkg/sessionservice"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils/expectations"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"testing"
)

func newSessionServiceSessions(c client.Client, healthy func() bool) *Store {
	return NewStore(c, healthy)
}

func servingSessionFixture(t *testing.T) (*agents.SessionService, *agents.Sandbox, client.WithWatch) {
	t.Helper()
	parent := &agents.SessionService{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "serving", UID: "serving-uid"}}
	box := &agents.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "member", UID: "member-uid", Labels: map[string]string{sessionbinding.SessionServiceUIDLabel: string(parent.UID)}, Annotations: map[string]string{"example.com/keep": "yes", sessionbinding.BindingsAnnotation: `{"000000000000000000000a":{"createdAt":"2026-11-10T00:00:00Z"},"000000000000000000000b":{"createdAt":"2026-11-10T00:00:00Z"}}`}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, agents.GroupVersion.WithKind("SessionService"))}}, Status: agents.SandboxStatus{Phase: agents.SandboxFailed}}
	scheme := runtime.NewScheme()
	if err := agents.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent, box).Build()
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), box); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		expectations.ResourceVersionExpectationDelete(box)
		// Fake clients have no informer to retire expectations for extra members.
		var members agents.SandboxList
		if err := c.List(context.Background(), &members); err != nil {
			t.Error(err)
			return
		}
		for i := range members.Items {
			expectations.ResourceVersionExpectationDelete(&members.Items[i])
		}
	})
	return parent, box, c
}

func TestTemplateLabelsDoNotRestrictMemberReads(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			parent, _, c := servingSessionFixture(t)
			if !missing {
				parent.Spec.SandboxTemplateSpec = agents.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"scope": "00000000000000000other"}}}}
			}
			if err := c.Update(t.Context(), parent); err != nil {
				t.Fatal(err)
			}
			backend := NewStore(c, func() bool { return true })
			snapshot, err := backend.ReadSessionServiceSnapshot(t.Context(), servingValue(parent))
			if err != nil || len(snapshot.Members) != 1 {
				t.Fatalf("read visible members: snapshot=%+v err=%v", snapshot, err)
			}
		})
	}
}

func TestSessionServiceMemberIsolation(t *testing.T) {
	for _, mode := range []string{"matching", "other namespace", "missing UID label", "wrong UID label", "missing owner", "non-controller owner", "wrong owner UID", "wrong owner name", "wrong owner kind", "wrong owner API version"} {
		t.Run(mode, func(t *testing.T) {
			parent, box, c := servingSessionFixture(t)
			candidate := box.DeepCopy()
			candidate.Name, candidate.UID, candidate.ResourceVersion = "candidate", "candidate-uid", ""
			switch mode {
			case "other namespace":
				candidate.Namespace = "other"
			case "missing UID label":
				delete(candidate.Labels, sessionbinding.SessionServiceUIDLabel)
			case "wrong UID label":
				candidate.Labels[sessionbinding.SessionServiceUIDLabel] = "other-parent"
			case "missing owner":
				candidate.OwnerReferences = nil
			case "non-controller owner":
				candidate.OwnerReferences[0].Controller = nil
			case "wrong owner UID":
				candidate.OwnerReferences[0].UID = "other-parent"
			case "wrong owner name":
				candidate.OwnerReferences[0].Name = "other-parent"
			case "wrong owner kind":
				candidate.OwnerReferences[0].Kind = "SandboxSet"
			case "wrong owner API version":
				candidate.OwnerReferences[0].APIVersion = "other.example.com/v1alpha1"
			}
			if err := c.Create(t.Context(), candidate); err != nil {
				t.Fatal(err)
			}
			snapshot, err := NewStore(c, func() bool { return true }).ReadSessionServiceSnapshot(t.Context(), servingValue(parent))
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if mode == "matching" {
				want = 2
			}
			if len(snapshot.Members) != want {
				t.Fatalf("visible members=%+v, want %d", snapshot.Members, want)
			}
			for _, member := range snapshot.Members {
				if member.UID != string(box.UID) && (mode != "matching" || member.UID != string(candidate.UID)) {
					t.Fatalf("foreign member passed membership validation: %+v", member)
				}
			}
		})
	}
}

func TestGetSessionServiceByName(t *testing.T) {
	for _, tc := range []struct {
		name, namespace, parentName string
		want                        error
	}{
		{name: "matching namespace and name", namespace: "team", parentName: "serving"},
		{name: "different namespace", namespace: "other", parentName: "serving", want: session.ErrSessionServiceNotFound},
		{name: "different name", namespace: "team", parentName: "other", want: session.ErrSessionServiceNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, _, c := servingSessionFixture(t)
			got, err := NewStore(c, func() bool { return true }).GetSessionService(t.Context(), tc.namespace, tc.parentName)
			if !errors.Is(err, tc.want) {
				t.Fatalf("lookup error=%v want=%v", err, tc.want)
			}
			if err == nil && (got.Namespace != parent.Namespace || got.Name != parent.Name || got.UID != string(parent.UID)) {
				t.Fatalf("incorrect parent identity: %+v", got)
			}
		})
	}
}

func TestGetSessionServiceByUID(t *testing.T) {
	for _, mode := range []string{"matching", "other namespace", "missing", "recreated", "missing index", "duplicate", "wrong UID"} {
		t.Run(mode, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := agents.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			parent := &agents.SessionService{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "serving", UID: "old-uid"}}
			other := parent.DeepCopy()
			other.Namespace, other.UID = "other", "other-uid"
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent, other)
			if mode != "missing index" {
				builder = builder.WithIndex(&agents.SessionService{}, SessionServiceUIDIndex, func(obj client.Object) []string { return []string{string(obj.GetUID())} })
			}
			base := builder.Build()
			uid := "old-uid"
			switch mode {
			case "other namespace":
				uid = "other-uid"
			case "missing":
				uid = "missing-uid"
			case "recreated":
				if err := base.Delete(t.Context(), parent); err != nil {
					t.Fatal(err)
				}
				replacement := parent.DeepCopy()
				replacement.UID, replacement.ResourceVersion = "replacement-uid", ""
				if err := base.Create(t.Context(), replacement); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			c := interceptor.NewClient(base, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				calls++
				options := &client.ListOptions{}
				options.ApplyOptions(opts)
				if options.Namespace != "" || options.FieldSelector == nil || options.FieldSelector.String() != SessionServiceUIDIndex+"="+uid {
					t.Fatalf("lookup must use only UID index across cache scope: %+v", options)
				}
				if mode == "duplicate" {
					list.(*agents.SessionServiceList).Items = []agents.SessionService{*parent, *parent}
					return nil
				}
				if mode == "wrong UID" {
					list.(*agents.SessionServiceList).Items = []agents.SessionService{*other}
					return nil
				}
				return c.List(ctx, list, opts...)
			}})
			got, err := NewStore(c, func() bool { return true }).GetSessionServiceByUID(t.Context(), uid)
			var want error
			switch mode {
			case "missing", "recreated":
				want = session.ErrSessionServiceNotFound
			case "missing index", "duplicate", "wrong UID":
				want = session.ErrSessionServiceUnavailable
			}
			if !errors.Is(err, want) {
				t.Fatalf("lookup error=%v, want=%v", err, want)
			}
			if calls != 1 {
				t.Fatalf("index lookups=%d", calls)
			}
			if err == nil && (got.UID != uid || got.Name != "serving" || (mode == "other namespace" && got.Namespace != "other")) {
				t.Fatalf("wrong identity: %+v", got)
			}
		})
	}
}
