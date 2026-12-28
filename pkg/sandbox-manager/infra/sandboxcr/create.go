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
	"cmp"
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/trace"
	"k8s.io/klog/v2"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxmetrics"
	"github.com/openkruise/agents/pkg/tracing"
)

// createOptions pins the selected Build for every delivery attempt.
type createOptions struct {
	infra.CreateSandboxOptions
	build *buildRef
}

func (i *Infra) CreateSandbox(ctx context.Context, request infra.CreateSandboxOptions) (infra.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Admins see system Builds but may also use ordinary sources across namespaces.
	templateBuildNamespace := cmp.Or(request.Namespace, i.systemNamespace)
	lookupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	templateBuild, err := i.resolveBuildRef(lookupCtx, templateBuildNamespace, request.Source)
	cancel()
	if err != nil {
		return nil, err
	}

	opts := createOptions{CreateSandboxOptions: request, build: templateBuild}
	var restore bool
	if templateBuild != nil {
		opts.Namespace = templateBuild.Namespace
		restore = templateBuild.CheckpointID != ""
		if restore {
			opts.Source = templateBuild.CheckpointID
		}
	} else {
		restore, err = i.resolvePoolOrSnapshotSource(ctx, request.Namespace, request.Source)
		if err != nil {
			return nil, err
		}
		if restore {
			// A user snapshot inherits the recorded environment. Build
			// captures instead initialize from the delivery request.
			opts.InitRuntime = nil
		}
	}

	if restore {
		if opts.OpenKruise.InplaceUpdate != nil {
			return nil, managererrors.ErrUnsupportedInplaceUpdate
		}
		trace.SpanFromContext(ctx).SetName(tracing.SpanManagerCloneSandbox)
		sandbox, metrics, err := i.cloneSandbox(ctx, opts)
		// Failed deliveries can still have created instances to record.
		recordSandboxCreations(metrics.CreationResults)
		err = finishCreation(ctx, opts, sandbox, err, "clone")
		if err != nil {
			sandboxCloneTotal.WithLabelValues(opts.Namespace, "failure").Inc()
			return nil, err
		}
		sandboxCloneTotal.WithLabelValues(sandbox.GetNamespace(), "success").Inc()
		sandboxCloneDuration.WithLabelValues(sandbox.GetNamespace()).Observe(metrics.Total.Seconds())
		return sandbox, nil
	}

	if opts.OpenKruise.Name != "" || opts.OpenKruise.GenerateName != "" {
		return nil, managererrors.ErrUnsupportedName
	}
	trace.SpanFromContext(ctx).SetName(tracing.SpanManagerClaimSandbox)
	if opts.build == nil {
		// Report a missing or unreadable pool before delivery. The warm claim
		// path only uses its pool lookup to order candidates and can still
		// claim cached stock when that lookup fails.
		found, err := i.HasTemplate(ctx, infra.HasTemplateOptions{Namespace: opts.Namespace, Name: opts.Source})
		if err != nil {
			incClaimRequestResult(opts.Namespace, "failure")
			return nil, managererrors.WrapError(managererrors.ErrorInternal, err, "failed to check template %s", opts.Source)
		}
		if !found {
			incClaimRequestResult(opts.Namespace, "failure")
			return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", opts.Source)
		}
	}
	sandbox, metrics, err := i.claimSandbox(ctx, opts)
	recordSandboxCreations(metrics.CreationResults)
	sandboxmetrics.RecordSandboxClaims(metrics.ClaimResults, sandboxClaimTotal, sandboxClaimDuration)
	err = finishCreation(ctx, opts, sandbox, err, "claim")
	if err != nil {
		incClaimRequestResult(opts.Namespace, "failure")
		return nil, err
	}
	incClaimRequestResult(sandbox.GetNamespace(), "success")
	sandboxClaimRetries.WithLabelValues(sandbox.GetNamespace()).Observe(float64(metrics.Retries))
	return sandbox, nil
}

func finishCreation(ctx context.Context, opts createOptions, sandbox *Sandbox, err error, operation string) error {
	if err == nil {
		return sandbox.installNetworkPolicy(ctx, opts.CreateSandboxOptions)
	}
	if managererrors.GetErrCode(err) != managererrors.ErrorUnknown {
		return err
	}
	return managererrors.WrapError(managererrors.ErrorInternal, err, "failed to %s sandbox: %v", operation, err)
}

// resolvePoolOrSnapshotSource reports whether the first visible match is a snapshot.
// A failed probe cannot hide a successful match from the other cache.
func (i *Infra) resolvePoolOrSnapshotSource(ctx context.Context, namespace, source string) (bool, error) {
	// Allow the final probe after the caches' five-second visibility window.
	lookupCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	type result struct {
		snapshot bool
		found    bool
		err      error
	}
	results := make(chan result, 2)
	go func() {
		found, err := i.HasTemplate(lookupCtx, infra.HasTemplateOptions{Namespace: namespace, Name: source})
		results <- result{found: found, err: err}
	}()
	go func() {
		found, err := i.HasCheckpoint(lookupCtx, infra.HasCheckpointOptions{Namespace: namespace, CheckpointID: source})
		results <- result{snapshot: true, found: found, err: err}
	}()
	var failure error
	for range 2 {
		select {
		case r := <-results:
			if err := ctx.Err(); err != nil {
				return false, err
			}
			// A probe canceled by our deadline is not a cache read failure.
			if lookupCtx.Err() != nil {
				return false, cmp.Or[error](ctx.Err(), failure, managererrors.ErrSourceNotFound)
			}
			if r.err == nil && r.found {
				return r.snapshot, nil
			}
			if r.err != nil {
				klog.FromContext(ctx).Error(r.err, "failed to check sandbox source", "source", source, "snapshot", r.snapshot)
				if failure == nil {
					kind := managererrors.ErrTemplateLookup
					if r.snapshot {
						kind = managererrors.ErrCheckpointLookup
					}
					failure = fmt.Errorf("%w: %w", kind, r.err)
				}
			}
		case <-lookupCtx.Done():
			return false, cmp.Or[error](ctx.Err(), failure, managererrors.ErrSourceNotFound)
		}
	}
	return false, cmp.Or[error](failure, managererrors.ErrSourceNotFound)
}
