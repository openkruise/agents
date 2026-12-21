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

// Package checkpointdaemon implements the node-local executor of the Checkpoint
// API. One instance runs per node and only ever touches Checkpoints whose
// target Pod is on that node: it dumps the Pod through the CRI CheckpointPod
// RPC into a directory on the node's own disk and records that directory in
// the Checkpoint status as a Local checkpoint source. The artifacts stay on
// the node, so the Sandbox controller pins the restored Pod back to it.
//
// In shared storage mode the checkpoint root is a network filesystem mounted
// at the same path on every checkpoint node. The dump still runs on the node
// of the target Pod, but a successful Checkpoint is published as a Remote
// checkpoint source, so the restored Pod may land on any checkpoint node and
// any daemon sharing the storage may reclaim the artifacts.
package checkpointdaemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	checkpointutils "github.com/openkruise/agents/pkg/controller/checkpoint"
	"github.com/openkruise/agents/pkg/utils"
)

// DefaultCheckpointRoot is the directory the daemon writes checkpoints into.
// It is a node-local path on purpose: the whole point of this daemon is to keep
// the artifacts next to the runtime that produced them.
const DefaultCheckpointRoot = "/var/lib/kruise-agents/checkpoints"

// DefaultCheckpointTimeout bounds a single CheckpointPod RPC. A dump writes
// the guest memory to disk, so it is minutes rather than seconds, but it must
// not be unbounded: a runtime that never returns would hold the Checkpoint in
// Creating forever and with it the sandbox pause that is waiting on it.
const DefaultCheckpointTimeout = 10 * time.Minute

// Options configures the node sandbox daemon.
type Options struct {
	// NodeName is the node this daemon runs on. It is recorded in the
	// Checkpoint status so the restore path can find the artifacts again.
	NodeName string
	// CRIEndpoint is the unix socket of the node's container runtime.
	CRIEndpoint string
	// CheckpointRoot is the parent directory of all checkpoint directories.
	CheckpointRoot string
	// RuntimeClasses restricts the daemon to Pods using one of these runtime
	// classes. Empty means every Pod on the node is eligible, which is only
	// safe when every runtime on the node implements CheckpointPod.
	RuntimeClasses []string
	// CheckpointTimeout bounds a single CheckpointPod RPC.
	CheckpointTimeout time.Duration
	// SharedStorage, when set, declares CheckpointRoot a shared filesystem
	// mounted by every checkpoint node, and identifies that storage as the
	// Endpoint of the Remote checkpoint sources this daemon publishes. Agents
	// sharing one storage must use the same value and the same root.
	SharedStorage string
}

// Reconciler executes Checkpoints for the Pods of a single node.
type Reconciler struct {
	client.Client
	runtime runtimeService
	opts    Options
	// dumps remembers, by Checkpoint UID, the outcome of every dump this
	// process ran until the Checkpoint is observed terminal or deleting. The
	// terminal status update races the next reconcile: an event delivered
	// before the informer catches up still reads Creating, and dumping again
	// would reset the directory under artifacts that already succeeded.
	dumps sync.Map
}

// dumpOutcome is the result of a completed CheckpointPod call.
type dumpOutcome struct {
	err error
}

// Add wires the node sandbox daemon into mgr. The returned error is fatal:
// without a runtime connection the daemon would accept Checkpoints it can
// never execute.
func Add(mgr ctrl.Manager, opts Options) error {
	if opts.NodeName == "" {
		return fmt.Errorf("node name is required")
	}
	if opts.CheckpointRoot == "" {
		opts.CheckpointRoot = DefaultCheckpointRoot
	}
	if opts.CheckpointTimeout <= 0 {
		opts.CheckpointTimeout = DefaultCheckpointTimeout
	}
	svc, conn, err := dialRuntimeService(opts.CRIEndpoint)
	if err != nil {
		return err
	}
	if err := mgr.Add(closeOnStop{conn}); err != nil {
		return err
	}
	if err := ensureCheckpointRoot(opts); err != nil {
		return err
	}
	r := &Reconciler{Client: mgr.GetClient(), runtime: svc, opts: opts}
	return ctrl.NewControllerManagedBy(mgr).
		Named("node-sandbox-daemon").
		For(&agentsv1alpha1.Checkpoint{}).
		Complete(r)
}

// Reconcile drives one Checkpoint through claim -> dump -> terminal phase, and
// removes the artifacts when the Checkpoint is deleted. Checkpoints targeting
// another node are left untouched: the Pod cache is restricted to this node,
// so they simply do not resolve to a Pod here.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cp := &agentsv1alpha1.Checkpoint{}
	if err := r.Get(ctx, req.NamespacedName, cp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !cp.DeletionTimestamp.IsZero() {
		r.dumps.Delete(cp.UID)
		return ctrl.Result{}, r.reconcileDeleting(ctx, cp)
	}

	switch cp.Status.Phase {
	case agentsv1alpha1.CheckpointSucceeded, agentsv1alpha1.CheckpointFailed:
		// Terminal: the artifacts are kept until the Checkpoint is deleted,
		// which is what the finalizer path below reclaims. The informer has
		// caught up with the outcome, so it no longer needs remembering.
		r.dumps.Delete(cp.UID)
		return ctrl.Result{}, nil
	case agentsv1alpha1.CheckpointCreating:
		if !r.ownsCheckpoint(cp) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.executeCheckpoint(ctx, cp)
	default:
		requeue, err := r.claimCheckpoint(ctx, cp)
		if err != nil {
			return ctrl.Result{}, err
		}
		if requeue {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, nil
	}
}

// claimCheckpoint decides whether this node executes the Checkpoint and, if
// so, publishes the destination directory before any dump happens. Recording
// the location first is what makes the execution recoverable: an daemon that
// restarts mid-dump finds the Checkpoint in Creating with its own node in the
// location and resumes from there, whereas a dump that ran before the
// location was published could leave artifacts nobody owns.
func (r *Reconciler) claimCheckpoint(ctx context.Context, cp *agentsv1alpha1.Checkpoint) (bool, error) {
	log := logf.FromContext(ctx)
	pod, err := r.resolvePod(ctx, cp)
	if err != nil {
		return false, err
	}
	if pod == nil {
		// The Checkpoint event can arrive before the Pod informer sees its target,
		// and this controller does not watch Pods, so nothing would wake it up
		// again. Retry for a bounded window instead of waiting for an unrelated
		// event or the resync; past that window the target really is elsewhere.
		if time.Since(cp.CreationTimestamp.Time) < r.opts.CheckpointTimeout {
			log.V(4).Info("checkpoint target pod not observed yet, retrying", "checkpoint", klogName(cp))
			return true, nil
		}
		log.V(4).Info("checkpoint target pod is not on this node, skipping", "checkpoint", klogName(cp))
		return false, nil
	}
	if !r.runtimeClassEligible(pod) {
		log.V(4).Info("checkpoint target pod runtime class is not checkpointable, skipping",
			"checkpoint", klogName(cp), "pod", pod.Name, "runtimeClass", pod.Spec.RuntimeClassName)
		return false, nil
	}

	// A pod-info-only checkpoint records no container state, so there is
	// nothing to dump, nothing on disk to reclaim, and no finalizer to hold.
	if agentsv1alpha1.IsPodInfoOnlyCheckpoint(cp) {
		return false, r.markSucceeded(ctx, cp, pod)
	}

	path, err := r.checkpointPath(checkpointIDFor(cp))
	if err != nil {
		return false, r.markFailed(ctx, cp, err)
	}
	cp.Status.Phase = agentsv1alpha1.CheckpointCreating
	cp.Status.CheckpointId = checkpointIDFor(cp)
	cp.Status.NodeName = r.opts.NodeName
	cp.Status.CheckpointLocation = &agentsv1alpha1.CheckpointSource{
		Type:      agentsv1alpha1.CheckpointSourceTypeNodeLocal,
		NodeLocal: &agentsv1alpha1.NodeLocalCheckpointSource{Path: cp.Status.CheckpointId},
	}
	cp.Status.Message = fmt.Sprintf("Checkpointing pod %s on node %s", pod.Name, r.opts.NodeName)
	cp.Status.ObservedGeneration = cp.Generation
	if err := r.Status().Update(ctx, cp); err != nil {
		return false, fmt.Errorf("failed to claim checkpoint: %w", err)
	}
	log.Info("claimed checkpoint", "checkpoint", klogName(cp), "pod", pod.Name, "path", path)
	return false, nil
}

// executeCheckpoint dumps the target Pod through the CRI and records the
// outcome. The destination directory is reset before every attempt, because
// CheckpointPod requires an existing empty directory and a retry after a
// partial failure must not inherit leftovers. A dump runs at most once per
// process: a Checkpoint that is still Creating after its dump completed is a
// stale read or a lost status update, so only the outcome is recorded again.
func (r *Reconciler) executeCheckpoint(ctx context.Context, cp *agentsv1alpha1.Checkpoint) error {
	log := logf.FromContext(ctx)
	if v, ok := r.dumps.Load(cp.UID); ok {
		return r.recordDumpOutcome(ctx, cp, v.(dumpOutcome))
	}
	// Take the finalizer before the first write to disk: artifacts that
	// outlive the Checkpoint CR have no owner left to reclaim them.
	//
	// Adopt the patched object: the patch bumped the resource version, and
	// the terminal status update below would otherwise conflict and requeue a
	// Checkpoint whose dump has already run, costing a second dump.
	patched, err := utils.PatchFinalizer(ctx, r.Client, cp, utils.AddFinalizerOpType, agentsv1alpha1.CheckpointFinalizer)
	if err != nil {
		return err
	}
	cp = patched.(*agentsv1alpha1.Checkpoint)

	// PatchFinalizer ignores NotFound, so a CR deleted between the read above and
	// the patch returns success without a finalizer being held. Confirm the CR is
	// still there before touching disk or the runtime: a dump taken without a CR
	// has no owner left to reclaim it. The shared helper is deliberately unchanged
	// — other controllers rely on its NotFound tolerance.
	live := &agentsv1alpha1.Checkpoint{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(cp), live); err != nil {
		if apierrors.IsNotFound(err) {
			logf.FromContext(ctx).V(4).Info("checkpoint disappeared before its dump started, skipping", "checkpoint", klogName(cp))
			return nil
		}
		return err
	}

	pod, err := r.resolvePod(ctx, cp)
	if err != nil {
		return err
	}
	if pod == nil {
		return r.markFailed(ctx, cp, fmt.Errorf("target pod is gone from node %s before the checkpoint started", r.opts.NodeName))
	}

	path, err := r.checkpointPath(cp.Status.CheckpointId)
	if err != nil {
		return r.markFailed(ctx, cp, err)
	}
	if err := resetDir(path); err != nil {
		return r.markFailed(ctx, cp, err)
	}

	// One deadline covers the whole RPC sequence. The two List calls used to run
	// on the plain context, so a hang there blocked the agent's only worker,
	// including cleanup, with no bound at all.
	rpcCtx, cancel := context.WithTimeout(ctx, r.opts.CheckpointTimeout)
	defer cancel()

	sandboxID, err := resolvePodSandboxID(rpcCtx, r.runtime, string(pod.UID))
	if err != nil {
		return r.markFailed(ctx, cp, err)
	}
	containerIDs, err := resolveContainerIDs(rpcCtx, r.runtime, sandboxID, cp.Spec.Containers)
	if err != nil {
		return r.markFailed(ctx, cp, err)
	}

	log.Info("checkpointing pod", "checkpoint", klogName(cp), "pod", pod.Name,
		"podSandboxID", sandboxID, "containers", len(containerIDs), "path", path)
	_, err = r.runtime.CheckpointPod(rpcCtx, &runtimeapi.CheckpointPodRequest{
		PodSandboxId: sandboxID,
		OutputPath:   path,
		ContainerIds: containerIDs,
	})
	if err != nil {
		// The runtime removes its own partial artifacts, but the directory
		// itself is owned by this daemon, so a failed attempt reclaims it
		// rather than leaving an empty directory behind forever.
		if rmErr := os.RemoveAll(path); rmErr != nil {
			log.Error(rmErr, "failed to remove checkpoint directory after a failed dump", "path", path)
		}
		err = fmt.Errorf("CheckpointPod failed: %w", err)
		r.dumps.Store(cp.UID, dumpOutcome{err: err})
		return r.markFailed(ctx, cp, err)
	}

	r.dumps.Store(cp.UID, dumpOutcome{})
	cp.Status.ContainerImages = r.collectContainerImages(ctx, containerIDs)
	return r.markSucceeded(ctx, cp, pod)
}

// collectContainerImages records each checkpointed container's pullable image
// reference and config digest, so an operator can tell which images a checkpoint
// was taken from. It records provenance only: nothing here pulls an image or
// gates a restore. It uses ContainerStatus.ImageRef (the repo digest, pullable);
// ListContainers.ImageRef is only the platform config digest and cannot be pulled.
// Best-effort: a missing status is logged and skipped, leaving restore to fail
// clearly later rather than discarding a successful dump.
func (r *Reconciler) collectContainerImages(ctx context.Context, containerIDs []string) []agentsv1alpha1.ContainerImage {
	images := make([]agentsv1alpha1.ContainerImage, 0, len(containerIDs))
	for _, id := range containerIDs {
		resp, err := r.runtime.ContainerStatus(ctx, &runtimeapi.ContainerStatusRequest{ContainerId: id})
		if err != nil {
			logf.FromContext(ctx).Error(err, "failed to get container status for image record", "containerID", id)
			continue
		}
		st := resp.GetStatus()
		images = append(images, agentsv1alpha1.ContainerImage{
			Name:     st.GetMetadata().GetName(),
			ImageRef: st.GetImageRef(),
			ImageID:  st.GetImageId(),
		})
	}
	return images
}

// recordDumpOutcome records the outcome of a dump this process already ran.
// The target Pod may be gone by now: a Sandbox pause stops it as soon as it
// observes the success, which is exactly what triggers the stale reconcile.
func (r *Reconciler) recordDumpOutcome(ctx context.Context, cp *agentsv1alpha1.Checkpoint, outcome dumpOutcome) error {
	if outcome.err != nil {
		return r.markFailed(ctx, cp, outcome.err)
	}
	pod, err := r.resolvePod(ctx, cp)
	if err != nil {
		return err
	}
	// A crash between recording the dump outcome and persisting status can leave
	// ContainerImages empty; re-collect best-effort so the provenance record is
	// not lost. It is still only a record: nothing here pulls or gates.
	if len(cp.Status.ContainerImages) == 0 && pod != nil {
		if sandboxID, err := resolvePodSandboxID(ctx, r.runtime, string(pod.UID)); err == nil {
			if ids, err := resolveContainerIDs(ctx, r.runtime, sandboxID, cp.Spec.Containers); err == nil {
				cp.Status.ContainerImages = r.collectContainerImages(ctx, ids)
			}
		}
	}
	return r.markSucceeded(ctx, cp, pod)
}

// reconcileDeleting removes the artifacts this node owns and releases the
// finalizer. A Checkpoint whose location points at another node is left
// alone — that node's daemon holds the same finalizer and owns the cleanup.
// A Checkpoint on the shared storage of this daemon is reclaimed by whichever
// sharing daemon gets there first, but only once the Sandbox controller has
// released it: a Pod restored from it maps the memory file for the whole life
// of its VM, and on a network filesystem a file removed by another node does
// not survive through that mapping.
func (r *Reconciler) reconcileDeleting(ctx context.Context, cp *agentsv1alpha1.Checkpoint) error {
	if !controllerutil.ContainsFinalizer(cp, agentsv1alpha1.CheckpointFinalizer) {
		return nil
	}
	artifactID := cp.Status.CheckpointId
	switch {
	case r.isSharedCheckpoint(cp):
		if cp.Annotations[agentsv1alpha1.AnnotationCheckpointRestorePod] != "" {
			// Deleting the restore claim is an update event, which brings the
			// Checkpoint back here. The daemon trusts the controller's claim
			// rather than looking for the restored pod itself: its pod cache is
			// node-scoped, and a shared-storage restore can land on any
			// checkpoint node.
			logf.FromContext(ctx).V(4).Info("shared checkpoint still has a restore claim, keeping its artifacts", "checkpoint", klogName(cp))
			return nil
		}
		artifactID = cp.Status.CheckpointLocation.Remote.Path
	case cp.Status.CheckpointLocation != nil && !r.ownsCheckpoint(cp):
		// A finalizer without a location can only come from this daemon
		// crashing between taking the finalizer and its first write, so
		// there is nothing on disk and the finalizer is still ours to
		// release.
		return nil
	}
	if artifactID != "" {
		path, err := r.checkpointPath(artifactID)
		if err != nil {
			// An unusable path cannot be reclaimed by retrying, and holding
			// the finalizer would strand the Checkpoint object. Surface it and
			// release.
			logf.FromContext(ctx).Error(err, "skipping checkpoint artifact cleanup", "checkpoint", klogName(cp))
		} else if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("failed to remove checkpoint directory %q: %w", path, err)
		}
	}
	if _, err := utils.PatchFinalizer(ctx, r.Client, cp, utils.RemoveFinalizerOpType, agentsv1alpha1.CheckpointFinalizer); err != nil {
		return err
	}
	logf.FromContext(ctx).Info("released checkpoint artifacts", "checkpoint", klogName(cp))
	return nil
}

// markSucceeded records the pod template delta and the terminal phase. Every
// checkpoint records the delta, not only the pod-info-only ones: a dump
// checkpoint is what the resume path reads to rebuild the pod spec, and the
// Sandbox controller never pairs a dump with a separate pod-info checkpoint.
//
// The delta is best-effort: a successful dump must not be reported as failed
// just because the Sandbox or the Pod it belongs to is already gone, which
// only costs the resumed Pod its recorded spec drift.
func (r *Reconciler) markSucceeded(ctx context.Context, cp *agentsv1alpha1.Checkpoint, pod *corev1.Pod) error {
	box, err := r.resolveSandbox(ctx, cp)
	if err != nil {
		return err
	}
	if box == nil {
		logf.FromContext(ctx).Info("sandbox not found, recording checkpoint without pod template delta",
			"checkpoint", klogName(cp))
	} else if pod == nil {
		logf.FromContext(ctx).Info("target pod not found, recording checkpoint without pod template delta",
			"checkpoint", klogName(cp))
	} else if delta, err := checkpointutils.BuildPodTemplateDelta(pod, box); err != nil {
		logf.FromContext(ctx).Error(err, "failed to build pod template delta", "checkpoint", klogName(cp))
	} else {
		cp.Status.PodTemplateDelta = delta
	}
	// The dump was written under the shared root, so publish it as Remote:
	// the restore is no longer bound to this node, and neither is the
	// cleanup. A pod-info-only Checkpoint has no location to publish.
	if r.opts.SharedStorage != "" && r.ownsCheckpoint(cp) {
		cp.Status.CheckpointLocation = &agentsv1alpha1.CheckpointSource{
			Type: agentsv1alpha1.CheckpointSourceTypeRemote,
			Remote: &agentsv1alpha1.RemoteCheckpointSource{
				Endpoint: r.opts.SharedStorage,
				Path:     cp.Status.CheckpointId,
			},
		}
	}
	cp.Status.Phase = agentsv1alpha1.CheckpointSucceeded
	cp.Status.Message = ""
	cp.Status.CompletionTime = ptrTime(metav1.Now())
	cp.Status.ObservedGeneration = cp.Generation
	if err := r.Status().Update(ctx, cp); err != nil {
		return fmt.Errorf("failed to record checkpoint success: %w", err)
	}
	logf.FromContext(ctx).Info("checkpoint succeeded", "checkpoint", klogName(cp))
	return nil
}

// markFailed records a terminal failure. The cause is returned to the caller
// only through the status: a Checkpoint that cannot be produced is not a
// transient reconcile error, and retrying it would re-run a dump the Sandbox
// controller has already been told to stop waiting for.
func (r *Reconciler) markFailed(ctx context.Context, cp *agentsv1alpha1.Checkpoint, cause error) error {
	logf.FromContext(ctx).Error(cause, "checkpoint failed", "checkpoint", klogName(cp))
	cp.Status.Phase = agentsv1alpha1.CheckpointFailed
	cp.Status.Message = utils.TruncateConditionMessage(cause.Error())
	cp.Status.CompletionTime = ptrTime(metav1.Now())
	cp.Status.ObservedGeneration = cp.Generation
	if err := r.Status().Update(ctx, cp); err != nil {
		return fmt.Errorf("failed to record checkpoint failure %q: %w", cause, err)
	}
	return nil
}

// ownsCheckpoint reports whether the Checkpoint's artifacts belong to this
// node.
func (r *Reconciler) ownsCheckpoint(cp *agentsv1alpha1.Checkpoint) bool {
	loc := cp.Status.CheckpointLocation
	return loc != nil && loc.Type == agentsv1alpha1.CheckpointSourceTypeNodeLocal &&
		loc.NodeLocal != nil && cp.Status.NodeName == r.opts.NodeName
}

// isSharedCheckpoint reports whether the Checkpoint's artifacts live on the
// shared storage this daemon mounts.
func (r *Reconciler) isSharedCheckpoint(cp *agentsv1alpha1.Checkpoint) bool {
	loc := cp.Status.CheckpointLocation
	return r.opts.SharedStorage != "" && loc != nil &&
		loc.Type == agentsv1alpha1.CheckpointSourceTypeRemote &&
		loc.Remote != nil && loc.Remote.Endpoint == r.opts.SharedStorage
}

// ensureCheckpointRoot prepares the checkpoint root. A node-local root is
// created on demand. A shared root must already exist: it is the mount point
// of the shared storage (or a directory inside it), and creating it would
// turn a missing mount into a local directory that silently collects dumps
// no other node can restore.
func ensureCheckpointRoot(opts Options) error {
	if opts.SharedStorage == "" {
		if err := os.MkdirAll(opts.CheckpointRoot, 0o700); err != nil {
			return fmt.Errorf("failed to create checkpoint root %q: %w", opts.CheckpointRoot, err)
		}
		return nil
	}
	info, err := os.Stat(opts.CheckpointRoot)
	if err != nil {
		return fmt.Errorf("shared checkpoint root %q is not available: %w", opts.CheckpointRoot, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("shared checkpoint root %q is not a directory", opts.CheckpointRoot)
	}
	return nil
}

// resolvePod returns the target Pod of the Checkpoint, or nil when it is not
// on this node. The Pod cache is restricted to this node, so a missing Pod and
// a Pod on another node are indistinguishable here, and both mean the same
// thing: this daemon is not the one to execute the Checkpoint.
func (r *Reconciler) resolvePod(ctx context.Context, cp *agentsv1alpha1.Checkpoint) (*corev1.Pod, error) {
	name := ""
	switch {
	case cp.Spec.PodName != nil && *cp.Spec.PodName != "":
		name = *cp.Spec.PodName
	case cp.Spec.SandboxName != nil && *cp.Spec.SandboxName != "":
		// The Sandbox controller names the Pod after the Sandbox.
		name = *cp.Spec.SandboxName
	default:
		return nil, nil
	}
	pod := &corev1.Pod{}
	err := r.Get(ctx, types.NamespacedName{Namespace: cp.Namespace, Name: name}, pod)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get pod %s/%s: %w", cp.Namespace, name, err)
	}
	return pod, nil
}

// resolveSandbox returns the Sandbox the Checkpoint belongs to, or nil when it
// is already gone.
func (r *Reconciler) resolveSandbox(ctx context.Context, cp *agentsv1alpha1.Checkpoint) (*agentsv1alpha1.Sandbox, error) {
	if cp.Spec.SandboxName == nil || *cp.Spec.SandboxName == "" {
		return nil, nil
	}
	box := &agentsv1alpha1.Sandbox{}
	err := r.Get(ctx, types.NamespacedName{Namespace: cp.Namespace, Name: *cp.Spec.SandboxName}, box)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get sandbox %s/%s: %w", cp.Namespace, *cp.Spec.SandboxName, err)
	}
	return box, nil
}

// runtimeClassEligible reports whether the Pod's runtime class is one the
// daemon was told can be checkpointed.
func (r *Reconciler) runtimeClassEligible(pod *corev1.Pod) bool {
	if len(r.opts.RuntimeClasses) == 0 {
		return true
	}
	if pod.Spec.RuntimeClassName == nil {
		return false
	}
	return slices.Contains(r.opts.RuntimeClasses, *pod.Spec.RuntimeClassName)
}

// checkpointPath resolves the directory of a checkpoint ID under the daemon's
// root. The ID ends up in a filesystem path, so it is validated as a single
// path element: the status is writable by anyone who can update a Checkpoint,
// and a crafted ID must not be able to escape the root.
func (r *Reconciler) checkpointPath(checkpointID string) (string, error) {
	if checkpointID == "" || checkpointID != filepath.Base(checkpointID) ||
		checkpointID == "." || checkpointID == ".." {
		return "", fmt.Errorf("invalid checkpoint id %q", checkpointID)
	}
	return filepath.Join(r.opts.CheckpointRoot, checkpointID), nil
}

// checkpointIDFor derives the checkpoint ID from the Checkpoint UID, which is
// unique for the lifetime of the cluster and is a safe single path element.
func checkpointIDFor(cp *agentsv1alpha1.Checkpoint) string {
	return "cp-" + string(cp.UID)
}

// resetDir makes path an existing, empty, caller-only directory, which is what
// CheckpointPod requires of its output path.
func resetDir(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("failed to clear checkpoint directory %q: %w", path, err)
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return fmt.Errorf("failed to create checkpoint directory %q: %w", path, err)
	}
	return nil
}

func ptrTime(t metav1.Time) *metav1.Time { return &t }

func klogName(cp *agentsv1alpha1.Checkpoint) string {
	return cp.Namespace + "/" + cp.Name
}

// closeOnStop releases the runtime connection when the manager stops.
type closeOnStop struct {
	closer interface{ Close() error }
}

func (c closeOnStop) Start(ctx context.Context) error {
	<-ctx.Done()
	return c.closer.Close()
}
