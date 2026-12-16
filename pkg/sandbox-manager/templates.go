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
	"math"
	"regexp"
	"slices"
	"time"

	"github.com/distribution/reference"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/logs"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

const (
	templateRequestTimeout = 30 * time.Second
	templateBuildIDLength  = 20
)

var templateBuildIDPattern = regexp.MustCompile("^" + sandboxtemplate.BuildIDPrefix + "[a-z0-9]{20}$")

func (m *SandboxManager) CreateTemplateBuild(ctx context.Context, opts infra.CreateTemplateBuildOptions) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", managererrors.WrapError(managererrors.ErrorUnavailable, err, "create template build: %v", err)
	}
	if opts.CPUCount <= 0 || opts.MemoryMB <= 0 || opts.MemoryMB > math.MaxInt64/(1024*1024) {
		return "", managererrors.NewError(managererrors.ErrorBadRequest, "template build CPU and memory must be positive")
	}
	opts.BuildID = sandboxtemplate.BuildIDPrefix + utils.RandStringN(templateBuildIDLength)
	opts.Runtimes = templateRuntimes(opts.Runtimes)
	if err := m.infra.CreateTemplateBuild(ctx, opts); err != nil {
		return "", err
	}
	log := klog.FromContext(ctx).WithValues("namespace", opts.Namespace, "template", opts.Name, "buildID", opts.BuildID)
	log.Info("template build reserved")
	// Best-effort: submission independently rejects superseded Drafts, so a
	// failed deletion only delays the holder's visible failure.
	if err := m.infra.SupersedeTemplateBuilds(ctx, infra.SupersedeTemplateBuildsOptions{Namespace: opts.Namespace, Name: opts.Name, KeepBuildID: opts.BuildID}); err != nil {
		log.Error(err, "failed to supersede older template builds")
	}
	return opts.BuildID, nil
}

// SubmitTemplateBuild accepts the definition of a reserved Build once.
func (m *SandboxManager) SubmitTemplateBuild(ctx context.Context, opts infra.SubmitTemplateBuildOptions) error {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if !templateBuildIDPattern.MatchString(opts.BuildID) {
		return managererrors.NewError(managererrors.ErrorBadRequest, "invalid template build ID %q", opts.BuildID)
	}
	if _, err := reference.ParseNormalizedNamed(opts.Image); err != nil {
		return managererrors.WrapError(managererrors.ErrorBadRequest, err, "template build image %q is invalid", opts.Image)
	}
	// Provisioning effects are published through a filesystem capture.
	opts.CaptureFilesystem = len(opts.Steps) > 0
	if len(opts.Runtimes) > 0 {
		opts.Runtimes = templateRuntimes(opts.Runtimes)
	}
	return m.infra.SubmitTemplateBuild(ctx, opts)
}

func templateRuntimes(names []string) []string {
	runtimes := []string{v1alpha1.RuntimeConfigForInjectAgentRuntime}
	for _, name := range names {
		if !slices.Contains(runtimes, name) {
			runtimes = append(runtimes, name)
		}
	}
	return runtimes
}

// PrepareTemplateUpload initializes the active Draft and returns its published
// Sandbox ID and existing runtime access token.
func (m *SandboxManager) PrepareTemplateUpload(ctx context.Context, namespace, name string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	start := time.Now()
	sandbox, err := m.infra.PrepareBuildSandboxForUpload(ctx, namespace, name, runtimeconfig.NewDefaultAccessToken())
	if err != nil {
		return "", "", err
	}
	if err := m.syncRoute(ctx, sandbox); err != nil {
		return "", "", managererrors.WrapError(managererrors.ErrorUnavailable, err, "publish build upload route")
	}
	sandboxID := sandbox.GetSandboxID()
	klog.FromContext(ctx).V(logs.DebugLogLevel).Info("template upload route ready", "namespace", namespace, "template", name, "sandboxID", sandboxID, "cost", time.Since(start))
	return sandboxID, utils.GetAccessToken(sandbox), nil
}

func (m *SandboxManager) GetTemplateBuild(ctx context.Context, opts infra.GetTemplateBuildOptions) (infra.TemplateBuild, error) {
	// Status lookups treat unknown IDs as missing without waiting for cache propagation.
	if !templateBuildIDPattern.MatchString(opts.BuildID) {
		return infra.TemplateBuild{}, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", opts.BuildID)
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	return m.infra.GetTemplateBuild(ctx, opts)
}

// ResolveTemplateBuildOptions identifies a template by logical name or pins an exact Build.
type ResolveTemplateBuildOptions struct {
	Namespace string
	Name      string
	BuildID   string
}

// ResolveTemplateBuild pins a Build ID or selects the latest-created Ready Build of a template name.
func (m *SandboxManager) ResolveTemplateBuild(ctx context.Context, poolNamespace string, opts ResolveTemplateBuildOptions) (*infra.TemplateBuild, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	var build *infra.TemplateBuild
	var err error
	if templateBuildIDPattern.MatchString(opts.Name) {
		build, err = m.infra.FindReadyTemplateBuild(ctx, opts.Namespace, opts.Name)
	}
	if build == nil && err == nil {
		if opts.BuildID != "" {
			build, err = m.infra.FindReadyTemplateBuild(ctx, opts.Namespace, opts.BuildID)
		} else {
			build, err = m.resolveNamedTemplateBuild(ctx, opts.Namespace, opts.Name)
		}
	}
	if err != nil && managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
		return nil, err
	}
	if build == nil && err == nil {
		return nil, nil
	}
	if _, lookupErr := m.checkTemplateNameConflict(ctx, poolNamespace, opts.Name); lookupErr != nil {
		return nil, lookupErr
	}
	return build, err
}

func (m *SandboxManager) resolveNamedTemplateBuild(ctx context.Context, namespace, name string) (*infra.TemplateBuild, error) {
	candidates, err := m.infra.ListTemplateBuildCandidates(ctx, namespace, name)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	var selected *infra.TemplateBuildCandidate
	for index := range candidates {
		candidate := &candidates[index]
		if !candidate.Deliverable {
			continue
		}
		if selected == nil || newerTemplateBuild(candidate.CreatedAt, candidate.BuildID, selected.CreatedAt, selected.BuildID) {
			selected = candidate
		}
	}
	if selected == nil {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", name)
	}

	build, err := m.infra.FindReadyTemplateBuild(ctx, namespace, selected.BuildID)
	if err != nil {
		return nil, err
	}
	if build == nil || build.UID != selected.UID || build.Name != name || build.CheckpointID != selected.CheckpointID {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s changed during selection", name, selected.BuildID)
	}
	return build, nil
}

// A Build already exists. Check for visible name collisions without waiting
// for an unrelated pool or checkpoint to appear.
// Deletion needs to distinguish a confirmed conflict from a lookup failure.
func (m *SandboxManager) checkTemplateNameConflict(ctx context.Context, namespace, name string) (bool, error) {
	found, err := m.infra.HasTemplate(ctx, infra.HasTemplateOptions{Namespace: namespace, Name: name, NoWait: true})
	if err == nil && !found {
		found, err = m.infra.HasCheckpoint(ctx, infra.HasCheckpointOptions{Namespace: namespace, CheckpointID: name, NoWait: true})
	}
	if err != nil || !found {
		return false, err
	}
	return true, managererrors.NewError(managererrors.ErrorConflict, "template name %q is ambiguous", name)
}
