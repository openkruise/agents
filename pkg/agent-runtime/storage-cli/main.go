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
	"context"
	"crypto/md5" // #nosec G501 -- compatibility identifier, not an integrity hash
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/protobuf/proto"
	"github.com/spf13/cobra"

	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
	_ "github.com/openkruise/agents/pkg/agent-runtime/storage-cli/customfuse"
	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/link"
	"github.com/openkruise/agents/pkg/agent-runtime/storage-cli/storage"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// Mount configuration remains compatible with the original two-flag contract.
var (
	driver     string // CSI driver name.
	config     string // Base64-encoded NodePublishVolumeRequest; "-" reads stdin.
	configFile string // File containing the encoded request, avoiding argv disclosure.
)

// version may be overridden with -ldflags "-X main.version=<version>".
var version = "v0.2.2"

const maxEncodedConfigSize = 4 << 20

// Parameters for the symlink subcommand.
var (
	symlinkTarget string // Existing source directory referenced by the symlink.
	symlinkLink   string // User-visible destination directory entry.
)

// Parameters for the bindmount subcommand.
var (
	bindMountTarget string // Source mount point visible in the current mount namespace.
	bindMountLink   string // User-visible destination mount point.
)

// Parameters for the read-only path validation subcommand.
var (
	validateMountPathValue string // Absolute user-visible path to validate.
)

const (
	// linkModeKey selects link.ModeSymlink or link.ModeBindMount in VolumeContext.
	linkModeKey = "linkMode"

	// storageCLIExitPermanent identifies failures that require caller intervention.
	storageCLIExitPermanent = 2
	// storageCLIExitTargetNotReady permits retry after CSI mount propagation.
	storageCLIExitTargetNotReady = 3
	// storageCLIExitPermission indicates a missing capability such as
	// CAP_SYS_ADMIN, or a read-only mount namespace or filesystem.
	storageCLIExitPermission = 4
	// storageCLIExitUnsupported indicates the kernel cannot provide the
	// required mount semantics.
	storageCLIExitUnsupported = 5
	// storageCLIExitInvalidPath indicates the target or link path cannot serve
	// its mount role (empty, over-long, a symlink as the mount source, a
	// non-directory, and other caller-fixable errors). Callers can map this
	// code to a client error (HTTP 400) instead of a server error, without
	// consuming the propagation retry budget.
	storageCLIExitInvalidPath = 6
)

func init() {
	// --config-file keeps the request off argv for callers that choose it. The
	// in-tree caller (pkg/utils/runtime/csi.go) still passes --config, so on
	// that path the base64 request, including Secrets and PublishContext,
	// remains visible in /proc/<pid>/cmdline; that argv exposure is unchanged
	// by this change and stays out of scope for it.
	rootCmd.PersistentFlags().StringVarP(&driver, "driver", "d", "", "CSI driver name registered by the deployment")
	rootCmd.PersistentFlags().StringVarP(&config, "config", "c", "", "base64-encoded CSI mount request; use - to read stdin")
	rootCmd.PersistentFlags().StringVar(&configFile, "config-file", "", "file containing a base64-encoded CSI mount request")
	rootCmd.MarkFlagsMutuallyExclusive("config", "config-file")

	symlinkCmd.Flags().StringVarP(&symlinkTarget, "target", "t", "", "real directory which symlink points to, e.g. /run/csi/mount-root/{subdir}/{md5}")
	symlinkCmd.Flags().StringVarP(&symlinkLink, "link", "l", "", "user specified directory, the symlink itself, e.g. /data")

	bindmountCmd.Flags().StringVarP(&bindMountTarget, "target", "t", "", "real directory to bind mount from, e.g. /run/csi/mount-root/{subdir}/{md5}")
	bindmountCmd.Flags().StringVarP(&bindMountLink, "link", "l", "", "user specified directory as the bind mount point, e.g. /data")

	validateMountPathCmd.Flags().StringVarP(&validateMountPathValue, "path", "p", "", "user visible absolute path to validate, e.g. /workspace/data")
}

var rootCmd = &cobra.Command{
	Use:           "sandbox-storage",
	Short:         "Publish CSI storage and expose directories in a sandbox runtime",
	SilenceUsage:  true,
	SilenceErrors: true,
	Run:           rootRun,
}

var mountCmd = &cobra.Command{
	Use:   "mount",
	Short: "Mount storage to a specified path",
	Run:   mountRun,
}

func rootRun(cmd *cobra.Command, args []string) {
	cmd.Help()
}

// Injectable indirection variables for external dependencies.
// Tests in the same package may replace these to inject fakes;
// production code MUST NOT reassign them.
var (
	mountFinderFn   = storage.FoundValidMountPath
	storageLookupFn = storage.Lookup
	// attachFn exposes link.Attach to tests; production code MUST NOT
	// reassign it.
	attachFn = link.Attach
	// createSymlinkFn and createBindMountFn expose the link operations to
	// tests; production code MUST NOT reassign them.
	createSymlinkFn   = link.CreateSymlink
	createBindMountFn = link.CreateBindMount
)

// exitFailure carries the classified CLI exit code for a failed mount attempt.
// mountRun maps it to os.Exit; tests exercise runMount and branch on the code
// without terminating the test process.
type exitFailure struct {
	code int
	err  error
}

func (e *exitFailure) Error() string { return e.err.Error() }

func (e *exitFailure) Unwrap() error { return e.err }

// failExit reports the failure on stderr and wraps it with its exit code.
func failExit(code int, format string, args ...any) error {
	fail(format, args...)
	return &exitFailure{code: code, err: fmt.Errorf(format, args...)}
}

// runMount executes one mount attempt: request decoding, validation, provider
// lookup, mount-root discovery, CSI publication, and link attachment. It
// returns the classified failure instead of terminating, so it can be driven
// directly by unit tests.
func runMount(cmd *cobra.Command, args []string, stdin io.Reader) error {
	startTime := time.Now()
	csiReq, err := readMountRequest(config, configFile, stdin)
	if err != nil {
		return failExit(1, "Invalid CSI mount configuration: %v", err)
	}
	if err := validateGeneralParams(csiReq); err != nil {
		return failExit(1, "Validate general params failed: %v", err)
	}
	// Validate the original destination before mount discovery or CSI publication.
	// The generated source path is reserved infrastructure, not a user destination.
	if err := link.ValidateUserMountPath(csiReq.TargetPath); err != nil {
		return failExit(mountPathExitCode(err), "Validate mount path failed: %v", err)
	}
	originDirectory := csiReq.TargetPath
	originDirectoryMd5 := getMD5String(originDirectory)

	provider, ok := storageLookupFn(driver)
	if !ok {
		return failExit(1, "Unsupported storage driver: %s; registered drivers: %v", driver, storage.Drivers())
	}
	if err := provider.Validate(csiReq); err != nil {
		return failExit(1, "Validate storage parameters failed: %v", err)
	}
	mountRootPath, err := mountFinderFn("mount-root")
	if err != nil {
		return failExit(1, "Failed to find mount root: %v", err)
	}
	toMountTargetPath := path.Join(mountRootPath, provider.SubDir(), originDirectoryMd5)
	csiReq.TargetPath = toMountTargetPath
	// Never log request payloads, Secrets, VolumeContext, or PublishContext.
	if err := provider.Mount(context.Background(), csiReq); err != nil {
		return failExit(1, "Mount failed: %v", err)
	}
	linkMode := csiReq.VolumeContext[linkModeKey]
	if err := attachFn(toMountTargetPath, originDirectory, link.AttachOptions{Mode: linkMode}); err != nil {
		// A policy recheck may reject the destination; bind-mount verdicts keep
		// their settled exit codes, other failures keep exit 1.
		return failExit(attachExitCode(err, linkMode), "Failed to attach storage: %v", err)
	}
	log.Printf("Storage published successfully (elapsed_ms=%d)", time.Since(startTime).Milliseconds())
	return nil
}

func mountRun(cmd *cobra.Command, args []string) {
	err := runMount(cmd, args, os.Stdin)
	if err == nil {
		return
	}
	var ef *exitFailure
	if errors.As(err, &ef) {
		exitFn(ef.code)
	}
	exitFn(1)
}

// readMountRequest limits input size and never includes configuration data in errors.
func readMountRequest(value, fileName string, input io.Reader) (*csi.NodePublishVolumeRequest, error) {
	req := &csi.NodePublishVolumeRequest{}
	if value != "" && fileName != "" {
		return nil, errors.New("config and config-file are mutually exclusive")
	}
	if fileName != "" {
		file, err := os.Open(fileName) // #nosec G304 -- explicit operator-supplied path via --config-file
		if err != nil {
			return nil, errors.New("could not open configuration file")
		}
		defer file.Close()
		input = file
	}
	if fileName != "" || value == "-" {
		data, err := io.ReadAll(io.LimitReader(input, maxEncodedConfigSize+1))
		if err != nil {
			return nil, errors.New("could not read configuration")
		}
		value = string(data)
	}
	if len(value) > maxEncodedConfigSize {
		return nil, errors.New("encoded configuration exceeds 4 MiB")
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, errors.New("provide config, config-file, or config - with stdin")
	}
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return nil, errors.New("configuration is not valid base64")
	}
	if err := proto.Unmarshal(raw, req); err != nil {
		return nil, errors.New("configuration is not a valid NodePublishVolumeRequest")
	}
	// Protobuf omits empty maps; initialize before applying the downward API fallback.
	if req.VolumeContext == nil {
		req.VolumeContext = make(map[string]string)
	}
	if req.VolumeContext["csi.storage.k8s.io/pod.uid"] == "" {
		req.VolumeContext["csi.storage.k8s.io/pod.uid"] = os.Getenv("POD_UID")
	}
	return req, nil
}

var symlinkCmd = &cobra.Command{
	Use:   "symlink",
	Short: "Create a symlink from user specified directory to the real mounted directory",
	Run:   symlinkRun,
}

// runSymlink executes one symlink attempt: unsafe-path precheck, parameter
// validation, and symlink creation. It returns the classified failure instead
// of terminating, so it can be driven directly by unit tests.
func runSymlink(cmd *cobra.Command, target, linkPath string) error {
	// Preserve the raw destination and classify unsafe paths as exit 64 before
	// ordinary parameter validation can classify them as exit 1.
	if err := link.ValidateUserMountPath(linkPath); err != nil {
		return failExit(mountPathExitCode(err), "Validate symlink link path failed: %v", err)
	}
	if err := validateSymlinkParams(); err != nil {
		out := failExit(1, "Validate symlink params failed: %v", err)
		cmd.Help()
		return out
	}

	startTime := time.Now()
	if err := createSymlinkFn(target, linkPath); err != nil {
		// Entry and locked rechecks preserve exit 64; other symlink errors keep exit 1.
		return failExit(mountPathExitCode(err), "Failed to create symlink from: %s to: %s, err: %v", linkPath, target, err)
	}
	log.Printf("Create symlink succeeded, from: %s to: %s, costTime: %v ms", logs.SanitizeValue(linkPath), logs.SanitizeValue(target), time.Since(startTime).Milliseconds())
	return nil
}

func symlinkRun(cmd *cobra.Command, args []string) {
	err := runSymlink(cmd, symlinkTarget, symlinkLink)
	if err == nil {
		return
	}
	var ef *exitFailure
	if errors.As(err, &ef) {
		exitFn(ef.code)
	}
	exitFn(1)
}

var bindmountCmd = &cobra.Command{
	Use:   "bindmount",
	Short: "Bind mount the real mounted directory onto the user specified directory (linux only)",
	Run:   bindmountRun,
}

// runBindMount executes one bind-mount attempt: unsafe-path precheck,
// parameter validation, and mount creation. It returns the classified failure
// instead of terminating, so it can be driven directly by unit tests.
func runBindMount(cmd *cobra.Command, target, linkPath string) error {
	// Reject an unsafe raw destination with exit 64 before permanent-failure mapping.
	if err := link.ValidateUserMountPath(linkPath); err != nil {
		return failExit(mountPathExitCode(err), "BINDMOUNT_ERROR: validate bind mount link path failed: %v", err)
	}
	if err := validateBindMountParams(); err != nil {
		err = fmt.Errorf("%w: %w", link.ErrBindMountPermanentFailure, err)
		out := failExit(bindMountExitCode(err), "BINDMOUNT_ERROR: %v", err)
		cmd.Help()
		return out
	}

	startTime := time.Now()
	if err := createBindMountFn(target, linkPath); err != nil {
		// Callers collect stderr for diagnostics, so essential failures belong there.
		return failExit(bindMountExitCode(err), "BINDMOUNT_ERROR: failed to create bind mount from: %s to %s, err: %v",
			linkPath, target, err)
	}
	log.Printf("Create bind mount succeeded, from: %s to %s, costTime: %v ms", logs.SanitizeValue(linkPath), logs.SanitizeValue(target), time.Since(startTime).Milliseconds())
	return nil
}

func bindmountRun(cmd *cobra.Command, args []string) {
	err := runBindMount(cmd, bindMountTarget, bindMountLink)
	if err == nil {
		return
	}
	var ef *exitFailure
	if errors.As(err, &ef) {
		exitFn(ef.code)
	}
	exitFn(1)
}

// attachExitCode classifies attach failures by link mode. Bind-mount attach
// carries the settled-verdict sentinels (exit 2/3/4/5/6); symlink attach keeps
// only the unsafe-path classification (exit 64), other failures stay retryable.
func attachExitCode(err error, linkMode string) int {
	if strings.EqualFold(strings.TrimSpace(linkMode), link.ModeBindMount) {
		return bindMountExitCode(err)
	}
	return mountPathExitCode(err)
}

// bindMountExitCode maps structured errors to the stable CLI exit-code contract.
// Unsafe-path classification takes precedence over permanent bind-mount failures.
// Unclassified errors retain exit 1 so callers may retry.
func bindMountExitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, mountpath.ErrUnsafeMountPath):
		return mountpath.UnsafePathExitCode
	case errors.Is(err, link.ErrBindMountPermission):
		return storageCLIExitPermission
	case errors.Is(err, link.ErrBindMountUnsupported):
		return storageCLIExitUnsupported
	case errors.Is(err, link.ErrBindMountInvalidPath):
		return storageCLIExitInvalidPath
	case errors.Is(err, link.ErrBindMountPermanentFailure):
		return storageCLIExitPermanent
	case errors.Is(err, link.ErrBindMountTargetNotReady):
		return storageCLIExitTargetNotReady
	default:
		return 1
	}
}

// mountPathExitCode maps unsafe paths to exit 64. Unverifiable environments and
// other unclassified failures retain exit 1 rather than permanent-failure exit 2.
func mountPathExitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, mountpath.ErrUnsafeMountPath):
		return mountpath.UnsafePathExitCode
	default:
		return 1
	}
}

// validateMountPathCmd performs a read-only precheck without CSI publication,
// directory creation, symlink creation, mounting, or propagation waits.
var validateMountPathCmd = &cobra.Command{
	Use:   "validate-mount-path",
	Short: "Validate a user-visible mount path without mounting anything (read-only precheck)",
	Run:   validateMountPathRun,
}

// runValidateMountPath performs the read-only precheck and returns the
// classified failure instead of terminating, so it can be driven by unit tests.
func runValidateMountPath(value string) error {
	// Pass the path as an argument, never as shell text. Report failures on stderr
	// without usage output so callers retain a concise diagnostic.
	if err := link.ValidateUserMountPath(value); err != nil {
		return failExit(mountPathExitCode(err), "Validate mount path failed: %v", err)
	}
	return nil
}

func validateMountPathRun(cmd *cobra.Command, args []string) {
	err := runValidateMountPath(validateMountPathValue)
	if err == nil {
		return
	}
	var ef *exitFailure
	if errors.As(err, &ef) {
		exitFn(ef.code)
	}
	exitFn(1)
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the version number of sandbox-storage",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Printf("sandbox-storage %s\n", version)
	},
}

var unmountCmd = &cobra.Command{
	Use:   "unmount",
	Short: "Unmount storage from specified path",
	Run:   unmountRun,
}

func unmountRun(cmd *cobra.Command, args []string) {
	// Do not report success for an operation that has not been implemented.
	fail("Unmount is not implemented; manage teardown in the owning runtime")
	exitFn(1)
}

// exitFn performs the process exit behind every command wrapper and main.
// Production always uses os.Exit; tests replace it to pin each wrapper's
// settled exit code without terminating the test process.
var exitFn = os.Exit

// fail writes what made the command fail to stderr, which the caller shows
// whoever asked for the mount. Deliberately not a logger: a source line reads as
// part of the reason, and a timestamp makes every attempt unique, costing the
// caller the event aggregation that collapses a repeating failure into one entry.
var failOut io.Writer = os.Stderr

func fail(format string, args ...any) {
	// Terminate on the rendered text, not the format: a mount helper's output
	// arrives through %v already ending in a newline, and checking the format
	// would add a second one, opening a blank line in the middle of the message.
	// Values may contain request-controlled paths: strip line delimiters so a
	// caller cannot forge log lines in the streams it collects (the control
	// plane embeds stderr into klog).
	msg := logs.SanitizeValue(fmt.Sprintf(format, args...))
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	fmt.Fprint(failOut, msg)
}

func main() {
	log.SetOutput(os.Stdout)
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	// Register the supported operations and the explicit unsupported teardown command.
	rootCmd.AddCommand(mountCmd, unmountCmd, symlinkCmd, bindmountCmd, validateMountPathCmd, versionCmd)

	// Execute the command tree.
	if err := rootCmd.Execute(); err != nil {
		fail("Command failed: %v", err)
		exitFn(1)
	}
}

func validateGeneralParams(csiReq *csi.NodePublishVolumeRequest) error {
	if strings.TrimSpace(csiReq.VolumeContext["csi.storage.k8s.io/pod.uid"]) == "" {
		return fmt.Errorf("Pod UID is required. Use csi.storage.k8s.io/pod.uid setting")
	}
	return nil
}

func validateSymlinkParams() error {
	if strings.TrimSpace(symlinkTarget) == "" {
		return fmt.Errorf("target is required for symlink. Use -t or --target flag")
	}
	if strings.TrimSpace(symlinkLink) == "" {
		return fmt.Errorf("link is required for symlink. Use -l or --link flag")
	}
	return nil
}

func validateBindMountParams() error {
	if strings.TrimSpace(bindMountTarget) == "" {
		return fmt.Errorf("target is required for bindmount. Use -t or --target flag")
	}
	if strings.TrimSpace(bindMountLink) == "" {
		return fmt.Errorf("link is required for bindmount. Use -l or --link flag")
	}
	return nil
}

// getMD5String preserves the historical mount-directory naming scheme.
// MD5 is a compatibility identifier, not an authentication or integrity check.
func getMD5String(s string) string {
	h := md5.New() // #nosec G401 -- compatibility identifier, not an integrity check
	h.Write([]byte(s))
	return fmt.Sprintf("%x", h.Sum(nil))
}
