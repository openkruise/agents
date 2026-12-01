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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

const receiptSuffix = ".receipt.json"

type artifactReceipt struct {
	UID       string                                 `json:"uid"`
	Namespace string                                 `json:"namespace"`
	Name      string                                 `json:"name"`
	Captured  bool                                   `json:"captured"`
	Delta     runtime.RawExtension                   `json:"delta,omitempty"`
	Remote    *agentsv1alpha1.RemoteCheckpointSource `json:"remote,omitempty"`
}

func receiptFor(cp *agentsv1alpha1.Checkpoint) *artifactReceipt {
	return &artifactReceipt{UID: string(cp.UID), Namespace: cp.Namespace, Name: cp.Name, Delta: cp.Status.PodTemplateDelta}
}

func readArtifactReceipt(root string) (*artifactReceipt, error) {
	data, err := os.ReadFile(root + receiptSuffix)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read checkpoint receipt: %w", err)
	}
	var receipt artifactReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return nil, fmt.Errorf("decode checkpoint receipt: %w", err)
	}
	return &receipt, nil
}

func writeArtifactReceipt(root string, receipt *artifactReceipt) error {
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return atomicWrite(root+receiptSuffix, data)
}

func atomicWrite(filename string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(filename), ".receipt-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close(), os.RemoveAll(f.Name())) }()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filename); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(filename))
}

func syncDirectory(filename string) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func removeArtifacts(root string) error {
	return errors.Join(os.RemoveAll(root), os.RemoveAll(root+receiptSuffix))
}

// Separate capture from upload: persist the capture result in a disk receipt
// before uploading, so upload retries never call CheckpointPod again.
func (r *Reconciler) finishCheckpoint(ctx context.Context, cp *agentsv1alpha1.Checkpoint, pod *corev1.Pod) error {
	if cp.Status.RemoteDestination == nil {
		return r.markSucceeded(ctx, cp, pod)
	}
	if r.store == nil {
		return fmt.Errorf("checkpoint requires OSS configuration")
	}
	r.artifactMu.Lock()
	defer r.artifactMu.Unlock()
	root, err := r.checkpointPath(cp.Status.CheckpointId)
	if err != nil {
		return err
	}
	receipt, err := readArtifactReceipt(root)
	if err != nil {
		return err
	}
	if receipt == nil || receipt.UID != string(cp.UID) {
		return fmt.Errorf("checkpoint capture receipt is missing or mismatched")
	}
	if !receipt.Captured {
		receipt.Captured = true
		if err := writeArtifactReceipt(root, receipt); err != nil {
			return err
		}
	}
	cp.Status.PodTemplateDelta = receipt.Delta
	if receipt.Remote == nil {
		loc, err := r.store.upload(ctx, cp, root)
		if err != nil {
			return fmt.Errorf("persist checkpoint to OSS (capture retained for retry): %w", err)
		}
		receipt.Remote = loc
		if err := writeArtifactReceipt(root, receipt); err != nil {
			return err
		}
	}
	if err := r.store.validateLocation(cp, receipt.Remote); err != nil {
		return err
	}
	cp.Status.CheckpointLocation = &agentsv1alpha1.CheckpointSource{Type: agentsv1alpha1.CheckpointSourceTypeRemote, Remote: receipt.Remote}
	// Do not overwrite the recorded delta with source Pod changes made after capture.
	return r.markSucceeded(ctx, cp, nil)
}

// The scheduler assigns a separate preparation Pod; no restore Pod is created during download.
type prefetchReconciler struct{ agent *Reconciler }

func (p *prefetchReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r := p.agent
	if r.store == nil {
		return ctrl.Result{}, fmt.Errorf("checkpoint prefetch requires OSS configuration")
	}
	pod := &corev1.Pod{}
	if err := r.Get(ctx, req.NamespacedName, pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if pod.Spec.NodeName != r.opts.NodeName || !pod.DeletionTimestamp.IsZero() || pod.Labels[agentsv1alpha1.CheckpointPrepareLabel] == "" {
		return ctrl.Result{}, nil
	}
	owner := pod.GetOwnerReferences()
	if len(owner) != 1 || owner[0].Kind != "Checkpoint" || owner[0].APIVersion != agentsv1alpha1.GroupVersion.String() || owner[0].Controller == nil || !*owner[0].Controller {
		return ctrl.Result{}, fmt.Errorf("invalid checkpoint preparation Pod owner")
	}
	cp := &agentsv1alpha1.Checkpoint{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: owner[0].Name}, cp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if cp.UID != owner[0].UID || string(cp.UID) != pod.Labels[agentsv1alpha1.CheckpointPrepareLabel] || !cp.DeletionTimestamp.IsZero() || cp.Status.Phase != agentsv1alpha1.CheckpointSucceeded {
		return ctrl.Result{}, nil
	}
	if cp.Status.CheckpointLocation == nil || cp.Status.CheckpointLocation.Type != agentsv1alpha1.CheckpointSourceTypeRemote || cp.Status.CheckpointLocation.Remote == nil {
		return ctrl.Result{}, fmt.Errorf("preparation requires a remote checkpoint")
	}
	if !r.runtimeClassEligible(pod) {
		return ctrl.Result{}, fmt.Errorf("preparation Pod runtime class is not supported on this node")
	}
	r.artifactMu.Lock()
	defer r.artifactMu.Unlock()
	root, err := r.checkpointPath(cp.Status.CheckpointId)
	if err != nil {
		return ctrl.Result{}, err
	}
	receipt, err := readArtifactReceipt(root)
	if err != nil {
		return ctrl.Result{}, err
	}
	loc := cp.Status.CheckpointLocation.Remote
	if err := r.store.validateLocation(cp, loc); err != nil {
		return ctrl.Result{}, err
	}
	valid := receipt != nil && receipt.UID == string(cp.UID) && receipt.Remote != nil && *receipt.Remote == *loc
	if valid {
		manifest, err := buildArtifactManifest(ctx, root, string(cp.UID), r.store.opts.MaxCheckpointBytes)
		if err != nil {
			if ctx.Err() != nil {
				return ctrl.Result{}, ctx.Err()
			}
			valid = false
		} else {
			data, err := json.Marshal(manifest)
			if err != nil {
				return ctrl.Result{}, err
			}
			valid = digestBytes(data) == loc.SHA256
		}
	}
	if !valid {
		// Revoke old readiness with optimistic locking, excluding a concurrent
		// controller delete that consumes the same resourceVersion.
		// Write even if readiness is absent from the cache: the informer may not
		// have observed the previous publication yet.
		original := pod.DeepCopy()
		delete(pod.Annotations, agentsv1alpha1.CheckpointPrepareReadyAnnotation)
		if err := r.Patch(ctx, pod, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("revoke checkpoint preparation readiness: %w", err)
		}
		if !pod.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		if err := ctx.Err(); err != nil {
			return ctrl.Result{}, err
		}
		// Record ownership before downloading so incomplete downloads remain reclaimable after restart.
		if err := removeArtifacts(root); err != nil {
			return ctrl.Result{}, err
		}
		receipt = receiptFor(cp)
		if err := writeArtifactReceipt(root, receipt); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.store.download(ctx, cp, root); err != nil {
			return ctrl.Result{}, err
		}
		receipt.Captured = true
		receipt.Remote = loc
		if err := writeArtifactReceipt(root, receipt); err != nil {
			return ctrl.Result{}, err
		}
	}
	ready := string(pod.UID) + ":" + pod.Spec.NodeName + ":" + loc.SHA256
	if pod.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation] != ready {
		original := pod.DeepCopy()
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation] = ready
		if err := r.Patch(ctx, pod, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// Scan disk receipts instead of listing all CRs; remote deletion does not require
// the original node to remain online. Reclaim only when the Checkpoint UID no
// longer exists, never by age while a checkpoint or restore is active.
// Clean temporary directories from the previous process only before controllers
// start, to avoid racing with active transfers.
func cleanupArtifactTemps(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".download-") || strings.HasPrefix(entry.Name(), ".receipt-") {
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

type artifactSweeper struct{ reconciler *Reconciler }

func (*artifactSweeper) NeedLeaderElection() bool { return false }
func (s *artifactSweeper) Start(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.sweep(ctx); err != nil {
				logf.FromContext(ctx).Error(err, "checkpoint cache cleanup failed")
			}
		}
	}
}

func (s *artifactSweeper) sweep(ctx context.Context) error {
	r := s.reconciler
	r.artifactMu.Lock()
	defer r.artifactMu.Unlock()
	entries, err := os.ReadDir(r.opts.CheckpointRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), receiptSuffix) {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), receiptSuffix)
		root, err := r.checkpointPath(id)
		if err != nil {
			return err
		}
		receipt, err := readArtifactReceipt(root)
		if err != nil {
			return err
		}
		if receipt == nil || id != "cp-"+receipt.UID || receipt.Namespace == "" || receipt.Name == "" {
			return fmt.Errorf("invalid artifact ownership receipt")
		}
		cp := &agentsv1alpha1.Checkpoint{}
		err = r.Get(ctx, types.NamespacedName{Namespace: receipt.Namespace, Name: receipt.Name}, cp)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil && string(cp.UID) == receipt.UID {
			continue
		}
		if err := removeArtifacts(root); err != nil {
			return err
		}
	}
	return nil
}
