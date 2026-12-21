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

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLayeringPatterns(t *testing.T) {
	tests := []struct {
		name, file, src, rule string
		want                  int
	}{
		{
			name: "public snapshot ID and backend artifact have distinct owners",
			file: "pkg/servers/e2b/create.go",
			src: `import neutral "github.com/openkruise/agents/pkg/sandbox-manager/infra"
func (sc *Controller) resolveSource() (source string, build *neutral.TemplateBuild, err error) { return }
func (sc *Controller) choose(cp neutral.CheckpointInfo) {
    _ = cp.CheckpointID
    _, build, _ := sc.resolveSource()
    chosen := build
    if chosen.CheckpointID != "" {}
}
func field(b *neutral.TemplateBuild) string { return b.CheckpointID }
`,
			rule: "api-build-artifact",
			want: 2,
		},
		{
			name: "catalog and delivery inputs carry Build artifacts",
			file: "pkg/servers/e2b/templates.go",
			src: `import manager "github.com/openkruise/agents/pkg/sandbox-manager"
import neutral "github.com/openkruise/agents/pkg/sandbox-manager/infra"
func (sc *Controller) inspectCatalog(entry *manager.TemplateEntry, opts neutral.ClaimSandboxOptions) {
    if entry.Build.CheckpointID != "" {}
    _ = opts.TemplateBuild.CheckpointID
    found, _ := sc.manager.GetCatalogEntry(ctx, ns, ns, name)
    _ = found.LatestBuild.CheckpointID
    entries, _ := sc.manager.ListTemplateCatalog(ctx, ns)
    _ = entries[0].Build.CheckpointID
    for _, item := range entries {
        _ = item.Build.CheckpointID
    }
}
`,
			rule: "api-build-artifact",
			want: 5,
		},
		{
			name: "E2B helper declared in a sibling file and optional Build assignments",
			file: "pkg/servers/e2b/templates.go",
			src: `import neutral "github.com/openkruise/agents/pkg/sandbox-manager/infra"
func (sc *Controller) create(build *neutral.TemplateBuild, skip bool) {
    if skip { build = nil }
    if build != nil && build.CheckpointID != "" {}
    _, chosen, _ := sc.resolveCreateSource(ctx, user, name)
    if skip { chosen = nil }
    if chosen != nil && chosen.CheckpointID != "" {}
}`,
			rule: "api-build-artifact",
			want: 2,
		},
		{
			name: "API bypass on the Manager built in Controller.Init",
			file: "pkg/servers/e2b/core.go",
			src: `import mgr "github.com/openkruise/agents/pkg/sandbox-manager"
func (sc *Controller) Init() {
    m, _ := mgr.NewSandboxManagerBuilder(opts).WithSandboxInfra().WithMemberlistPeers().Build()
    _ = m.SystemKubernetes()
    m.GetInfra().ListTemplates(ctx, "")
}`,
			rule: "api-infra-bypass",
			want: 1,
		},
		{
			name: "Manager options wrap the selected Build",
			file: "pkg/servers/e2b/create.go",
			src: `import mgr "github.com/openkruise/agents/pkg/sandbox-manager"
func choose(claim mgr.ClaimSandboxOptions) {
    opts := mgr.CloneSandboxOptions{Infra: infraOpts}
    if opts.Infra.TemplateBuild.CheckpointID != "" {}
    if claim.Infra.TemplateBuild.CheckpointID != "" {}
}`,
			rule: "api-build-artifact",
			want: 2,
		},
		{
			name: "self-referencing alias",
			file: "pkg/servers/e2b/create.go",
			src: `type Loop = Loop
func invalid(b *Loop) { _ = b.CheckpointID }`,
		},
		{
			name: "concrete Infra method through an existing import",
			file: "pkg/servers/e2b/create.go",
			src: `import backend "github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
func bad() { _ = backend.NewInfraBuilder; _ = backend.NewInfraBuilder }`,
			rule: "api-infra-bypass",
			want: 3,
		},
		{
			name: "qualified runtime constant and local shadow",
			file: "pkg/sandbox-manager/templates.go",
			src: `import kube "github.com/openkruise/agents/api/v1alpha1"
func bad() { _ = kube.RuntimeConfigForInjectAgentRuntime }
func ok(kube struct{ RuntimeConfigForInjectAgentRuntime string }) {
    _ = kube.RuntimeConfigForInjectAgentRuntime
}`,
			rule: "manager-runtime-injection",
			want: 1,
		},
		{
			name: "neutral processing after runtime injection moves to the backend",
			file: "pkg/sandbox-manager/templates.go",
			src: `func templateRuntimes(names []string) []string { return names }
func submit() { opts.Runtimes = templateRuntimes(nil) }`,
		},
		{
			name: "concrete backend state in Manager",
			file: "pkg/sandbox-manager/templates.go",
			src: `import kube "github.com/openkruise/agents/api/v1alpha1"
var obj kube.SandboxTemplate`,
			rule: "manager-backend-state",
			want: 1,
		},
		{
			name: "neutral backend identity",
			file: "pkg/servers/e2b/routes.go",
			src: `import infraid "github.com/openkruise/agents/pkg/sandbox-manager/infra/id"
var id = infraid.OpenKruise`,
		},
		{
			name: "Manager startup wiring",
			file: "pkg/sandbox-manager/core_infra.go",
			src: `import backend "github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
func (b *SandboxManagerBuilder) WithSandboxInfra() { _ = backend.NewInfraBuilder }
func (b *SandboxManagerBuilder) Build(i any) { _, _ = i.(*backend.Infra) }`,
		},
		{
			name: "native reads during Manager startup",
			file: "pkg/sandbox-manager/core.go",
			src: `import infracache "github.com/openkruise/agents/pkg/cache"
func (b *SandboxManagerBuilder) WithSandboxInfra() {
    cache, err := infracache.NewCacheWithHealth(mgr, health, false)
    if err != nil { return }
    cache.EnableTemplateBuilds()
    cache.WithVolumeInformers()
    cache.ListLiveSandboxesByOwner(ctx, "")
    cache.GetClient()
}`,
			rule: "manager-backend-state",
			want: 2,
		},
		{
			name: "local Manager accessor reaches the backend cache",
			file: "pkg/sandbox-manager/api.go",
			src: `func (m *SandboxManager) read() {
    m.GetInfra().GetCache().ListLiveSandboxesByOwner(ctx, owner)
}`,
			rule: "manager-backend-state",
			want: 1,
		},
		{
			name: "Manager Kubernetes client on neutral interface",
			file: "pkg/sandbox-manager/infra/interface.go",
			src: `import "github.com/openkruise/agents/pkg/sandbox-manager/clients"
type Contract interface { Client() clients.K8sClient }`,
			rule: "infra-native-contract",
			want: 2,
		},
		{
			name: "generated Sandbox client on neutral interface",
			file: "pkg/sandbox-manager/infra/interface.go",
			src: `import "github.com/openkruise/agents/client/clientset/versioned"
type Contract interface { Client() versioned.Interface }`,
			rule: "infra-native-contract",
			want: 2,
		},
		{
			name: "Manager process coordination uses the system Kubernetes cache",
			file: "pkg/sandbox-manager/system_kubernetes.go",
			src: `import "sigs.k8s.io/controller-runtime/pkg/cluster"
func coordinate(kube cluster.Cluster) { _ = kube.GetCache() }`,
		},
		{
			name: "neutral contract leaks native object",
			file: "pkg/sandbox-manager/infra/types.go",
			src: `import storage "k8s.io/api/storage/v1"
type Leaks struct { Class *storage.StorageClass }`,
			rule: "infra-native-contract",
			want: 2,
		},
		{
			name: "runtime object while preserving utility",
			file: "pkg/sandbox-manager/infra/types.go",
			src: `import native "k8s.io/apimachinery/pkg/runtime"
var _ = native.Encode
type Contract interface { Get() native.Object }`,
			rule: "infra-native-contract",
			want: 1,
		},
		{
			name: "native metadata list on neutral interface",
			file: "pkg/sandbox-manager/infra/interface.go",
			src: `import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
type Contract interface { ListNative() (*metav1.PartialObjectMetadataList, error) }`,
			rule: "infra-native-contract",
			want: 2,
		},
		{
			name: "cluster exposes native clients on neutral interface",
			file: "pkg/sandbox-manager/infra/interface.go",
			src: `import "sigs.k8s.io/controller-runtime/pkg/cluster"
type Contract interface { Get() cluster.Cluster }`,
			rule: "infra-native-contract",
			want: 2,
		},
		{
			name: "controller cache on neutral interface",
			file: "pkg/sandbox-manager/infra/interface.go",
			src: `import native "sigs.k8s.io/controller-runtime/pkg/cache"
type Contract interface { Get() native.Cache }`,
			rule: "infra-native-contract",
			want: 2,
		},
		{
			name: "concrete Infra depends on API",
			file: "pkg/sandbox-manager/infra/sandboxcr/clone.go",
			src: `import protocol "github.com/openkruise/agents/pkg/servers/e2b/models"
func bad() { _ = protocol.Template{} }`,
			rule: "api-dependency",
			want: 2,
		},
		{
			name: "concrete Infra configures native runtime",
			file: "pkg/sandbox-manager/infra/sandboxcr/clone.go",
			src: `import kube "github.com/openkruise/agents/api/v1alpha1"
func allowed() { _ = kube.RuntimeConfigForInjectAgentRuntime }`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := inspect(tt.file, []byte("package fixture\n"+tt.src), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tt.want {
				t.Fatalf("got %d findings, want %d: %+v", len(got), tt.want, got)
			}
			for _, finding := range got {
				if !strings.HasPrefix(finding.key.rule, tt.rule+":") {
					t.Errorf("got %q, want rule %q", finding.key.rule, tt.rule)
				}
			}
		})
	}
}

func TestBuildArtifactUse(t *testing.T) {
	key := func(statement string) violationKey {
		t.Helper()
		src := `package e2b
import neutral "github.com/openkruise/agents/pkg/sandbox-manager/infra"
func clone(build neutral.TemplateBuild) { ` + statement + ` }`
		got, err := inspect("pkg/servers/e2b/create.go", []byte(src), nil)
		if err != nil || len(got) != 1 {
			t.Fatalf("inspect %s: %v, %v", statement, got, err)
		}
		return got[0].key
	}
	const before = `package e2b
import neutral "github.com/openkruise/agents/pkg/sandbox-manager/infra"
func (sc *Controller) clone(build neutral.TemplateBuild) { infraOpts.CheckPointID = build.CheckpointID }`
	check := func(src string) []violation {
		t.Helper()
		result, err := inspect("pkg/servers/e2b/create.go", []byte(src), nil)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	original := key("infraOpts.CheckPointID = build.CheckpointID")
	base := check(before)
	renamed := check(strings.Replace(before, "clone(", "cloneTemplate(", 1))
	if len(base) != 1 || len(renamed) != 1 || base[0].key != renamed[0].key {
		t.Error("pure method rename was treated as a new violation")
	}
	reused := check(strings.Replace(before, "infraOpts.CheckPointID = build.CheckpointID", `
    id := build.CheckpointID
    infraOpts.CheckPointID = id
    if id != "" { restore() }`, 1))
	if len(reused) < 2 || reused[len(reused)-1].pos.Line != 6 {
		t.Errorf("missed a new decision using a local copy: %v", reused)
	}
	flag := check(strings.Replace(before, "infraOpts.CheckPointID = build.CheckpointID", `
    captured := build.CheckpointID != ""
    if captured { restore() }`, 1))
	if len(flag) != 2 || flag[1].pos.Line != 5 {
		t.Errorf("missed a new decision using a local flag: %v", flag)
	}
	reassigned := check(strings.Replace(before, "infraOpts.CheckPointID = build.CheckpointID", `var id string
    id = build.CheckpointID
    infraOpts.CheckPointID = id
    if id != "" { restore() }`, 1))
	if len(newViolations(base, reassigned)) == 0 {
		t.Fatal("assignment to a local variable was hidden by a legacy field write")
	}
	assigned := strings.Replace(before, "infraOpts.CheckPointID = build.CheckpointID", `var id string
    id = build.CheckpointID
    use(id)`, 1)
	branched := strings.Replace(assigned, "use(id)", `use(id)
    if id != "" { restore() }`, 1)
	if got := newViolations(check(assigned), check(branched)); len(got) != 1 || got[0].pos.Line != 6 {
		t.Fatalf("missed new branch on a previously assigned local: %v", got)
	}
	copied := strings.Replace(assigned, "use(id)", `saved := id
    id = ""
    use(saved)`, 1)
	useCopy := strings.Replace(copied, "use(saved)", `use(saved)
    if saved != "" { restore() }`, 1)
	if got := newViolations(check(copied), check(useCopy)); len(got) != 1 || got[0].pos.Line != 8 {
		t.Fatalf("reassignment hid a branch on an earlier copy: %v", got)
	}
	if original != key("cloneOpts.CheckPointID = build.CheckpointID") {
		t.Fatal("renaming the local destination widened an existing violation")
	}
	if original == key(`infraOpts.CheckPointID = "checkpoint-" + build.CheckpointID`) {
		t.Fatal("a legacy field write hid a new rewrite of the backend ID")
	}
	if key(`switch build.CheckpointID { case "": claim() }`) ==
		key(`switch build.CheckpointID { case "": claim(); case "known": restore() }`) {
		t.Fatal("a legacy switch hid a new dependency on the backend ID")
	}
	condition := key(`if build.CheckpointID != "" {}`)
	if condition == key(`if strings.HasPrefix(build.CheckpointID, "checkpoint-") {}`) {
		t.Fatal("a legacy condition hid a new dependency on the backend ID format")
	}
	if original == condition {
		t.Fatal("using the artifact as a condition was hidden by an existing assignment")
	}
}

// Exercise the real template delivery change when repository history is
// available. The PR job checks out full history, local clones may be shallow.
func TestTemplateDeliveryHistory(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))
	const delivery = "8579a15456126a95abc76abaf51e262494a5971e"
	if _, err := commit(delivery + "^"); err != nil {
		t.Skipf("template delivery history unavailable: %v", err)
	}
	var diagnostics bytes.Buffer
	passed, err := check(delivery+"^", delivery, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	if passed || strings.Count(diagnostics.String(), buildArtifact) != 3 ||
		strings.Count(diagnostics.String(), runtimeInjection) != 3 {
		t.Fatalf("expected three API artifact reads, the runtime constant and both Manager calls: %s", &diagnostics)
	}
	diagnostics.Reset()
	passed, err = check(delivery, delivery, &diagnostics)
	if err != nil || !passed {
		t.Fatalf("unchanged baseline: %v %s", err, &diagnostics)
	}
}

func TestLayeringIncrement(t *testing.T) {
	t.Chdir(t.TempDir())
	runGit := func(args ...string) string {
		t.Helper()
		out, err := git(args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(file, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checkTree := func(base, head string, expected ...string) {
		t.Helper()
		var diagnostics bytes.Buffer
		passed, err := check(base, head, &diagnostics)
		if err != nil {
			t.Fatal(err)
		}
		if passed != (len(expected) == 0) {
			t.Fatalf("got pass=%t, want %d diagnostics: %s", passed, len(expected), &diagnostics)
		}
		output := strings.Split(strings.TrimSuffix(diagnostics.String(), "\n"), "\n")
		if len(expected) != 0 && len(output) != len(expected) {
			t.Fatalf("got %d diagnostics, want %d: %s", len(output), len(expected), &diagnostics)
		}
		for _, occurrence := range expected {
			if !strings.Contains(diagnostics.String(), occurrence) {
				t.Errorf("missing %q in diagnostics: %s", occurrence, &diagnostics)
			}
		}
	}
	runGit("init", "-q")
	const api = "pkg/servers/e2b/create.go"
	const renamed = "pkg/servers/e2b/create_sandbox.go"
	const managerFile = "pkg/sandbox-manager/templates.go"
	const backend = "pkg/sandbox-manager/infra/sandboxcr/resource.go"
	const contract = "pkg/sandbox-manager/infra/resource.go"
	const apiSource = `package e2b
import neutral "github.com/openkruise/agents/pkg/sandbox-manager/infra"
func (sc *Controller) resolveCreateSource() (string, *neutral.TemplateBuild, error) { return "", nil, nil }
func historical(b *neutral.TemplateBuild) string { return b.CheckpointID }
`
	const managerSource = `package sandboxmanager
import kube "github.com/openkruise/agents/api/v1alpha1"
var historical = kube.RuntimeConfigForInjectAgentRuntime
func templateRuntimes(input []string) []string { return append([]string{kube.RuntimeConfigForInjectAgentRuntime}, input...) }
func submit(names []string) {
    if len(names) != 0 { templateRuntimes(names) }
}
`
	const backendSource = `package sandboxcr
import kube "k8s.io/apimachinery/pkg/runtime"
type Resource interface { Get() kube.Object }
`
	const clients = "pkg/sandbox-manager/clients/client.go"
	const clientSource = `package clients
import sandboxclient "github.com/openkruise/agents/client/clientset/versioned"
type SandboxClient sandboxclient.Interface
`
	write(clients, clientSource)
	write(api, apiSource)
	write(managerFile, managerSource)
	write(backend, backendSource)
	runGit("add", ".")
	save := func() string {
		// Record a fixture snapshot without creating a branch or invoking hooks.
		return runGit("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
			"commit-tree", runGit("write-tree"), "-m", "Fixture")
	}
	base := save()
	checkTree(base, "")
	write("pkg/servers/e2b/testdata/invalid.go", "invalid Go fixture")
	write("pkg/servers/e2b/fixture_test.go", apiSource)
	checkTree(base, "")
	write(managerFile, strings.Replace(managerSource, "len(names) != 0", "len(names) != 0 && enabled", 1))
	checkTree(base, "")
	const sibling = "pkg/sandbox-manager/submit.go"
	write(sibling, "package sandboxmanager\nfunc other() { templateRuntimes(nil) }")
	checkTree(base, "", sibling+":2:")
	write(managerFile, strings.Replace(managerSource, "return append([]string{kube.RuntimeConfigForInjectAgentRuntime}, input...)", "return input", 1))
	checkTree(base, "")
	write(managerFile, strings.ReplaceAll(managerSource, "templateRuntimes", "injectAgent"))
	write(sibling, "package sandboxmanager\nfunc other() { injectAgent(nil) }")
	checkTree(base, "", sibling+":2:")
	write(sibling, "package sandboxmanager\n")
	write(managerFile, managerSource+`func reuse(names []string) {
    inject := templateRuntimes
    _ = inject(names)
}
`)
	checkTree(base, "", managerFile+":9:")
	write(managerFile, strings.Replace(managerSource, "if len(names) != 0 { templateRuntimes(names) }", "templateRuntimes(names)", 1))
	checkTree(base, "", managerFile+":6:")
	write(managerFile, strings.Replace(managerSource, "templateRuntimes(names) }", "templateRuntimes(names); report() }", 1))
	checkTree(base, "")
	write(managerFile, strings.Replace(managerSource, "templateRuntimes(names) }", "templateRuntimes(names) } else { templateRuntimes(nil) }", 1))
	checkTree(base, "", managerFile+":6:")
	write(managerFile, managerSource)
	write(clients, clientSource+`func read(cfg *rest.Config) {
    client := sandboxclient.NewForConfigOrDie(cfg)
    client.ApiV1alpha1().Sandboxes(ns).Get(ctx, name, opts)
}
`)
	checkTree(base, "", clients+":5:")
	write(clients, clientSource)

	// Both conditions have the same rule, symbol and use. Report the new
	// condition in CreateSandbox even though it precedes the old one.
	const oldBranch = `func existing(b *neutral.TemplateBuild) {
    if b.CheckpointID != "" { restore() }
}
`
	const newBranch = `func (sc *Controller) CreateSandbox() {
    _, build, _ := sc.resolveCreateSource()
    if build != nil && build.CheckpointID != "" { restore() }
}
`
	write(api, apiSource+oldBranch)
	runGit("add", api)
	withBranch := save()
	write(api, apiSource+strings.Replace(oldBranch, `b.CheckpointID != ""`, `strings.HasPrefix(b.CheckpointID, "checkpoint-")`, 1))
	checkTree(withBranch, "", api+":6:")
	write(api, apiSource+strings.Replace(oldBranch, "restore()", "restoreWithTimeout()", 1))
	checkTree(withBranch, "")
	write(api, apiSource+strings.Replace(oldBranch, "existing(", "added(", 1)+oldBranch)
	checkTree(withBranch, "", api+":6:")
	write(api, apiSource+newBranch+oldBranch)
	checkTree(withBranch, "", api+":7:")
	write(api, apiSource+newBranch)
	checkTree(withBranch, "", api+":7:")
	write(api, apiSource+strings.Replace(oldBranch, "existing(", "renamed(", 1))
	checkTree(withBranch, "")
	write(api, apiSource)
	runGit("add", api)
	if err := os.Rename(api, renamed); err != nil {
		t.Fatal(err)
	}
	checkTree(base, "")
	runGit("add", "-A")
	checkTree(base, save())

	write(renamed, apiSource+`func (sc *Controller) CreateSandbox() {
    _, build, _ := sc.resolveCreateSource()
    if build.CheckpointID != "" {}
    _, _ = sc.manager.GetInfra().ListTemplates(ctx, "ns")
}
`)
	write(managerFile, managerSource+`func (m *SandboxManager) crossedBoundary() {
    _ = kube.RuntimeConfigForInjectAgentRuntime
    _, _ = m.infra.GetCache().ListLiveSandboxesByOwner(ctx, "owner")
}
`)
	if err := os.Rename(backend, contract); err != nil {
		t.Fatal(err)
	}
	checkTree(base, "", renamed+":7:", renamed+":8:", managerFile+":9:", managerFile+":10:", contract+":3:")
}
