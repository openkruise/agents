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
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agents "github.com/openkruise/agents/api/v1alpha1"
	session "github.com/openkruise/agents/pkg/sessionservice"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

func TestSessionServiceFailedBindingWriteDoesNotBlockSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		committed bool
		want      error
	}{
		{name: "throttled", err: apierrors.NewTooManyRequests("busy", 1), want: session.ErrSessionServiceUnavailable},
		{name: "internal error", err: apierrors.NewInternalError(errors.New("failed")), want: session.ErrSessionServiceWriteUnknown},
		{name: "service unavailable", err: apierrors.NewServiceUnavailable("busy"), want: session.ErrSessionServiceWriteUnknown},
		{name: "timeout", err: apierrors.NewTimeoutError("unknown outcome", 1), want: session.ErrSessionServiceWriteUnknown},
		{name: "transport", err: errors.New("connection reset"), want: session.ErrSessionServiceWriteUnknown},
		{name: "committed response lost", err: errors.New("connection reset"), committed: true, want: session.ErrSessionServiceWriteUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, _, base := servingSessionFixture(t)
			attempts := 0
			c := interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				attempts++
				if attempts == 1 {
					if tc.committed {
						if err := c.Patch(ctx, obj, patch, opts...); err != nil {
							return err
						}
					}
					return tc.err
				}
				return c.Patch(ctx, obj, patch, opts...)
			}})
			backend := newSessionServiceSessions(c, func() bool { return true })
			snapshot, err := backend.ReadSessionServiceSnapshot(t.Context(), servingValue(parent))
			if err != nil {
				t.Fatal(err)
			}
			target := snapshot.Members[0]
			bindings := sessionbinding.Bindings{}
			for id, record := range target.Bindings {
				bindings[id] = record
			}
			const first = "000000000000000000000c"
			bindings[first] = sessionbinding.Record{CreatedAt: time.Now().UTC().Format(time.RFC3339)}
			if err := backend.ReplaceSessionServiceBindings(t.Context(), snapshot, target, bindings); !errors.Is(err, tc.want) {
				t.Fatalf("write error=%v, want %v", err, tc.want)
			}
			fresh, err := backend.ReadSessionServiceSnapshot(t.Context(), snapshot.SessionService)
			if err != nil {
				t.Fatalf("failed write blocked unchanged parent snapshot: %v", err)
			}
			_, found := fresh.Members[0].Bindings[first]
			if found != tc.committed {
				t.Fatalf("observed binding=%v, committed=%v", found, tc.committed)
			}
			if !tc.committed && fresh.Members[0].Version != target.Version {
				t.Fatal("failed write changed member version")
			}
			otherBindings := sessionbinding.Bindings{}
			for id, record := range fresh.Members[0].Bindings {
				otherBindings[id] = record
			}
			otherBindings["000000000000000000000d"] = sessionbinding.Record{CreatedAt: time.Now().UTC().Format(time.RFC3339)}
			if err := backend.ReplaceSessionServiceBindings(t.Context(), fresh, fresh.Members[0], otherBindings); err != nil {
				t.Fatalf("failed write blocked another Session: %v", err)
			}
		})
	}
}

func TestSessionServiceAllocationSnapshotCAS(t *testing.T) {
	for _, change := range []string{"target version", "parent version", "other member version", "no change"} {
		t.Run(change, func(t *testing.T) {
			parent, box, c := servingSessionFixture(t)
			other := box.DeepCopy()
			other.Name = "other"
			other.UID = "other"
			other.ResourceVersion = ""
			other.Annotations[sessionbinding.BindingsAnnotation] = "{}"
			if err := c.Create(t.Context(), other); err != nil {
				t.Fatal(err)
			}
			backend := newSessionServiceSessions(c, func() bool { return true })
			snapshot, err := backend.ReadSessionServiceSnapshot(t.Context(), servingValue(parent))
			if err != nil {
				t.Fatal(err)
			}
			var target session.SessionServiceMember
			for _, member := range snapshot.Members {
				if member.UID == string(box.UID) {
					target = member
				}
			}
			switch change {
			case "target version":
				box.Annotations["example.com/concurrent"] = "yes"
				err = c.Update(t.Context(), box)
			case "parent version":
				parent.Annotations = map[string]string{"example.com/concurrent": "yes"}
				err = c.Update(t.Context(), parent)
			case "other member version":
				other.Annotations["example.com/concurrent"] = "yes"
				err = c.Update(t.Context(), other)
			}
			if err != nil {
				t.Fatal(err)
			}
			bindings := sessionbinding.Bindings{}
			for id, record := range target.Bindings {
				bindings[id] = record
			}
			delete(bindings, "000000000000000000000a")
			err = backend.ReplaceSessionServiceBindings(t.Context(), snapshot, target, bindings)
			if change != "no change" {
				if !errors.Is(err, session.ErrSessionServiceConflict) {
					t.Fatalf("stale snapshot wrote: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var current agents.Sandbox
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &current); err != nil {
				t.Fatal(err)
			}
			records, err := sessionbinding.Decode(current.Annotations)
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 1 || records["000000000000000000000b"] != target.Bindings["000000000000000000000b"] || current.Annotations["example.com/keep"] != "yes" {
				t.Fatal("conditional binding patch lost remaining binding or unrelated annotations")
			}
			if strings.Contains(current.Annotations[sessionbinding.BindingsAnnotation], `"future"`) {
				t.Fatal("conditional binding patch preserved an unknown record field")
			}
			if !reflect.DeepEqual(current.Finalizers, box.Finalizers) {
				t.Fatal("binding write changed member finalizers")
			}
		})
	}
}

func TestSessionServiceAllocationSnapshotRejectsCapturedListAfterObserve(t *testing.T) {
	parent, box, base := servingSessionFixture(t)
	stale := box.DeepCopy()
	lag := false
	c := interceptor.NewClient(base, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if err := c.List(ctx, list, opts...); err != nil {
			return err
		}
		if members, ok := list.(*agents.SandboxList); ok && lag {
			fresh := members.Items[0].DeepCopy()
			members.Items = []agents.Sandbox{*stale.DeepCopy()}
			expectations.ResourceVersionExpectationObserve(fresh)
		}
		return nil
	}})
	backend := newSessionServiceSessions(c, func() bool { return true })
	snapshot, err := backend.ReadSessionServiceSnapshot(t.Context(), servingValue(parent))
	if err != nil {
		t.Fatal(err)
	}
	target := snapshot.Members[0]
	bindings := sessionbinding.Bindings{"000000000000000000000b": target.Bindings["000000000000000000000b"]}
	if err := backend.ReplaceSessionServiceBindings(t.Context(), snapshot, target, bindings); err != nil {
		t.Fatal(err)
	}
	lag = true
	if _, err := backend.ReadSessionServiceSnapshot(t.Context(), snapshot.SessionService); !errors.Is(err, session.ErrSessionServiceUnavailable) {
		t.Fatalf("captured stale snapshot passed compact write watermark after Observe: %v", err)
	}
	lag = false
	fresh, err := backend.ReadSessionServiceSnapshot(t.Context(), snapshot.SessionService)
	if err != nil || len(fresh.Members[0].Bindings) != 1 {
		t.Fatalf("fresh snapshot failed: %+v %v", fresh, err)
	}
}

func TestSessionServiceAllocationSnapshotReadsParentOnce(t *testing.T) {
	for _, operation := range []string{"read", "replace bindings"} {
		t.Run(operation, func(t *testing.T) {
			parent, _, base := servingSessionFixture(t)
			parentReads := 0
			c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*agents.SessionService); ok {
					parentReads++
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			backend := newSessionServiceSessions(c, func() bool { return true })
			snapshot, err := backend.ReadSessionServiceSnapshot(t.Context(), servingValue(parent))
			if err != nil {
				t.Fatal(err)
			}
			if operation == "replace bindings" {
				parentReads = 0
				err = backend.ReplaceSessionServiceBindings(t.Context(), snapshot, snapshot.Members[0], sessionbinding.Bindings{})
				if err != nil {
					t.Fatal(err)
				}
			}
			if parentReads != 1 {
				t.Fatalf("one snapshot read the parent %d times", parentReads)
			}
		})
	}
}

func TestSessionServiceAllocationMemberTransitionWinsBeforeBindingPatch(t *testing.T) {
	for _, tc := range []struct {
		name, timing string
		drain        bool
	}{
		{name: "delete before replacement snapshot", timing: "before replacement snapshot"},
		{name: "delete immediately before conditional patch", timing: "immediately before conditional patch"},
		{name: "drain before replacement snapshot", timing: "before replacement snapshot", drain: true},
		{name: "drain immediately before conditional patch", timing: "immediately before conditional patch", drain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, box, base := servingSessionFixture(t)
			box.Status.Phase = agents.SandboxRunning
			box.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
			box.Finalizers = []string{"test/keep"}
			if err := base.Update(t.Context(), box); err != nil {
				t.Fatal(err)
			}
			originalAnnotations := box.DeepCopy().Annotations
			originalFinalizers := append([]string(nil), box.Finalizers...)
			transitioned := false
			patchAttempts := 0
			transitionMember := func(ctx context.Context) error {
				uid, rv := box.UID, box.ResourceVersion
				if tc.drain {
					annotations := map[string]string{sessionbinding.StateAnnotation: "draining"}
					raw, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": rv, "annotations": annotations}})
					if err != nil {
						return err
					}
					if err := base.Patch(ctx, box, client.RawPatch(types.MergePatchType, raw)); err != nil {
						return err
					}
					originalAnnotations = box.DeepCopy().Annotations
				} else {
					if err := base.Delete(ctx, box, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
						return err
					}
				}
				transitioned = true
				return nil
			}
			c := interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patchAttempts++
				if tc.timing == "immediately before conditional patch" {
					if err := transitionMember(ctx); err != nil {
						return err
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			}})
			backend := newSessionServiceSessions(c, func() bool { return true })
			snapshot, err := backend.ReadSessionServiceSnapshot(t.Context(), servingValue(parent))
			if err != nil {
				t.Fatal(err)
			}
			target := snapshot.Members[0]
			if target.Deleting || !target.Ready || target.Phase != string(agents.SandboxRunning) {
				t.Fatalf("fixture is not bindable: %+v", target)
			}
			bindings := sessionbinding.Bindings{}
			for id, record := range target.Bindings {
				bindings[id] = record
			}
			bindings["00000000000new-session"] = target.Bindings["000000000000000000000a"]
			if tc.timing == "before replacement snapshot" {
				if err := transitionMember(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			err = backend.ReplaceSessionServiceBindings(t.Context(), snapshot, target, bindings)
			if !errors.Is(err, session.ErrSessionServiceConflict) && !errors.Is(err, session.ErrSessionServiceUnavailable) {
				t.Fatalf("member transition accepted stale binding write: %v", err)
			}
			if !transitioned || (tc.timing == "immediately before conditional patch" && patchAttempts != 1) {
				t.Fatalf("transition=%v patch attempts=%d", transitioned, patchAttempts)
			}
			var got agents.Sandbox
			if err := base.Get(t.Context(), client.ObjectKeyFromObject(box), &got); err != nil {
				t.Fatal(err)
			}
			if !tc.drain && got.DeletionTimestamp.IsZero() {
				t.Fatal("Delete did not persist termination")
			}
			if !reflect.DeepEqual(got.Annotations, originalAnnotations) || !reflect.DeepEqual(got.Finalizers, originalFinalizers) {
				t.Fatalf("stale write changed transitioned bindings or finalizers: %+v", got.ObjectMeta)
			}
			records, err := sessionbinding.Decode(got.Annotations)
			if err != nil {
				t.Fatal(err)
			}
			if tc.drain && (got.Annotations[sessionbinding.StateAnnotation] != "draining" || !reflect.DeepEqual(records, target.Bindings)) {
				t.Fatal("state-only drain or stale allocation changed the existing Active bindings")
			}
			if _, exists := records["00000000000new-session"]; exists {
				t.Fatal("new Session survived losing CAS")
			}
		})
	}
}

func TestSessionServiceAllocationBackendLockCancellation(t *testing.T) {
	for _, operation := range []string{"snapshot read", "snapshot write"} {
		t.Run(operation, func(t *testing.T) {
			parent, _, base := servingSessionFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			var patches atomic.Int32
			wrapped := interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if patches.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			}})
			backend := newSessionServiceSessions(wrapped, func() bool { return true })
			serving := servingValue(parent)
			snapshot, err := backend.ReadSessionServiceSnapshot(t.Context(), serving)
			if err != nil {
				t.Fatal(err)
			}
			target := snapshot.Members[0]
			holderCtx, holderCancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer holderCancel()
			closeDone := make(chan error, 1)
			go func() {
				closeDone <- func() error {
					bindings := target.Bindings
					delete(bindings, "000000000000000000000a")
					e := backend.ReplaceSessionServiceBindings(holderCtx, snapshot, target, bindings)
					return e
				}()
			}()
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			select {
			case <-entered:
			case <-holderCtx.Done():
				t.Fatal("Binding write did not acquire shared backend lock")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				var e error
				switch operation {
				case "snapshot read":
					_, e = backend.ReadSessionServiceSnapshot(ctx, serving)
				case "snapshot write":
					bindings := sessionbinding.Bindings{"0000000000000000000new": target.Bindings["000000000000000000000a"]}
					e = backend.ReplaceSessionServiceBindings(ctx, snapshot, target, bindings)
				}
				done <- e
			}()
			returnedWhileHeld := false
			var canceledErr error
			select {
			case canceledErr = <-done:
				returnedWhileHeld = true
			case <-time.After(250 * time.Millisecond):
			}
			once.Do(func() { close(release) })
			if err := <-closeDone; err != nil {
				t.Fatal("holding binding write failed:", err)
			}
			if !returnedWhileHeld {
				canceledErr = <-done
			}
			if !returnedWhileHeld {
				t.Fatalf("%s ignored cancellation until shared lock released: %v", operation, canceledErr)
			}
			if !errors.Is(canceledErr, context.DeadlineExceeded) {
				t.Fatalf("%s cancellation=%v", operation, canceledErr)
			}
			if patches.Load() != 1 {
				t.Fatalf("canceled operation patched after lock release: %d", patches.Load())
			}
			observed, err := backend.ReadSessionServiceSnapshot(t.Context(), serving)
			if err != nil {
				t.Fatal(err)
			}
			records := observed.Members[0].Bindings
			if len(records) != 1 || records["000000000000000000000b"].CreatedAt == "" {
				t.Fatalf("canceled operation changed surviving records: %+v", records)
			}
		})
	}
}

func TestForgetSessionService(t *testing.T) {
	for _, uid := range []string{"deleted-parent", "missing-parent"} {
		t.Run(uid, func(t *testing.T) {
			backend := NewStore(nil, nil)
			backend.memberWrites = map[types.UID]servingMemberWrite{
				"deleted-member":     {sessionServiceUID: "deleted-parent", version: "2"},
				"replacement-member": {sessionServiceUID: "replacement-parent", version: "3"},
			}
			for range 2 {
				if err := backend.ForgetSessionService(t.Context(), uid); err != nil {
					t.Fatal(err)
				}
			}
			_, found := backend.memberWrites["deleted-member"]
			if found != (uid != "deleted-parent") {
				t.Fatalf("deleted member retained=%t", found)
			}
			if backend.memberWrites["replacement-member"].version != "3" {
				t.Fatal("cleanup removed another parent's watermark")
			}
		})
	}
}

func TestForgetSessionServiceWaitsForBindingWrite(t *testing.T) {
	parent, _, base := servingSessionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	committed, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	c := interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if err := c.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
		close(committed)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	backend := NewStore(c, func() bool { return true })
	snapshot, err := backend.ReadSessionServiceSnapshot(ctx, servingValue(parent))
	if err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() {
		written <- backend.ReplaceSessionServiceBindings(ctx, snapshot, snapshot.Members[0], sessionbinding.Bindings{})
	}()
	select {
	case <-committed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := base.Delete(ctx, parent); err != nil {
		t.Fatal(err)
	}
	// Cleanup cannot pass the write's critical section while its response is pending.
	canceled, stop := context.WithCancel(ctx)
	stop()
	if err := backend.ForgetSessionService(canceled, string(parent.UID)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup ignored cancellation: %v", err)
	}
	cleaned := make(chan error, 1)
	go func() { cleaned <- backend.ForgetSessionService(ctx, string(parent.UID)) }()
	once.Do(func() { close(release) })
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if err := <-cleaned; err != nil {
		t.Fatal(err)
	}
	if len(backend.memberWrites) != 0 {
		t.Fatalf("late response restored watermark: %+v", backend.memberWrites)
	}
	if err := backend.ReplaceSessionServiceBindings(ctx, snapshot, snapshot.Members[0], sessionbinding.Bindings{}); !errors.Is(err, session.ErrSessionServiceNotFound) {
		t.Fatalf("deleted parent accepted another write: %v", err)
	}
	if len(backend.memberWrites) != 0 {
		t.Fatal("rejected write restored watermark")
	}
}
