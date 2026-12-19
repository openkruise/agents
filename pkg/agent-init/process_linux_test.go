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

package agentinit

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLinuxKillGroup(t *testing.T) {
	// Linux's PID limit is below this value; never broadcast to group 1.
	const missingPID = 1 << 30
	for _, tc := range []struct {
		name string
		call func() error
		want error
	}{
		{"missing-group", func() error { return killGroup(missingPID, syscall.SIGTERM) }, syscall.ESRCH},
		{"missing-group-normalized", func() error {
			return signalGroup(&child{process: &os.Process{Pid: missingPID}}, syscall.SIGKILL)
		}, nil},
		{"nil-child", func() error { return signalGroup(nil, syscall.SIGTERM) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, tc.want) {
				t.Fatalf("signal error = %v, want %v", err, tc.want)
			}
		})
	}
	if os.Getpid() != 1 {
		if err := signalOrphans(syscall.SIGTERM); err != nil {
			t.Fatalf("non-PID1 signalOrphans: %v", err)
		}
	}
}

func TestLinuxReapChildren(t *testing.T) {
	if os.Getpid() == 1 {
		t.Skip("non-PID1 cases must not drain unrelated namespace children")
	}
	for _, name := range []string{"empty", "nil", "live", "exact-child", "grace", "already-waited"} {
		t.Run(name, func(t *testing.T) {
			if name == "empty" || name == "nil" {
				var children []*child
				if name == "nil" {
					children = []*child{nil}
				}
				pids, remaining, err := reapChildren(children, time.Now())
				if err != nil || len(pids) != 0 || remaining {
					t.Fatalf("empty reap = %v, %v, %v", pids, remaining, err)
				}
				return
			}
			mode := "exit"
			if name == "live" {
				mode = "hold"
			}
			p := linuxChild(t, mode)
			if name == "live" {
				pids, remaining, err := reapChildren([]*child{nil, p}, time.Now())
				if err != nil || len(pids) != 0 || remaining {
					t.Fatalf("live reap = %v, %v, %v", pids, remaining, err)
				}
				return
			}
			linuxWaitExit(t, p.process.Pid)
			if name == "already-waited" {
				if _, err := p.process.Wait(); err != nil {
					t.Fatal(err)
				}
				pids, remaining, err := reapChildren([]*child{p}, time.Now())
				if !errors.Is(err, syscall.ECHILD) || len(pids) != 0 || !remaining {
					t.Fatalf("already-waited reap = %v, %v, %v", pids, remaining, err)
				}
				return
			}
			var other *child
			if name == "exact-child" {
				other = linuxChild(t, "exit")
				linuxWaitExit(t, other.process.Pid)
			}
			if name == "grace" {
				p.deadline = time.Now().Add(100 * time.Millisecond)
				pids, remaining, err := reapChildren([]*child{p}, time.Now())
				if err != nil || len(pids) != 0 || remaining {
					t.Fatalf("grace reap = %v, %v, %v", pids, remaining, err)
				}
				linuxWaitExit(t, p.process.Pid)
				linuxEventually(t, "real grace deadline", func() (bool, error) {
					return !time.Now().Before(p.deadline), nil
				})
			}
			pids, remaining, err := reapChildren([]*child{nil, p}, time.Now())
			if err != nil || remaining || !reflect.DeepEqual(pids, []int{p.process.Pid}) {
				t.Fatalf("exact reap = %v, %v, %v", pids, remaining, err)
			}
			if other != nil {
				state, err := other.process.Wait()
				if err != nil || !state.Success() {
					t.Fatalf("unregistered child's waiter lost its exit: %v, %v", state, err)
				}
			}
		})
	}
}

func TestLinuxOrphanDrain(t *testing.T) {
	for _, name := range []string{"live", "exited", "registered"} {
		t.Run(name, func(t *testing.T) {
			mode := "exit"
			if name == "live" {
				mode = "hold"
			}
			p := linuxChild(t, mode)
			if mode == "exit" {
				linuxWaitExit(t, p.process.Pid)
			}
			registered := map[int]struct{}{}
			if name == "registered" {
				registered[p.process.Pid] = struct{}{}
			}
			pids, remaining, err := reapOrphans(registered)
			if err != nil || !remaining {
				t.Fatalf("orphan scan: %v, %v", remaining, err)
			}
			if name == "exited" {
				if !reflect.DeepEqual(pids, []int{p.process.Pid}) {
					t.Fatalf("orphan reap = %v", pids)
				}
			} else if len(pids) != 0 {
				t.Fatalf("reaped live or registered child: %v", pids)
			}
		})
	}
}

const linuxNamespaceEnv = "AGENT_INIT_TEST_PID1"
const linuxNamespaceUnavailable = "PID1 namespace unavailable:"

func TestLinuxPID1(t *testing.T) {
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{"orphan-reaping", testLinuxOrphanReaping},
		{"orphan-grace", testLinuxOrphanGrace},
		{"term-ignoring-orphan", testLinuxIgnoringOrphan},
		{"cross-thread-registered", testLinuxCrossThreadRegistered},
		{"shutdown-graceful", func(t *testing.T) { testLinuxShutdown(t, "graceful", "hold") }},
		{"shutdown-term-ignoring", func(t *testing.T) { testLinuxShutdown(t, "ignore", "ignore") }},
	}
	if name := os.Getenv(linuxNamespaceEnv); name != "" {
		if os.Getpid() != 1 {
			t.Fatal("PID1 regression helper must run in a new PID namespace")
		}
		// A fresh proc mount reports namespace PIDs, not the host's child PIDs.
		if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
			linuxNamespaceMountError(t, err)
		}
		if err := syscall.Mount("proc", "/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
			linuxNamespaceMountError(t, err)
		}
		for _, tc := range cases {
			if tc.name == name {
				t.Run(name, tc.run)
				return
			}
		}
		t.Fatalf("unknown PID1 scenario %q", name)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { linuxReexecPID1(t, tc.name) })
	}
}

func linuxNamespaceMountError(t *testing.T, err error) {
	t.Helper()
	if linuxNamespaceUnsupported(err) {
		t.Skipf("%s proc mount: %v", linuxNamespaceUnavailable, err)
	}
	t.Fatalf("mount namespace proc: %v", err)
}

func linuxNamespaceUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EUSERS)
}

func linuxReexecPID1(t *testing.T, name string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestLinuxPID1$", "-test.v", "-test.timeout=20s", "-test.count=1"}
	if testing.CoverMode() != "" {
		dir := ""
		if f := flag.Lookup("test.gocoverdir"); f != nil {
			dir = f.Value.String()
		}
		if dir == "" {
			dir = os.Getenv("GOCOVERDIR")
		}
		if dir != "" {
			// Testing merges this binary's child counters during parent teardown.
			args = append(args, "-test.gocoverdir="+dir)
		} else {
			t.Log("no shared test.gocoverdir; PID1 child coverage will not merge into the parent profile")
		}
	}
	attrs := []*syscall.SysProcAttr{{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
	}}
	if os.Geteuid() == 0 {
		attrs = append(attrs, &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS})
	}
	var unavailable []error
	for _, attr := range attrs {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Env = append(os.Environ(), linuxNamespaceEnv+"="+name)
		cmd.SysProcAttr = attr
		output, err := cmd.CombinedOutput()
		cancel()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) && linuxNamespaceUnsupported(err) {
			unavailable = append(unavailable, err)
			continue
		}
		if err != nil {
			t.Fatalf("PID1 %s: %v\n%s", name, err, output)
		}
		if strings.Contains(string(output), linuxNamespaceUnavailable) {
			unavailable = append(unavailable, errors.New(strings.TrimSpace(string(output))))
			continue
		}
		t.Logf("PID1 %s:\n%s", name, output)
		return
	}
	t.Skipf("%s %v", linuxNamespaceUnavailable, errors.Join(unavailable...))
}

func testLinuxOrphanReaping(t *testing.T) {
	pid, _ := linuxOrphan(t, "hold")
	pids, remaining, err := reapChildren(nil, time.Now())
	if err != nil || len(pids) != 0 || !remaining {
		t.Fatalf("live orphan reap = %v, %v, %v", pids, remaining, err)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	linuxWaitExit(t, pid)
	linuxDrain(t, []int{pid})
	if err := signalOrphans(syscall.Signal(0)); err != nil {
		t.Fatalf("empty namespace signal (ESRCH normalized): %v", err)
	}
}

func testLinuxOrphanGrace(t *testing.T) {
	pid, _ := linuxOrphan(t, "hold")
	p := linuxChild(t, "hold")
	s := &supervisor{cfg: Config{StopTimeout: time.Second}}
	if err := s.stopChild(p, time.Now()); err != nil {
		t.Fatal(err)
	}
	linuxWaitExit(t, p.process.Pid)
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	linuxWaitExit(t, pid)
	if !time.Now().Before(p.deadline) {
		t.Fatal("children did not exit within the grace period")
	}
	pids, remaining, err := reapChildren([]*child{nil, p}, time.Now())
	if err != nil || len(pids) != 0 || remaining {
		t.Fatalf("orphan grace reap = %v, %v, %v", pids, remaining, err)
	}
	linuxWaitExit(t, pid)
	linuxWaitExit(t, p.process.Pid)
	linuxEventually(t, "real orphan grace deadline", func() (bool, error) {
		return !time.Now().Before(p.deadline), nil
	})
	pids, _, err = reapChildren([]*child{p}, time.Now())
	if err != nil || !linuxSamePIDs(pids, []int{p.process.Pid, pid}) {
		t.Fatalf("post-grace reap = %v, %v", pids, err)
	}
	linuxDrain(t, nil)
}

func testLinuxIgnoringOrphan(t *testing.T) {
	pid, _ := linuxOrphan(t, "ignore")
	if err := signalOrphans(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var info unix.Siginfo
	if err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil); err != nil || info.Signo != 0 {
		t.Fatalf("TERM-ignoring orphan exited: signo=%d err=%v", info.Signo, err)
	}
	if err := signalOrphans(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	linuxWaitExit(t, pid)
	linuxDrain(t, []int{pid})
}

func testLinuxCrossThreadRegistered(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	callerTID := syscall.Gettid()
	type started struct {
		p, other *child
		tid      int
		err      error
	}
	ready, release, done := make(chan started, 1), make(chan struct{}), make(chan struct{})
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spawn := func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		s := &supervisor{cwd: dir, env: append(os.Environ(), "AGENT_INIT_TEST_CHILD=1")}
		p, err := s.spawn([]string{exe, "-test.run=^TestChildProcess$", "--", "hold", dir}, s.env)
		var other *child
		if err == nil {
			other, err = s.spawn([]string{exe, "-test.run=^TestChildProcess$", "--", "exit", dir}, s.env)
		}
		ready <- started{p, other, syscall.Gettid(), err}
		<-release
	}
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		if syscall.Gettid() == os.Getpid() {
			// Reserve the leader too, so the spawning thread cannot be PID 1.
			finished := make(chan struct{})
			go func() { spawn(); close(finished) }()
			<-finished
		} else {
			spawn()
		}
	}()
	defer func() { close(release); <-done }()
	children := <-ready
	if children.p != nil {
		linuxCleanupChild(t, children.p.process)
	}
	if children.other != nil {
		linuxCleanupChild(t, children.other.process)
	}
	if children.err != nil {
		t.Fatal(children.err)
	}
	if children.tid == callerTID || children.tid == os.Getpid() {
		t.Fatalf("child did not start on a separate nonleader OS thread: tid=%d", children.tid)
	}
	p, other := children.p, children.other
	(&fixture{dir: dir}).record(t, p.process.Pid)
	linuxWaitExit(t, other.process.Pid)
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/task/%d/children", children.tid))
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{p.process.Pid, other.process.Pid} {
		if !strings.Contains(" "+strings.TrimSpace(string(data))+" ", " "+strconv.Itoa(pid)+" ") {
			t.Fatalf("PID %d missing from spawning thread's children: %s", pid, data)
		}
	}
	pids, remaining, err := reapChildren([]*child{p}, time.Now())
	if err != nil || !remaining || !reflect.DeepEqual(pids, []int{other.process.Pid}) {
		t.Fatalf("cross-thread orphan/registered reap = %v, %v, %v", pids, remaining, err)
	}
	racing := linuxChild(t, "exit")
	linuxWaitExit(t, racing.process.Pid)
	if err := signalGroup(p, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// An orphan is waitable while the registered child exits on another thread.
	registered := []*child{p}
	seen := make(map[int]bool)
	linuxEventually(t, "cross-thread registered/orphan exit race", func() (bool, error) {
		pids, _, err := reapChildren(registered, time.Now())
		if err != nil {
			return false, err
		}
		for _, pid := range pids {
			if (pid != p.process.Pid && pid != racing.process.Pid) || seen[pid] {
				return false, fmt.Errorf("unexpected or duplicate exit PID %d", pid)
			}
			seen[pid] = true
			if pid == p.process.Pid {
				registered = nil
			}
		}
		return len(seen) == 2, nil
	})
	linuxDrain(t, nil)
}

func testLinuxShutdown(t *testing.T, orphanMode, businessMode string) {
	pid, dir := linuxOrphan(t, orphanMode)
	f := newFixture(t, Config{StopTimeout: 150 * time.Millisecond}, businessMode)
	st := f.wait(t, func(st Status) bool { return st.PID != 0 })
	f.record(t, st.PID)
	start := time.Now()
	f.cancel()
	select {
	case err := <-f.result:
		// Keep the existing fixture's cleanup responsible for its result.
		f.result <- err
		if err != nil {
			t.Fatalf("PID1 Run shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PID1 Run did not finish bounded shutdown")
	}
	if businessMode == "ignore" && time.Since(start) < f.cfg.StopTimeout {
		t.Fatal("TERM-ignoring business was killed before the grace deadline")
	}
	for _, pid := range []int{pid, st.PID, st.BackendPID} {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("PID %d survives Run return (namespace exit must not hide leaks): %v", pid, err)
		}
	}
	if orphanMode == "graceful" {
		if _, err := os.Stat(filepath.Join(dir, "terminated")); err != nil {
			t.Fatalf("adopted child did not receive TERM: %v", err)
		}
	}
	if _, err := os.Stat(f.socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control socket survives shutdown: %v", err)
	}
	linuxDrain(t, nil)
}

// The launcher exits without waiting; its independently grouped child is adopted.
func TestLinuxDescendantProcess(t *testing.T) {
	if os.Getenv("AGENT_INIT_TEST_DESCENDANT") != "1" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) != 2 {
		t.Fatal("descendant helper needs mode and directory")
	}
	mode, dir := args[0], args[1]
	if mode == "graceful-leaf" {
		terms := make(chan os.Signal, 1)
		signal.Notify(terms, syscall.SIGTERM)
		defer signal.Stop(terms)
		data, err := json.Marshal(childRecord{PID: os.Getpid()})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("child-%d.json", os.Getpid())), data, 0600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-terms:
			if err := os.WriteFile(filepath.Join(dir, "terminated"), []byte("TERM\n"), 0600); err != nil {
				t.Fatal(err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("graceful orphan did not receive TERM")
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{exe, "-test.run=^TestChildProcess$", "--", mode, dir}
	if mode == "graceful" {
		argv = []string{exe, "-test.run=^TestLinuxDescendantProcess$", "--", "graceful-leaf", dir}
	}
	s := &supervisor{cwd: dir, env: append(os.Environ(), "AGENT_INIT_TEST_CHILD=1")}
	p, err := s.spawn(argv, s.env)
	if err != nil {
		t.Fatal(err)
	}
	(&fixture{dir: dir}).record(t, p.process.Pid)
	if err := os.WriteFile(filepath.Join(dir, "descendant.pid"), []byte(strconv.Itoa(p.process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.process.Release(); err != nil {
		t.Fatal(err)
	}
}

func linuxChild(t *testing.T, mode string) *child {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := &supervisor{cwd: dir, env: append(os.Environ(), "AGENT_INIT_TEST_CHILD=1")}
	p, err := s.spawn([]string{exe, "-test.run=^TestChildProcess$", "--", mode, dir}, s.env)
	if err != nil {
		t.Fatal(err)
	}
	linuxCleanupChild(t, p.process)
	(&fixture{dir: dir}).record(t, p.process.Pid)
	return p
}

func linuxOrphan(t *testing.T, mode string) (int, string) {
	t.Helper()
	if os.Getpid() != 1 {
		t.Fatal("orphan helper requires PID1")
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := &supervisor{cwd: dir, env: append(os.Environ(), "AGENT_INIT_TEST_DESCENDANT=1")}
	p, err := s.spawn([]string{exe, "-test.run=^TestLinuxDescendantProcess$", "--", mode, dir}, s.env)
	if err != nil {
		t.Fatal(err)
	}
	linuxCleanupChild(t, p.process)
	state, err := p.process.Wait()
	if err != nil || !state.Success() {
		t.Fatalf("orphan launcher: %v, %v", state, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "descendant.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid descendant PID %q: %v", data, err)
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	linuxCleanupChild(t, process)
	data, err = os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "PPid:\t1\n") {
		t.Fatalf("descendant was not adopted by PID1: %s", data)
	}
	return pid, dir
}

func linuxCleanupChild(t *testing.T, p *os.Process) {
	t.Helper()
	t.Cleanup(func() {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, p.Pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		if errors.Is(err, syscall.ECHILD) {
			if err := p.Release(); err != nil {
				t.Error(err)
			}
			return
		}
		if err != nil {
			t.Errorf("cleanup waitid PID %d: %v", p.Pid, err)
			return
		}
		// Only signal while this exact child still reserves its PID.
		if err := syscall.Kill(p.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Error(err)
		}
		if _, err := p.Wait(); err != nil {
			t.Errorf("cleanup wait PID %d: %v", p.Pid, err)
		}
	})
}

func linuxWaitExit(t *testing.T, pid int) {
	t.Helper()
	linuxEventually(t, fmt.Sprintf("PID %d exit without consuming status", pid), func() (bool, error) {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		return info.Signo != 0, err
	})
}

func linuxDrain(t *testing.T, want []int) {
	t.Helper()
	var got []int
	linuxEventually(t, "namespace orphan drain", func() (bool, error) {
		pids, remaining, err := reapChildren(nil, time.Now())
		got = append(got, pids...)
		return !remaining, err
	})
	if !linuxSamePIDs(got, want) {
		t.Fatalf("drained PIDs = %v, want %v", got, want)
	}
}

func linuxSamePIDs(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	counts := make(map[int]int, len(want))
	for _, pid := range want {
		counts[pid]++
	}
	for _, pid := range got {
		counts[pid]--
		if counts[pid] < 0 {
			return false
		}
	}
	return true
}

func linuxEventually(t *testing.T, description string, condition func() (bool, error)) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		ok, err := condition()
		if err != nil {
			t.Fatalf("%s: %v", description, err)
		}
		if ok {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", description)
		case <-tick.C:
		}
	}
}
