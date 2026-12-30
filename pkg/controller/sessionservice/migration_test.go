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
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agents "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sessionservice/allocator"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/sessionservice/kubernetes"
)

// The normal path completes without waiting for another informer observation.
func TestRebindingCompletesInSingleReconcile(t *testing.T) {
	for _, mode := range []string{"normal", "terminating source"} {
		t.Run(mode, func(t *testing.T) {
			const sid = "000000000000000session"
			parent := serving(2)
			parent.Spec.SessionPolicy.Affinity = "BestEffort"
			source, target := member(parent, "source"), member(parent, "target")
			if mode == "terminating source" {
				now := metav1.Now()
				source.DeletionTimestamp = &now
				source.Finalizers = []string{"test/retain"}
			}
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving}
			var err error
			source.Annotations, err = sessionbinding.Encode(map[string]string{"example.com/keep": "yes"}, sessionbinding.Bindings{sid: record, "00000000000000000other": {CreatedAt: "2026-11-18T09:00:00Z"}})
			if err != nil {
				t.Fatal(err)
			}
			target.Status.Phase = agents.SandboxRunning
			target.Status.PodInfo.PodIP = "10.0.0.2"
			target.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, source, target).Build()
			var list agents.SandboxList
			if err := c.List(t.Context(), &list); err != nil {
				t.Fatal(err)
			}
			changed, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, list.Items), map[string]string{})
			if err != nil || !changed {
				t.Fatalf("changed=%t err=%v", changed, err)
			}
			var current agents.Sandbox
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &current); err != nil {
				t.Fatal(err)
			}
			records, err := sessionbinding.Decode(current.Annotations)
			require.NoError(t, err)
			otherID := "00000000000000000other"
			other := sessionbinding.Record{CreatedAt: "2026-11-18T09:00:00Z"}
			if mode == "terminating source" {
				require.Empty(t, records)
			} else {
				require.Equal(t, sessionbinding.Bindings{otherID: other}, records)
			}
			require.Equal(t, "yes", current.Annotations["example.com/keep"])
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(target), &current); err != nil {
				t.Fatal(err)
			}
			records, err = sessionbinding.Decode(current.Annotations)
			require.NoError(t, err)
			want := sessionbinding.Bindings{sid: {CreatedAt: record.CreatedAt}}
			if mode == "terminating source" {
				want[otherID] = other
			}
			require.Equal(t, want, records)
		})
	}
}

func TestConflictingActiveBindingsIdentifyMembers(t *testing.T) {
	parent := serving(1)
	source, a, b := member(parent, "source"), member(parent, "a"), member(parent, "b")
	const id = "000000000000000000000s"
	for _, box := range []*agents.Sandbox{a, b} {
		readyRetentionMember(box)
	}
	active := sessionbinding.Bindings{id: {CreatedAt: "2026-11-18T10:00:00Z"}}
	m := bindingMigration{parent: parent, source: source, bindings: map[*agents.Sandbox]sessionbinding.Bindings{b: active, a: active}}
	_, _, err := m.selectTarget(id, sessionbinding.Record{Phase: sessionbinding.Moving})
	require.EqualError(t, err, fmt.Sprintf("SessionBindingConflict: session %s has conflicting Active bindings on %s (UID %s) and %s (UID %s)", id, client.ObjectKeyFromObject(a), a.UID, client.ObjectKeyFromObject(b), b.UID))
}

func TestRebindingAdoptsActiveCopy(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		addNew, fullSource, targetConflict bool
		wantWrites                         []string
	}{
		{name: "full source", fullSource: true, wantWrites: []string{"target", "source"}},
		{name: "mixed batch", addNew: true, wantWrites: []string{"source", "target", "source"}},
		{name: "clean active copy to free journal space", addNew: true, fullSource: true, wantWrites: []string{"target", "source", "source", "target", "source"}},
		{name: "target changed before confirmation", fullSource: true, targetConflict: true, wantWrites: []string{"target"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The new record sorts first so a full journal must not hide the recoverable record.
			const newID, activeID = "0000000000000000000001", "0000000000000000000002"
			parent := serving(1)
			source, target := member(parent, "source"), member(parent, "target")
			readyRetentionMember(target)
			moving := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving}
			active := sessionbinding.Record{CreatedAt: moving.CreatedAt}
			sourceRecords := sessionbinding.Bindings{activeID: moving}
			if tc.addNew {
				sourceRecords[newID] = moving
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(map[string]string{sessionbinding.StateAnnotation: stateDraining}, sourceRecords)
			require.NoError(t, err)
			if tc.fullSource {
				const key = "example.com/padding"
				free := sessionbinding.MaxAnnotationBytes - len(key)
				for k, v := range source.Annotations {
					free -= len(k) + len(v)
				}
				source.Annotations[key] = strings.Repeat("x", free)
			}
			target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{activeID: active})
			require.NoError(t, err)
			var writes []string
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(source, target).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					writes = append(writes, obj.GetName())
					if tc.targetConflict && obj.GetName() == target.Name {
						return apierrors.NewConflict(agents.Resource("sandboxes"), target.Name, errors.New("stale target"))
					}
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if obj.GetName() == source.Name {
						records, err := sessionbinding.Decode(obj.GetAnnotations())
						require.NoError(t, err)
						require.Empty(t, records[activeID].TargetSandboxUID)
					}
					return nil
				}}).Build()
			var snapshot agents.SandboxList
			require.NoError(t, c.List(t.Context(), &snapshot))
			_, err = NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, snapshot.Items), map[string]string{})
			require.Equal(t, tc.wantWrites, writes)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
			remaining, decodeErr := sessionbinding.Decode(source.Annotations)
			require.NoError(t, decodeErr)
			if tc.targetConflict {
				require.True(t, apierrors.IsConflict(err))
				require.Equal(t, sourceRecords, remaining)
				return
			}
			require.NoError(t, err)
			require.Empty(t, remaining)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
			got, err := sessionbinding.Decode(target.Annotations)
			require.NoError(t, err)
			want := sessionbinding.Bindings{activeID: active}
			if tc.addNew {
				want[newID] = active
			}
			require.Equal(t, want, got)
		})
	}
}

func TestRebindingUnknownWriteRecovery(t *testing.T) {
	for _, loseAt := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("lost patch %d", loseAt), func(t *testing.T) {
			const sid = "000000000000000session"
			parent := serving(2)
			source, target := member(parent, "source"), member(parent, "target")
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{sid: record})
			if err != nil {
				t.Fatal(err)
			}
			target.Status.Phase = agents.SandboxRunning
			target.Status.PodInfo.PodIP = "10.0.0.2"
			target.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
			patches := 0
			lost := false
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, source, target).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if patches == loseAt {
					lost = true
					return context.DeadlineExceeded
				}
				return nil
			}}).Build()
			for range 8 {
				var list agents.SandboxList
				if err := c.List(t.Context(), &list); err != nil {
					t.Fatal(err)
				}
				_, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, list.Items), map[string]string{})
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			}
			if !lost {
				t.Fatal("write result loss was not injected")
			}
			var current agents.Sandbox
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &current); err != nil {
				t.Fatal(err)
			}
			records, err := sessionbinding.Decode(current.Annotations)
			if err != nil || len(records) != 0 {
				t.Fatalf("source=%+v %v", records, err)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(target), &current); err != nil {
				t.Fatal(err)
			}
			records, err = sessionbinding.Decode(current.Annotations)
			if err != nil || records[sid].CreatedAt != record.CreatedAt || records[sid].Phase != "" {
				t.Fatalf("target=%+v %v", records, err)
			}
		})
	}
}

func TestRebindingBatches(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sessions      int
		targets       int
		limit         int32
		prefill       int
		budgetSide    string
		wantBatches   []int
		wantRemaining int
		wantLoads     []int
	}{
		{name: "single target", sessions: 512, targets: 1, limit: 512, wantBatches: []int{512}},
		{name: "one target can take all", sessions: 129, targets: 2, limit: 512, wantBatches: []int{129}, wantLoads: []int{129, 0}},
		{name: "spill to next occupied target", sessions: 95, targets: 2, limit: 100, prefill: 25, wantBatches: []int{75, 20}, wantLoads: []int{100, 45}},
		{name: "insufficient combined capacity", sessions: 85, targets: 2, limit: 100, prefill: 60, wantBatches: []int{40, 40}, wantRemaining: 5, wantLoads: []int{100, 100}},
		{name: "one free slot", sessions: 65, targets: 1, limit: 65, prefill: 64, wantBatches: []int{1}, wantRemaining: 64},
		{name: "source journal byte budget", sessions: 2, targets: 1, limit: 512, budgetSide: "source", wantBatches: []int{1, 1}},
		{name: "target byte budget", sessions: 10, targets: 1, limit: 512, budgetSide: "target", wantBatches: []int{1}, wantRemaining: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := serving(int32(tc.targets + 1))
			parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &tc.limit
			source := member(parent, "source")
			const createdAt = "2026-11-18T10:00:00Z"
			records := sessionbinding.Bindings{}
			for i := range tc.sessions {
				records[fmt.Sprintf("%022d", i)] = sessionbinding.Record{CreatedAt: createdAt, Phase: sessionbinding.Moving}
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, records)
			require.NoError(t, err)
			objects := []client.Object{source}
			loads := map[string]int{}
			for i := range tc.targets {
				target := member(parent, fmt.Sprintf("target-%d", i))
				readyRetentionMember(target)
				records := sessionbinding.Bindings{}
				for j := range tc.prefill {
					records[fmt.Sprintf("x%010d%011d", i, j)] = sessionbinding.Record{CreatedAt: createdAt}
				}
				target.Annotations, err = sessionbinding.Encode(nil, records)
				require.NoError(t, err)
				objects = append(objects, target)
				loads[target.Name] = tc.prefill
			}
			if tc.budgetSide != "" {
				box := source
				record := sessionbinding.Record{CreatedAt: createdAt, Phase: sessionbinding.Moving, TargetSandboxUID: string(objects[1].GetUID())}
				if tc.budgetSide == "target" {
					box = objects[1].(*agents.Sandbox)
					record = sessionbinding.Record{CreatedAt: createdAt}
				}
				trial, err := sessionbinding.Decode(box.Annotations)
				require.NoError(t, err)
				trial[fmt.Sprintf("%022d", 0)] = record
				annotations, err := sessionbinding.Encode(nil, trial)
				require.NoError(t, err)
				const paddingKey = "example.com/padding"
				padding := sessionbinding.MaxAnnotationBytes - len(paddingKey)
				for key, value := range annotations {
					padding -= len(key) + len(value)
				}
				box.Annotations[paddingKey] = strings.Repeat("x", padding)
			}
			var batches []int
			patches := 0
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					patches++
					if obj.GetName() != source.Name {
						records, err := sessionbinding.Decode(obj.GetAnnotations())
						require.NoError(t, err)
						batches = append(batches, len(records)-loads[obj.GetName()])
						loads[obj.GetName()] = len(records)
					}
					return nil
				}}).Build()
			var snapshot agents.SandboxList
			require.NoError(t, c.List(t.Context(), &snapshot))
			before := snapshot.DeepCopy()
			changed, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, snapshot.Items), map[string]string{})
			require.NoError(t, err)
			require.True(t, changed)

			require.Equal(t, before, &snapshot, "migration must not mutate the caller's snapshot")
			require.Equal(t, tc.wantBatches, batches)
			require.Equal(t, 3*len(tc.wantBatches), patches, "each batch needs one source intent, target write and source cleanup")
			require.NoError(t, c.List(t.Context(), &snapshot))
			owners := map[string]string{}
			for _, box := range snapshot.Items {
				records, err := sessionbinding.Decode(box.Annotations)
				require.NoError(t, err)
				if box.Name == source.Name {
					require.Len(t, records, tc.wantRemaining)
				}
				for id, record := range records {
					require.NotContains(t, owners, id, "successful batches must leave one binding per session")
					owners[id] = box.Name
					require.Equal(t, createdAt, record.CreatedAt)
					if box.Name == source.Name {
						require.Equal(t, sessionbinding.Moving, record.Phase)
					} else {
						require.Empty(t, record.Phase)
					}
				}
			}
			require.Len(t, owners, tc.sessions+tc.prefill*tc.targets)
			for i, want := range tc.wantLoads {
				require.Equal(t, want, loads[fmt.Sprintf("target-%d", i)])
			}
		})
	}
}

func TestRetiringBindingsFitSourceJournal(t *testing.T) {
	for _, initiallyReady := range []bool{true, false} {
		t.Run(fmt.Sprintf("target initially Ready=%t", initiallyReady), func(t *testing.T) {
			parent := serving(1)
			source, target := member(parent, "source"), member(parent, "target")
			source.UID = "00000000-0000-4000-8000-000000000001"
			target.UID = "00000000-0000-4000-8000-000000000002"
			bindings := sessionbinding.Bindings{}
			for i := range 8 {
				bindings[fmt.Sprintf("%022d", i)] = sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z"}
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(map[string]string{sessionbinding.StateAnnotation: stateDraining}, bindings)
			require.NoError(t, err)
			const key = "example.com/padding"
			padding := sessionbinding.MaxAnnotationBytes - len(key) - 100
			for k, v := range source.Annotations {
				padding -= len(k) + len(v)
			}
			source.Annotations[key] = strings.Repeat("x", padding)
			if initiallyReady {
				readyRetentionMember(target)
			}
			c := indexedClientBuilder(testScheme(t)).WithObjects(parent, source, target).Build()
			r := NewReconciler(c)
			step := func() {
				t.Helper()
				var members agents.SandboxList
				require.NoError(t, c.List(t.Context(), &members))
				_, _, err := r.reconcileSessions(t.Context(), parent, members.Items, &parent.Status)
				require.NoError(t, err)
			}
			if !initiallyReady {
				step()
				step()
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
				readyRetentionMember(target)
				require.NoError(t, c.Update(t.Context(), target))
			}
			step()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
			remaining, err := sessionbinding.Decode(source.Annotations)
			require.NoError(t, err)
			require.Empty(t, remaining)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
			migrated, err := sessionbinding.Decode(target.Annotations)
			require.NoError(t, err)
			require.Equal(t, bindings, migrated)
		})
	}
}

func TestRebindingSourcesShareTargetView(t *testing.T) {
	for _, tc := range []struct {
		name          string
		wantTarget    int
		wantRemaining [2]int
		wantCalls     int
	}{
		{name: "shared target", wantTarget: 128, wantCalls: 2},
		{name: "capacity exhausted", wantTarget: 100, wantRemaining: [2]int{0, 28}, wantCalls: 2},
		{name: "external allocation conflict", wantTarget: 1, wantRemaining: [2]int{64, 64}, wantCalls: 1},
		{name: "unknown committed", wantTarget: 64, wantRemaining: [2]int{64, 64}, wantCalls: 1},
		{name: "unknown uncommitted", wantRemaining: [2]int{64, 64}, wantCalls: 1},
		{name: "cleanup conflict", wantTarget: 128, wantRemaining: [2]int{64, 0}, wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := serving(5)
			limit := int32(256)
			if tc.name == "capacity exhausted" {
				limit = 100
			}
			parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &limit
			target, independent := member(parent, "target"), member(parent, "independent")
			readyRetentionMember(target)
			readyRetentionMember(independent)
			sources := []*agents.Sandbox{member(parent, "a-source"), member(parent, "b-source"), member(parent, "z-source")}
			const createdAt = "2026-11-18T10:00:00Z"
			objects := []client.Object{target}
			if tc.name == "capacity exhausted" {
				sources = sources[:2]
			} else {
				objects = append(objects, independent)
			}
			for i, source := range sources {
				destination, count := target, 64
				if i == 2 {
					destination, count = independent, 1
				}
				records := sessionbinding.Bindings{}
				for j := range count {
					records[fmt.Sprintf("%022d", i*1000+j)] = sessionbinding.Record{CreatedAt: createdAt, Phase: sessionbinding.Moving, TargetSandboxUID: string(destination.UID)}
				}
				var err error
				source.Annotations, err = sessionbinding.Encode(nil, records)
				require.NoError(t, err)
				objects = append(objects, source)
			}
			injected, targetWritten, calls := false, false, 0
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if obj.GetName() == target.Name {
						calls++
						if !injected {
							switch tc.name {
							case "external allocation conflict":
								injected = true
								var current agents.Sandbox
								require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(target), &current))
								var err error
								current.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{
									"0000000000000000009999": {CreatedAt: createdAt},
								})
								require.NoError(t, err)
								require.NoError(t, c.Update(ctx, &current))
							case "unknown committed", "unknown uncommitted":
								injected = true
								if tc.name == "unknown committed" {
									require.NoError(t, c.Patch(ctx, obj, patch, opts...))
								}
								return context.DeadlineExceeded
							}
						}
					}
					if tc.name == "cleanup conflict" && !injected && targetWritten && obj.GetName() == sources[0].Name {
						injected = true
						return apierrors.NewConflict(agents.Resource("sandboxes"), obj.GetName(), errors.New("concurrent source write"))
					}
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					targetWritten = targetWritten || obj.GetName() == target.Name
					return nil
				}}).Build()
			var snapshot agents.SandboxList
			require.NoError(t, c.List(t.Context(), &snapshot))
			changed, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, snapshot.Items), map[string]string{})
			switch tc.name {
			case "external allocation conflict", "cleanup conflict":
				require.True(t, apierrors.IsConflict(err), "expected conflict, got %v", err)
			case "unknown committed", "unknown uncommitted":
				require.ErrorIs(t, err, context.DeadlineExceeded)
			default:
				require.NoError(t, err)
			}
			require.True(t, changed)

			require.Equal(t, tc.wantCalls, calls, "a failed target snapshot must not be written by another source")
			for i, source := range sources {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
				records, err := sessionbinding.Decode(source.Annotations)
				require.NoError(t, err)
				want := 0
				if i < 2 {
					want = tc.wantRemaining[i]
				}
				require.Len(t, records, want, "source %s", source.Name)
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
			records, decodeErr := sessionbinding.Decode(target.Annotations)
			require.NoError(t, decodeErr)
			require.Len(t, records, tc.wantTarget)
			if tc.name != "capacity exhausted" {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(independent), independent))
				records, decodeErr = sessionbinding.Decode(independent.Annotations)
				require.NoError(t, decodeErr)
				require.Len(t, records, 1, "an unrelated source must complete despite another member's error")
			}

			// A fresh observation resumes uncertain batches at their recorded targets.
			require.NoError(t, c.List(t.Context(), &snapshot))
			_, err = NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, snapshot.Items), map[string]string{})
			require.NoError(t, err)
			for i, source := range sources[:2] {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
				records, err := sessionbinding.Decode(source.Annotations)
				require.NoError(t, err)
				want := 0
				if tc.name == "capacity exhausted" && i == 1 {
					want = 28
				}
				require.Len(t, records, want)
			}
		})
	}
}

func TestRebindingTargetOrder(t *testing.T) {
	// Target a is on the old revision. Targets b and (when present) c are updated.
	steady := func(parent *agents.SessionService, _, _ *agents.Sandbox) {
		parent.Status.CurrentRevision = parent.Status.UpdateRevision
	}
	for _, tc := range []struct {
		name           string
		bindings       []int
		byteFullTarget string
		setup          func(parent *agents.SessionService, old, updated *agents.Sandbox)
		wantTargets    []string
	}{
		{name: "more free slots first", bindings: []int{2, 5}, setup: steady, wantTargets: []string{"a"}},
		{name: "emptiest target has no annotation space", bindings: []int{0, 1}, setup: steady, byteFullTarget: "a", wantTargets: []string{"b"}},
		{name: "equal free slots ordered by UID", bindings: []int{0, 0}, setup: steady, wantTargets: []string{"a"}},
		{name: "retain source when targets fill", bindings: []int{6, 5}, setup: steady, wantTargets: []string{"b", "source"}},
		{name: "updated target created last", bindings: []int{2, 5}, wantTargets: []string{"b"}},
		{name: "updated target created first", bindings: []int{2, 5}, wantTargets: []string{"b"},
			setup: func(_ *agents.SessionService, old, updated *agents.Sandbox) {
				old.CreationTimestamp, updated.CreationTimestamp = updated.CreationTimestamp, old.CreationTimestamp
			}},
		{name: "updated targets by load", bindings: []int{0, 5, 4}, wantTargets: []string{"c"}},
		{name: "updated targets by UID", bindings: []int{0, 4, 4}, wantTargets: []string{"c"},
			setup: func(_ *agents.SessionService, _, updated *agents.Sandbox) { updated.UID = "z-uid" }},
		{name: "next updated target has annotation space", bindings: []int{0, 1, 2}, byteFullTarget: "b", wantTargets: []string{"c"}},
		{name: "updated target lacks annotation space", bindings: []int{2, 1}, byteFullTarget: "b", wantTargets: []string{"a"}},
		{name: "last updated slot then old target", bindings: []int{2, 5}, wantTargets: []string{"b", "a"}},
		{name: "all targets full during rollout", bindings: []int{6, 6}, wantTargets: []string{"source"}},
		{name: "updated target not ready", bindings: []int{2, 0}, wantTargets: []string{"a"},
			setup: func(_ *agents.SessionService, _, updated *agents.Sandbox) { updated.Status.Conditions = nil }},
		{name: "updated target draining", bindings: []int{2, 0}, wantTargets: []string{"a"},
			setup: func(_ *agents.SessionService, _, updated *agents.Sandbox) {
				updated.Annotations[sessionbinding.StateAnnotation] = stateDraining
			}},
		{name: "missing member revision", bindings: []int{2, 5}, wantTargets: []string{"b"},
			setup: func(_ *agents.SessionService, old, _ *agents.Sandbox) {
				delete(old.Labels, sessionbinding.SessionServiceRevisionLabel)
			}},
		{name: "missing current revision", bindings: []int{2, 5}, wantTargets: []string{"a"},
			setup: func(parent *agents.SessionService, _, _ *agents.Sandbox) { parent.Status.CurrentRevision = "" }},
		{name: "missing update revision", bindings: []int{2, 5}, wantTargets: []string{"a"},
			setup: func(parent *agents.SessionService, _, updated *agents.Sandbox) {
				parent.Status.UpdateRevision = ""
				delete(updated.Labels, sessionbinding.SessionServiceRevisionLabel)
			}},
		{name: "template changed before revision status", bindings: []int{2, 5}, wantTargets: []string{"a"},
			setup: func(parent *agents.SessionService, _, _ *agents.Sandbox) {
				parent.Spec.Template.Spec.Containers[0].Image = "app:v3"
				parent.Status.ObservedGeneration = parent.Generation
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := serving(2)
			limit := int32(6)
			parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &limit
			source := member(parent, "source")
			old := member(parent, "a")
			parent.Status.CurrentRevision = old.Labels[sessionbinding.SessionServiceRevisionLabel]
			parent.Spec.Template.Spec.Containers[0].Image = "app:v2"
			updated := member(parent, "b")
			parent.Status.UpdateRevision = updated.Labels[sessionbinding.SessionServiceRevisionLabel]
			old.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			updated.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			targets := []*agents.Sandbox{old, updated}
			if len(tc.bindings) == 3 {
				targets = append(targets, member(parent, "c"))
			}
			const createdAt = "2026-11-18T10:00:00Z"
			records := sessionbinding.Bindings{}
			for i := range tc.wantTargets {
				records[fmt.Sprintf("%022d", i)] = sessionbinding.Record{CreatedAt: createdAt}
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(map[string]string{sessionbinding.StateAnnotation: stateDraining}, records)
			require.NoError(t, err)
			objects := []client.Object{source}
			wantBindings := map[string]sessionbinding.Bindings{source.Name: {}}
			for i, target := range targets {
				objects = append(objects, target)
				readyRetentionMember(target)
				records := sessionbinding.Bindings{}
				for j := range tc.bindings[i] {
					records[fmt.Sprintf("%s%021d", target.Name, j)] = sessionbinding.Record{CreatedAt: createdAt}
				}
				target.Annotations, err = sessionbinding.Encode(nil, records)
				require.NoError(t, err)
				wantBindings[target.Name] = records
				if target.Name == tc.byteFullTarget {
					const key = "example.com/padding"
					free := sessionbinding.MaxAnnotationBytes - len(key) - len(sessionbinding.BindingsAnnotation) - len(target.Annotations[sessionbinding.BindingsAnnotation])
					target.Annotations[key] = strings.Repeat("x", free)
				}
			}
			if tc.setup != nil {
				tc.setup(parent, old, updated)
			}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()
			var snapshot agents.SandboxList
			require.NoError(t, c.List(t.Context(), &snapshot))
			_, changed, err := NewReconciler(c).reconcileSessions(t.Context(), parent, snapshot.Items, &parent.Status)
			require.NoError(t, err)
			require.True(t, changed)
			require.NoError(t, c.List(t.Context(), &snapshot))
			for i, wantTarget := range tc.wantTargets {
				record := sessionbinding.Record{CreatedAt: createdAt}
				if wantTarget == source.Name {
					record.Phase = sessionbinding.Moving
				}
				wantBindings[wantTarget][fmt.Sprintf("%022d", i)] = record
			}
			for _, box := range snapshot.Items {
				records, err := sessionbinding.Decode(box.Annotations)
				require.NoError(t, err)
				require.Equal(t, wantBindings[box.Name], records, "bindings on %s", box.Name)
				delete(wantBindings, box.Name)
			}
			require.Empty(t, wantBindings)
		})
	}
}

func TestRebindingTargetFailure(t *testing.T) {
	for _, mode := range []string{"full", "storage full", "stale full", "stale available", "parent limit lowered", "missing", "recreated", "foreign target", "unready", "paused", "expired", "already bound full", "already bound unready", "already bound paused", "already bound deleting", "already bound starts deleting", "already bound terminal", "draining", "already bound deleting no alternative", "deleting", "unrelated duplicate", "no alternative", "preferred available"} {
		t.Run(mode, func(t *testing.T) {
			const sid = "000000000000000session"
			parent := serving(3)
			limit := int32(1)
			parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &limit
			source, target := member(parent, "source"), member(parent, "target")
			// A valid journal target or Active copy wins even when a newer member is available.
			parent.Status.CurrentRevision = target.Labels[sessionbinding.SessionServiceRevisionLabel]
			parent.Spec.Template.Spec.Containers[0].Image = "app:v2"
			next := member(parent, "next")
			parent.Status.UpdateRevision = next.Labels[sessionbinding.SessionServiceRevisionLabel]
			for _, box := range []*agents.Sandbox{target, next} {
				box.Status.Phase = agents.SandboxRunning
				box.Status.PodInfo.PodIP = "10.0.0.2"
				box.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
			}
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving, TargetSandboxUID: string(target.UID)}
			if mode == "recreated" {
				target.UID = "replacement-uid"
			}
			if mode == "foreign target" {
				target.OwnerReferences[0].UID = "another-parent"
			}
			if mode == "paused" {
				target.Spec.Paused = true
			}
			if mode == "expired" {
				timestamp := metav1.NewTime(time.Now().Add(-time.Hour))
				target.Spec.ShutdownTime = &timestamp
			}
			if mode == "storage full" {
				limit = 2
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{sid: record})
			if err != nil {
				t.Fatal(err)
			}
			targetRecords := sessionbinding.Bindings{"00000000000000000other": {CreatedAt: record.CreatedAt}}
			if strings.HasPrefix(mode, "already bound") {
				targetRecords = sessionbinding.Bindings{sid: {CreatedAt: record.CreatedAt}}
			}
			if mode == "unready" || mode == "already bound unready" {
				target.Status.Conditions = nil
			}
			if mode == "already bound paused" {
				target.Spec.Paused = true
			}
			if mode == "already bound terminal" {
				target.Status.Phase = agents.SandboxFailed
			}
			if mode == "already bound deleting" || mode == "already bound deleting no alternative" || mode == "deleting" {
				timestamp := metav1.Now()
				target.DeletionTimestamp = &timestamp
				target.Finalizers = []string{"test/retain"}
			}
			if mode == "unready" || mode == "stale available" || mode == "preferred available" || mode == "deleting" || mode == "draining" {
				targetRecords = sessionbinding.Bindings{}
			}
			target.Annotations, err = sessionbinding.Encode(nil, targetRecords)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "draining" {
				target.Annotations[sessionbinding.StateAnnotation] = stateDraining
			}
			if mode == "storage full" {
				size := 0
				for key, value := range target.Annotations {
					size += len(key) + len(value)
				}
				const paddingKey = "example.com/padding"
				target.Annotations[paddingKey] = strings.Repeat("x", sessionbinding.MaxAnnotationBytes-size-len(paddingKey)-40)
			}
			if mode == "unrelated duplicate" {
				next.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{sid: {CreatedAt: record.CreatedAt}})
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "no alternative" || mode == "already bound deleting no alternative" {
				next.Status.Conditions = nil
			}
			objects := []client.Object{parent, source, next}
			if mode != "missing" {
				objects = append(objects, target)
			}
			if mode == "already bound starts deleting" {
				target.Finalizers = append(target.Finalizers, "test/retain")
			}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if mode == "already bound starts deleting" && obj.GetName() == target.Name {
						if err := c.Delete(ctx, obj); err != nil {
							return err
						}
						return c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
					}
					return nil
				},
			}).Build()
			var list agents.SandboxList
			if err := c.List(t.Context(), &list); err != nil {
				t.Fatal(err)
			}
			if mode == "stale full" || mode == "stale available" {
				var current agents.Sandbox
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(target), &current); err != nil {
					t.Fatal(err)
				}
				records := sessionbinding.Bindings{}
				if mode == "stale available" {
					records[sid] = sessionbinding.Record{CreatedAt: record.CreatedAt}
				}
				current.Annotations, err = sessionbinding.Encode(nil, records)
				if err != nil {
					t.Fatal(err)
				}
				if err := c.Update(t.Context(), &current); err != nil {
					t.Fatal(err)
				}
			}
			changed, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, list.Items), map[string]string{})
			if mode == "stale available" {
				require.True(t, apierrors.IsConflict(err), "stale target must return a conflict: %v", err)
			} else if err != nil {
				t.Fatal(err)
			}
			var current agents.Sandbox
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &current); err != nil {
				t.Fatal(err)
			}
			records, err := sessionbinding.Decode(current.Annotations)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "stale available", "already bound starts deleting":
				if !changed || records[sid] != record {
					t.Fatalf("conflicting write changed migration target: %+v", records)
				}
			case "no alternative", "already bound deleting no alternative":
				// A deleting target also starts retiring its own Active copy.
				require.Equal(t, mode == "already bound deleting no alternative", changed)
				if records[sid] != record {
					t.Fatalf("no alternative lost hint: %+v", records)
				}
			default:
				if !changed || len(records) != 0 {
					t.Fatalf("source not cleaned after recovery: %+v", records)
				}
				chosen := next
				if strings.HasPrefix(mode, "already bound") && mode != "already bound deleting" && mode != "already bound terminal" || mode == "preferred available" {
					chosen = target
				}
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(chosen), &current); err != nil {
					t.Fatal(err)
				}
				active, err := sessionbinding.Decode(current.Annotations)
				if err != nil || active[sid].CreatedAt != record.CreatedAt || active[sid].Phase != "" {
					t.Fatalf("recovery target=%+v err=%v", active, err)
				}
				if mode == "deleting" || mode == "draining" {
					if err := c.Get(t.Context(), client.ObjectKeyFromObject(target), &current); err != nil {
						t.Fatal(err)
					}
					records, err := sessionbinding.Decode(current.Annotations)
					if err != nil || len(records) != 0 {
						t.Fatalf("retiring target accepted binding: %+v err=%v", records, err)
					}
				}
			}
		})
	}
}

func TestRebindingBatchProgress(t *testing.T) {
	for _, mode := range []string{"success", "conflict", "error"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(4)
			var objects []client.Object
			for i := 0; i < 2; i++ {
				source := member(parent, fmt.Sprintf("source-%d", i))
				target := member(parent, fmt.Sprintf("target-%d", i))
				// Distinct sessions avoid a duplicate binding across independent tasks.
				id := fmt.Sprintf("%021d%d", 0, i)
				record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving, TargetSandboxUID: string(target.UID)}
				var err error
				source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
				if err != nil {
					t.Fatal(err)
				}
				target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: {CreatedAt: record.CreatedAt}})
				if err != nil {
					t.Fatal(err)
				}
				objects = append(objects, source, target)
			}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetName() == "source-0" {
					if mode == "conflict" {
						return apierrors.NewConflict(agents.GroupVersion.WithResource("sandboxs").GroupResource(), obj.GetName(), errors.New("concurrent write"))
					}
					if mode == "error" {
						return errors.New("patch failed")
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			}}).Build()
			var snapshot agents.SandboxList
			if err := c.List(t.Context(), &snapshot); err != nil {
				t.Fatal(err)
			}
			changed, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, snapshot.Items), map[string]string{})
			if !changed {
				t.Fatalf("lost batch progress: changed=%v err=%v", changed, err)
			}
			if (err != nil) != (mode != "success") {
				t.Fatalf("unexpected batch error: %v", err)
			}
			for i := 0; i < 2; i++ {
				var source agents.Sandbox
				if err := c.Get(t.Context(), client.ObjectKey{Namespace: parent.Namespace, Name: fmt.Sprintf("source-%d", i)}, &source); err != nil {
					t.Fatal(err)
				}
				records, err := sessionbinding.Decode(source.Annotations)
				if err != nil {
					t.Fatal(err)
				}
				want := 0
				if i == 0 && mode != "success" {
					want = 1
				}
				if len(records) != want {
					t.Fatalf("source %d: got %d bindings, want %d", i, len(records), want)
				}
			}
		})
	}
}

func TestRebindingSkipsInvalidMemberBindings(t *testing.T) {
	for _, mode := range []string{"migration", "duplicate repair"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(3)
			const id = "000000000000000session"
			source, target, broken := member(parent, "source"), member(parent, "target"), member(parent, "broken")
			for _, box := range []*agents.Sandbox{target, broken} {
				box.Status.Phase = agents.SandboxRunning
				box.Status.PodInfo.PodIP = "10.0.0.2"
				box.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			}
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z"}
			if mode == "migration" {
				record.Phase, record.TargetSandboxUID = sessionbinding.Moving, string(target.UID)
			} else {
				var err error
				target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
				if err != nil {
					t.Fatal(err)
				}
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			if err != nil {
				t.Fatal(err)
			}
			broken.Annotations = map[string]string{sessionbinding.BindingsAnnotation: "invalid"}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(source, target, broken).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if obj.GetName() == broken.Name {
						t.Fatal("corrupt binding member was used as a target or overwritten")
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			var list agents.SandboxList
			if err := c.List(t.Context(), &list); err != nil {
				t.Fatal(err)
			}
			r := NewReconciler(c)
			var progressed bool
			if mode == "duplicate repair" {
				progressed, err = r.reconcileDuplicateBindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, list.Items))
			} else {
				progressed, err = r.reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, list.Items), map[string]string{})
			}
			if err != nil || !progressed {
				t.Fatalf("healthy bindings blocked: progress=%v err=%v", progressed, err)
			}
			for _, box := range []*agents.Sandbox{source, target, broken} {
				var current agents.Sandbox
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &current); err != nil {
					t.Fatal(err)
				}
				if box == broken {
					if current.Annotations[sessionbinding.BindingsAnnotation] != "invalid" {
						t.Fatal("corrupt annotation was reset")
					}
					continue
				}
				records, err := sessionbinding.Decode(current.Annotations)
				if err != nil || (box == target && (records[id].Phase != "" || records[id].CreatedAt != record.CreatedAt)) || box == source && len(records) != 0 {
					t.Fatalf("%s bindings=%v err=%v", box.Name, records, err)
				}
			}
		})
	}
}

func TestExpiredMigrationDoesNotAdvance(t *testing.T) {
	parent := serving(2)
	parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
	source, target := member(parent, "source"), member(parent, "target")
	target.Status.Phase = agents.SandboxRunning
	target.Status.PodInfo.PodIP = "10.0.0.2"
	target.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{"000000000000000session": {CreatedAt: time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339), Phase: sessionbinding.Moving, TargetSandboxUID: string(target.UID)}})
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, source, target).Build()
	var snapshot agents.SandboxList
	if err := c.List(t.Context(), &snapshot); err != nil {
		t.Fatal(err)
	}
	changed, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, snapshot.Items), map[string]string{})
	if err != nil || changed {
		t.Fatalf("expired migration advanced: changed=%v err=%v", changed, err)
	}
	var current agents.Sandbox
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(target), &current); err != nil {
		t.Fatal(err)
	}
	records, err := sessionbinding.Decode(current.Annotations)
	if err != nil || len(records) != 0 {
		t.Fatalf("expired target written: %v %v", records, err)
	}
}

func TestRebindingSingleReconcile(t *testing.T) {
	for _, mode := range []string{"same source", "same source shared target", "shared target", "independent sources", "partial error", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(4)
			limit := int32(1)
			if mode == "same source shared target" || mode == "shared target" {
				limit = 2
			}
			parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &limit
			var objects []client.Object
			var sources []*agents.Sandbox
			for i := 0; i < 2; i++ {
				source := member(parent, fmt.Sprintf("source-%d", i))
				if strings.HasPrefix(mode, "same source") && i == 1 {
					source = sources[0]
				}
				records, err := sessionbinding.Decode(source.Annotations)
				if err != nil {
					t.Fatal(err)
				}
				if records == nil {
					records = sessionbinding.Bindings{}
				}
				record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving}
				if mode == "independent sources" {
					record.TargetSandboxUID = fmt.Sprintf("target-%d-uid", i)
				}
				records[fmt.Sprintf("%022d", i)] = record
				source.Annotations, err = sessionbinding.Encode(source.Annotations, records)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(mode, "same source") || i == 0 {
					sources = append(sources, source)
				}
				target := member(parent, fmt.Sprintf("target-%d", i))
				target.Status.Phase = agents.SandboxRunning
				target.Status.PodInfo.PodIP = "10.0.0.2"
				target.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
				if (mode != "shared target" && mode != "same source shared target") || i == 0 {
					objects = append(objects, target)
				}
			}
			for _, source := range sources {
				objects = append(objects, source)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if strings.HasPrefix(obj.GetName(), "target-") && mode == "partial error" {
					return errors.New("target write rejected")
				}

				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				// Model admission changing more than the RV in the successful response.
				if strings.HasPrefix(mode, "same source") && strings.HasPrefix(obj.GetName(), "source-") {
					obj.SetAnnotations(maps.Clone(obj.GetAnnotations()))
					obj.GetAnnotations()["example.com/admitted"] = "retained"
					return c.Update(ctx, obj)
				}
				return nil
			}}).Build()

			var list agents.SandboxList
			if err := c.List(t.Context(), &list); err != nil {
				t.Fatal(err)
			}
			changed, err := NewReconciler(c).reconcileRebindings(ctx, parent, collectOwnedBindings(ctx, parent, list.Items), map[string]string{})
			if changed != (mode != "canceled") || (err != nil) != (mode == "partial error" || mode == "canceled") {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			if err := c.List(t.Context(), &list); err != nil {
				t.Fatal(err)
			}
			active, moving := 0, 0
			for _, box := range list.Items {
				if strings.HasPrefix(mode, "same source") && strings.HasPrefix(box.Name, "source-") && box.Annotations["example.com/admitted"] != "retained" {
					t.Fatal("lost complete patch response")
				}
				records, err := sessionbinding.Decode(box.Annotations)
				if err != nil {
					t.Fatal(err)
				}
				for _, record := range records {
					if record.Phase == sessionbinding.Moving {
						moving++
					} else {
						active++
					}
				}
			}
			wantActive, wantMoving := 2, 0
			if mode == "partial error" || mode == "canceled" {
				wantActive, wantMoving = 0, 2
			}
			if active != wantActive || moving != wantMoving {
				t.Fatalf("active=%d moving=%d, want %d/%d", active, moving, wantActive, wantMoving)
			}
		})
	}
}

func TestRebindingCancellationStopsFurtherBatches(t *testing.T) {
	parent := serving(3)
	limit := int32(80)
	parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &limit
	source, target := member(parent, "source"), member(parent, "target-0")
	second := member(parent, "target-1")
	readyRetentionMember(target)
	readyRetentionMember(second)
	records := sessionbinding.Bindings{}
	for i := range 129 {
		records[fmt.Sprintf("%022d", i)] = sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving}
	}
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, records)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	targetWrites := 0
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(source, target, second).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := c.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if obj.GetName() != source.Name {
				targetWrites++
				cancel()
			}
			return nil
		}}).Build()
	var snapshot agents.SandboxList
	require.NoError(t, c.List(t.Context(), &snapshot))
	changed, err := NewReconciler(c).reconcileRebindings(ctx, parent, collectOwnedBindings(ctx, parent, snapshot.Items), map[string]string{})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, changed)

	require.Equal(t, 1, targetWrites)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
	records, err = sessionbinding.Decode(source.Annotations)
	require.NoError(t, err)
	require.Len(t, records, 129, "cancellation must retain every source record")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
	records, err = sessionbinding.Decode(target.Annotations)
	require.NoError(t, err)
	require.Len(t, records, int(limit), "only the first batch may reach the target")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(second), second))
	records, err = sessionbinding.Decode(second.Annotations)
	require.NoError(t, err)
	require.Empty(t, records)
}

func TestRebindingRepairsLateActiveWrite(t *testing.T) {
	for _, mode := range []string{"late write", "reverse snapshot", "stale loser", "stale winner", "lost cleanup response", "deleting lower UID", "terminal lower UID", "unready lower UID", "winner deleting in response"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(3)
			const id = "000000000000000session"
			winner, loser := member(parent, "a-winner"), member(parent, "z-loser")
			for i, box := range []*agents.Sandbox{winner, loser} {
				var err error
				box.Annotations, err = sessionbinding.Encode(map[string]string{"example.com/keep": "yes"}, sessionbinding.Bindings{id: {CreatedAt: "2026-11-18T10:00:00Z"}, fmt.Sprintf("%022d", i+1): {CreatedAt: "2026-11-18T10:00:00Z"}})
				if err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasSuffix(mode, "lower UID") {
				loser.Status.Phase = agents.SandboxRunning
				loser.Status.PodInfo.PodIP = "10.0.0.2"
				loser.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
				switch mode {
				case "deleting lower UID":
					now := metav1.Now()
					winner.DeletionTimestamp = &now
					winner.Finalizers = []string{"test/retain"}
				case "terminal lower UID":
					winner.Status.Phase = agents.SandboxFailed
				}
				winner, loser = loser, winner
			}
			if mode == "winner deleting in response" {
				winner.Finalizers = []string{"test/retain"}
			}
			// The source has already been cleaned. A late old-target write now
			// leaves two Active copies, so repair cannot depend on Moving records.
			lost := false
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(winner, loser).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if mode == "winner deleting in response" && obj.GetName() == winner.Name {
					if err := c.Delete(ctx, obj); err != nil {
						return err
					}
					return c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
				}
				if mode == "lost cleanup response" && obj.GetName() == loser.Name && !lost {
					lost = true
					return context.DeadlineExceeded
				}
				return nil
			}}).Build()
			var list agents.SandboxList
			if err := c.List(t.Context(), &list); err != nil {
				t.Fatal(err)
			}
			if mode == "reverse snapshot" {
				slices.Reverse(list.Items)
			}
			if mode == "stale loser" || mode == "stale winner" {
				box := loser.DeepCopy()
				if mode == "stale winner" {
					box = winner.DeepCopy()
				}
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), box); err != nil {
					t.Fatal(err)
				}
				box.Annotations["example.com/concurrent"] = "keep"
				if err := c.Update(t.Context(), box); err != nil {
					t.Fatal(err)
				}
			}
			pending, err := NewReconciler(c).reconcileDuplicateBindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, list.Items))
			if !pending || (err != nil) != (mode == "lost cleanup response" || mode == "stale loser" || mode == "stale winner") {
				t.Fatalf("pending=%v err=%v", pending, err)
			}
			var current agents.Sandbox
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(winner), &current); err != nil {
				t.Fatal(err)
			}
			records, err := sessionbinding.Decode(current.Annotations)
			if err != nil || len(records) != 2 {
				t.Fatalf("winner changed: %v %v", records, err)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(loser), &current); err != nil {
				t.Fatal(err)
			}
			records, err = sessionbinding.Decode(current.Annotations)
			if err != nil || current.Annotations["example.com/keep"] != "yes" {
				t.Fatal("loser unrelated state lost")
			}
			_, exists := records[id]
			if exists != (mode == "stale loser" || mode == "stale winner" || mode == "winner deleting in response") {
				t.Fatalf("loser=%v", records)
			}
		})
	}
}

func TestRebindingRetargetLateWriteAfterSourceCleanup(t *testing.T) {
	parent := serving(3)
	const id = "000000000000000session"
	source, oldTarget, newTarget := member(parent, "source"), member(parent, "a-old"), member(parent, "z-new")
	record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving, TargetSandboxUID: string(oldTarget.UID)}
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
	if err != nil {
		t.Fatal(err)
	}
	newTarget.Status.Phase = agents.SandboxRunning
	newTarget.Status.PodInfo.PodIP = "10.0.0.2"
	newTarget.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(source, oldTarget, newTarget).Build()
	var list agents.SandboxList
	if err := c.List(t.Context(), &list); err != nil {
		t.Fatal(err)
	}
	if changed, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, list.Items), map[string]string{}); err != nil || !changed {
		t.Fatalf("migration=%v %v", changed, err)
	}
	var current agents.Sandbox
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &current); err != nil {
		t.Fatal(err)
	}
	records, err := sessionbinding.Decode(current.Annotations)
	if err != nil || len(records) != 0 {
		t.Fatalf("source not cleaned before late write: %v %v", records, err)
	}
	// A delayed write from an earlier decision appears only after source cleanup.
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(oldTarget), &current); err != nil {
		t.Fatal(err)
	}
	current.Annotations, err = sessionbinding.Encode(current.Annotations, sessionbinding.Bindings{id: {CreatedAt: record.CreatedAt}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Update(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
	if err := c.List(t.Context(), &list); err != nil {
		t.Fatal(err)
	}
	if pending, err := NewReconciler(c).reconcileDuplicateBindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, list.Items)); err != nil || !pending {
		t.Fatalf("repair pending=%v err=%v", pending, err)
	}
	for _, box := range []*agents.Sandbox{source, oldTarget, newTarget} {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &current); err != nil {
			t.Fatal(err)
		}
		records, err := sessionbinding.Decode(current.Annotations)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if box == newTarget {
			want = 1
		}
		if len(records) != want {
			t.Fatalf("%s bindings=%v", box.Name, records)
		}
	}
}

func TestReconcileDuplicateBindingsByAffinity(t *testing.T) {
	for _, tc := range []struct {
		affinity string
		phase    agents.SandboxPhase
	}{
		{bestEffortAffinity, agents.SandboxFailed},
		{strictAffinity, agents.SandboxFailed},
		{bestEffortAffinity, agents.SandboxRunning},
		{strictAffinity, agents.SandboxRunning},
	} {
		t.Run(tc.affinity+"/"+string(tc.phase), func(t *testing.T) {
			parent := serving(2)
			const id = "000000000000000session"
			boxes := []*agents.Sandbox{member(parent, "a-old"), member(parent, "b-old")}
			objects := []client.Object{parent}
			for _, box := range boxes {
				box.Status.Phase = tc.phase
				if tc.phase == agents.SandboxRunning {
					readyRetentionMember(box)
				}
				var err error
				box.Annotations, err = sessionbinding.Encode(map[string]string{"example.com/keep": "yes"}, sessionbinding.Bindings{id: {CreatedAt: "2026-11-18T10:00:00Z"}})
				if err != nil {
					t.Fatal(err)
				}
				objects = append(objects, box)
			}
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(objects...).Build()
			// BestEffort can leave late Active copies before switching to Strict.
			parent.Spec.SessionPolicy.Affinity = tc.affinity
			require.NoError(t, c.Update(t.Context(), parent))
			r := NewReconciler(c)
			for round := 0; round < 2; round++ {
				reconcile(t, r, parent)
			}
			for i, box := range boxes {
				var current agents.Sandbox
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &current); err != nil {
					t.Fatal(err)
				}
				records, err := sessionbinding.Decode(current.Annotations)
				if err != nil || len(records) != 1-i || current.Annotations["example.com/keep"] != "yes" {
					t.Fatalf("%s bindings=%v err=%v", box.Name, records, err)
				}
				if i == 0 && records[id].Phase != "" {
					t.Fatal("duplicate repair must not initiate migration")
				}
			}
			if tc.phase == agents.SandboxRunning {
				store := kubernetes.NewStore(c, func() bool { return true })
				admitted, err := store.GetSessionService(t.Context(), parent.Namespace, parent.Name)
				require.NoError(t, err)
				route, err := allocator.New(store).Resolve(t.Context(), admitted, id)
				require.NoError(t, err, "duplicate repair must restore routing under either affinity")
				require.Equal(t, boxes[0].Name, route.Name)
			}
		})
	}
}

func TestRebindingDuplicateSessionsShareMembers(t *testing.T) {
	for _, duplicates := range []bool{true, false} {
		name := "duplicates"
		if !duplicates {
			name = "no duplicates"
		}
		t.Run(name, func(t *testing.T) {
			parent := serving(3)
			winner, loser, unrelated := member(parent, "a-winner"), member(parent, "z-loser"), member(parent, "unrelated")
			const first = "0000000000000000000001"
			const second = "0000000000000000000002"
			const unique = "0000000000000000000003"
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z"}
			var err error
			winner.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{first: record, second: record})
			require.NoError(t, err)
			loserRecords := sessionbinding.Bindings{unique: record}
			if duplicates {
				loserRecords[first], loserRecords[second] = record, record
			}
			loser.Annotations, err = sessionbinding.Encode(map[string]string{"example.com/keep": "yes"}, loserRecords)
			require.NoError(t, err)
			unrelated.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{"0000000000000000000004": record})
			require.NoError(t, err)
			patches := map[string]int{}
			lastVersion := map[string]string{winner.Name: winner.ResourceVersion, loser.Name: loser.ResourceVersion}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(winner, loser, unrelated).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					require.True(t, duplicates, "a legal snapshot without duplicates must perform no writes")
					require.NotEqual(t, unrelated.Name, obj.GetName(), "unique-only members must not participate in repair")
					data, err := patch.Data(obj)
					require.NoError(t, err)
					var payload struct {
						Metadata struct {
							ResourceVersion string `json:"resourceVersion"`
						} `json:"metadata"`
					}
					require.NoError(t, json.Unmarshal(data, &payload))
					require.Equal(t, lastVersion[obj.GetName()], payload.Metadata.ResourceVersion, "sessions sharing a member must reuse the latest confirmed RV")
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					lastVersion[obj.GetName()] = obj.GetResourceVersion()
					patches[obj.GetName()]++
					return nil
				}}).Build()
			var snapshot agents.SandboxList
			require.NoError(t, c.List(t.Context(), &snapshot))
			before := snapshot.DeepCopy()
			pending, err := NewReconciler(c).reconcileDuplicateBindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, snapshot.Items))
			require.NoError(t, err)
			require.Equal(t, duplicates, pending)
			require.Equal(t, before, &snapshot, "repair must never mutate the outer read-only member snapshot")
			if duplicates {
				require.Equal(t, map[string]int{winner.Name: 2, loser.Name: 2}, patches, "both duplicate sessions must reuse each participant's private view")
			} else {
				require.Empty(t, patches)
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(loser), loser))
			remaining, err := sessionbinding.Decode(loser.Annotations)
			require.NoError(t, err)
			require.Equal(t, sessionbinding.Bindings{unique: record}, remaining)
			require.Equal(t, "yes", loser.Annotations["example.com/keep"])
		})
	}
}

func TestRebindingMultipleMovingSourcesConverge(t *testing.T) {
	for _, mode := range []string{"different hints", "missing hints", "no alternative", "late active"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(4)
			const id = "000000000000000session"
			a, b, target := member(parent, "a-source"), member(parent, "b-source"), member(parent, "target")
			for i, source := range []*agents.Sandbox{a, b} {
				// Both journals are otherwise eligible members: neither may be
				// selected as a destination or overwritten by the other source.
				source.Status.Phase = agents.SandboxRunning
				source.Status.PodInfo.PodIP = "10.0.0.3"
				source.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
				record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving}
				if mode == "different hints" {
					record.TargetSandboxUID = []string{string(b.UID), "missing-target"}[i]
				}
				var err error
				source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
				if err != nil {
					t.Fatal(err)
				}
			}
			target.Status.Phase = agents.SandboxRunning
			target.Status.PodInfo.PodIP = "10.0.0.2"
			target.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
			if mode == "no alternative" {
				target.Status.Conditions = nil
			}
			if mode == "late active" {
				var err error
				target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: {CreatedAt: "2026-11-18T10:00:00Z"}})
				if err != nil {
					t.Fatal(err)
				}
			}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(a, b, target).Build()
			for round := range 5 {
				var snapshot agents.SandboxList
				if err := c.List(t.Context(), &snapshot); err != nil {
					t.Fatal(err)
				}
				if _, err := NewReconciler(c).reconcileRebindings(t.Context(), parent, collectOwnedBindings(t.Context(), parent, snapshot.Items), map[string]string{}); err != nil && !apierrors.IsConflict(err) {
					t.Fatal(err)
				}
				if round == 0 && mode != "late active" {
					var current agents.Sandbox
					if err := c.Get(t.Context(), client.ObjectKeyFromObject(b), &current); err != nil {
						t.Fatal(err)
					}
					records, err := sessionbinding.Decode(current.Annotations)
					if record, exists := records[id]; err != nil || exists && record.Phase != sessionbinding.Moving {
						t.Fatalf("noncanonical journal overwritten: %v %v", records, err)
					}
				}
			}
			var snapshot agents.SandboxList
			if err := c.List(t.Context(), &snapshot); err != nil {
				t.Fatal(err)
			}
			active, moving := 0, 0
			for _, box := range snapshot.Items {
				records, err := sessionbinding.Decode(box.Annotations)
				if err != nil {
					t.Fatal(err)
				}
				if record, ok := records[id]; ok {
					if record.Phase == "" {
						active++
					} else {
						moving++
					}
				}
			}
			wantActive, wantMoving := 1, 0
			if mode == "no alternative" {
				wantActive, wantMoving = 0, 2
			}
			if active != wantActive || moving != wantMoving {
				t.Fatalf("active=%d moving=%d, want %d/%d", active, moving, wantActive, wantMoving)
			}
		})
	}
}

func TestRebindingCleanupResult(t *testing.T) {
	for _, mode := range []string{"source gone", "cleanup conflict", "cleanup unknown", "target not found"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(2)
			source, target := member(parent, "source"), member(parent, "target")
			const first = "0000000000000000000001"
			const second = "0000000000000000000002"
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z", Phase: sessionbinding.Moving}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{first: record, second: record})
			if err != nil {
				t.Fatal(err)
			}
			target.Status.Phase = agents.SandboxRunning
			target.Status.PodInfo.PodIP = "10.0.0.2"
			target.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
			targetWritten, targetCalls := false, 0
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(source, target).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetName() == target.Name {
					targetCalls++
					if mode == "target not found" {
						return apierrors.NewNotFound(agents.GroupVersion.WithResource("sandboxes").GroupResource(), target.Name)
					}
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					targetWritten = true
					if mode == "source gone" {
						var current agents.Sandbox
						if err := c.Get(ctx, client.ObjectKeyFromObject(source), &current); err != nil {
							return err
						}
						current.Finalizers = nil
						if err := c.Update(ctx, &current); err != nil {
							return err
						}
						return c.Delete(ctx, &current)
					}
					return nil
				}
				if targetWritten {
					if mode == "cleanup conflict" {
						return apierrors.NewConflict(agents.GroupVersion.WithResource("sandboxes").GroupResource(), source.Name, errors.New("concurrent write"))
					}
					if mode == "cleanup unknown" {
						return context.DeadlineExceeded
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			}}).Build()
			var snapshot agents.SandboxList
			if err := c.List(t.Context(), &snapshot); err != nil {
				t.Fatal(err)
			}
			bindings := collectOwnedBindings(t.Context(), parent, snapshot.Items)
			sources := movingSources(bindings)
			if len(sources) != 1 {
				t.Fatalf("sources=%v", sources)
			}
			changed, err := NewReconciler(c).reconcileSourceBindings(t.Context(), parent, sources[0], bindings, make(map[*agents.Sandbox]bool), map[string]string{}, "")
			if !changed || targetCalls != 1 {
				t.Fatalf("changed=%v target calls=%d err=%v", changed, targetCalls, err)
			}
			var current agents.Sandbox
			if getErr := c.Get(t.Context(), client.ObjectKeyFromObject(target), &current); getErr != nil {
				t.Fatal(getErr)
			}
			records, decodeErr := sessionbinding.Decode(current.Annotations)
			if decodeErr != nil {
				t.Fatal(decodeErr)
			}
			if mode == "target not found" {
				if len(records) != 0 {
					t.Fatalf("failed target unexpectedly bound: %v", records)
				}
			} else {
				require.Equal(t, sessionbinding.Bindings{
					first: {CreatedAt: record.CreatedAt}, second: {CreatedAt: record.CreatedAt},
				}, records, "the whole confirmed batch must remain on the target")
			}
			switch mode {
			case "source gone":
				if err != nil {
					t.Fatal(err)
				}
			case "cleanup conflict":
				if !apierrors.IsConflict(err) {
					t.Fatalf("lost conflict: %v", err)
				}
			case "cleanup unknown":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("lost unknown outcome: %v", err)
				}
			case "target not found":
				if !apierrors.IsNotFound(err) {
					t.Fatalf("target failure hidden: %v", err)
				}
			}
		})
	}
}

func TestBindingPatchProgress(t *testing.T) {
	for _, mode := range []string{"success", "rejected", "invalid response"} {
		t.Run(mode, func(t *testing.T) {
			source := member(serving(1), "source")
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(source).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if mode == "rejected" {
						return apierrors.NewConflict(agents.Resource("sandboxes"), obj.GetName(), errors.New("stale snapshot"))
					}
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if mode == "invalid response" {
						obj.SetAnnotations(map[string]string{sessionbinding.BindingsAnnotation: "invalid"})
					}
					return nil
				},
			}).Build()
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), source); err != nil {
				t.Fatal(err)
			}
			records := sessionbinding.Bindings{"000000000000000session": {CreatedAt: "2026-11-18T10:00:00Z"}}
			migration := bindingMigration{reconciler: NewReconciler(c), source: source, bindings: map[*agents.Sandbox]sessionbinding.Bindings{source: {}}, staleMembers: make(map[*agents.Sandbox]bool)}
			err := migration.patchAndObserve(t.Context(), source, records)
			wantPatched := mode != "rejected"
			if (err != nil) != (mode != "success") || migration.changed != wantPatched || migration.staleMembers[source] != (mode != "success") {
				t.Fatalf("changed=%t stale=%t err=%v", migration.changed, migration.staleMembers[source], err)
			}
			if mode == "success" && !reflect.DeepEqual(migration.bindings[source], records) {
				t.Fatalf("view=%v", migration.bindings[source])
			}
			if mode == "invalid response" {
				require.Equal(t, sessionbinding.Bindings{}, migration.bindings[source], "invalid responses must preserve the last decoded binding view")
			}
		})
	}
}

func TestConfirmedTargetCompletesMigrationAfterBecomingNotReady(t *testing.T) {
	for _, state := range []string{"deleting", "draining"} {
		t.Run(state, func(t *testing.T) {
			parent := serving(1)
			source, target := member(parent, "source"), member(parent, "target")
			readyRetentionMember(source)
			readyRetentionMember(target)
			const id = "000000000000000000000s"
			const createdAt = "2026-11-18T10:00:00Z"
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: {
				CreatedAt: createdAt, Phase: sessionbinding.Moving, TargetSandboxUID: string(target.UID),
			}})
			require.NoError(t, err)
			target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: {CreatedAt: createdAt}})
			require.NoError(t, err)
			if state == "deleting" {
				now := metav1.Now()
				source.DeletionTimestamp = &now
			} else {
				source.Annotations[sessionbinding.StateAnnotation] = stateDraining
			}
			target.Status.Conditions = nil
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent, source, target).Build()

			for range 3 {
				reconcile(t, NewReconciler(c), parent)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{}); !apierrors.IsNotFound(err) {
				t.Fatalf("confirmed NotReady target did not release source: %v", err)
			}
		})
	}
}

func TestDeletingMemberUnknownTargetWriteRetainsFinalizer(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "unknown write without commit"
		if committed {
			name = "committed response lost"
		}
		t.Run(name, func(t *testing.T) {
			parent := serving(1)
			source, target := member(parent, "source"), member(parent, "target")
			readyRetentionMember(target)
			now := metav1.Now()
			source.DeletionTimestamp = &now
			const id = "000000000000000000000s"
			record := sessionbinding.Record{CreatedAt: time.Now().UTC().Format(time.RFC3339)}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			require.NoError(t, err)
			base := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent, source, target).Build()
			unknown := true
			c := interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if unknown && obj.GetName() == target.Name {
					if committed {
						if err := underlying.Patch(ctx, obj, patch, opts...); err != nil {
							return err
						}
					}
					return context.DeadlineExceeded
				}
				return underlying.Patch(ctx, obj, patch, opts...)
			}})
			r := NewReconciler(c)
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Zero(t, result.RequeueAfter)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			blocked := meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked")
			require.NotNil(t, blocked)
			require.Contains(t, blocked.Message, context.DeadlineExceeded.Error())
			var retained agents.Sandbox
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(source), &retained))
			records, err := sessionbinding.Decode(retained.Annotations)
			require.NoError(t, err)
			require.Equal(t, sessionbinding.Moving, records[id].Phase)
			require.True(t, hasSessionRetention(&retained))
			unknown = false
			r = NewReconciler(c)
			for range 4 {
				reconcile(t, r, parent)
			}
			require.True(t, apierrors.IsNotFound(base.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{})))
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(target), target))
			records, err = sessionbinding.Decode(target.Annotations)
			require.NoError(t, err)
			require.Equal(t, record, records[id])
		})
	}
}
