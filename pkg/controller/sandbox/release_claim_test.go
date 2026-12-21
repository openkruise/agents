package sandbox

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

// countingReader is an uncached reader stand-in that records how often the
// release path consulted the API server.
type countingReader struct {
	client.Reader
	calls int
	pod   *corev1.Pod
	err   error
}

func (r *countingReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	r.calls++
	if r.err != nil {
		return r.err
	}
	if r.pod == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, obj.GetName())
	}
	r.pod.DeepCopyInto(obj.(*corev1.Pod))
	return nil
}

// Releasing a restore claim authorises a daemon to delete artifacts a restored
// VM still maps. A Create whose outcome was unknown can leave a Pod persisted
// but unobserved, and the scale expectation no longer covers that window, so the
// release is confirmed against the API server. The confirmation must not be paid
// for on every reconcile of a paused sandbox: it only runs when a claim exists.
func TestReleaseCheckpointsAfterPodGoneConfirmsAgainstAPIServer(t *testing.T) {
	const ns, name = "ns", "box"
	newBox := func() *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	}
	newCP := func(claimed bool) *agentsv1alpha1.Checkpoint {
		cp := &agentsv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-cp"},
			Spec:       agentsv1alpha1.CheckpointSpec{SandboxName: ptrTo(name)},
		}
		if claimed {
			cp.Annotations = map[string]string{agentsv1alpha1.AnnotationCheckpointRestorePod: name}
		}
		return cp
	}
	tests := []struct {
		name         string
		claimed      bool
		podArg       *corev1.Pod
		readerPod    *corev1.Pod
		readerErr    error
		wantCalls    int
		wantReleased bool
		wantErr      bool
	}{
		{"no claim means no API server read", false, nil, nil, nil, 0, false, false},
		{"confirmed gone releases the claim", true, nil, nil, nil, 1, true, false},
		{"pod still there keeps the claim", true, nil, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}, nil, 1, false, false},
		{"terminating pod keeps the claim", true, nil, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time}}}, nil, 1, false, false},
		{"read failure is returned and nothing is released", true, nil, nil, apierrors.NewInternalError(fmt.Errorf("apiserver down")), 1, false, true},
		{"an observed pod short-circuits before any read", true, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}, nil, nil, 0, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			cp := newCP(tt.claimed)
			cli := fake.NewClientBuilder().WithScheme(scheme).
				WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
				WithObjects(cp).Build()
			reader := &countingReader{pod: tt.readerPod, err: tt.readerErr}
			r := &SandboxReconciler{
				Client:                  cli,
				checkpointControl:       core.NewCheckpointControl(cli, record.NewFakeRecorder(10)),
				releaseCheckpointsInUse: true,
				apiReader:               reader,
			}
			err := r.releaseCheckpointsAfterPodGone(context.TODO(), newBox(), tt.podArg)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantCalls, reader.calls, "API server reads")
			got := &agentsv1alpha1.Checkpoint{}
			require.NoError(t, cli.Get(context.TODO(), types.NamespacedName{Namespace: ns, Name: cp.Name}, got))
			if tt.claimed {
				released := got.Annotations[agentsv1alpha1.AnnotationCheckpointRestorePod] == ""
				assert.Equal(t, tt.wantReleased, released, "claim released")
			}
		})
	}
}

// An empty pod name is an invariant violation rather than a normal branch:
// PodNameFor falls back to the sandbox name, and the sandbox-name index does not
// index empty names, so the real call graph cannot reach it. The guard is driven
// here through a List interceptor to pin that it fails closed instead of
// releasing a claim it could not confirm.
func TestReleaseCheckpointsAfterPodGoneRefusesEmptyPodName(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	claimed := &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "cp",
			Annotations: map[string]string{agentsv1alpha1.AnnotationCheckpointRestorePod: "pod"}},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
		WithObjects(claimed).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*agentsv1alpha1.CheckpointList); ok {
					list.(*agentsv1alpha1.CheckpointList).Items = []agentsv1alpha1.Checkpoint{*claimed.DeepCopy()}
					return nil
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	reader := &countingReader{}
	r := &SandboxReconciler{
		Client:                  cli,
		checkpointControl:       core.NewCheckpointControl(cli, record.NewFakeRecorder(10)),
		releaseCheckpointsInUse: true,
		apiReader:               reader,
	}
	box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "ns"}}
	err := r.releaseCheckpointsAfterPodGone(context.TODO(), box, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no pod name to confirm")
	assert.Equal(t, 0, reader.calls, "must not read with an empty name")
	got := &agentsv1alpha1.Checkpoint{}
	require.NoError(t, cli.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "cp"}, got))
	assert.Equal(t, "pod", got.Annotations[agentsv1alpha1.AnnotationCheckpointRestorePod], "claim kept")
}

func ptrTo(s string) *string { return &s }
