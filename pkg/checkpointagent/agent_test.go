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

package checkpointagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

const (
	testNodeName    = "node-a"
	testOtherNode   = "node-b"
	testRuntimeCls  = "kata-checkpoint"
	testCheckpointA = "cp-checkpoint-uid-1"
	testPodSandboxA = "sbx-1"
	// testArtifact is a file a dump left in the checkpoint directory.
	testArtifact = "manifest.json"
)

// fakeRuntime stands in for the node's container runtime. It ignores the CRI
// filters and returns canned objects, so the requests it records are the only
// place the filter contents can be asserted.
type fakeRuntime struct {
	sandboxes  []*runtimeapi.PodSandbox
	containers []*runtimeapi.Container

	listSandboxErr    error
	listContainersErr error
	checkpointErr     error
	checkpointWrite   func(string) error

	sandboxReqs    []*runtimeapi.ListPodSandboxRequest
	containerReqs  []*runtimeapi.ListContainersRequest
	checkpointReqs []*runtimeapi.CheckpointPodRequest
}

func (f *fakeRuntime) ListPodSandbox(_ context.Context, in *runtimeapi.ListPodSandboxRequest, _ ...grpc.CallOption) (*runtimeapi.ListPodSandboxResponse, error) {
	f.sandboxReqs = append(f.sandboxReqs, in)
	if f.listSandboxErr != nil {
		return nil, f.listSandboxErr
	}
	return &runtimeapi.ListPodSandboxResponse{Items: f.sandboxes}, nil
}

func (f *fakeRuntime) ListContainers(_ context.Context, in *runtimeapi.ListContainersRequest, _ ...grpc.CallOption) (*runtimeapi.ListContainersResponse, error) {
	f.containerReqs = append(f.containerReqs, in)
	if f.listContainersErr != nil {
		return nil, f.listContainersErr
	}
	return &runtimeapi.ListContainersResponse{Containers: f.containers}, nil
}

func (f *fakeRuntime) CheckpointPod(_ context.Context, in *runtimeapi.CheckpointPodRequest, _ ...grpc.CallOption) (*runtimeapi.CheckpointPodResponse, error) {
	f.checkpointReqs = append(f.checkpointReqs, in)
	if f.checkpointErr != nil {
		return nil, f.checkpointErr
	}
	if f.checkpointWrite != nil {
		if err := f.checkpointWrite(in.OutputPath); err != nil {
			return nil, err
		}
	}
	return &runtimeapi.CheckpointPodResponse{}, nil
}

// readyRuntime is a runtime holding one ready sandbox with two running
// containers: "main" from the sandbox template and "agent-runtime" injected at
// pod creation.
func readyRuntime() *fakeRuntime {
	return &fakeRuntime{
		sandboxes: []*runtimeapi.PodSandbox{
			{Id: testPodSandboxA, State: runtimeapi.PodSandboxState_SANDBOX_READY},
		},
		containers: []*runtimeapi.Container{
			{Id: "ctr-main", PodSandboxId: testPodSandboxA, Metadata: &runtimeapi.ContainerMetadata{Name: "main"}},
			{Id: "ctr-runtime", PodSandboxId: testPodSandboxA, Metadata: &runtimeapi.ContainerMetadata{Name: "agent-runtime"}},
		},
	}
}

func agentTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add client-go scheme: %v", err)
	}
	if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add agents scheme: %v", err)
	}
	return scheme
}

// newAgentTestSandbox declares only the "main" container, so a pod carrying
// "agent-runtime" as well produces a non-empty pod template delta.
func newAgentTestSandbox() *agentsv1alpha1.Sandbox {
	return &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "sandbox-uid-1"},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "main", Image: "nginx:1.21"}},
					},
				},
			},
		},
	}
}

func newAgentTestPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "pod-uid-1"},
		Spec: corev1.PodSpec{
			NodeName:         testNodeName,
			RuntimeClassName: ptr.To(testRuntimeCls),
			Containers: []corev1.Container{
				{Name: "main", Image: "nginx:1.21"},
				{Name: "agent-runtime", Image: "agent-runtime:v1"},
			},
		},
	}
}

func newAgentTestCheckpoint(contents ...string) *agentsv1alpha1.Checkpoint {
	return &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-checkpoint",
			Namespace: "default",
			UID:       "checkpoint-uid-1",
		},
		Spec: agentsv1alpha1.CheckpointSpec{
			SandboxName:        ptr.To("test-sandbox"),
			PersistentContents: contents,
		},
	}
}

// localSource is the status location an agent publishes when it claims a
// checkpoint for node.
func localSource(node, path string) *agentsv1alpha1.CheckpointSource {
	return &agentsv1alpha1.CheckpointSource{
		Type:  agentsv1alpha1.CheckpointSourceTypeLocal,
		Local: &agentsv1alpha1.LocalCheckpointSource{NodeName: node, Path: path},
	}
}

func TestReconcile(t *testing.T) {
	scheme := agentTestScheme(t)

	// creating returns a checkpoint already claimed by node, which is the
	// state executeCheckpoint starts from.
	creating := func(node string) *agentsv1alpha1.Checkpoint {
		cp := newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory)
		cp.Finalizers = []string{agentsv1alpha1.CheckpointFinalizer}
		cp.Status.Phase = agentsv1alpha1.CheckpointCreating
		cp.Status.CheckpointId = testCheckpointA
		cp.Status.CheckpointLocation = localSource(node, filepath.Join("/does-not-matter", testCheckpointA))
		return cp
	}

	tests := []struct {
		name string
		cp   *agentsv1alpha1.Checkpoint
		// podOnNode controls whether the target pod exists in the cache; the
		// cache is restricted to this node, so absent means "not ours".
		podOnNode bool
		// mutatePod adjusts the pod before it is seeded.
		mutatePod func(*corev1.Pod)
		// sandboxMissing drops the owning Sandbox, which must not fail a
		// completed dump.
		sandboxMissing bool
		// allRuntimeClasses leaves Options.RuntimeClasses empty, making every
		// pod on the node eligible.
		allRuntimeClasses bool
		// seedDir pre-creates the checkpoint directory holding an artifact,
		// standing in for what a previous dump wrote. Whenever the directory
		// is expected to exist afterwards, the artifact must have survived.
		seedDir bool
		// rememberedDump seeds the outcome of a dump this process already
		// ran, which is the state a stale reconcile finds.
		rememberedDump *dumpOutcome
		// rootIsFile replaces the checkpoint root with a regular file, which is
		// what a misconfigured host path mount looks like to the agent.
		rootIsFile bool
		runtime    *fakeRuntime

		wantErr             bool
		wantPhase           agentsv1alpha1.CheckpointPhase
		wantLocationNode    string
		wantCheckpointID    string
		wantFinalizer       bool
		wantDeltaRecorded   bool
		wantCheckpointCalls int
		wantDirExists       bool
		// wantRemembered expects the dump outcome to still be remembered,
		// which holds until a terminal or deleting Checkpoint is observed.
		wantRemembered bool
		// wantGone expects the checkpoint object itself to be collected, which
		// only happens once the last finalizer is released.
		wantGone bool
	}{
		{
			name:      "pod is not on this node, nothing is claimed",
			cp:        newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory),
			podOnNode: false,
			runtime:   readyRuntime(),
			wantPhase: "",
		},
		{
			name:      "checkpoint without a target is not claimed",
			cp:        &agentsv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "test-checkpoint", Namespace: "default", UID: "checkpoint-uid-1"}},
			podOnNode: true,
			runtime:   readyRuntime(),
			wantPhase: "",
		},
		{
			name:      "pod runtime class is not checkpointable",
			cp:        newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory),
			podOnNode: true,
			mutatePod: func(pod *corev1.Pod) { pod.Spec.RuntimeClassName = ptr.To("runc") },
			runtime:   readyRuntime(),
			wantPhase: "",
		},
		{
			name:      "pod without a runtime class is not checkpointable when classes are restricted",
			cp:        newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory),
			podOnNode: true,
			mutatePod: func(pod *corev1.Pod) { pod.Spec.RuntimeClassName = nil },
			runtime:   readyRuntime(),
			wantPhase: "",
		},
		{
			name:              "empty runtime class list makes every pod eligible",
			cp:                newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory),
			podOnNode:         true,
			mutatePod:         func(pod *corev1.Pod) { pod.Spec.RuntimeClassName = nil },
			allRuntimeClasses: true,
			runtime:           readyRuntime(),
			wantPhase:         agentsv1alpha1.CheckpointCreating,
			wantLocationNode:  testNodeName,
			wantCheckpointID:  testCheckpointA,
		},
		{
			name:             "fresh checkpoint is claimed with a node-local location",
			cp:               newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory),
			podOnNode:        true,
			runtime:          readyRuntime(),
			wantPhase:        agentsv1alpha1.CheckpointCreating,
			wantLocationNode: testNodeName,
			wantCheckpointID: testCheckpointA,
			// Claiming publishes the destination before dumping anything.
			wantCheckpointCalls: 0,
			wantDirExists:       false,
		},
		{
			name: "pod-info-only checkpoint succeeds without dumping",
			cp: func() *agentsv1alpha1.Checkpoint {
				return newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentPodInfo)
			}(),
			podOnNode:         true,
			runtime:           readyRuntime(),
			wantPhase:         agentsv1alpha1.CheckpointSucceeded,
			wantDeltaRecorded: true,
			// No artifacts, so no finalizer is taken and no directory exists.
			wantFinalizer: false,
			wantDirExists: false,
		},
		{
			name:                "claimed checkpoint is dumped and recorded",
			cp:                  creating(testNodeName),
			podOnNode:           true,
			runtime:             readyRuntime(),
			wantPhase:           agentsv1alpha1.CheckpointSucceeded,
			wantCheckpointID:    testCheckpointA,
			wantLocationNode:    testNodeName,
			wantFinalizer:       true,
			wantDeltaRecorded:   true,
			wantCheckpointCalls: 1,
			wantDirExists:       true,
			wantRemembered:      true,
		},
		{
			// The first execution is the one that takes the finalizer, so it is
			// also the one whose terminal status update has to survive the
			// resource version the finalizer patch bumped.
			name: "first execution takes the finalizer and still records the outcome",
			cp: func() *agentsv1alpha1.Checkpoint {
				cp := creating(testNodeName)
				cp.Finalizers = nil
				return cp
			}(),
			podOnNode:           true,
			runtime:             readyRuntime(),
			wantPhase:           agentsv1alpha1.CheckpointSucceeded,
			wantCheckpointID:    testCheckpointA,
			wantLocationNode:    testNodeName,
			wantFinalizer:       true,
			wantDeltaRecorded:   true,
			wantCheckpointCalls: 1,
			wantDirExists:       true,
			wantRemembered:      true,
		},
		{
			name:                "dump succeeds even when the sandbox is already gone",
			cp:                  creating(testNodeName),
			podOnNode:           true,
			sandboxMissing:      true,
			runtime:             readyRuntime(),
			wantPhase:           agentsv1alpha1.CheckpointSucceeded,
			wantCheckpointID:    testCheckpointA,
			wantLocationNode:    testNodeName,
			wantFinalizer:       true,
			wantDeltaRecorded:   false,
			wantCheckpointCalls: 1,
			wantDirExists:       true,
			wantRemembered:      true,
		},
		{
			// The success update raced the next reconcile, which still reads
			// Creating after the sandbox pause already stopped the pod. The
			// artifacts must survive and the success be recorded again.
			name:                "dump already run in this process is recorded, not repeated",
			cp:                  creating(testNodeName),
			podOnNode:           false,
			seedDir:             true,
			rememberedDump:      &dumpOutcome{},
			runtime:             readyRuntime(),
			wantPhase:           agentsv1alpha1.CheckpointSucceeded,
			wantCheckpointID:    testCheckpointA,
			wantLocationNode:    testNodeName,
			wantFinalizer:       true,
			wantCheckpointCalls: 0,
			wantDirExists:       true,
			wantRemembered:      true,
		},
		{
			name:                "dump that already failed in this process is recorded, not repeated",
			cp:                  creating(testNodeName),
			podOnNode:           true,
			rememberedDump:      &dumpOutcome{err: errors.New("CheckpointPod failed: boom")},
			runtime:             readyRuntime(),
			wantPhase:           agentsv1alpha1.CheckpointFailed,
			wantCheckpointID:    testCheckpointA,
			wantLocationNode:    testNodeName,
			wantFinalizer:       true,
			wantCheckpointCalls: 0,
			wantRemembered:      true,
		},
		{
			name:                "dump fails when the target pod left the node",
			cp:                  creating(testNodeName),
			podOnNode:           false,
			runtime:             readyRuntime(),
			wantPhase:           agentsv1alpha1.CheckpointFailed,
			wantLocationNode:    testNodeName,
			wantCheckpointID:    testCheckpointA,
			wantFinalizer:       true,
			wantCheckpointCalls: 0,
		},
		{
			name:      "dump fails when the runtime has no ready sandbox",
			cp:        creating(testNodeName),
			podOnNode: true,
			runtime:   &fakeRuntime{},
			wantPhase: agentsv1alpha1.CheckpointFailed,
			// The directory is created before the runtime is queried and is
			// only reclaimed when the dump itself fails.
			wantDirExists:       true,
			wantLocationNode:    testNodeName,
			wantCheckpointID:    testCheckpointA,
			wantFinalizer:       true,
			wantCheckpointCalls: 0,
		},
		{
			name:      "failed dump reclaims its directory",
			cp:        creating(testNodeName),
			podOnNode: true,
			runtime: func() *fakeRuntime {
				f := readyRuntime()
				f.checkpointErr = errors.New("runtime does not implement CheckpointPod")
				return f
			}(),
			wantPhase:           agentsv1alpha1.CheckpointFailed,
			wantLocationNode:    testNodeName,
			wantCheckpointID:    testCheckpointA,
			wantFinalizer:       true,
			wantCheckpointCalls: 1,
			wantDirExists:       false,
			wantRemembered:      true,
		},
		{
			name: "checkpoint id that escapes the root is rejected",
			cp: func() *agentsv1alpha1.Checkpoint {
				cp := creating(testNodeName)
				cp.Status.CheckpointId = "../escaped"
				return cp
			}(),
			podOnNode:           true,
			runtime:             readyRuntime(),
			wantPhase:           agentsv1alpha1.CheckpointFailed,
			wantLocationNode:    testNodeName,
			wantCheckpointID:    "../escaped",
			wantFinalizer:       true,
			wantCheckpointCalls: 0,
		},
		{
			name:                "dump fails when the checkpoint root is not a directory",
			cp:                  creating(testNodeName),
			podOnNode:           true,
			rootIsFile:          true,
			runtime:             readyRuntime(),
			wantPhase:           agentsv1alpha1.CheckpointFailed,
			wantLocationNode:    testNodeName,
			wantCheckpointID:    testCheckpointA,
			wantFinalizer:       true,
			wantCheckpointCalls: 0,
		},
		{
			name:             "checkpoint claimed by another node is left alone",
			cp:               creating(testOtherNode),
			podOnNode:        true,
			runtime:          readyRuntime(),
			wantPhase:        agentsv1alpha1.CheckpointCreating,
			wantLocationNode: testOtherNode,
			wantCheckpointID: testCheckpointA,
			wantFinalizer:    true,
		},
		{
			name: "terminal checkpoint keeps its artifacts",
			cp: func() *agentsv1alpha1.Checkpoint {
				cp := creating(testNodeName)
				cp.Status.Phase = agentsv1alpha1.CheckpointSucceeded
				return cp
			}(),
			podOnNode:        true,
			seedDir:          true,
			rememberedDump:   &dumpOutcome{},
			runtime:          readyRuntime(),
			wantPhase:        agentsv1alpha1.CheckpointSucceeded,
			wantLocationNode: testNodeName,
			wantCheckpointID: testCheckpointA,
			wantFinalizer:    true,
			wantDirExists:    true,
		},
		{
			name: "deleted checkpoint releases its artifacts and finalizer",
			cp: func() *agentsv1alpha1.Checkpoint {
				cp := creating(testNodeName)
				cp.Status.Phase = agentsv1alpha1.CheckpointSucceeded
				cp.DeletionTimestamp = ptr.To(metav1.Now())
				return cp
			}(),
			podOnNode:      true,
			seedDir:        true,
			rememberedDump: &dumpOutcome{},
			runtime:        readyRuntime(),
			wantDirExists:  false,
			wantGone:       true,
		},
		{
			name: "deleted checkpoint owned by another node keeps its finalizer",
			cp: func() *agentsv1alpha1.Checkpoint {
				cp := creating(testOtherNode)
				cp.Status.Phase = agentsv1alpha1.CheckpointSucceeded
				cp.DeletionTimestamp = ptr.To(metav1.Now())
				return cp
			}(),
			podOnNode: true,
			seedDir:   true,
			runtime:   readyRuntime(),
			wantPhase: agentsv1alpha1.CheckpointSucceeded,
			// The other node's agent holds the same finalizer and owns both
			// the artifacts and their removal.
			wantLocationNode: testOtherNode,
			wantCheckpointID: testCheckpointA,
			wantFinalizer:    true,
			wantDirExists:    true,
		},
		{
			name: "deleted checkpoint with an unusable id still releases the finalizer",
			cp: func() *agentsv1alpha1.Checkpoint {
				cp := creating(testNodeName)
				cp.Status.Phase = agentsv1alpha1.CheckpointFailed
				cp.Status.CheckpointId = "../escaped"
				cp.DeletionTimestamp = ptr.To(metav1.Now())
				return cp
			}(),
			podOnNode: true,
			runtime:   readyRuntime(),
			wantGone:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.rootIsFile {
				root = filepath.Join(root, "not-a-directory")
				if err := os.WriteFile(root, nil, 0o600); err != nil {
					t.Fatalf("failed to seed the checkpoint root: %v", err)
				}
			}
			objects := []client.Object{tt.cp}
			if !tt.sandboxMissing {
				objects = append(objects, newAgentTestSandbox())
			}
			if tt.podOnNode {
				pod := newAgentTestPod()
				if tt.mutatePod != nil {
					tt.mutatePod(pod)
				}
				objects = append(objects, pod)
			}
			if tt.seedDir {
				if err := os.MkdirAll(filepath.Join(root, testCheckpointA), 0o700); err != nil {
					t.Fatalf("failed to seed checkpoint directory: %v", err)
				}
				if err := os.WriteFile(filepath.Join(root, testCheckpointA, testArtifact), nil, 0o600); err != nil {
					t.Fatalf("failed to seed checkpoint artifact: %v", err)
				}
			}

			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&agentsv1alpha1.Checkpoint{}).Build()
			opts := Options{
				NodeName:          testNodeName,
				CheckpointRoot:    root,
				CheckpointTimeout: DefaultCheckpointTimeout,
			}
			if !tt.allRuntimeClasses {
				opts.RuntimeClasses = []string{testRuntimeCls}
			}
			r := &Reconciler{Client: fc, runtime: tt.runtime, opts: opts}
			if tt.rememberedDump != nil {
				r.dumps.Store(tt.cp.UID, *tt.rememberedDump)
			}

			key := types.NamespacedName{Namespace: tt.cp.Namespace, Name: tt.cp.Name}
			_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: key})
			if (err != nil) != tt.wantErr {
				t.Fatalf("Reconcile() error = %v, wantErr %v", err, tt.wantErr)
			}

			got := &agentsv1alpha1.Checkpoint{}
			getErr := fc.Get(context.TODO(), key, got)
			if tt.wantGone {
				if getErr == nil {
					t.Errorf("expected checkpoint to be collected, finalizers = %v", got.Finalizers)
				}
			} else {
				if getErr != nil {
					t.Fatalf("failed to get checkpoint: %v", getErr)
				}
				if got.Status.Phase != tt.wantPhase {
					t.Errorf("phase = %q, want %q (message %q)", got.Status.Phase, tt.wantPhase, got.Status.Message)
				}
				if got.Status.CheckpointId != tt.wantCheckpointID {
					t.Errorf("checkpointId = %q, want %q", got.Status.CheckpointId, tt.wantCheckpointID)
				}
				gotNode := ""
				if loc := got.Status.CheckpointLocation; loc != nil {
					if loc.Type != agentsv1alpha1.CheckpointSourceTypeLocal || loc.Local == nil {
						t.Fatalf("checkpointLocation = %+v, want a local source", loc)
					}
					gotNode = loc.Local.NodeName
				}
				if gotNode != tt.wantLocationNode {
					t.Errorf("checkpointLocation node = %q, want %q", gotNode, tt.wantLocationNode)
				}
				if has := controllerutil.ContainsFinalizer(got, agentsv1alpha1.CheckpointFinalizer); has != tt.wantFinalizer {
					t.Errorf("has finalizer = %v, want %v", has, tt.wantFinalizer)
				}
				if has := len(got.Status.PodTemplateDelta.Raw) > 0; has != tt.wantDeltaRecorded {
					t.Errorf("pod template delta recorded = %v, want %v", has, tt.wantDeltaRecorded)
				}
				if tt.wantPhase == agentsv1alpha1.CheckpointFailed && got.Status.Message == "" {
					t.Error("expected a failure message on the checkpoint status")
				}
			}

			if calls := len(tt.runtime.checkpointReqs); calls != tt.wantCheckpointCalls {
				t.Errorf("CheckpointPod calls = %d, want %d", calls, tt.wantCheckpointCalls)
			}
			if _, statErr := os.Stat(filepath.Join(root, testCheckpointA)); (statErr == nil) != tt.wantDirExists {
				t.Errorf("checkpoint directory exists = %v, want %v", statErr == nil, tt.wantDirExists)
			}
			if tt.seedDir && tt.wantDirExists {
				if _, statErr := os.Stat(filepath.Join(root, testCheckpointA, testArtifact)); statErr != nil {
					t.Errorf("expected the seeded artifact to survive, stat error = %v", statErr)
				}
			}
			if _, remembered := r.dumps.Load(tt.cp.UID); remembered != tt.wantRemembered {
				t.Errorf("dump outcome remembered = %v, want %v", remembered, tt.wantRemembered)
			}
		})
	}
}

// TestReconcileDeletingWithoutFinalizer covers the one deleting branch the
// table cannot reach: the fake client refuses to hold an object that carries a
// deletion timestamp without a finalizer.
func TestReconcileDeletingWithoutFinalizer(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, testCheckpointA), 0o700); err != nil {
		t.Fatalf("failed to seed checkpoint directory: %v", err)
	}
	cp := newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory)
	cp.DeletionTimestamp = ptr.To(metav1.Now())
	cp.Status.CheckpointId = testCheckpointA
	cp.Status.CheckpointLocation = localSource(testNodeName, filepath.Join(root, testCheckpointA))

	r := &Reconciler{
		Client:  fake.NewClientBuilder().WithScheme(agentTestScheme(t)).Build(),
		runtime: readyRuntime(),
		opts:    Options{NodeName: testNodeName, CheckpointRoot: root},
	}
	if err := r.reconcileDeleting(context.TODO(), cp); err != nil {
		t.Fatalf("reconcileDeleting() error = %v", err)
	}
	// Without the finalizer the artifacts were never this agent's to reclaim.
	if _, err := os.Stat(filepath.Join(root, testCheckpointA)); err != nil {
		t.Errorf("expected the checkpoint directory to be left alone, stat error = %v", err)
	}
}

func TestOSSCheckpointLifecycle(t *testing.T) {
	for _, tt := range []struct {
		name                                                      string
		retry, restart, missingPod, captured, uncertain, wrongUID bool
		wantCalls                                                 int
		wantPhase                                                 agentsv1alpha1.CheckpointPhase
		wantErr                                                   bool
	}{
		{name: "publish only after upload succeeds", wantCalls: 1, wantPhase: agentsv1alpha1.CheckpointSucceeded},
		{name: "upload retries never repeat the dump", retry: true, wantCalls: 1, wantPhase: agentsv1alpha1.CheckpointSucceeded},
		{name: "finish upload after restart even if the source Pod is deleted", retry: true, restart: true, missingPod: true, wantCalls: 1, wantPhase: agentsv1alpha1.CheckpointSucceeded},
		{name: "resume from a successful capture receipt", captured: true, missingPod: true, wantPhase: agentsv1alpha1.CheckpointSucceeded},
		{name: "uncertain RPC outcome prevents another dump", uncertain: true, wantPhase: agentsv1alpha1.CheckpointFailed},
		{name: "reject a receipt with a mismatched UID", captured: true, wrongUID: true, wantPhase: agentsv1alpha1.CheckpointCreating, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			var failPut atomic.Bool
			store, _ := newTestOSSObjects(t, &failPut)
			root := t.TempDir()
			cp := newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory)
			pod := newAgentTestPod()
			cli := fake.NewClientBuilder().WithScheme(agentTestScheme(t)).WithObjects(cp, pod, newAgentTestSandbox()).WithStatusSubresource(&agentsv1alpha1.Checkpoint{}).Build()
			fr := readyRuntime()
			fr.checkpointWrite = func(output string) error { return os.WriteFile(filepath.Join(output, "memory"), []byte("vm!"), 0o600) }
			opts := Options{NodeName: testNodeName, CheckpointRoot: root, CheckpointTimeout: DefaultCheckpointTimeout}
			r := &Reconciler{Client: cli, runtime: fr, opts: opts, store: store}
			key := types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name}
			req := ctrl.Request{NamespacedName: key}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, cli.Get(ctx, key, cp))
			require.Equal(t, agentsv1alpha1.CheckpointCreating, cp.Status.Phase)
			assert.Equal(t, store.location(cp), cp.Status.RemoteDestination)
			assert.Equal(t, agentsv1alpha1.CheckpointSourceTypeLocal, cp.Status.CheckpointLocation.Type)
			assert.Empty(t, fr.checkpointReqs)
			artifactRoot := filepath.Join(root, cp.Status.CheckpointId)
			if tt.captured || tt.uncertain {
				require.NoError(t, os.Mkdir(artifactRoot, 0o700))
				require.NoError(t, fr.checkpointWrite(artifactRoot))
				receipt := receiptFor(cp)
				receipt.Captured = tt.captured
				receipt.Delta.Raw = []byte(`{"metadata":{"annotations":{"captured":"true"}}}`)
				if tt.wrongUID {
					receipt.UID = "wrong"
				}
				require.NoError(t, writeArtifactReceipt(artifactRoot, receipt))
			}
			if tt.retry {
				failPut.Store(true)
				_, err := r.Reconcile(ctx, req)
				require.ErrorContains(t, err, "capture retained for retry")
				require.NoError(t, cli.Get(ctx, key, cp))
				assert.Equal(t, agentsv1alpha1.CheckpointCreating, cp.Status.Phase)
				assert.Equal(t, agentsv1alpha1.CheckpointSourceTypeLocal, cp.Status.CheckpointLocation.Type)
				receipt, err := readArtifactReceipt(artifactRoot)
				require.NoError(t, err)
				require.NotNil(t, receipt)
				assert.True(t, receipt.Captured)
				assert.Nil(t, receipt.Remote)
				require.NoError(t, cli.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, pod))
				pod.Spec.Containers[1].Image = "changed-after-capture"
				require.NoError(t, cli.Update(ctx, pod))
				if tt.restart {
					r = &Reconciler{Client: cli, runtime: fr, opts: opts, store: store}
				}
				failPut.Store(false)
			}
			if tt.missingPod {
				require.NoError(t, cli.Delete(ctx, pod))
			}
			_, err = r.Reconcile(ctx, req)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, cli.Get(ctx, key, cp))
			assert.Equal(t, tt.wantPhase, cp.Status.Phase)
			assert.Len(t, fr.checkpointReqs, tt.wantCalls)
			data, err := os.ReadFile(filepath.Join(artifactRoot, "memory"))
			require.NoError(t, err)
			assert.Equal(t, []byte("vm!"), data)
			if tt.wantPhase == agentsv1alpha1.CheckpointSucceeded {
				require.Equal(t, agentsv1alpha1.CheckpointSourceTypeRemote, cp.Status.CheckpointLocation.Type)
				require.Len(t, cp.Status.CheckpointLocation.Remote.SHA256, 64)
				receipt, err := readArtifactReceipt(artifactRoot)
				require.NoError(t, err)
				assert.JSONEq(t, string(receipt.Delta.Raw), string(cp.Status.PodTemplateDelta.Raw))
				assert.Equal(t, receipt.Remote, cp.Status.CheckpointLocation.Remote)
				_, err = r.Reconcile(ctx, req)
				require.NoError(t, err)
				assert.Len(t, fr.checkpointReqs, tt.wantCalls)
			} else if tt.uncertain {
				assert.Contains(t, cp.Status.Message, "refusing to dump")
			}
		})
	}
}

func TestOSSPrefetch(t *testing.T) {
	for _, tt := range []struct {
		name                                                      string
		wrongOwner, wrongRuntime, foreign, corruptRemote          bool
		rebuild, failDownload, denyRevoke, staleUnready, consumed bool
		cancel                                                    bool
	}{
		{name: "cross-node download and cache reuse"},
		{name: "failed ready-cache rebuild blocks restore", rebuild: true, failDownload: true},
		{name: "successful cache repair restores readiness", rebuild: true},
		{name: "failed readiness revocation preserves the cache", rebuild: true, denyRevoke: true},
		{name: "unobserved readiness prevents cache rebuild", rebuild: true, staleUnready: true},
		{name: "consumed readiness prevents cache rebuild", rebuild: true, consumed: true},
		{name: "cancelled verification preserves the complete cache", cancel: true},
		{name: "corrupt artifacts block restore", corruptRemote: true},
		{name: "wrong owner blocks restore", wrongOwner: true},
		{name: "wrong runtime blocks restore", wrongRuntime: true},
		{name: "ignore preparations on other nodes", foreign: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store, objects := newTestOSSObjects(t, nil)
			cp := newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory)
			cp.Status.Phase = agentsv1alpha1.CheckpointSucceeded
			cp.Status.CheckpointId = checkpointIDFor(cp)
			source := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(source, "memory"), []byte("vm!"), 0o600))
			loc, err := store.upload(ctx, cp, source)
			require.NoError(t, err)
			cp.Status.CheckpointLocation = &agentsv1alpha1.CheckpointSource{Type: agentsv1alpha1.CheckpointSourceTypeRemote, Remote: loc}
			pod := newAgentTestPod()
			pod.Name = "prepare"
			pod.Spec.NodeName = testOtherNode
			pod.Labels = map[string]string{agentsv1alpha1.CheckpointPrepareLabel: string(cp.UID)}
			pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cp, agentsv1alpha1.CheckpointControllerKind)}
			if tt.wrongOwner {
				pod.OwnerReferences[0].Kind = "Sandbox"
			}
			if tt.wrongRuntime {
				pod.Spec.RuntimeClassName = ptr.To("runc")
			}
			if tt.foreign {
				pod.Spec.NodeName = testNodeName
			}
			if tt.corruptRemote {
				objects.Store(loc.Path+"/memory", []byte("bad"))
			}
			key := client.ObjectKeyFromObject(pod)
			var cachedPod *corev1.Pod
			denyPatch := false
			cli := fake.NewClientBuilder().WithScheme(agentTestScheme(t)).WithObjects(cp, pod).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cli client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if got, ok := obj.(*corev1.Pod); ok && k == key && cachedPod != nil {
							cachedPod.DeepCopyInto(got)
							return nil
						}
						return cli.Get(ctx, k, obj, opts...)
					},
					Patch: func(ctx context.Context, cli client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if denyPatch {
							return errors.New("patch denied")
						}
						return cli.Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			require.NoError(t, cli.Get(ctx, key, pod))
			initial := pod.DeepCopy()
			r := &Reconciler{Client: cli, store: store, opts: Options{NodeName: testOtherNode, CheckpointRoot: t.TempDir(), RuntimeClasses: []string{testRuntimeCls}}}
			prefetch := &prefetchReconciler{agent: r}
			_, err = prefetch.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if tt.wrongOwner || tt.wrongRuntime || tt.corruptRemote {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, cli.Get(ctx, key, pod))
			root := filepath.Join(r.opts.CheckpointRoot, cp.Status.CheckpointId)
			filename := filepath.Join(root, "memory")
			if tt.wrongOwner || tt.wrongRuntime || tt.corruptRemote || tt.foreign {
				assert.Empty(t, pod.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation])
				_, err := os.Stat(root)
				assert.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			ready := string(pod.UID) + ":" + testOtherNode + ":" + loc.SHA256
			require.Equal(t, ready, pod.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation])
			if tt.rebuild {
				require.NoError(t, os.WriteFile(filename, []byte("bad"), 0o600))
				if tt.failDownload {
					objects.Store(loc.Path+"/memory", []byte("bad"))
				}
				denyPatch = tt.denyRevoke
				if tt.staleUnready {
					cachedPod = initial
				}
				if tt.consumed {
					cachedPod = pod.DeepCopy()
					require.NoError(t, cli.Delete(ctx, pod))
				}
				_, err = prefetch.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				cachedPod = nil
				if tt.denyRevoke || tt.staleUnready || tt.consumed {
					require.ErrorContains(t, err, "revoke checkpoint preparation readiness")
					data, err := os.ReadFile(filename)
					require.NoError(t, err, "failed revocation or consumed readiness must not delete the artifact directory")
					assert.Equal(t, []byte("bad"), data)
					return
				}
				if tt.failDownload {
					require.Error(t, err)
					require.NoError(t, cli.Get(ctx, key, pod))
					assert.Empty(t, pod.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation], "failed cache rebuild must not retain stale readiness")
					_, statErr := os.Stat(root)
					assert.ErrorIs(t, statErr, os.ErrNotExist)
					objects.Store(loc.Path+"/memory", []byte("vm!"))
					_, err = prefetch.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				}
				require.NoError(t, err)
			} else if tt.cancel {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				_, err = prefetch.Reconcile(cancelled, ctrl.Request{NamespacedName: key})
				require.ErrorIs(t, err, context.Canceled)
			} else {
				objects.Range(func(key, _ any) bool { objects.Delete(key); return true })
				_, err = prefetch.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err, "a complete cache must not depend on the source node or OSS remaining available")
			}
			require.NoError(t, cli.Get(ctx, key, pod))
			assert.Equal(t, ready, pod.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation])
			data, err := os.ReadFile(filename)
			require.NoError(t, err)
			assert.Equal(t, []byte("vm!"), data)
		})
	}
}

func TestOSSArtifactSweeper(t *testing.T) {
	for _, scenario := range []string{"retain active cache", "reclaim cache for a deleted UID", "reclaim cache after same-name recreation"} {
		t.Run(scenario, func(t *testing.T) {
			cp := newAgentTestCheckpoint()
			root := t.TempDir()
			artifactRoot := filepath.Join(root, checkpointIDFor(cp))
			require.NoError(t, os.Mkdir(artifactRoot, 0o700))
			require.NoError(t, writeArtifactReceipt(artifactRoot, receiptFor(cp)))
			builder := fake.NewClientBuilder().WithScheme(agentTestScheme(t))
			if scenario != "reclaim cache for a deleted UID" {
				if scenario == "reclaim cache after same-name recreation" {
					cp.UID = "new-uid"
				}
				builder = builder.WithObjects(cp)
			}
			sweeper := &artifactSweeper{reconciler: &Reconciler{Client: builder.Build(), opts: Options{CheckpointRoot: root}}}
			require.NoError(t, sweeper.sweep(context.Background()))
			_, err := os.Stat(artifactRoot)
			if scenario == "retain active cache" {
				require.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestOSSCheckpointDeletion(t *testing.T) {
	for _, scenario := range []string{"remote deletion does not depend on the source node", "retain finalizer without configuration", "retain finalizer for a mismatched storage domain", "enabling OSS preserves existing Local checkpoints"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			store, objects := newTestOSSObjects(t, nil)
			cp := newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory)
			cp.Status.CheckpointId = checkpointIDFor(cp)
			cp.Status.Phase = agentsv1alpha1.CheckpointSucceeded
			cp.Finalizers = []string{agentsv1alpha1.CheckpointFinalizer}
			cp.DeletionTimestamp = ptr.To(metav1.Now())
			loc := store.location(cp)
			cp.Status.RemoteDestination = loc.DeepCopy()
			cp.Status.CheckpointLocation = &agentsv1alpha1.CheckpointSource{Type: agentsv1alpha1.CheckpointSourceTypeRemote, Remote: loc}
			objects.Store(loc.Path+"/memory", []byte("vm!"))
			if scenario == "retain finalizer without configuration" {
				store = nil
			}
			if scenario == "retain finalizer for a mismatched storage domain" {
				cp.Status.CheckpointLocation.Remote.Endpoint = "oss://another-bucket"
			}
			if scenario == "enabling OSS preserves existing Local checkpoints" {
				cp.Status.RemoteDestination = nil
				cp.Status.CheckpointLocation = localSource(testOtherNode, "/checkpoints/"+cp.Status.CheckpointId)
			}
			cli := fake.NewClientBuilder().WithScheme(agentTestScheme(t)).WithObjects(cp).WithStatusSubresource(&agentsv1alpha1.Checkpoint{}).Build()
			r := &Reconciler{Client: cli, store: store, opts: Options{NodeName: testOtherNode, CheckpointRoot: t.TempDir()}}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)})
			if scenario == "retain finalizer without configuration" || scenario == "retain finalizer for a mismatched storage domain" {
				require.Error(t, err)
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(cp), cp))
				assert.Contains(t, cp.Finalizers, agentsv1alpha1.CheckpointFinalizer)
				return
			}
			require.NoError(t, err)
			assert.Error(t, cli.Get(ctx, client.ObjectKeyFromObject(cp), &agentsv1alpha1.Checkpoint{}))
			_, exists := objects.Load(store.location(cp).Path + "/memory")
			assert.Equal(t, scenario == "enabling OSS preserves existing Local checkpoints", exists)
		})
	}
}

func TestCleanupArtifactTemps(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{".download-old", ".receipt-old", "cp-active"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, name), 0o700))
	}
	require.NoError(t, cleanupArtifactTemps(root))
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "cp-active", entries[0].Name())
}

// TestCheckpointPodRequest asserts the CRI calls a dump issues: the pod
// sandbox is looked up by Pod UID, and CheckpointPod receives exactly the
// requested containers plus the directory published in the status.
func TestCheckpointPodRequest(t *testing.T) {
	tests := []struct {
		name           string
		specContainers []string
		wantIDs        []string
	}{
		{
			name:    "no container selection dumps every running container",
			wantIDs: []string{"ctr-main", "ctr-runtime"},
		},
		{
			name:           "explicit selection dumps only the named containers",
			specContainers: []string{"main"},
			wantIDs:        []string{"ctr-main"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			cp := newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory)
			cp.Spec.Containers = tt.specContainers
			cp.Finalizers = []string{agentsv1alpha1.CheckpointFinalizer}
			cp.Status.Phase = agentsv1alpha1.CheckpointCreating
			cp.Status.CheckpointId = testCheckpointA
			cp.Status.CheckpointLocation = localSource(testNodeName, filepath.Join(root, testCheckpointA))

			fc := fake.NewClientBuilder().WithScheme(agentTestScheme(t)).
				WithObjects(cp, newAgentTestSandbox(), newAgentTestPod()).
				WithStatusSubresource(&agentsv1alpha1.Checkpoint{}).Build()
			fr := readyRuntime()
			r := &Reconciler{
				Client:  fc,
				runtime: fr,
				opts: Options{
					NodeName:          testNodeName,
					CheckpointRoot:    root,
					RuntimeClasses:    []string{testRuntimeCls},
					CheckpointTimeout: DefaultCheckpointTimeout,
				},
			}

			key := types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name}
			if _, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}

			if len(fr.sandboxReqs) != 1 {
				t.Fatalf("ListPodSandbox calls = %d, want 1", len(fr.sandboxReqs))
			}
			if uid := fr.sandboxReqs[0].GetFilter().GetLabelSelector()[criPodUIDLabel]; uid != "pod-uid-1" {
				t.Errorf("pod sandbox filter uid = %q, want %q", uid, "pod-uid-1")
			}
			if len(fr.checkpointReqs) != 1 {
				t.Fatalf("CheckpointPod calls = %d, want 1", len(fr.checkpointReqs))
			}
			req := fr.checkpointReqs[0]
			if req.GetPodSandboxId() != testPodSandboxA {
				t.Errorf("podSandboxId = %q, want %q", req.GetPodSandboxId(), testPodSandboxA)
			}
			if want := filepath.Join(root, testCheckpointA); req.GetOutputPath() != want {
				t.Errorf("outputPath = %q, want %q", req.GetOutputPath(), want)
			}
			if got := req.GetContainerIds(); !slices.Equal(got, tt.wantIDs) {
				t.Errorf("containerIds = %v, want %v", got, tt.wantIDs)
			}
			// CheckpointPod requires an existing empty directory it owns.
			if entries, err := os.ReadDir(req.GetOutputPath()); err != nil {
				t.Errorf("output path is not a directory: %v", err)
			} else if len(entries) != 0 {
				t.Errorf("output path is not empty: %d entries", len(entries))
			}
		})
	}
}

// TestReconcileTargetsPodName checks the Pod-named target, which the Sandbox
// controller does not use today but the API allows.
func TestReconcileTargetsPodName(t *testing.T) {
	root := t.TempDir()
	cp := newAgentTestCheckpoint(agentsv1alpha1.CheckpointPersistentContentMemory)
	cp.Spec.SandboxName = nil
	cp.Spec.PodName = ptr.To("test-sandbox")

	fc := fake.NewClientBuilder().WithScheme(agentTestScheme(t)).
		WithObjects(cp, newAgentTestSandbox(), newAgentTestPod()).
		WithStatusSubresource(&agentsv1alpha1.Checkpoint{}).Build()
	r := &Reconciler{
		Client:  fc,
		runtime: readyRuntime(),
		opts:    Options{NodeName: testNodeName, CheckpointRoot: root, RuntimeClasses: []string{testRuntimeCls}},
	}
	key := types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name}
	if _, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	got := &agentsv1alpha1.Checkpoint{}
	if err := fc.Get(context.TODO(), key, got); err != nil {
		t.Fatalf("failed to get checkpoint: %v", err)
	}
	if got.Status.Phase != agentsv1alpha1.CheckpointCreating {
		t.Errorf("phase = %q, want %q", got.Status.Phase, agentsv1alpha1.CheckpointCreating)
	}
}

func TestReconcileMissingCheckpoint(t *testing.T) {
	r := &Reconciler{
		Client:  fake.NewClientBuilder().WithScheme(agentTestScheme(t)).Build(),
		runtime: readyRuntime(),
		opts:    Options{NodeName: testNodeName, CheckpointRoot: t.TempDir()},
	}
	key := types.NamespacedName{Namespace: "default", Name: "gone"}
	if _, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Errorf("Reconcile() error = %v, want nil for a deleted checkpoint", err)
	}
}

func TestCheckpointPath(t *testing.T) {
	r := &Reconciler{opts: Options{CheckpointRoot: "/var/lib/checkpoints"}}
	tests := []struct {
		name         string
		checkpointID string
		want         string
		wantErr      bool
	}{
		{name: "plain id", checkpointID: "cp-uid-1", want: "/var/lib/checkpoints/cp-uid-1"},
		{name: "empty id", checkpointID: "", wantErr: true},
		{name: "parent traversal", checkpointID: "..", wantErr: true},
		{name: "current directory", checkpointID: ".", wantErr: true},
		{name: "relative escape", checkpointID: "../../etc", wantErr: true},
		{name: "absolute path", checkpointID: "/etc/passwd", wantErr: true},
		{name: "nested path", checkpointID: "a/b", wantErr: true},
		{name: "trailing separator", checkpointID: "cp-uid-1/", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.checkpointPath(tt.checkpointID)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkpointPath(%q) error = %v, wantErr %v", tt.checkpointID, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("checkpointPath(%q) = %q, want %q", tt.checkpointID, got, tt.want)
			}
		})
	}
}

func TestAddRejectsMissingNodeName(t *testing.T) {
	// Add dials the runtime and registers with a manager, so only the
	// precondition that needs no node is exercised here.
	if err := Add(nil, Options{}); err == nil {
		t.Error("expected Add to reject an empty node name")
	}
}
