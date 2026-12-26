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

package runtime

// process.go groups the native envd process-protocol capability of the runtime:
// starting a process over the connect/gRPC Process service and small helpers
// built on top of it. These map to the upstream envd protocol rather than to a
// KruiseAgents-specific extended HTTP route.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/proto/envd/process"
	"github.com/openkruise/agents/proto/envd/process/processconnect"
)

var AccessToken = "access-token"

// runtimeGRPCHTTPClient is the package-level HTTP client shared by the connect
// (gRPC) callers of the runtime: the Process service here and the Filesystem
// service in filesystem.go. It deliberately does not use http.DefaultClient so
// tests can substitute their own transport without monkey-patching the global,
// mirroring runtimeFilesHTTPClient which backs the multipart /files path.
//
// The two capabilities speak the same connect-over-gRPC protocol against the
// same runtime endpoint, so they must not diverge on transport. Keeping a
// single variable makes any future transport tuning (for example the pending
// migration to the pinned TLS transport) apply to both at once.
//
// Intentionally no http.Client.Timeout is set: every caller wraps the context
// with context.WithTimeout, which stays the single source of truth for the RPC
// deadline (mirrors runtimeFilesHTTPClient).
var runtimeGRPCHTTPClient = &http.Client{}

type RunCommandResult struct {
	PID      uint32
	Stdout   []string
	Stderr   []string
	ExitCode int32
	Exited   bool
	Error    error
}

// ProcessOutputOptions controls output retention and result logging for one
// process call. Its zero value preserves the historical behavior: capture all
// output and include the complete result in debug logs.
type ProcessOutputOptions struct {
	// MaxBytes bounds the combined stdout and stderr bytes retained in the
	// result. A non-positive value means unlimited.
	MaxBytes int
	// SuppressResultLog omits the complete RunCommandResult — including captured
	// output — from the debug result log, logging only status fields instead.
	SuppressResultLog bool
}

type RunCmdFuncArgs struct {
	Sbx           *agentsv1alpha1.Sandbox
	ProcessConfig *process.ProcessConfig
	// Timeout bounds the client stream, including the time allowed to receive
	// the process terminal event.
	Timeout time.Duration
	// ProcessTimeout bounds the server-side process lifetime through envd's
	// Connect-Timeout-Ms header. Zero preserves the historical behavior and
	// sends no server-side deadline.
	ProcessTimeout time.Duration
	// OutputOptions bounds captured output and result logging for this call.
	// The zero value keeps the historical behavior.
	OutputOptions ProcessOutputOptions
	// AuthUser is the user identity sent as an HTTP Basic Authorization header
	// (empty password). Empty means no Authorization header is sent; callers
	// that need the runtime to resolve a user identity (e.g. "root") must set
	// it explicitly.
	AuthUser string
}

// ProcessAPI is the runtime process capability group, backed by the envd Process
// service. Like every other group it is addressed through the transport
// resolved by the owning runtimeClient, so a TLS-capable sandbox is reached over
// HTTPS with forced resolution while a legacy sandbox keeps the plaintext
// runtime URL. The group is bound to one sandbox at construction time, so no
// method takes a *Sandbox argument.
type ProcessAPI interface {
	// Run starts a process in the sandbox and consumes its event stream until the
	// process exits, returning the collected output and exit status.
	Run(ctx context.Context, req RunCommandRequest) (RunCommandResult, error)
	// Chmod applies mode to filePath inside the sandbox by running chmod as root.
	Chmod(ctx context.Context, filePath, mode string) error
}

// RunCommandRequest describes a single process execution. It is RunCmdFuncArgs
// without the sandbox, which the capability group already carries.
type RunCommandRequest struct {
	// ProcessConfig is the command, arguments and environment to execute.
	ProcessConfig *process.ProcessConfig
	// Timeout bounds the client stream, including consuming the terminal event.
	Timeout time.Duration
	// ProcessTimeout bounds the server-side process lifetime through envd's
	// Connect-Timeout-Ms header. Zero sends no server-side deadline.
	ProcessTimeout time.Duration
	// OutputOptions bounds captured output and result logging for this call.
	// The zero value keeps the historical behavior.
	OutputOptions ProcessOutputOptions
	// AuthUser is the user identity sent as an HTTP Basic Authorization header
	// (empty password). Empty means no Authorization header is sent.
	AuthUser string
}

// processAPI is the default ProcessAPI implementation. It delegates transport to
// the owning runtimeClient and carries no domain logic of its own.
type processAPI struct {
	r *runtimeClient
}

// RunCommandWithRuntime starts a process in the sandbox runtime and waits for it
// to exit.
//
// rtOpts selects the transport for this sandbox: non-empty (typically the TLS
// options resolved by TransportOptionsFor) routes the call over HTTPS to the
// agent-runtime, empty keeps the legacy plaintext runtime URL. The call is
// delegated to ProcessAPI.Run, which owns the implementation.
func RunCommandWithRuntime(ctx context.Context, args RunCmdFuncArgs, rtOpts ...Option) (RunCommandResult, error) {
	// Keep the nil-sandbox guard here: NewRuntime binds the sandbox at
	// construction time, so a nil one would otherwise surface later as an
	// unresolved endpoint instead of naming the actual programming error.
	if args.Sbx == nil {
		return RunCommandResult{}, fmt.Errorf("sandbox is nil")
	}
	return NewRuntime(args.Sbx, rtOpts...).Process().Run(ctx, RunCommandRequest{
		ProcessConfig:  args.ProcessConfig,
		Timeout:        args.Timeout,
		ProcessTimeout: args.ProcessTimeout,
		OutputOptions:  args.OutputOptions,
		AuthUser:       args.AuthUser,
	})
}

// Run implements ProcessAPI. It is the single implementation of the process
// execution path, shared by the capability group and the RunCommandWithRuntime
// convenience wrapper.
func (p *processAPI) Run(ctx context.Context, req RunCommandRequest) (RunCommandResult, error) {
	sbx, processConfig, timeout := p.r.sbx, req.ProcessConfig, req.Timeout
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(sbx)).V(logs.DebugLogLevel)
	// A TLS-config construction failure is permanent: report it before refresh
	// or retry so a broken certificate bundle cannot be mistaken for a transient
	// runtime startup condition.
	if p.r.tlsEnabled && p.r.tlsConfigErr != nil {
		return RunCommandResult{}, fmt.Errorf("invalid runtime TLS configuration: %w", p.r.tlsConfigErr)
	}
	ctxWithTimeout, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The process RPC shares the transport decision with every other capability
	// group; runtimeGRPCHTTPClient stays the plaintext client so the existing
	// test seam keeps working. Endpoint preparation is retried against refreshed
	// sandbox snapshots until the overall call timeout expires. The process Start
	// RPC is never replayed: it has no idempotency key, so even a transport error
	// can mean the remote process already exists.
	var (
		firstEvent *process.ProcessEvent
		stream     *connect.ServerStreamForClient[process.StartResponse]
		attempt    int
		lastErr    error
	)
	shouldRetry := retriableProcessPreparationError(ctxWithTimeout)
	err := wait.ExponentialBackoffWithContext(ctxWithTimeout, p.r.backoff, func(attemptCtx context.Context) (bool, error) {
		attempt++
		if p.r.refreshFn != nil {
			updated, err := p.r.refreshFn(attemptCtx)
			if err != nil {
				err = fmt.Errorf("failed to refresh sandbox before starting runtime process: %w", err)
				if shouldRetry(err) {
					lastErr = err
					return false, nil
				}
				return false, err
			}
			if updated != nil {
				sbx = updated
			}
		}

		base, httpClient, err := p.r.resolveTransport(sbx, runtimeGRPCHTTPClient)
		if err != nil {
			if p.r.refreshFn != nil && shouldRetry(err) {
				lastErr = err
				return false, nil
			}
			return false, err
		}
		client := processconnect.NewProcessClient(httpClient, base, connect.WithGRPC())

		clientContext, callInfo := connect.NewClientContext(attemptCtx)
		callInfo.RequestHeader().Set(accessTokenHeader, sandboxobservation.AccessToken(sbx))
		// The Basic user credential is caller-supplied: it is sent only when
		// req.AuthUser expresses a user identity for the runtime to resolve.
		if req.AuthUser != "" {
			callInfo.RequestHeader().Set("Authorization", basicAuthHeader(req.AuthUser))
		}
		if req.ProcessTimeout > 0 {
			callInfo.RequestHeader().Set("Connect-Timeout-Ms", strconv.FormatInt(req.ProcessTimeout.Milliseconds(), 10))
		}

		startReq := connect.NewRequest(&process.StartRequest{
			Process: processConfig,
			Tag:     nil,
			Pty:     nil,
			Stdin:   nil,
		})
		streamCandidate, err := client.Start(clientContext, startReq)
		if err != nil {
			log.Info("runtime process start attempt failed",
				append(p.r.transportLogValues(sbx), "attempt", attempt, "err", err.Error())...)
			return false, err
		}
		if !streamCandidate.Receive() {
			err = streamCandidate.Err()
			if err != nil {
				log.Info("runtime process start attempt failed",
					append(p.r.transportLogValues(sbx), "attempt", attempt, "err", err.Error())...)
				if closeErr := streamCandidate.Close(); closeErr != nil {
					log.Error(closeErr, "failed to close stream after start failure")
				}
				return false, err
			}
		} else {
			firstEvent = streamCandidate.Msg().Event
		}
		stream = streamCandidate
		return true, nil
	})
	if errors.Is(err, wait.ErrWaitTimeout) && lastErr != nil {
		err = lastErr
	}
	if err != nil {
		return RunCommandResult{}, err
	}
	if stream == nil {
		return RunCommandResult{}, fmt.Errorf("runtime process start returned no stream")
	}
	defer func() {
		if err := stream.Close(); err != nil {
			log.Error(err, "failed to close stream")
		} else {
			log.Info("stream closed")
		}
	}()

	var result RunCommandResult
	capturedBytes := 0
	start := time.Now()
	log.Info("receiving messages", "timeout", timeout, "processTimeout", req.ProcessTimeout)
	applyProcessEvent(&result, firstEvent, req.OutputOptions, &capturedBytes)
	for stream.Receive() {
		applyProcessEvent(&result, stream.Msg().Event, req.OutputOptions, &capturedBytes)
	}
	if req.OutputOptions.SuppressResultLog {
		log.Info("all messages are received", "cost", time.Since(start), "pid", result.PID,
			"exitCode", result.ExitCode, "exited", result.Exited, "hasProcessError", result.Error != nil)
	} else {
		log.Info("all messages are received", "cost", time.Since(start), "result", result)
	}
	return result, errors.Join(result.Error, stream.Err())
}

func applyProcessEvent(result *RunCommandResult, event *process.ProcessEvent, opts ProcessOutputOptions, capturedBytes *int) {
	if result == nil || event == nil {
		return
	}
	switch evt := event.Event.(type) {
	case *process.ProcessEvent_Start:
		result.PID = evt.Start.Pid
	case *process.ProcessEvent_Data:
		switch data := evt.Data.Output.(type) {
		case *process.ProcessEvent_DataEvent_Stdout:
			captureProcessOutput(&result.Stdout, data.Stdout, opts, capturedBytes)
		case *process.ProcessEvent_DataEvent_Stderr:
			captureProcessOutput(&result.Stderr, data.Stderr, opts, capturedBytes)
		}
	case *process.ProcessEvent_End:
		result.ExitCode = evt.End.ExitCode
		result.Exited = evt.End.Exited
		if evt.End.Error != nil {
			result.Error = fmt.Errorf("process error: %s", *evt.End.Error)
		}
	}
}

// captureProcessOutput appends one output chunk to dst while the combined
// capture stays within opts.MaxBytes; chunks past the bound are dropped.
func captureProcessOutput(dst *[]string, data []byte, opts ProcessOutputOptions, capturedBytes *int) {
	if len(data) == 0 {
		return
	}
	if opts.MaxBytes > 0 {
		remaining := opts.MaxBytes - *capturedBytes
		if remaining <= 0 {
			return
		}
		if len(data) > remaining {
			data = data[:remaining]
		}
	}
	*dst = append(*dst, string(data))
	*capturedBytes += len(data)
}

// retriableProcessPreparationError mirrors the JSON runtime helper policy for
// pre-dispatch work: stop on caller cancellation, treat clear client-side
// connect codes as permanent, and retry everything else (unresolved endpoint
// and refresh failure). Start itself is intentionally not retried because it
// could have created a remote process before returning an error.
func retriableProcessPreparationError(ctx context.Context) func(error) bool {
	return func(err error) bool {
		if err == nil {
			return false
		}
		if ctx.Err() != nil {
			return false
		}
		var connectErr *connect.Error
		if errors.As(err, &connectErr) {
			switch connectErr.Code() {
			case connect.CodeCanceled,
				connect.CodeInvalidArgument,
				connect.CodeNotFound,
				connect.CodeAlreadyExists,
				connect.CodePermissionDenied,
				connect.CodeFailedPrecondition,
				connect.CodeUnauthenticated,
				connect.CodeOutOfRange,
				connect.CodeUnimplemented:
				return false
			}
		}
		return true
	}
}

// ChmodFileOnRuntime executes `chmod <mode> <filePath>` inside the sandbox runtime
// via the process capability group. This is a temporary measure to enforce file
// permissions until the agent-runtime (envd) natively honors the X-File-Mode header.
//
// rtOpts selects the transport for this sandbox exactly as in
// RunCommandWithRuntime. The call is delegated to ProcessAPI.Chmod.
func ChmodFileOnRuntime(ctx context.Context, sbx *agentsv1alpha1.Sandbox, filePath, mode string, rtOpts ...Option) error {
	if sbx == nil {
		return fmt.Errorf("sandbox is nil")
	}
	return NewRuntime(sbx, rtOpts...).Process().Chmod(ctx, filePath, mode)
}

// Chmod implements ProcessAPI. It is the single implementation of the chmod
// path, shared by the capability group and the ChmodFileOnRuntime convenience
// wrapper.
func (p *processAPI) Chmod(ctx context.Context, filePath, mode string) error {
	result, err := p.Run(ctx, RunCommandRequest{
		ProcessConfig: &process.ProcessConfig{
			Cmd:  "chmod",
			Args: []string{mode, filePath},
		},
		Timeout: 5 * time.Second,
		// chmod must run as root to adjust files owned by arbitrary users.
		AuthUser: "root",
	})
	if err != nil {
		return fmt.Errorf("chmod command failed: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("chmod exited with code %d: stderr=%v", result.ExitCode, result.Stderr)
	}
	return nil
}
