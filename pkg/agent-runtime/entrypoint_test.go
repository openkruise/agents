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

package agentruntime

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestEntrypointExitsOnSIGTERM runs the entrypoint of the agent-runtime image.
// Exit code 0 shows that its SIGTERM handler ran: the shell is not PID 1 here,
// so without a handler the signal would kill it.
func TestEntrypointExitsOnSIGTERM(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the entrypoint only runs in the Linux agent-runtime image")
	}
	entrypoint, err := filepath.Abs("../../cmd/agent-runtime/entrypoint.sh")
	if err != nil {
		t.Fatal(err)
	}
	// The entrypoint publishes both artifacts from its working directory.
	workDir := t.TempDir()
	for _, name := range []string{"envd", "envd-run.sh"} {
		if err := os.WriteFile(filepath.Join(workDir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	outPath := filepath.Join(t.TempDir(), "out")
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()

	cmd := exec.Command("sh", entrypoint)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "ENVD_DIR="+t.TempDir())
	cmd.Stdout = out
	cmd.Stderr = out
	// In the container, the kernel kills the idle sleep when PID 1 exits. Here it
	// would outlive the shell, so run both in one process group and kill that.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	run := &wrapperRun{cmd: cmd, outPath: outPath, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(run.done)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-run.done
	})

	const ready = "Runtime artifacts prepared in"
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(run.output(t), ready) {
		if time.Now().After(deadline) {
			t.Fatalf("entrypoint never printed %q; output:\n%s", ready, run.output(t))
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(time.Second):
		t.Fatal("entrypoint did not exit promptly on SIGTERM")
	}
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("exit code = %d, want 0 from the TERM trap; output:\n%s", code, run.output(t))
	}
}
