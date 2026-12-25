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

package poolautoscaler

import (
	"context"
	"math"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

const pendingSafetyMargin = 10 * time.Second

// resolveScaleUpCooldown returns the effective cooldown for consecutive scale-up actions.
func resolveScaleUpCooldown(policy *agentsv1alpha1.CapacityPolicy, sbxMaxPendingTimeout time.Duration) time.Duration {
	if sbxMaxPendingTimeout <= 0 {
		sbxMaxPendingTimeout = defaultScaleUpStabilization - pendingSafetyMargin
	}
	minimumCooldown := sbxMaxPendingTimeout + pendingSafetyMargin
	configured := defaultScaleUpStabilization
	if policy != nil && policy.ScaleUp != nil && policy.ScaleUp.StabilizationWindowSeconds != nil {
		configured = time.Duration(*policy.ScaleUp.StabilizationWindowSeconds) * time.Second
	}
	return max(configured, minimumCooldown)
}

// scalingPolicySource identifies which policy produced a scaling decision.
type scalingPolicySource string

const (
	sourceBounds   scalingPolicySource = "bounds"
	sourceCapacity scalingPolicySource = "capacity"
	sourceCron     scalingPolicySource = "cron"
)

// Observation window parameters — set once via command-line flags at startup
// and read-only afterwards. NOT safe for concurrent modification at runtime.
const (
	defaultObservationWindowSeconds = 30
	defaultSamplingIntervalSeconds  = 5
)

var (
	observationWindowSeconds = defaultObservationWindowSeconds
	samplingIntervalSeconds  = defaultSamplingIntervalSeconds
)

// sample records a single observation of available and status replicas.
type sample struct {
	timestamp      time.Time
	available      int32
	statusReplicas int32
}

// capacityMonitor tracks sustained-condition timers for a single PoolAutoscaler.
type capacityMonitor struct {
	mu sync.Mutex

	// Identity of the PoolAutoscaler this monitor belongs to. When the PA is
	// recreated (UID change) or retargeted (targetRef change), the accumulated
	// samples and cooldown timestamps are stale and the monitor is discarded.
	paUID     types.UID
	targetRef string

	// Observation window samples. Continuously maintained — NOT cleared
	// after scaling. Each sample captures (available, statusReplicas)
	// at a point in time, collected at samplingInterval cadence.
	samples      []sample
	lastSampleAt time.Time

	// Cooldown timestamps: last time a scale operation was executed
	// in each direction. Zero means never scaled in that direction
	// (no cooldown — first scale is immediate).
	lastScaleUpAt   time.Time
	lastScaleDownAt time.Time

	// Whether a cooldown block was already reported in each direction since the
	// last scale operation.
	scaleUpBlockReported   bool
	scaleDownBlockReported bool
}

// recordScale sets the cooldown timestamp for the given direction and makes
// cooldown blocks reportable again in both directions.
// Called after a scale operation completes. Does NOT clear samples —
// the observation window is continuously maintained.
func (m *capacityMonitor) recordScale(scaleUp bool, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if scaleUp {
		m.lastScaleUpAt = now
	} else {
		m.lastScaleDownAt = now
	}
	m.scaleUpBlockReported, m.scaleDownBlockReported = false, false
}

// shouldReportCooldownBlock returns true only for the first blocked reconcile in
// the given direction since the last scale operation. Reconcile runs every
// sampling interval, so an event per pass can exhaust the per-object event
// budget and get later ScaledUp/ScaledDown events dropped.
func (m *capacityMonitor) shouldReportCooldownBlock(scaleUp bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	reported := &m.scaleDownBlockReported
	if scaleUp {
		reported = &m.scaleUpBlockReported
	}
	if *reported {
		return false
	}
	*reported = true
	return true
}

// addSampleIfDue adds a new sample if the sampling interval has elapsed.
// Returns true if a sample was added.
func (m *capacityMonitor) addSampleIfDue(available, statusReplicas int32, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	interval := time.Duration(samplingIntervalSeconds) * time.Second
	if !m.lastSampleAt.IsZero() && now.Sub(m.lastSampleAt) < interval {
		return false
	}
	// Pre-allocate capacity on first use
	if cap(m.samples) == 0 {
		maxSamples := observationWindowSeconds/samplingIntervalSeconds + 1
		m.samples = make([]sample, 0, maxSamples)
	}
	m.samples = append(m.samples, sample{
		timestamp:      now,
		available:      available,
		statusReplicas: statusReplicas,
	})
	m.lastSampleAt = now
	return true
}

// pruneSamples removes samples older than the observation window.
func (m *capacityMonitor) pruneSamples(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	window := time.Duration(observationWindowSeconds) * time.Second
	cutoff := now.Add(-window)
	idx := 0
	for i, s := range m.samples {
		if !s.timestamp.Before(cutoff) {
			idx = i
			break
		}
		idx = i + 1
	}
	if idx > 0 {
		m.samples = m.samples[idx:]
	}
}

// windowIsWarm reports whether the collected samples span enough of the
// observation window to be statistically meaningful.
func (m *capacityMonitor) windowIsWarm() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.samples) < 2 {
		return false
	}
	span := m.samples[len(m.samples)-1].timestamp.Sub(m.samples[0].timestamp)
	return span >= time.Duration(observationWindowSeconds)*time.Second/2
}

// aggregatedValues returns the average available and statusReplicas
// from samples within the observation window, along with the sample count.
// Returns ok=false if no samples exist.
func (m *capacityMonitor) aggregatedValues() (avgAvailable, avgReplicas int32, sampleCount int, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.samples)
	if n == 0 {
		return 0, 0, 0, false
	}
	var sumAvailable, sumReplicas int64
	for _, s := range m.samples {
		sumAvailable += int64(s.available)
		sumReplicas += int64(s.statusReplicas)
	}
	return int32(math.Round(float64(sumAvailable) / float64(n))), int32(math.Round(float64(sumReplicas) / float64(n))), n, true
}

// getLastSampleAt returns the time of the last sample in a thread-safe manner.
func (m *capacityMonitor) getLastSampleAt() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastSampleAt
}

// computeDesiredReplicas calculates the desired spec.replicas for the SandboxSet.
//
// Key insight: SandboxSet.Spec.Replicas controls the number of *unclaimed* sandboxes.
// When a sandbox is claimed, it leaves the SandboxSet's scope and the SandboxSet
// auto-creates a replacement. So we only need to decide the pool size — the
// SandboxSet handles replenishment after claims.
//
// The formula avoids conflating "creating" (not yet ready) pods with "used" (claimed)
// pods, which was the source of oscillation in the original implementation.

// computeDesiredReplicasResult holds the output of computeDesiredReplicas.
type computeDesiredReplicasResult struct {
	desiredReplicas     int32
	reason              string
	appliedCronPolicies []agentsv1alpha1.CronScalingPolicyStatus
	source              scalingPolicySource // which policy determined the desired replicas
	// limitReason is "TooManyReplicas" or "TooFewReplicas" when a bound
	// actively suppresses unmet demand. Empty when not limited.
	limitReason string
}

func (r *Reconciler) computeDesiredReplicas(ctx context.Context, pa *agentsv1alpha1.PoolAutoscaler, specReplicas, avgReplicas, avgAvailable int32) (computeDesiredReplicasResult, error) {
	logger := klog.FromContext(ctx)

	// Evaluate cron policies first — cron takes priority over capacity when triggered.
	// The cron statuses are kept even when no policy triggered, so that the capacity
	// path below still carries them for status reporting.
	var cronStatuses []agentsv1alpha1.CronScalingPolicyStatus
	if len(pa.Spec.CronPolicies) > 0 {
		desired, reason, statuses, err := r.computeCronDesiredReplicas(ctx, pa, specReplicas, time.Now())
		if err != nil {
			return computeDesiredReplicasResult{}, err
		}
		cronStatuses = statuses
		// If a cron policy has triggered, use its targetReplicas directly.
		if reason != ReasonNoCronTriggered {
			logger.V(3).Info("Cron policy triggered, overriding capacity", "reason", reason, "desired", desired)
			return computeDesiredReplicasResult{desired, reason, cronStatuses, sourceCron, ""}, nil
		}
	}

	if pa.Spec.CapacityPolicy == nil {
		return computeDesiredReplicasResult{specReplicas, "no scaling policy", cronStatuses, sourceBounds, ""}, nil
	}

	// Use avgReplicas as the percentage base for watermark calculations.
	// Combined with the SandboxSet watch and the in-progress guard
	// (specReplicas > avgReplicas), the autoscaler reacts immediately
	// when available drops after claims without runaway feedback loops.
	// For percentage targets, minReplicas >= 1 is enforced by the webhook
	// to prevent empty-pool deadlock (target = pct * 0 = 0).
	targetAvailable, lowerWatermark, upperWatermark := computeWatermarks(
		pa.Spec.CapacityPolicy.TargetAvailable,
		pa.Spec.CapacityPolicy.Tolerance,
		avgReplicas,
	)

	logger.V(5).Info("Capacity policy evaluation",
		"specReplicas", specReplicas,
		"avgReplicas", avgReplicas,
		"avgAvailable", avgAvailable,
		"targetAvailable", targetAvailable,
		"lowerWatermark", lowerWatermark,
		"upperWatermark", upperWatermark,
	)

	// Scale up: available dropped below lower watermark.
	// desired = avgReplicas + deficit, clamped to maxReplicas below.
	if avgAvailable < lowerWatermark {
		// Guard: don't scale up further while a previous scale-up is still in progress
		// (pods are being created). This prevents runaway feedback loops. Checked
		// before the warm-up guard so an in-progress scale-up keeps reporting its
		// specific wait reason even while the observation window is filling up.
		if specReplicas > avgReplicas {
			return computeDesiredReplicasResult{specReplicas, "waiting for previous scale-up to complete", cronStatuses, sourceCapacity, ""}, nil
		}
		deficit := targetAvailable - avgAvailable
		if deficit <= 0 {
			deficit = 1 // Safety: if below lower watermark, always scale up by at least 1
		}
		desired := avgReplicas + deficit
		// Clamp to maxReplicas inside the capacity path so the decision carries
		// the correct boundary semantics instead of relying on the controller's
		// generic clampToBounds, which would misreport a pool already at the
		// boundary.
		if desired > pa.Spec.MaxReplicas {
			if pa.Spec.MaxReplicas == specReplicas {
				return computeDesiredReplicasResult{specReplicas, "already at maxReplicas, scale-up skipped", cronStatuses, sourceCapacity, "TooManyReplicas"}, nil
			}
			return computeDesiredReplicasResult{pa.Spec.MaxReplicas, "scale-up limited by maxReplicas", cronStatuses, sourceCapacity, "TooManyReplicas"}, nil
		}
		return computeDesiredReplicasResult{desired, "available below lower watermark", cronStatuses, sourceCapacity, ""}, nil
	}

	// Scale down: available exceeded upper watermark.
	// desired = avgReplicas - excess, clamped to minReplicas below.
	if avgAvailable > upperWatermark {
		// A previous scale-down is still converging (status lags spec) — wait
		// instead of deriving a target from stale, larger status replicas.
		if specReplicas < avgReplicas {
			return computeDesiredReplicasResult{specReplicas, "waiting for previous scale-down to complete", cronStatuses, sourceCapacity, ""}, nil
		}
		excess := avgAvailable - targetAvailable
		desired := avgReplicas - excess
		if desired < 0 {
			desired = 0
		}
		// Clamp to minReplicas inside the capacity path so the decision carries
		// the correct boundary semantics instead of relying on the controller's
		// generic clampToBounds, which would misreport a pool already at the
		// boundary.
		if desired < pa.Spec.MinReplicas {
			if pa.Spec.MinReplicas == specReplicas {
				return computeDesiredReplicasResult{specReplicas, "already at minReplicas, scale-down skipped", cronStatuses, sourceCapacity, ""}, nil
			}
			return computeDesiredReplicasResult{pa.Spec.MinReplicas, "scale-down limited by minReplicas", cronStatuses, sourceCapacity, "TooFewReplicas"}, nil
		}
		return computeDesiredReplicasResult{desired, "available above upper watermark", cronStatuses, sourceCapacity, ""}, nil
	}

	// Within dead zone [lower, upper] — stable, no change.
	return computeDesiredReplicasResult{specReplicas, "within tolerance", cronStatuses, sourceCapacity, ""}, nil
}

// computeCronDesiredReplicas evaluates cron policies and returns the desired replicas
// along with the applied cron policy statuses for status reporting.
func (r *Reconciler) computeCronDesiredReplicas(ctx context.Context, pa *agentsv1alpha1.PoolAutoscaler, specReplicas int32, now time.Time) (int32, string, []agentsv1alpha1.CronScalingPolicyStatus, error) {
	targetReplicas, reason, appliedStatuses, err := evaluateCronPolicies(
		ctx, pa.Spec.CronPolicies, now, pa.Status.AppliedCronPolicies,
	)
	if err != nil {
		return specReplicas, "", nil, err
	}

	if reason == ReasonNoCronTriggered {
		return specReplicas, reason, appliedStatuses, nil
	}

	return targetReplicas, reason, appliedStatuses, nil
}

// applyStabilizationWindow checks whether the cooldown period has elapsed
// since the last scale operation. Scaling only proceeds when the cooldown
// has expired (or when no prior scale has occurred).
//
// This is a cooldown model, NOT a sustained-condition model:
//   - First scale is immediate (no cooldown).
//   - Scale-up waits for its resolved window after any scale action.
//   - Scale-down uses its own cooldown and is not blocked by scale-up limits.
//   - The observation window samples are NOT cleared after scaling.
//
// cooldownExpired checks if enough time has elapsed since the last scale action.
// Returns true if scaling is allowed (cooldown expired or first-time scale).
func cooldownExpired(lastScaleAt time.Time, window time.Duration, now time.Time) bool {
	if window == 0 {
		return true
	}
	if lastScaleAt.IsZero() {
		return true // first scale, no cooldown
	}
	return now.Sub(lastScaleAt) >= window
}

// applyStabilizationWindow checks whether the cooldown period has elapsed since
// the last scale operation. It returns the replicas to apply, whether the scale
// was blocked by the cooldown, and the remaining cooldown duration when blocked.
func (r *Reconciler) applyStabilizationWindow(pa *agentsv1alpha1.PoolAutoscaler, specReplicas, desiredReplicas int32) (int32, bool, time.Duration) {
	if desiredReplicas == specReplicas {
		return desiredReplicas, false, 0
	}

	key := types.NamespacedName{Namespace: pa.Namespace, Name: pa.Name}
	monitor := r.getOrCreateMonitorFor(key, pa.UID, pa.Spec.ScaleTargetRef.Name)
	now := time.Now()

	monitor.mu.Lock()
	defer monitor.mu.Unlock()

	var lastScaleAt time.Time
	var window time.Duration
	if desiredReplicas > specReplicas {
		// A scale-up waits after any successful scale action. Persisted status
		// preserves this cooldown across controller restarts, while the local
		// monitor covers the interval before a successful status patch is observed.
		lastScaleAt = monitor.lastScaleUpAt
		if monitor.lastScaleDownAt.After(lastScaleAt) {
			lastScaleAt = monitor.lastScaleDownAt
		}
		if pa.Status.LastScaleTime != nil && pa.Status.LastScaleTime.Time.After(lastScaleAt) {
			lastScaleAt = pa.Status.LastScaleTime.Time
		}
		window = resolveScaleUpCooldown(pa.Spec.CapacityPolicy, r.sbxMaxPendingTimeout)
	} else {
		// Scale-down has its own stabilization window and is not blocked by the
		// scale-up cooldown or SandboxSet startup limits.
		lastScaleAt = monitor.lastScaleDownAt
		window = defaultScaleDownStabilization
		if pa.Spec.CapacityPolicy != nil && pa.Spec.CapacityPolicy.ScaleDown != nil &&
			pa.Spec.CapacityPolicy.ScaleDown.StabilizationWindowSeconds != nil {
			window = time.Duration(*pa.Spec.CapacityPolicy.ScaleDown.StabilizationWindowSeconds) * time.Second
		}
	}

	if cooldownExpired(lastScaleAt, window, now) {
		return desiredReplicas, false, 0
	}
	remaining := window - now.Sub(lastScaleAt)
	return specReplicas, true, remaining // in cooldown
}

// observeAndAggregate records a sample (if sampling interval has elapsed)
// and returns the aggregated (averaged) available and statusReplicas values
// from samples within the observation window, along with the sample count.
//
// When no samples exist yet (e.g., after controller restart), returns the
// raw instantaneous values as fallback — equivalent to the behavior without
// observation window.
//
// The aggregated values are passed to computeDesiredReplicas as if they were
// instantaneous values.
func (r *Reconciler) observeAndAggregate(
	ctx context.Context,
	pa *agentsv1alpha1.PoolAutoscaler,
	rawAvailable, rawStatusReplicas int32,
) (avgAvailable, avgReplicas int32, sampleCount int) {
	logger := klog.FromContext(ctx)

	key := types.NamespacedName{Namespace: pa.Namespace, Name: pa.Name}
	monitor := r.getOrCreateMonitorFor(key, pa.UID, pa.Spec.ScaleTargetRef.Name)
	now := time.Now()

	monitor.addSampleIfDue(rawAvailable, rawStatusReplicas, now)
	monitor.pruneSamples(now)

	avgAvail, avgStatus, count, ok := monitor.aggregatedValues()
	if !ok {
		// Warm-up fallback: no samples, use raw values
		return rawAvailable, rawStatusReplicas, 0
	}

	logger.V(3).Info("Observation window aggregation",
		"rawAvailable", rawAvailable,
		"rawStatusReplicas", rawStatusReplicas,
		"avgAvailable", avgAvail,
		"avgReplicas", avgStatus,
		"sampleCount", count,
	)
	return avgAvail, avgStatus, count
}

// getOrCreateMonitorFor returns the capacity monitor bound to the given
// PoolAutoscaler identity, creating it when absent. An existing monitor whose
// UID or targetRef no longer matches (PA recreated or retargeted) is discarded
// and replaced by a fresh one, so stale samples and cooldowns never leak
// across object lifecycles.
func (r *Reconciler) getOrCreateMonitorFor(key types.NamespacedName, uid types.UID, targetRef string) *capacityMonitor {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.monitors[key]; ok && m.paUID == uid && m.targetRef == targetRef {
		return m
	}
	m := &capacityMonitor{paUID: uid, targetRef: targetRef}
	r.monitors[key] = m
	return m
}

// deleteMonitor removes the capacity monitor for the given key.
func (r *Reconciler) deleteMonitor(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.monitors, key)
}

// recordScaleAction sets the cooldown timestamp after a scale operation.
// Does NOT clear observation window samples.
func (r *Reconciler) recordScaleAction(key types.NamespacedName, scaleUp bool) {
	r.mu.Lock()
	m, ok := r.monitors[key]
	r.mu.Unlock()
	if ok {
		m.recordScale(scaleUp, time.Now())
	}
}

// computeWatermarks computes targetAvailable, lower and upper watermarks.
//
// For percentage-based configs, the proposal requires combining the percentages
// BEFORE applying to the base and rounding up:
//
//	Lower = ceil(base × (targetPercent - tolerancePercent))
//	Upper = ceil(base × (targetPercent + tolerancePercent))
//
// NOT: ceil(base × targetPercent) - ceil(base × tolerancePercent),
// which produces different results due to ceiling rounding.
func computeWatermarks(targetVal intstr.IntOrString, toleranceVal *intstr.IntOrString, base int32) (target, lower, upper int32) {
	toleranceWithDefault := defaultToleranceForType(toleranceVal)

	if targetVal.Type == intstr.String && toleranceWithDefault.Type == intstr.String {
		// Both are percentages: combine before applying to base
		targetPct := parsePercentValue(targetVal)
		tolerancePct := parsePercentValue(toleranceWithDefault)

		target = int32(math.Ceil(float64(base) * targetPct / 100.0))
		lower = int32(math.Ceil(float64(base) * (targetPct - tolerancePct) / 100.0))
		upper = int32(math.Ceil(float64(base) * (targetPct + tolerancePct) / 100.0))
	} else {
		// Mixed or absolute configs: resolve the target against the pool size first,
		// then resolve tolerance against the resolved target. Anchoring a
		// percentage tolerance to the pool size would widen the dead zone as the
		// pool grows and — when tolerance exceeds target — clamp the lower
		// watermark to 0, making the scale-up condition unreachable.
		target = resolveIntOrPercent(targetVal, base)
		var tol int32
		if toleranceWithDefault.Type == intstr.String {
			tol = int32(math.Ceil(float64(target) * parsePercentValue(toleranceWithDefault) / 100.0))
		} else {
			tol = toleranceWithDefault.IntVal
		}
		lower = target - tol
		upper = target + tol
	}

	if lower < 0 {
		lower = 0
	}
	return target, lower, upper
}

// defaultToleranceForType returns the configured tolerance, or the default 10%.
func defaultToleranceForType(tolerance *intstr.IntOrString) intstr.IntOrString {
	if tolerance != nil {
		return *tolerance
	}
	// Default tolerance: 10% (as percentage) when target is percentage,
	// otherwise resolve 10% of total as absolute (handled by caller).
	return intstr.FromString("10%")
}

// parsePercentValue extracts the numeric portion from a percentage IntOrString (e.g., "70%" → 70).
func parsePercentValue(val intstr.IntOrString) float64 {
	p, _ := intstr.GetScaledValueFromIntOrPercent(&val, 100, false)
	return float64(p)
}

// resolveIntOrPercent resolves an IntOrString value to an absolute int32.
// If the value is a percentage, it is computed relative to `total` and rounded up.
func resolveIntOrPercent(val intstr.IntOrString, total int32) int32 {
	if val.Type == intstr.Int {
		return val.IntVal
	}
	percent, _ := intstr.GetScaledValueFromIntOrPercent(&val, int(total), true)
	if percent > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(percent) // #nosec G115 -- overflow guarded by MaxInt32 check above
}
