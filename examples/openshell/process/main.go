//go:build linux && amd64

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

// This test launcher supplements RuntimeDefault on a dedicated reporter.
// Its scope is the exec'd task and descendants. Never expose an alternate
// exec/attach path or let the task choose the template or startup command.
package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"golang.org/x/sys/unix"
)

var denied = []string{
	"memfd_create", "ptrace", "bpf", "process_vm_readv", "process_vm_writev",
	"io_uring_setup", "userfaultfd", "perf_event_open", "setns", "unshare",
	"mount", "umount2", "pivot_root", "fsopen", "fsconfig", "fsmount",
	"fspick", "move_mount", "open_tree", "pidfd_getfd", "pidfd_send_signal",
}

func baseline() int {
	b, err := os.ReadFile("/proc/thread-self/status")
	if err != nil {
		log.Fatal(err)
	}
	fields := map[string]string{}
	for line := range strings.SplitSeq(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok {
			fields[k] = strings.TrimSpace(v)
		}
	}
	if os.Getuid() != 65534 || os.Getgid() != 65534 || os.Geteuid() != 65534 || os.Getegid() != 65534 ||
		fields["NoNewPrivs"] != "1" || fields["Seccomp"] != "2" {
		log.Fatal("missing UID/GID or runtime protections")
	}
	for _, key := range []string{"CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb"} {
		value, err := strconv.ParseUint(fields[key], 16, 64)
		if err != nil || value != 0 {
			log.Fatalf("expected empty %s", key)
		}
	}
	filters, err := strconv.Atoi(fields["Seccomp_filters"])
	if err != nil || filters < 1 {
		log.Fatal("cannot establish runtime filter count")
	}
	return filters
}

// Create one empty, anonymous file and close it immediately. No data is
// written and no privileged or cross-process operation is attempted.
func check(phase string, requireDeny bool) int {
	count := baseline()
	fd, err := unix.MemfdCreate("weekly-check", unix.MFD_CLOEXEC)
	verdict := "allowed"
	if err == nil {
		if err := unix.Close(fd); err != nil {
			log.Fatal(err)
		}
	} else if errors.Is(err, unix.EPERM) {
		verdict = "EPERM"
	} else {
		log.Fatalf("unexpected memfd_create result: %v", err)
	}
	fmt.Printf("%s filters=%d memfd_create=%s\n", phase, count, verdict)
	if requireDeny && verdict != "EPERM" {
		log.Fatal("missing syscall denial")
	}
	return count
}

func main() {
	runtime.LockOSThread()
	log.SetFlags(0)
	if len(os.Args) == 2 && os.Args[1] == "--verify-child" {
		check("child", true)
		return
	}
	if len(os.Args) < 2 || !strings.HasPrefix(os.Args[1], "/") {
		log.Fatal("expected absolute task path")
	}
	before := check("runtime", false)
	filter := seccomp.Filter{NoNewPrivs: true, Flag: seccomp.FilterFlagTSync, Policy: seccomp.Policy{
		DefaultAction: seccomp.ActionAllow,
		Syscalls:      []seccomp.SyscallGroup{{Names: denied, Action: seccomp.ActionErrno}},
	}}
	if err := seccomp.LoadFilter(filter); err != nil {
		log.Fatalf("install: %v", err)
	}
	if check("restricted", true) <= before {
		log.Fatal("filter count did not increase")
	}
	child := exec.Command("/proc/self/exe", "--verify-child")
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Run(); err != nil {
		log.Fatalf("child check: %v", err)
	}
	fmt.Printf("installed %d rules; checked memfd_create in parent and child\n", len(denied))
	if err := unix.Exec(os.Args[1], os.Args[1:], os.Environ()); err != nil {
		log.Fatal(err)
	}
}
