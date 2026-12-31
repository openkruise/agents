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

package sandbox_manager

import (
	"context"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/templatebuild"
	testutils "github.com/openkruise/agents/test/utils"
)

func TestManagerWithoutPools(t *testing.T) {
	m, _ := setupTestManager(t)
	m.infra = struct{ infra.Infrastructure }{m.infra}
	pools, err := m.ListPools(t.Context(), "default")
	require.NoError(t, err)
	assert.Empty(t, pools)
	exists, err := m.HasPool(t.Context(), infra.HasPoolOptions{Namespace: "default", Name: "app", NoWait: true})
	require.NoError(t, err)
	assert.False(t, exists)
	_, err = m.GetPool(t.Context(), "default", "app")
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
}

func TestTemplatesWithoutBuildSupport(t *testing.T) {
	m, c := setupTestManager(t)
	ctx := t.Context()
	id := testutils.TemplateBuildID(7)
	createCatalogVersion(t, c, testutils.NewTemplateVersion("default", "app", id, v1alpha1.SandboxTemplatePhaseReady, 100))
	// Expose only ordinary Sandbox operations, even though the underlying store has a Build.
	m.infra = struct{ infra.Infrastructure }{m.infra}
	for _, tag := range []string{"", id} {
		build, err := m.ResolveTemplateBuild(ctx, "default", "app", tag)
		require.NoError(t, err)
		assert.Nil(t, build)
	}
	templates, err := m.ListTemplates(ctx, "default")
	require.NoError(t, err)
	require.Len(t, templates, 1, "template listing does not require the optional build provider")
	assert.Equal(t, "app", templates[0].Name)
	entry, err := m.GetTemplateBuildGroup(ctx, "default", "default", "app")
	require.NoError(t, err)
	assert.Nil(t, entry)
	exists, err := m.TemplateExists(ctx, "default", "app")
	require.NoError(t, err)
	assert.False(t, exists)
	handled, err := m.DeleteCatalogTemplate(ctx, "default", "default", "app")
	require.NoError(t, err)
	assert.False(t, handled)

	_, err = m.CreateTemplateBuild(ctx, "default", infra.CreateTemplateBuildOptions{CPUCount: 1, MemoryMB: 768})
	assert.ErrorIs(t, err, managererrors.ErrTemplateBuildUnsupported)
	err = m.SubmitTemplateBuild(ctx, infra.SubmitTemplateBuildOptions{BuildID: id, Image: "busybox:1.37"})
	assert.ErrorIs(t, err, managererrors.ErrTemplateBuildUnsupported)
	_, err = m.GetTemplateBuild(ctx, infra.GetTemplateBuildOptions{BuildID: id})
	assert.ErrorIs(t, err, managererrors.ErrTemplateBuildUnsupported)
	_, _, err = m.PrepareTemplateUpload(ctx, "default", "app")
	assert.ErrorIs(t, err, managererrors.ErrTemplateBuildUnsupported)
	_, err = m.ListTemplateTags(ctx, "default", "app")
	assert.ErrorIs(t, err, managererrors.ErrTemplateBuildUnsupported)
	_, err = m.AssignTemplateTags(ctx, "default", "app", "", []string{"prod"})
	assert.ErrorIs(t, err, managererrors.ErrTemplateBuildUnsupported)
	err = m.RemoveTemplateTags(ctx, "default", "app", []string{"prod"})
	assert.ErrorIs(t, err, managererrors.ErrTemplateBuildUnsupported)
}

func TestCreateTemplateBuild(t *testing.T) {
	m, c := setupTestManager(t)
	opts := infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 1024, OpenKruise: infra.OpenKruiseTemplateBuildOptions{Runtimes: []string{"custom", "agent-runtime", "custom"}}}
	for _, invalid := range []struct{ cpu, memory int64 }{{0, 1024}, {-1, 1024}, {1, 0}, {1, math.MaxInt64/(1024*1024) + 1}} {
		bad := opts
		bad.CPUCount, bad.MemoryMB = invalid.cpu, invalid.memory
		_, err := m.CreateTemplateBuild(t.Context(), bad.Namespace, bad)
		assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err), invalid)
	}
	interceptCatalogClient(m, interceptor.Funcs{
		// The fake client's Create ignores cancellation. Match client-go's preflight check.
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			t.Error("reservation must not scan siblings")
			return errors.New("unexpected list")
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	id, err := m.CreateTemplateBuild(ctx, opts.Namespace, opts)
	assert.Empty(t, id)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))

	opts.BuildSandboxID = "caller-supplied"
	first, err := m.CreateTemplateBuild(t.Context(), opts.Namespace, opts)
	require.NoError(t, err)
	second, err := m.CreateTemplateBuild(t.Context(), opts.Namespace, opts)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	for _, id := range []string{first, second} {
		assert.True(t, templatebuild.ValidID(id), id)
		var v v1alpha1.SandboxTemplate
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: opts.Namespace, Name: "st-" + id}, &v))
		assert.Equal(t, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom"}}, v.Spec.Runtimes)
		assert.Equal(t, id, v.Labels[v1alpha1.LabelSandboxID])
		assert.Nil(t, v.DeletionTimestamp)
		assert.Empty(t, v.Status.Phase)
	}
}

func TestPrepareTemplateUpload(t *testing.T) {
	m, c := setupTestManager(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	id, token, err := m.PrepareTemplateUpload(ctx, "default", "app")
	assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
	assert.Empty(t, id)
	assert.Empty(t, token)

	runtimeURL, _ := testutils.NewInitRecorder(t, nil)
	// A newer reservation in another namespace must not influence selection.
	require.NoError(t, c.Create(t.Context(), testutils.NewTemplateVersion("other", "app", testutils.TemplateBuildID(10), "", 300)))
	var previous string
	for index, buildID := range []string{testutils.TemplateBuildID(10), testutils.TemplateBuildID(11)} {
		v := testutils.NewTemplateVersion("default", "app", buildID, "", int64(100+index))
		v.Spec.Template.Spec.Containers[0].Image = ""
		require.NoError(t, c.Create(t.Context(), v))
		testutils.CreateBuildWorker(t, c, v, runtimeURL)
		id, token, err := m.PrepareTemplateUpload(t.Context(), v.Namespace, "app")
		require.NoError(t, err)
		assert.Equal(t, v.Namespace+"--"+v.Name, id)
		route, ok := m.proxy.LoadRoute(id)
		require.True(t, ok)
		assert.True(t, route.TemplateBuild)
		assert.True(t, token != "" && token == route.AccessToken && token != previous, "each Build publishes its own token")
		previous = token
	}
}

func TestBuildSandboxShortID(t *testing.T) {
	m, c := setupTestManager(t, config.SandboxManagerOptions{EnableShortSandboxID: true, ShortSandboxIDPrefix: "prod-"})
	ctx := t.Context()
	opts := infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 768}
	id, err := m.CreateTemplateBuild(ctx, opts.Namespace, opts)
	require.NoError(t, err)
	var version v1alpha1.SandboxTemplate
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: "st-" + id}, &version))
	const shortID = "prod-aaaaaaaaaaaac"
	require.Equal(t, shortID, version.Labels[v1alpha1.LabelSandboxID])
	runtimeURL, _ := testutils.NewInitRecorder(t, nil)
	testutils.CreateBuildWorker(t, c, &version, runtimeURL)
	generateErr := errors.New("generator unavailable")
	m.generateSandboxID = func() (string, error) { return "", generateErr }
	for range 2 {
		workerID, _, err := m.PrepareTemplateUpload(ctx, opts.Namespace, opts.Name)
		require.NoError(t, err)
		require.Equal(t, shortID, workerID)
	}
	route, ok := m.proxy.LoadRoute(shortID)
	require.True(t, ok)
	assert.Equal(t, version.Name, route.Name)
	_, err = m.CreateTemplateBuild(ctx, opts.Namespace, opts)
	assert.ErrorIs(t, err, generateErr)
}

func TestPrepareTemplateUploadTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := setupTestManager(t)
		_, err := m.CreateTemplateBuild(t.Context(), "default", infra.CreateTemplateBuildOptions{
			Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 768,
		})
		require.NoError(t, err)

		// Leave the worker pending to exercise both the Manager and Infra deadlines.
		start := time.Now()
		_, _, err = m.PrepareTemplateUpload(t.Context(), "default", "app")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 60*time.Second, time.Since(start))
	})
}

func TestSubmitTemplateBuild(t *testing.T) {
	m, c := setupTestManager(t)
	opts := infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 1024, OpenKruise: infra.OpenKruiseTemplateBuildOptions{Runtimes: []string{"custom"}}}
	for _, capture := range []bool{false, true} {
		id, err := m.CreateTemplateBuild(t.Context(), opts.Namespace, opts)
		require.NoError(t, err)
		submit := infra.SubmitTemplateBuildOptions{Namespace: opts.Namespace, Name: opts.Name, BuildID: id,
			Image: "busybox:1.37", OpenKruise: infra.OpenKruiseTemplateBuildOptions{Runtimes: []string{"custom", "custom"}}}
		if capture {
			submit.Steps = []templatebuild.Step{{Command: &templatebuild.Command{Command: "echo ready"}}}
		}
		require.NoError(t, m.SubmitTemplateBuild(t.Context(), submit))
		var v v1alpha1.SandboxTemplate
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: opts.Namespace, Name: "st-" + id}, &v))
		assert.Equal(t, capture, v.Spec.Checkpoint != nil && v.Spec.Checkpoint.Enable, "OpenKruise derives capture from steps")
	}
}

func TestTemplateBuildValidationBeforeRead(t *testing.T) {
	m, _ := setupTestManager(t)
	// A cache lookup with this context would fail; malformed inputs must still get their validation errors.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Reservation generates UUIDv4. Lookup accepts other UUID versions too.
	const validID = "0192d399-0496-7a43-bf08-0c0e78650d27"
	err := m.SubmitTemplateBuild(ctx, infra.SubmitTemplateBuildOptions{BuildID: validID, Image: "INVALID IMAGE"})
	assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	err = m.SubmitTemplateBuild(ctx, infra.SubmitTemplateBuildOptions{BuildID: validID, Image: "busybox:1.37"})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
	invalidID := "st-" + validID
	err = m.SubmitTemplateBuild(ctx, infra.SubmitTemplateBuildOptions{BuildID: invalidID, Image: "busybox:1.37"})
	assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	_, err = m.GetTemplateBuild(ctx, infra.GetTemplateBuildOptions{BuildID: invalidID})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	_, err = m.GetTemplateBuild(ctx, infra.GetTemplateBuildOptions{BuildID: validID})
	assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
	assert.ErrorIs(t, err, context.Canceled)
}

func TestCreateStaticBuildSkipsPoolLookup(t *testing.T) {
	m, c := setupTestManager(t)
	id := testutils.TemplateBuildID(0)
	build := testutils.NewTemplateVersion("default", "app", id, v1alpha1.SandboxTemplatePhaseReady, 100)
	createCatalogVersion(t, c, build)
	buildReads := 0
	interceptCatalogClient(m, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isBuild := obj.(*v1alpha1.SandboxTemplate); isBuild && key == client.ObjectKeyFromObject(build) {
				buildReads++
				if buildReads > 1 {
					return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, key.Name)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	_, err := m.CreateSandbox(t.Context(), CreateSandboxOptions{Infra: infra.CreateSandboxOptions{
		Source:    "app:" + id,
		Namespace: build.Namespace,
		User:      "user",
	}})
	require.Error(t, err)
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	assert.ErrorContains(t, err, "template build "+id)
	assert.Equal(t, 2, buildReads, "creation must attempt the selected version without a pool")
}

func TestCreateTemplate(t *testing.T) {
	m, c := setupTestManager(t, config.SandboxManagerOptions{SandboxLabelSelector: "scope=manager"})
	const spec = `{"containers":[{"name":"app","image":"busybox"}]}`
	ctx := t.Context()
	for _, def := range []TemplateDefinition{
		{Labels: map[string]string{v1alpha1.LabelTemplateName: "other"}},
		{Annotations: map[string]string{v1alpha1.AnnotationRestoreFrom: "other"}},
		{Labels: map[string]string{"scope": "other"}},
	} {
		def.PodWorkloadV1 = []byte(spec)
		_, err := m.CreateTemplate(ctx, "team-a", "team-a", "app", def)
		assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	}
	def := TemplateDefinition{PodWorkloadV1: []byte(spec)}
	var previous string
	for _, ns := range []string{"team-a", "team-b"} {
		info, err := m.CreateTemplate(ctx, ns, ns, "app", def)
		require.NoError(t, err)
		assert.Equal(t, ns, info.Namespace)
		require.NotNil(t, info.Catalog)
		id := info.Catalog.Build.BuildID
		assert.True(t, templatebuild.ValidID(id))
		assert.NotEqual(t, previous, id)
		previous = id
		_, err = m.CreateTemplate(ctx, ns, ns, "app", def)
		assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
	}
	var versions v1alpha1.SandboxTemplateList
	require.NoError(t, c.List(ctx, &versions))
	assert.Len(t, versions.Items, 2)
}

// Model two writers that read the same empty index before either Version
// becomes visible. Distinct IDs keep both reservations in one logical group.
func TestCreateTemplateBeforeInformerSync(t *testing.T) {
	m, _ := setupTestManager(t)
	lists := 0
	interceptCatalogClient(m, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		lists++
		if lists <= 3 { // Both create checks and the first detail poll miss.
			return nil
		}
		return c.List(ctx, list, opts...)
	}})
	ctx := t.Context()
	for range 2 {
		_, err := m.CreateTemplate(ctx, "team-a", "team-a", "app", TemplateDefinition{PodWorkloadV1: []byte(`{"containers":[{"name":"app","image":"app"}]}`)})
		require.NoError(t, err)
	}
	info, err := m.GetTemplate(ctx, "team-a", "app")
	require.NoError(t, err)
	require.Len(t, info.Revisions, 2)
	templates, err := m.ListTemplates(ctx, "team-a")
	require.NoError(t, err)
	require.Len(t, templates, 1)
}
