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

// Package logstest captures klog output so tests can assert on log content.
package logstest

import (
	"bytes"
	"fmt"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
)

// Buffer is a logr.LogSink that keeps every log line as text. The shared core
// is safe for concurrent use because components log from their own goroutines.
type Buffer struct {
	core  *core
	bound []any
}

type core struct {
	mu    sync.Mutex
	lines bytes.Buffer
}

// New installs a Buffer as the backing logger of klog for the duration of the
// test. Loggers derived through klog.FromContext and klog.Background all reach
// it, and no log line is filtered by verbosity.
func New(t testing.TB) *Buffer {
	t.Helper()
	b := &Buffer{core: &core{}}
	klog.SetLoggerWithOptions(logr.New(b), klog.ContextualLogger(true))
	t.Cleanup(klog.ClearLogger)
	return b
}

// String returns the captured log lines.
func (b *Buffer) String() string {
	b.core.mu.Lock()
	defer b.core.mu.Unlock()
	return b.core.lines.String()
}

// Init implements logr.LogSink.
func (b *Buffer) Init(logr.RuntimeInfo) {}

// Enabled implements logr.LogSink: every level is recorded.
func (b *Buffer) Enabled(int) bool { return true }

// Info implements logr.LogSink.
func (b *Buffer) Info(_ int, msg string, keysAndValues ...any) {
	b.append(msg, nil, keysAndValues)
}

// Error implements logr.LogSink.
func (b *Buffer) Error(err error, msg string, keysAndValues ...any) {
	b.append(msg, err, keysAndValues)
}

// WithValues implements logr.LogSink. The bound values are kept so that lines
// carry the context they were written with.
func (b *Buffer) WithValues(keysAndValues ...any) logr.LogSink {
	return &Buffer{core: b.core, bound: append(b.bound, keysAndValues...)}
}

// WithName implements logr.LogSink.
func (b *Buffer) WithName(name string) logr.LogSink {
	return &Buffer{core: b.core, bound: append(append([]any{}, b.bound...), "logger", name)}
}

func (b *Buffer) append(msg string, err error, keysAndValues []any) {
	b.core.mu.Lock()
	defer b.core.mu.Unlock()
	if err != nil {
		fmt.Fprintf(&b.core.lines, "ERROR %s: %v", msg, err)
	} else {
		fmt.Fprintf(&b.core.lines, "INFO %s", msg)
	}
	for _, values := range [][]any{b.bound, keysAndValues} {
		for idx := 0; idx+1 < len(values); idx += 2 {
			fmt.Fprintf(&b.core.lines, " %v=%v", values[idx], values[idx+1])
		}
	}
	b.core.lines.WriteByte('\n')
}
