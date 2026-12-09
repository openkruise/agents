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

package quota

import (
	"context"
	"errors"
	"testing"
	"time"

	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type managerTestBackend struct {
	beforeAcquire func()
	acquireCalls  int
	releaseCalls  int
	cleanupCalls  int
	acquireParams []AcquireParams
	releaseArgs   []ReleaseRequest
	cleanupKeys   []string
	acquireErr    error
	releaseErr    error
	cleanupErr    error
}

func (b *managerTestBackend) Acquire(_ context.Context, p AcquireParams) error {
	b.acquireCalls++
	b.acquireParams = append(b.acquireParams, p)
	if b.beforeAcquire != nil {
		b.beforeAcquire()
	}
	return b.acquireErr
}

func (b *managerTestBackend) Release(_ context.Context, user, lockString string) error {
	b.releaseCalls++
	b.releaseArgs = append(b.releaseArgs, ReleaseRequest{User: user, LockString: lockString})
	return b.releaseErr
}

func (b *managerTestBackend) ListEntries(context.Context, string) (map[string]Entry, error) {
	return map[string]Entry{}, nil
}

func (b *managerTestBackend) Cleanup(_ context.Context, user string) error {
	b.cleanupCalls++
	b.cleanupKeys = append(b.cleanupKeys, user)
	return b.cleanupErr
}

func TestManagerAcquire(t *testing.T) {
	quota := &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{{
		Dimension: quotaspec.DimSandboxCount,
		Scope:     quotaspec.ScopeAll,
		Limit:     2,
	}, {
		Dimension: quotaspec.DimLimitsCPU,
		Scope:     quotaspec.ScopeRunning,
		Limit:     4000,
	}}}

	tests := []struct {
		name                string
		req                 AcquireRequest
		acquireErr          error
		cancelBefore        bool
		cancelDuring        bool
		deadline            bool
		expectError         string
		expectMetric        string
		expectBackendCalls  int
		expectBackendErrors int
		wantParams          *AcquireParams
	}{
		{
			name: "unlimited short circuits without backend io",
			req: AcquireRequest{
				User:       "K",
				LockString: "l1",
				Scopes:     []quotaspec.QuotaScope{quotaspec.ScopeRunning},
			},
			expectMetric: "unlimited",
		},
		{
			name: "limited forwards full request to backend",
			req: AcquireRequest{
				User:       "K",
				LockString: "l1",
				Quota:      quota,
				Footprint: map[quotaspec.QuotaDimension]int64{
					quotaspec.DimLimitsCPU: 2000,
				},
				Scopes: []quotaspec.QuotaScope{quotaspec.ScopeRunning},
			},
			expectMetric:       "allowed",
			expectBackendCalls: 1,
			wantParams: &AcquireParams{
				User:       "K",
				LockString: "l1",
				Footprint: map[quotaspec.QuotaDimension]int64{
					quotaspec.DimLimitsCPU: 2000,
				},
				Scopes:  []quotaspec.QuotaScope{quotaspec.ScopeRunning},
				Enforce: true,
				Limits:  quota.LimitedPairs(),
			},
		},
		{
			name: "quota exceeded propagates",
			req: AcquireRequest{
				User:       "K",
				LockString: "l1",
				Quota:      quota,
				Scopes:     []quotaspec.QuotaScope{quotaspec.ScopeRunning},
			},
			acquireErr:         ErrQuotaExceeded,
			expectError:        "quota exceeded",
			expectMetric:       "rejected",
			expectBackendCalls: 1,
		},
		{
			name: "backend transport error fails open",
			req: AcquireRequest{
				User:       "K",
				LockString: "l1",
				Quota:      quota,
				Scopes:     []quotaspec.QuotaScope{quotaspec.ScopeRunning},
			},
			acquireErr:          ErrBackendUnavailable,
			expectMetric:        "fail_open",
			expectBackendCalls:  1,
			expectBackendErrors: 1,
		},
		{
			name: "unexpected backend error fails open",
			req: AcquireRequest{
				User:       "K",
				LockString: "l1",
				Quota:      quota,
				Scopes:     []quotaspec.QuotaScope{quotaspec.ScopeRunning},
			},
			acquireErr:          errors.New("boom"),
			expectMetric:        "fail_open",
			expectBackendCalls:  1,
			expectBackendErrors: 1,
		},
		{
			name:         "canceled caller skips backend",
			req:          AcquireRequest{User: "K", LockString: "l1", Quota: quota},
			cancelBefore: true,
			expectError:  context.Canceled.Error(),
			expectMetric: "error",
		},
		{
			name:               "caller cancellation during acquire does not fail open",
			req:                AcquireRequest{User: "K", LockString: "l1", Quota: quota},
			acquireErr:         ErrBackendUnavailable,
			cancelDuring:       true,
			expectError:        context.Canceled.Error(),
			expectMetric:       "error",
			expectBackendCalls: 1,
		},
		{
			name:               "caller deadline during acquire does not fail open",
			req:                AcquireRequest{User: "K", LockString: "l1", Quota: quota},
			acquireErr:         ErrBackendUnavailable,
			deadline:           true,
			expectError:        context.DeadlineExceeded.Error(),
			expectMetric:       "error",
			expectBackendCalls: 1,
		},
		{
			name:                "backend deadline with live caller fails open",
			req:                 AcquireRequest{User: "K", LockString: "l1", Quota: quota},
			acquireErr:          context.DeadlineExceeded,
			expectMetric:        "fail_open",
			expectBackendCalls:  1,
			expectBackendErrors: 1,
		},
		{
			name: "limited missing identity returns error before backend io",
			req: AcquireRequest{
				LockString: "l1",
				Quota:      quota,
			},
			expectError:  "quota acquire missing identity",
			expectMetric: "error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &managerTestBackend{acquireErr: tt.acquireErr}
			manager := NewManager(backend)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancelBefore {
				cancel()
			}
			if tt.cancelDuring {
				backend.beforeAcquire = cancel
			}
			if tt.deadline {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer cancel()
				backend.beforeAcquire = func() { <-ctx.Done() }
			}
			beforeMetric := testutil.ToFloat64(acquireTotal.WithLabelValues(tt.expectMetric))
			beforeBackendErrors := testutil.ToFloat64(backendErrorsTotal.WithLabelValues("acquire"))

			err := manager.Acquire(ctx, tt.req)
			if tt.cancelBefore || tt.cancelDuring || tt.deadline {
				require.ErrorIs(t, err, ctx.Err())
			}
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.expectBackendCalls, backend.acquireCalls)
			wantMetric := beforeMetric + 1
			if tt.cancelBefore || tt.cancelDuring || tt.deadline {
				wantMetric = beforeMetric
			}
			assert.Equal(t, wantMetric, testutil.ToFloat64(acquireTotal.WithLabelValues(tt.expectMetric)))
			assert.Equal(t, beforeBackendErrors+float64(tt.expectBackendErrors), testutil.ToFloat64(backendErrorsTotal.WithLabelValues("acquire")))
			if tt.wantParams != nil {
				require.Len(t, backend.acquireParams, 1)
				assert.Equal(t, *tt.wantParams, backend.acquireParams[0])
			}
		})
	}
}

func TestManagerAcquireCancellationKeepsQuotaEnforced(t *testing.T) {
	backend, redisClient := newTestRedisBackend(t)
	manager := NewManager(NewBreakerBackend(backend, 3, 30*time.Second))
	req := AcquireRequest{
		User:       "limited",
		LockString: "first",
		Quota: &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{{
			Dimension: quotaspec.DimSandboxCount,
			Scope:     quotaspec.ScopeAll,
			Limit:     1,
		}}},
	}
	require.NoError(t, manager.Acquire(t.Context(), req))
	req.LockString = "second"
	require.ErrorIs(t, manager.Acquire(t.Context(), req), ErrQuotaExceeded)
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		canceled := req
		canceled.User = "disconnected"
		require.ErrorIs(t, manager.Acquire(ctx, canceled), context.Canceled)
	}
	require.NoError(t, redisClient.Ping(t.Context()).Err())
	require.ErrorIs(t, manager.Acquire(t.Context(), req), ErrQuotaExceeded)
}

func TestManagerRelease(t *testing.T) {
	tests := []struct {
		name                string
		req                 ReleaseRequest
		releaseErr          error
		expectError         string
		expectBackendCalls  int
		expectBackendErrors int
		expectMetric        string
	}{
		{
			name:         "empty user is no op",
			req:          ReleaseRequest{LockString: "l1"},
			expectMetric: "skipped",
		},
		{
			name:         "empty lock string is no op",
			req:          ReleaseRequest{User: "K"},
			expectMetric: "skipped",
		},
		{
			name:               "release delegates to backend",
			req:                ReleaseRequest{User: "K", LockString: "l1"},
			expectBackendCalls: 1,
			expectMetric:       "released",
		},
		{
			name:                "release propagates backend error",
			req:                 ReleaseRequest{User: "K", LockString: "l1"},
			releaseErr:          ErrBackendUnavailable,
			expectError:         "quota backend unavailable",
			expectBackendCalls:  1,
			expectBackendErrors: 1,
			expectMetric:        "error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &managerTestBackend{releaseErr: tt.releaseErr}
			manager := NewManager(backend)
			beforeBackendErrors := testutil.ToFloat64(backendErrorsTotal.WithLabelValues("release"))
			beforeReleaseTotal := testutil.ToFloat64(releaseTotal.WithLabelValues(tt.expectMetric))

			err := manager.Release(context.Background(), tt.req)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.expectBackendCalls, backend.releaseCalls)
			assert.Equal(t, beforeBackendErrors+float64(tt.expectBackendErrors), testutil.ToFloat64(backendErrorsTotal.WithLabelValues("release")))
			assert.Equal(t, beforeReleaseTotal+1, testutil.ToFloat64(releaseTotal.WithLabelValues(tt.expectMetric)))
		})
	}
}

func TestManagerCleanup(t *testing.T) {
	tests := []struct {
		name                string
		user                string
		cleanupErr          error
		expectError         string
		expectBackendCalls  int
		expectBackendErrors int
	}{
		{
			name: "empty user is no op",
		},
		{
			name:               "cleanup delegates to backend",
			user:               "K",
			expectBackendCalls: 1,
		},
		{
			name:                "cleanup propagates backend error",
			user:                "K",
			cleanupErr:          ErrBackendUnavailable,
			expectError:         "quota backend unavailable",
			expectBackendCalls:  1,
			expectBackendErrors: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &managerTestBackend{cleanupErr: tt.cleanupErr}
			manager := NewManager(backend)
			beforeBackendErrors := testutil.ToFloat64(backendErrorsTotal.WithLabelValues("cleanup"))

			err := manager.Cleanup(context.Background(), tt.user)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.expectBackendCalls, backend.cleanupCalls)
			assert.Equal(t, beforeBackendErrors+float64(tt.expectBackendErrors), testutil.ToFloat64(backendErrorsTotal.WithLabelValues("cleanup")))
		})
	}
}
