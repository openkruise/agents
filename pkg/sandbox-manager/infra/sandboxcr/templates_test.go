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
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/lifecycle/pool"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/templatebuild"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func createBuildObject(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	require.NoError(t, c.Create(t.Context(), obj))
	require.NoError(t, c.Status().Update(t.Context(), obj))
}

const readyBuildID = "01234567-89ab-4cde-8fab-0123456789ab"

func readyBuildVersion() *v1alpha1.SandboxTemplate {
	return &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "st-" + readyBuildID, UID: types.UID("version-uid"), Generation: 1, CreationTimestamp: metav1.NewTime(time.Unix(100, 0)), Labels: map[string]string{v1alpha1.LabelTemplateName: "app", "scope": "manager"}},
		Spec:       v1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: sandboxtemplate.BuildContainerName, Image: "busybox:1.37"}}}}},
		Status:     v1alpha1.SandboxTemplateStatus{Phase: v1alpha1.SandboxTemplatePhaseReady, ObservedGeneration: 1},
	}
}

func TestTemplateScopeLabels(t *testing.T) {
	tests := []struct {
		name, namespace, selector string
		want                      map[string]string
		invalid                   bool
	}{
		{name: "empty", want: map[string]string{}},
		{name: "equal and exists", selector: "scope=manager,enabled", want: map[string]string{"scope": "manager", "enabled": "true"}},
		{name: "in", selector: "scope in (b,a)", want: map[string]string{"scope": "a"}},
		{name: "double equals", selector: "scope==manager", want: map[string]string{"scope": "manager"}},
		{name: "negative", selector: "scope!=other,!disabled", want: map[string]string{}},
		{name: "namespace", namespace: "other", invalid: true},
		{name: "syntax", selector: "scope in (", invalid: true},
		{name: "unsatisfiable", selector: "scope=a,scope=b", invalid: true},
		{name: "claimed", selector: v1alpha1.LabelSandboxIsClaimed + "=true", invalid: true},
		{name: "session member", selector: sessionbinding.SessionServiceUIDLabel, invalid: true},
		{name: "selector cannot assign worker identity", selector: v1alpha1.LabelSandboxID + "=other", invalid: true},
		{name: "selector matches template name", selector: v1alpha1.LabelTemplateName + "=app", want: map[string]string{}},
		{name: "selector requires a different template", selector: v1alpha1.LabelTemplateName + "=other", invalid: true},
		{name: "selector excludes Version label", selector: "!" + v1alpha1.LabelTemplateName, invalid: true},
		{name: "selector excludes another template", selector: v1alpha1.LabelTemplateName + "!=other", want: map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i := &Infra{sandboxNamespace: tt.namespace, sandboxLabelSelector: tt.selector}
			got, err := i.templateScopeLabels("default", "app", readyBuildID, nil)
			if tt.invalid {
				assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
				tt.want[v1alpha1.LabelTemplateName] = "app"
				tt.want[v1alpha1.LabelSandboxID] = readyBuildID
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestCreateTemplateBuild(t *testing.T) {
	i, c := NewTestInfra(t)
	i.sandboxLabelSelector = "scope=manager"
	opts := infra.CreateTemplateBuildOptions{
		Namespace: "default", Name: "app", BuildID: readyBuildID, BuildSandboxID: readyBuildID,
		CPUCount: 2, MemoryMB: 1536, Tags: []string{"v1", "latest"},
	}
	ctx := t.Context()
	require.NoError(t, i.CreateTemplateBuild(ctx, opts))
	var v v1alpha1.SandboxTemplate
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: "st-" + opts.BuildID}, &v))
	assert.Equal(t, "manager", v.Labels["scope"])
	assert.Equal(t, opts.Name, v.Labels[v1alpha1.LabelTemplateName])
	tags := templateTags(t.Context(), &v)
	require.Len(t, tags, 2)
	assert.WithinDuration(t, time.Now(), tags["v1"], time.Minute)
	assert.Equal(t, tags["v1"], tags["latest"], "reservation stamps all tags together")
	assert.Equal(t, v1alpha1.SandboxTemplateBackendKubernetes, v.Spec.Backend)
	require.Len(t, v.Spec.Template.Spec.Containers, 1)
	container := v.Spec.Template.Spec.Containers[0]
	assert.Empty(t, container.Image)
	assert.Equal(t, opts.CPUCount, container.Resources.Requests.Cpu().Value())
	assert.Equal(t, opts.MemoryMB*1024*1024, container.Resources.Requests.Memory().Value())
	assert.Equal(t, container.Resources.Requests, container.Resources.Limits)
	assert.Equal(t, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}}, v.Spec.Runtimes)
	var boxes v1alpha1.SandboxList
	require.NoError(t, c.List(ctx, &boxes))
	assert.Empty(t, boxes.Items, "only the build controller materializes the Sandbox")

	// Exercise the real AlreadyExists response from the fake client.
	assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(i.CreateTemplateBuild(ctx, opts)))
	i.sandboxNamespace = "elsewhere"
	assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(i.CreateTemplateBuild(ctx, opts)))
}

func TestSubmitTemplateBuild(t *testing.T) {
	wantSteps := []v1alpha1.TemplateBuildStep{
		{Command: &v1alpha1.TemplateBuildCommand{Command: "echo ready", User: "worker", Cwd: "/work", Env: map[string]string{"A": "1"}}},
		{Copy: &v1alpha1.TemplateBuildCopy{Src: "src", Dest: "/work/", User: "worker", Mode: ptr.To(int32(0755)), FilesHash: strings.Repeat("a", 64)}},
	}
	submitted := draftVersion("submitted", 200)
	submitted.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
	tests := []struct {
		name      string
		sibling   *v1alpha1.SandboxTemplate
		phase     v1alpha1.SandboxTemplateBuildPhase
		mutate    func(*v1alpha1.SandboxTemplate, *infra.SubmitTemplateBuildOptions)
		patchErr  error
		conflicts int
		code      managererrors.ErrorCode
	}{
		{name: "accept"},
		{name: "newer draft", sibling: draftVersion("newer", 200), code: managererrors.ErrorConflict},
		{name: "newer submitted sibling", sibling: submitted, code: managererrors.ErrorConflict},
		{name: "same timestamp", sibling: draftVersion("other", 100)},
		{name: "terminal failed draft", phase: v1alpha1.SandboxTemplatePhaseFailed, code: managererrors.ErrorConflict},
		{name: "unexpected ready draft", phase: v1alpha1.SandboxTemplatePhaseReady, code: managererrors.ErrorConflict},
		{name: "initializing draft", phase: v1alpha1.SandboxTemplatePhaseInitializing},
		{name: "idempotent despite newer reservation", sibling: draftVersion("newer", 200), mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Template.Spec.Containers[0].Image = o.Image
			v.Spec.Runtimes = append(v.Spec.Runtimes, v1alpha1.RuntimeConfig{Name: "custom"})
			o.OpenKruise.Runtimes = []string{"custom", "agent-runtime"}
			v.Spec.BuildOptions = &v1alpha1.SandboxTemplateBuildOptions{Steps: wantSteps}
			v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
			v.Spec.ArtifactsAcceleration = &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}
			v.Spec.PersistentContents = []string{v1alpha1.PersistentContentFilesystem}
		}},
		{name: "different definition", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Template.Spec.Containers[0].Image = "other:1"
		}, code: managererrors.ErrorConflict},
		{name: "runtime mismatch", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			o.OpenKruise.Runtimes = []string{"other"}
		}, code: managererrors.ErrorConflict},
		{name: "runtime missing", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Runtimes = append(v.Spec.Runtimes, v1alpha1.RuntimeConfig{Name: "custom"})
			o.OpenKruise.Runtimes = []string{"agent-runtime"}
		}, code: managererrors.ErrorConflict},
		{name: "runtime multiplicity changed", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Runtimes = []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom"}, {Name: "custom"}}
			o.OpenKruise.Runtimes = []string{"custom", "agent-runtime", "agent-runtime"}
		}, code: managererrors.ErrorConflict},
		{name: "matching runtimes", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			o.OpenKruise.Runtimes = []string{"agent-runtime"}
		}},
		{name: "matching runtimes in different order", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Runtimes = []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom"}, {Name: "traffic-proxy"}}
			o.OpenKruise.Runtimes = []string{"traffic-proxy", "custom", "traffic-proxy"}
		}},
		{name: "nil pod", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) { v.Spec.Template = nil }, code: managererrors.ErrorBadRequest},
		{name: "missing container", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Template.Spec.Containers[0].Name = "other"
		}, code: managererrors.ErrorBadRequest},
		{name: "conflict retry", conflicts: 1}, {name: "conflict exhausted", conflicts: 100, code: managererrors.ErrorUnavailable},
		{name: "write failure", patchErr: apierrors.NewServiceUnavailable("unavailable"), code: managererrors.ErrorUnavailable},
		{name: "wrong template", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) { o.Name = "other" }, code: managererrors.ErrorNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := draftVersion("st-"+readyBuildID, 100)
			v.Spec.Runtimes = []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}}
			o := infra.SubmitTemplateBuildOptions{
				Namespace: v.Namespace, Name: "app", BuildID: readyBuildID, Image: "busybox:1.37",
				Steps: []templatebuild.Step{
					{Command: &templatebuild.Command{Command: "echo ready", User: "worker", Cwd: "/work", Env: map[string]string{"A": "1"}}},
					{Copy: &templatebuild.Copy{Src: "src", Dest: "/work/", User: "worker", Mode: ptr.To(int32(0755)), FilesHash: strings.Repeat("a", 64)}},
				},
				OpenKruise: infra.OpenKruiseTemplateBuildOptions{AccelerateArtifacts: true},
			}
			if tt.mutate != nil {
				tt.mutate(v, &o)
			}
			v.Status.Phase = tt.phase
			createBuildObject(t, c, v)
			if tt.sibling != nil {
				require.NoError(t, c.Create(t.Context(), tt.sibling))
			}
			calls := 0
			i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				calls++
				if calls <= tt.conflicts {
					return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name, errors.New("changed"))
				}
				if tt.patchErr != nil {
					return tt.patchErr
				}
				return c.Patch(ctx, obj, p, opts...)
			}})
			err := i.SubmitTemplateBuild(t.Context(), o)
			if tt.code != "" {
				require.Error(t, err)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			var got v1alpha1.SandboxTemplate
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), &got))
			assert.Equal(t, o.Image, got.Spec.Template.Spec.Containers[0].Image)
			assert.Equal(t, v.Spec.Runtimes, got.Spec.Runtimes)
			assert.Equal(t, &v1alpha1.SandboxTemplateBuildOptions{Steps: wantSteps}, got.Spec.BuildOptions)
			assert.Equal(t, &v1alpha1.CheckpointStrategy{Enable: true}, got.Spec.Checkpoint)
			assert.Equal(t, &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}, got.Spec.ArtifactsAcceleration)
			assert.Equal(t, []string{v1alpha1.PersistentContentFilesystem}, got.Spec.PersistentContents)
			if sandboxtemplate.IsSubmitted(v) {
				assert.Zero(t, calls)
			}
			if tt.conflicts > 0 {
				assert.Equal(t, tt.conflicts+1, calls)
			}
		})
	}
}

func draftVersion(name string, created int64) *v1alpha1.SandboxTemplate {
	v := readyBuildVersion()
	v.Name = name
	v.UID = types.UID(name + "-uid")
	v.CreationTimestamp = metav1.NewTime(time.Unix(created, 0))
	v.Status = v1alpha1.SandboxTemplateStatus{}
	v.Spec.Template.Spec.Containers[0].Image = ""
	return v
}

func TestCatalogDeletePreconditions(t *testing.T) {
	unavailable := errors.New("transport unavailable")
	for _, tt := range []struct {
		name                                          string
		missing, replaced, deleting, observedDeleting bool
		deleteErr                                     error
		code                                          managererrors.ErrorCode
	}{
		{name: "metadata changed since selection"},
		{name: "same name replacement", replaced: true, code: managererrors.ErrorConflict},
		{name: "deletion started after selection", deleting: true},
		{name: "already deleting at selection", deleting: true, observedDeleting: true},
		{name: "already absent", missing: true},
		{name: "delete failure", deleteErr: unavailable, code: managererrors.ErrorUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			v.Finalizers = []string{"keep"}
			build := toTemplateBuild(t.Context(), v)
			if tt.replaced {
				v.UID = "replacement"
			}
			if !tt.missing {
				require.NoError(t, c.Create(t.Context(), v))
				v.Annotations = map[string]string{"concurrent": "preserved"}
				require.NoError(t, c.Update(t.Context(), v))
				if tt.deleting {
					require.NoError(t, c.Delete(t.Context(), v))
					if tt.observedDeleting {
						require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
						build = toTemplateBuild(t.Context(), v)
					}
				}
			}
			calls := 0
			i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return errors.New("explicit delete must use the selected UID directly")
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					calls++
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.Equal(t, client.ObjectKeyFromObject(v), client.ObjectKeyFromObject(obj))
					require.Equal(t, &metav1.Preconditions{UID: ptr.To(types.UID(build.UID))}, options.Preconditions)
					require.Equal(t, ptr.To(metav1.DeletePropagationForeground), options.PropagationPolicy)
					// The fake client only implements RV preconditions; simulate the API server's UID check.
					if *options.Preconditions.UID != v.UID {
						return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name, errors.New("UID mismatch"))
					}
					if tt.deleteErr != nil {
						return tt.deleteErr
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			err := i.DeleteTemplateBuild(t.Context(), build)
			if tt.observedDeleting {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			if tt.code == "" {
				require.NoError(t, err)
			} else {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				assert.ErrorContains(t, err, build.BuildID)
				if tt.deleteErr != nil {
					assert.ErrorIs(t, err, tt.deleteErr)
				}
			}
			if !tt.missing {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
				assert.Equal(t, tt.code == "", v.DeletionTimestamp != nil)
				assert.Equal(t, "preserved", v.Annotations["concurrent"])
			}
		})
	}
}

func TestRetryBuildConflict(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, "build", errors.New("stale RV"))
	businessConflict := managererrors.NewError(managererrors.ErrorConflict, "identity changed")
	for _, tt := range []struct {
		name  string
		errs  []error
		code  managererrors.ErrorCode
		calls int
	}{
		{"retry RV conflict", []error{conflict, nil}, "", 2},
		{"bounded retries", []error{conflict, conflict}, managererrors.ErrorUnavailable, 2},
		{"business conflict", []error{businessConflict}, managererrors.ErrorConflict, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			err := retryBuildConflict(t.Context(), wait.Backoff{Steps: 2}, func(context.Context) error {
				calls++
				return tt.errs[calls-1]
			})
			assert.Equal(t, tt.calls, calls)
			if tt.code == "" {
				require.NoError(t, err)
			} else {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				assert.ErrorIs(t, err, tt.errs[tt.calls-1])
			}
		})
	}
}

func TestPinnedTemplateBuildValidation(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*buildRef)
	}{
		{"stale generation", nil},
		{"missing version", func(b *buildRef) { b.BuildID = "missing" }},
		{"uid changed", func(b *buildRef) { b.UID = "other" }},
		{"name changed", func(b *buildRef) { b.Name = "other" }},
		{"artifact changed", func(b *buildRef) { b.CheckpointID = "other" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			createBuildObject(t, c, v)
			b := toBuildRef(v)
			if tt.mutate != nil {
				tt.mutate(&b)
			} else {
				v.Generation++
				require.NoError(t, c.Update(t.Context(), v))
			}
			_, err := getPinnedReadyBuild(t.Context(), i.Cache.GetClient(), &b)
			assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
		})
	}
}

func capturedBuildFixture() (*v1alpha1.SandboxTemplate, *v1alpha1.Checkpoint) {
	v := readyBuildVersion()
	v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
	return v, &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "artifact", UID: "cp-uid", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}},
		Status:     v1alpha1.CheckpointStatus{CheckpointId: "cp-id", Phase: v1alpha1.CheckpointSucceeded},
	}
}

func TestTemplateBuildSandboxExclusions(t *testing.T) {
	i, c := NewTestInfra(t)
	v := readyBuildVersion()
	reserved := createTestSandbox("reserved", "user", v1alpha1.SandboxRunning, true)
	reserved.UID = "reserved-uid"
	reserved.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}
	delivered := createTestSandbox("delivered", "user", v1alpha1.SandboxRunning, true)
	delivered.UID = "delivered-uid"
	CreateSandboxWithStatus(t, c, reserved)
	CreateSandboxWithStatus(t, c, delivered)
	got, err := i.SelectSandboxes(t.Context(), infra.SelectSandboxesOptions{User: "user"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, delivered.Name, got[0].GetName())

	opts := infra.GetSandboxOptions{Namespace: reserved.Namespace, SandboxID: sandboxid.Resolve(reserved)}
	_, err = i.GetSandbox(t.Context(), opts)
	assert.ErrorIs(t, err, infra.ErrSandboxNotFound)

	// Only the fresh observation identifies the template build.
	stale := reserved.DeepCopy()
	stale.OwnerReferences = nil
	stale.ResourceVersion = "10"
	reserved.ResourceVersion = "20"
	fallback, reader := newInfraWithRetryingCache(&retryingClaimedSandboxCache{sandbox: stale, succeedAfter: 1}, reserved)
	setRouteResourceVersion(fallback, opts.SandboxID, reserved.ResourceVersion)
	_, err = fallback.GetSandbox(t.Context(), opts)
	assert.Equal(t, int64(1), reader.getCalls.Load())
	assert.ErrorIs(t, err, infra.ErrSandboxNotFound)

	_, ok := quotaSnapshotFromSandbox(reserved)
	assert.False(t, ok)
	_, ok = quotaSnapshotFromSandbox(delivered)
	assert.True(t, ok)
}

func TestTemplateBuildClaimInventory(t *testing.T) {
	for _, stock := range []string{"empty", "locked", "ready while queued"} {
		t.Run(stock, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				i, c := NewTestInfra(t, config.SandboxManagerOptions{MaxClaimWorkers: 1})
				v := readyBuildVersion()
				createBuildObject(t, c, v)
				b := toBuildRef(v)
				recorder := &resourceRecordingAdmission{}
				opts := createOptions{build: &b, CreateSandboxOptions: infra.CreateSandboxOptions{
					Namespace: v.Namespace, Source: b.Name, User: "test-user", CreateTimeout: time.Second,
					OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(false)},
					Admission:  recorder.admission(),
				}}

				// Hold the only worker until the request is queued and the pool is populated.
				i.claimLockChannel <- struct{}{}
				done := make(chan struct{})
				var delivered *Sandbox
				var metrics claim.Metrics
				var err error
				go func() {
					defer close(done)
					delivered, metrics, err = i.claimSandbox(t.Context(), opts)
				}()
				synctest.Wait()
				if stock != "empty" {
					hash, hashErr := pool.RevisionHash(&v.Spec)
					require.NoError(t, hashErr)
					owner := GetSbsOwnerReference()[0]
					createBuildObject(t, c, &v1alpha1.SandboxSet{
						ObjectMeta: metav1.ObjectMeta{Name: owner.Name, UID: owner.UID, Namespace: v.Namespace},
						Spec:       v1alpha1.SandboxSetSpec{TemplateRef: &v1alpha1.SandboxTemplateRef{Name: v.Name}},
						Status:     v1alpha1.SandboxSetStatus{UpdateRevision: hash},
					})
					createAvailableSandboxForFailureRecord(t, c, v.Name, func(sbx *v1alpha1.Sandbox) {
						sbx.Spec.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("750m")}
						sbx.Labels[v1alpha1.LabelTemplateHash] = hash
						sbx.Annotations[v1alpha1.AnnotationTemplateName] = b.Name
						if stock == "locked" {
							sbx.Annotations[v1alpha1.AnnotationLock] = "other"
						}
					})
				}
				<-i.claimLockChannel
				<-done
				assert.Empty(t, metrics.CreationResults)
				if stock == "ready while queued" {
					require.NoError(t, err)
					assert.Equal(t, claim.LockTypeUpdate, metrics.LockType)
					assert.Zero(t, metrics.Retries)
					snapshot, ok := quotaSnapshotFromSandbox(delivered.Sandbox)
					require.True(t, ok)
					require.Len(t, recorder.attempts, 1)
					require.Len(t, snapshot.Resources, 1)
					assert.Equal(t, int64(750), snapshot.Resources[0].Limits.CPUMilli)
					assert.Equal(t, snapshot.Resources, recorder.attempts[0])
				} else {
					assert.Empty(t, recorder.attempts)
					require.ErrorContains(t, err, "no available sandboxes")
					assert.Empty(t, metrics.LockType)
				}
			})
		})
	}
}

func TestTemplateBuildMaterialization(t *testing.T) {
	i, _ := NewTestInfra(t)
	v, cp := capturedBuildFixture()
	v.Labels[v1alpha1.LabelSandboxID] = "build-aaaaaaaaaaaac"
	b := toBuildRef(v)
	candidate := pool.NewSandboxFromTemplate(v, templateMetadata(v, &b))
	assert.NotContains(t, candidate.Labels, v1alpha1.LabelSandboxIsClaimed)
	assert.NotContains(t, candidate.Annotations, v1alpha1.AnnotationOwner)
	assert.NotContains(t, candidate.Annotations, v1alpha1.AnnotationClaimTime)

	buildInit := runtimeconfig.InitRuntimeOptions{AccessToken: "build-runtime-token", EnvVars: map[string]string{"BUILD": "1"}}
	raw, err := json.Marshal(buildInit)
	require.NoError(t, err)
	cp.Annotations = map[string]string{v1alpha1.AnnotationInitRuntimeRequest: string(raw)}
	for _, tt := range []struct {
		name string
		init *runtimeconfig.InitRuntimeOptions
	}{
		{"skip init", nil},
		{"fresh init", &runtimeconfig.InitRuntimeOptions{AccessToken: "fresh", EnvVars: map[string]string{"NEW": "2"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := createOptions{
				CreateSandboxOptions: infra.CreateSandboxOptions{Source: b.CheckpointID, Namespace: b.Namespace},
				build:                &b,
			}
			if tt.init != nil {
				opts.InitRuntime = &infra.InitRuntimeOptions{EnvVars: tt.init.EnvVars}
				opts.AccessToken = tt.init.AccessToken
			}
			sbx, init, err := prepareSandboxFromCheckpoint(t.Context(), opts, v, cp, i.Cache, requestMounts{}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.init, init)
			assert.Equal(t, v.Name, sbx.Annotations[v1alpha1.AnnotationSandboxTemplate])
			assert.NotContains(t, sbx.Labels, v1alpha1.LabelSandboxID)
			token := sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken]
			assert.NotEmpty(t, token)
			assert.NotEqual(t, buildInit.AccessToken, token, "upload credentials must not authorize the delivered Sandbox")
			if tt.init == nil {
				assert.NotContains(t, sbx.Annotations, v1alpha1.AnnotationInitRuntimeRequest)
				return
			}
			var saved runtimeconfig.InitRuntimeOptions
			require.NoError(t, json.Unmarshal([]byte(sbx.Annotations[v1alpha1.AnnotationInitRuntimeRequest]), &saved))
			assert.Equal(t, *tt.init, saved)
			assert.Equal(t, tt.init.AccessToken, token)
		})
	}
}

func TestTemplateError(t *testing.T) {
	gr := schema.GroupResource{Resource: "sandboxtemplates"}
	tests := []struct {
		name string
		err  error
		code managererrors.ErrorCode
	}{
		{"not found", apierrors.NewNotFound(gr, "v"), managererrors.ErrorNotFound}, {"exists", apierrors.NewAlreadyExists(gr, "v"), managererrors.ErrorConflict}, {"conflict", apierrors.NewConflict(gr, "v", errors.New("changed")), managererrors.ErrorConflict}, {"bad request", apierrors.NewBadRequest("invalid"), managererrors.ErrorBadRequest}, {"invalid", apierrors.NewInvalid(v1alpha1.SandboxTemplateControllerKind.GroupKind(), "v", nil), managererrors.ErrorBadRequest}, {"unavailable", errors.New("transport"), managererrors.ErrorUnavailable},
		{"classified conflict", managererrors.NewError(managererrors.ErrorConflict, "identity changed"), managererrors.ErrorConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := templateError(tt.err, "operation %s", "v")
			assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			assert.ErrorIs(t, err, tt.err)
			assert.Contains(t, err.Error(), "operation v")
		})
	}
}

func TestCreateStaticTemplate(t *testing.T) {
	i, c := NewTestInfra(t)
	i.sandboxLabelSelector = "scope=manager"
	ctx := t.Context()
	opts := infra.CreateTemplateOptions{
		Namespace: "team-a", Name: "app", BuildID: readyBuildID,
		Definition: infra.TemplateDefinition{
			Labels: map[string]string{"env": "dev"}, Annotations: map[string]string{"note": "app"},
			PodWorkloadV1: []byte(`{
				"containers":[{"name":"main","image":"app","volumeMounts":[{"name":"data","mountPath":"/data"},{"name":"scratch","mountPath":"/scratch"}]},{"name":"side","image":"busybox"}],
				"volumes":[{"name":"scratch","ephemeral":{"volumeClaimTemplate":{
					"metadata":{"labels":{"env":"dev"},"annotations":{"example.com/note":"cache"}},
					"spec":{"accessModes":["ReadWriteOnce"],"resources":{"requests":{"storage":"1Gi"}}}
				}}}],
				"volumeClaimTemplates":[{"metadata":{"name":"data"},"spec":{"accessModes":["ReadWriteOnce"],"resources":{"requests":{"storage":"1Gi"}}}}],
				"persistentContents":["ip","memory","filesystem"],"pauseStrategy":{"type":"Hibernate"},
				"runtimes":[{"name":"traffic-proxy"},{"name":"agent-runtime"},{"name":"custom"},{"name":"traffic-proxy"}],
				"checkpoint":{"enable":false}
			}`),
		},
	}
	info, err := i.CreateTemplate(ctx, opts)
	require.NoError(t, err)
	assert.Equal(t, templatebuild.Pending, info.State)
	assert.False(t, info.Deliverable)
	var v v1alpha1.SandboxTemplate
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: "st-" + opts.BuildID}, &v))
	assert.Equal(t, v1alpha1.SandboxTemplateBackendKubernetes, v.Spec.Backend)
	assert.Equal(t, "manager", v.Labels["scope"])
	assert.Equal(t, "dev", v.Labels["env"])
	assert.Equal(t, "app", v.Annotations["note"])
	assert.NotContains(t, v.Labels, sandboxid.LabelKey)
	assert.True(t, sandboxtemplate.IsSubmitted(&v))
	assert.Nil(t, v.Spec.BuildOptions)
	assert.Equal(t, []string{"ip", "memory", "filesystem"}, v.Spec.PersistentContents)
	assert.Equal(t, &v1alpha1.CheckpointStrategy{Enable: false}, v.Spec.Checkpoint)
	assert.Equal(t, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "traffic-proxy"}, {Name: "custom"}}, v.Spec.Runtimes)
	var boxes v1alpha1.SandboxList
	require.NoError(t, c.List(ctx, &boxes))
	assert.Empty(t, boxes.Items)

	// Only the controller can publish readiness. Delivery reuses the selected Version.
	v.Status.Phase = v1alpha1.SandboxTemplatePhaseReady
	v.Status.ObservedGeneration = v.Generation
	require.NoError(t, c.Status().Update(ctx, &v))
	ref, err := i.resolveBuildRef(ctx, opts.Namespace, opts.Name)
	require.NoError(t, err)
	require.NotNil(t, ref)
	pinned, err := i.pinTemplateBuild(ctx, ref)
	require.NoError(t, err)
	box := pinned.Version
	assert.Equal(t, v.Name, box.Name)
	assert.Len(t, box.Spec.Template.Spec.Containers, 2)
	assert.Len(t, box.Spec.VolumeClaimTemplates, 1)
	require.Len(t, box.Spec.Template.Spec.Volumes, 1)
	claim := box.Spec.Template.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate
	assert.Equal(t, "dev", claim.Labels["env"])
	assert.Equal(t, "cache", claim.Annotations["example.com/note"])
	assert.Equal(t, v.Spec.PersistentContents, box.Spec.PersistentContents)
	assert.Equal(t, v.Spec.PauseStrategy, box.Spec.PauseStrategy)
}

func TestCreateStaticTemplateErrors(t *testing.T) {
	resource := schema.GroupResource{Resource: "sandboxtemplates"}
	for _, tt := range []struct {
		name  string
		cause error
		code  managererrors.ErrorCode
	}{
		{"policy denied", apierrors.NewForbidden(resource, "app", errors.New("denied by policy")), managererrors.ErrorInternal},
		{"invalid", apierrors.NewBadRequest("invalid template"), managererrors.ErrorBadRequest},
		{"unavailable", apierrors.NewServiceUnavailable("offline"), managererrors.ErrorUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, _ := NewTestInfra(t)
			i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return tt.cause
				},
			})
			_, err := i.CreateTemplate(t.Context(), infra.CreateTemplateOptions{
				Namespace: "team-a", Name: "app", BuildID: readyBuildID,
				Definition: infra.TemplateDefinition{PodWorkloadV1: []byte(`{"containers":[{"name":"app","image":"a"}]}`)},
			})
			assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			assert.ErrorIs(t, err, tt.cause)
		})
	}
}

func TestRejectStaticTemplate(t *testing.T) {
	i, c := NewTestInfra(t)
	i.sandboxLabelSelector = "scope=manager"
	for _, tt := range []struct{ spec, field string }{
		{`{"containers":[{"name":"app"}]}`, "image"},
		{`{"containers":[{"name":"app","image":" "}]}`, "image"},
		{`{"containers":[{"name":"app","image":"a"},{"name":"side"}]}`, "image"},
		{`{"containers":[{"name":"app","image":"a"}],"checkpoint":{"enable":true}}`, "checkpoint"},
		{`{"backend":"k8s"}`, "backend"},
		{`{"containers":[{"name":"app","image":"a"}],"persistentContents":["memory","unsupported"]}`, "persistentContents[1]"},
		{`{"containers":[{"name":"app","image":"a"}],"runtimes":[{}]}`, "runtimes[0].name"},
		{`{"containers":[{"name":"app","image":"a"}],"runtimes":[{"name":"agent-runtime"},{"name":"bad_name"}]}`, "runtimes[1].name"},
		{`{"containers":[{"name":"app","image":"a","securityContext":{"privileged":true}}]}`, "privileged"},
		{`{"containers":[{"name":"app","image":"a"}],"hostNetwork":true}`, "host"},
		{`{"containers":[{"name":"app","image":"a"}],"volumes":[{"name":"tmp","ephemeral":{"volumeClaimTemplate":{"metadata":{"annotations":{"agents.kruise.io/owner":"user"}}}}}]}`, "agents.kruise.io/owner"},
		{`{"containers":[{"name":"app","image":"a"}],"volumes":[{"name":"tmp","ephemeral":{"volumeClaimTemplate":{"metadata":{"labels":{"e2b.agents.kruise.io/template-name":"other"}}}}}]}`, "e2b.agents.kruise.io/template-name"},
		{`{"containers":[{"name":"app","image":"a"}],"volumes":[{"name":"host","hostPath":{"path":"/"}}]}`, "hostPath"},
	} {
		t.Run(tt.field, func(t *testing.T) {
			_, err := i.CreateTemplate(t.Context(), infra.CreateTemplateOptions{
				Namespace: "default", Name: "app", BuildID: readyBuildID,
				Definition: infra.TemplateDefinition{PodWorkloadV1: []byte(tt.spec)},
			})
			assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
			assert.ErrorContains(t, err, tt.field)
		})
	}
	var versions v1alpha1.SandboxTemplateList
	require.NoError(t, c.List(t.Context(), &versions))
	assert.Empty(t, versions.Items)
}
