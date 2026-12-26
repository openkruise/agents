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
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBreaker(t *testing.T) {
	t.Run("opens after consecutive failures and closes after successful probe", func(t *testing.T) {
		clk := &breakerTestClock{t: time.Unix(0, 0)}
		backend := &breakerTestBackend{acquireErr: errors.New("dial tcp")}
		b := NewBreakerBackend(backend, 3, 30*time.Second)
		b.now = clk.now

		ctx := context.Background()
		for i := 0; i < 3; i++ {
			require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l"}), ErrBackendUnavailable)
		}
		require.Equal(t, 3, backend.acquireCalls)

		require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l2"}), ErrBackendUnavailable)
		require.Equal(t, 3, backend.acquireCalls, "open breaker must not touch inner")

		clk.t = clk.t.Add(31 * time.Second)
		require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l3"}), ErrBackendUnavailable)
		require.Equal(t, 4, backend.acquireCalls)

		backend.acquireErr = nil
		clk.t = clk.t.Add(31 * time.Second)
		require.NoError(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l4"}))
		require.Equal(t, 5, backend.acquireCalls)
		require.NoError(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l5"}))
		require.Equal(t, 6, backend.acquireCalls)
	})

	t.Run("quota exceeded does not trip breaker", func(t *testing.T) {
		clk := &breakerTestClock{t: time.Unix(0, 0)}
		backend := &breakerTestBackend{acquireErr: ErrQuotaExceeded}
		b := NewBreakerBackend(backend, 3, 30*time.Second)
		b.now = clk.now

		ctx := context.Background()
		for i := 0; i < 4; i++ {
			require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l"}), ErrQuotaExceeded)
		}
		require.Equal(t, 4, backend.acquireCalls)
		clk.t = clk.t.Add(time.Hour)
		require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l2"}), ErrQuotaExceeded)
		require.Equal(t, 5, backend.acquireCalls)
	})

	for _, tt := range []struct {
		name string
		call func(t *testing.T, b *BreakerBackend, backend *breakerTestBackend)
	}{
		{
			name: "release failure opens breaker and acquire fast-fails",
			call: func(t *testing.T, b *BreakerBackend, backend *breakerTestBackend) {
				b.n = 1
				backend.releaseErr = errors.New("dial tcp")
				require.ErrorIs(t, b.Release(context.Background(), "K", "l1"), ErrBackendUnavailable)
				require.Equal(t, 1, backend.releaseCalls)
				require.ErrorIs(t, b.Acquire(context.Background(), AcquireParams{User: "K", LockString: "l2"}), ErrBackendUnavailable)
				require.Equal(t, 0, backend.acquireCalls)
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := &breakerTestBackend{}
			tt.call(t, NewBreakerBackend(backend, 1, 30*time.Second), backend)
		})
	}

	t.Run("failed half-open probe reopens full window", func(t *testing.T) {
		clk := &breakerTestClock{t: time.Unix(0, 0)}
		backend := &breakerTestBackend{acquireErr: errors.New("dial tcp")}
		b := NewBreakerBackend(backend, 3, 30*time.Second)
		b.now = clk.now

		ctx := context.Background()
		for i := 0; i < 3; i++ {
			require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l"}), ErrBackendUnavailable)
		}
		require.Equal(t, 3, backend.acquireCalls)

		clk.t = clk.t.Add(31 * time.Second)
		require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "probe"}), ErrBackendUnavailable)
		require.Equal(t, 4, backend.acquireCalls)
		require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "blocked"}), ErrBackendUnavailable)
		require.Equal(t, 4, backend.acquireCalls, "failed probe must reopen breaker without touching inner")
	})

	t.Run("defaults are applied when configured values are non-positive", func(t *testing.T) {
		backend := &breakerTestBackend{}
		b := NewBreakerBackend(backend, 0, 0)
		require.Equal(t, 3, b.n)
		require.Equal(t, 30*time.Second, b.d)
	})

	t.Run("list and cleanup bypass the open breaker", func(t *testing.T) {
		clk := &breakerTestClock{t: time.Unix(0, 0)}
		backend := &breakerTestBackend{
			acquireErr:     errors.New("dial tcp"),
			releaseErr:     errors.New("dial tcp"),
			listEntriesErr: errors.New("dial tcp"),
			cleanupErr:     errors.New("dial tcp"),
		}
		b := NewBreakerBackend(backend, 1, 30*time.Second)
		b.now = clk.now

		ctx := context.Background()
		require.ErrorIs(t, b.Acquire(ctx, AcquireParams{User: "K", LockString: "l0"}), ErrBackendUnavailable)
		require.Equal(t, 1, backend.acquireCalls)

		_, err := b.ListEntries(ctx, "K")
		require.ErrorIs(t, err, ErrBackendUnavailable)
		require.Equal(t, 1, backend.listEntriesCalls)

		require.ErrorIs(t, b.Cleanup(ctx, "K"), ErrBackendUnavailable)
		require.Equal(t, 1, backend.cleanupCalls)
		require.ErrorIs(t, b.Cleanup(ctx, "K"), ErrBackendUnavailable)
		require.Equal(t, 2, backend.cleanupCalls)
	})
}

func TestBreakerAcquireAfterInnerPanicDoesNotStayHalfOpen(t *testing.T) {
	clk := &breakerTestClock{t: time.Unix(0, 0)}
	backend := &breakerTestBackend{acquireErr: errors.New("dial tcp")}
	b := NewBreakerBackend(backend, 1, 30*time.Second)
	b.now = clk.now

	require.ErrorIs(t, b.Acquire(context.Background(), AcquireParams{User: "K", LockString: "l0"}), ErrBackendUnavailable)

	backend.acquireErr = nil
	backend.panicAcquire = true
	clk.t = clk.t.Add(31 * time.Second)
	require.Panics(t, func() {
		_ = b.Acquire(context.Background(), AcquireParams{User: "K", LockString: "l1"})
	})

	backend.panicAcquire = false
	clk.t = clk.t.Add(31 * time.Second)
	require.NoError(t, b.Acquire(context.Background(), AcquireParams{User: "K", LockString: "l2"}))
}

func TestBreakerMaintenanceSuccessDoesNotResetAcquireFailures(t *testing.T) {
	backend := &breakerTestBackend{acquireErr: errors.New("dial tcp")}
	b := NewBreakerBackend(backend, 2, 30*time.Second)

	require.ErrorIs(t, b.Acquire(context.Background(), AcquireParams{User: "K", LockString: "l1"}), ErrBackendUnavailable)
	_, err := b.ListEntries(context.Background(), "K")
	require.NoError(t, err)
	require.ErrorIs(t, b.Acquire(context.Background(), AcquireParams{User: "K", LockString: "l2"}), ErrBackendUnavailable)
	require.Equal(t, 2, backend.acquireCalls)
	require.ErrorIs(t, b.Acquire(context.Background(), AcquireParams{User: "K", LockString: "l3"}), ErrBackendUnavailable)
	require.Equal(t, 2, backend.acquireCalls, "open acquire breaker must not touch inner")
}

func TestBreakerCallerCancellation(t *testing.T) {
	for _, tt := range []struct {
		name     string
		release  bool
		halfOpen bool
		deadline bool
	}{
		{name: "acquire cancellation"},
		{name: "release cancellation", release: true},
		{name: "caller deadline", deadline: true},
		{name: "canceled acquire probe", halfOpen: true},
		{name: "canceled release probe", release: true, halfOpen: true},
		{name: "expired probe deadline", halfOpen: true, deadline: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := &breakerTestClock{t: time.Unix(0, 0)}
			backend := &breakerTestBackend{acquireErr: ErrBackendUnavailable, releaseErr: ErrBackendUnavailable}
			b := NewBreakerBackend(backend, 3, 30*time.Second)
			b.now = clk.now
			failures := 1
			if tt.halfOpen {
				failures = 3
			}
			for i := 0; i < failures; i++ {
				require.ErrorIs(t, b.Acquire(t.Context(), AcquireParams{}), ErrBackendUnavailable)
			}
			clk.t = clk.t.Add(31 * time.Second)
			openedUntil, consecutiveErr := b.openedUntil, b.consecutiveErr

			for i := 0; i < 3; i++ {
				ctx, cancel := context.WithCancel(t.Context())
				wantErr := context.Canceled
				backend.beforeReturn = cancel
				if tt.deadline {
					cancel()
					ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
					wantErr = context.DeadlineExceeded
					backend.beforeReturn = func() { <-ctx.Done() }
				}
				var err error
				if tt.release {
					err = b.Release(ctx, "caller", "lock")
				} else {
					err = b.Acquire(ctx, AcquireParams{User: "caller", LockString: "lock"})
				}
				cancel()
				require.ErrorIs(t, err, wantErr)
				require.NotErrorIs(t, err, ErrBackendUnavailable)
				require.Equal(t, consecutiveErr, b.consecutiveErr)
				require.Equal(t, openedUntil, b.openedUntil)
				require.False(t, b.halfOpen, "a canceled probe must allow another probe")
			}
			if tt.release {
				require.Equal(t, 3, backend.releaseCalls)
			} else {
				require.Equal(t, failures+3, backend.acquireCalls)
			}

			backend.beforeReturn = nil
			backend.acquireErr = ErrQuotaExceeded
			require.ErrorIs(t, b.Acquire(t.Context(), AcquireParams{User: "other", LockString: "lock"}), ErrQuotaExceeded)
		})
	}
}

func TestBreakerBackendTimeout(t *testing.T) {
	backend, _ := newTestRedisBackend(t)
	b := NewBreakerBackend(backend, 3, 30*time.Second)
	// Hold the connection gate so Redis's own 50ms acquire deadline expires.
	require.NoError(t, backend.operationGate.Acquire(t.Context(), math.MaxInt64))
	defer backend.operationGate.Release(math.MaxInt64)
	for i := 0; i < 3; i++ {
		require.ErrorIs(t, b.Acquire(t.Context(), AcquireParams{}), ErrBackendUnavailable)
		require.NoError(t, t.Context().Err(), "the caller must still be live")
	}
	require.True(t, time.Now().Before(b.openedUntil), "backend timeouts must still open the breaker")
}

func TestBreakerCanceledCallDoesNotReleaseAnotherProbe(t *testing.T) {
	clk := &breakerTestClock{t: time.Unix(0, 0)}
	started, finish := make(chan struct{}), make(chan struct{})
	backend := &breakerTestBackend{
		acquireErr:   ErrBackendUnavailable,
		releaseErr:   ErrBackendUnavailable,
		beforeReturn: func() { close(started); <-finish },
	}
	b := NewBreakerBackend(backend, 1, 30*time.Second)
	b.now = clk.now
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.Acquire(ctx, AcquireParams{}) }()
	<-started

	// Open the breaker while the earlier call is still in flight.
	backend.beforeReturn = nil
	require.ErrorIs(t, b.Release(t.Context(), "user", "lock"), ErrBackendUnavailable)
	clk.t = clk.t.Add(31 * time.Second)
	probeStarted, finishProbe := make(chan struct{}), make(chan struct{})
	backend.beforeReturn = func() { close(probeStarted); <-finishProbe }
	probeCtx, cancelProbe := context.WithCancel(t.Context())
	defer cancelProbe()
	probeDone := make(chan error, 1)
	go func() { probeDone <- b.Acquire(probeCtx, AcquireParams{}) }()
	<-probeStarted

	cancel()
	close(finish)
	require.ErrorIs(t, <-done, context.Canceled)
	b.mu.Lock()
	halfOpen := b.halfOpen
	b.mu.Unlock()
	require.True(t, halfOpen, "the earlier caller does not own the probe slot")
	require.ErrorIs(t, b.Acquire(t.Context(), AcquireParams{}), ErrBackendUnavailable)

	cancelProbe()
	close(finishProbe)
	require.ErrorIs(t, <-probeDone, context.Canceled)
	require.False(t, b.halfOpen)
}

type breakerTestClock struct {
	t time.Time
}

func (c *breakerTestClock) now() time.Time {
	return c.t
}

type breakerTestBackend struct {
	beforeReturn   func()
	acquireErr     error
	panicAcquire   bool
	releaseErr     error
	listEntries    map[string]Entry
	listEntriesErr error
	cleanupErr     error

	acquireCalls     int
	releaseCalls     int
	listEntriesCalls int
	cleanupCalls     int
}

func (b *breakerTestBackend) Acquire(context.Context, AcquireParams) error {
	b.acquireCalls++
	if b.panicAcquire {
		panic("boom")
	}
	if b.beforeReturn != nil {
		b.beforeReturn()
	}
	return b.acquireErr
}

func (b *breakerTestBackend) Release(context.Context, string, string) error {
	b.releaseCalls++
	if b.beforeReturn != nil {
		b.beforeReturn()
	}
	return b.releaseErr
}

func (b *breakerTestBackend) ListEntries(context.Context, string) (map[string]Entry, error) {
	b.listEntriesCalls++
	return b.listEntries, b.listEntriesErr
}

func (b *breakerTestBackend) Cleanup(context.Context, string) error {
	b.cleanupCalls++
	return b.cleanupErr
}
