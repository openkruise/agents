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

package main

import (
	"encoding/binary"
	"testing"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"github.com/elastic/go-seccomp-bpf/arch"
	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"
)

// Evaluate synthetic seccomp_data with the BPF interpreter. These are
// syscall numbers fed to the VM. This test never executes the syscalls.
func TestWeeklyPolicy(t *testing.T) {
	p := seccomp.Policy{
		DefaultAction: seccomp.ActionAllow,
		Syscalls:      []seccomp.SyscallGroup{{Names: denied, Action: seccomp.ActionErrno}},
	}
	program, err := p.Assemble()
	if err != nil {
		t.Fatal(err)
	}
	vm, err := bpf.NewVM(program)
	if err != nil {
		t.Fatal(err)
	}
	run := func(number int, want int) {
		t.Helper()
		// x/net/bpf decodes packet words in network byte order.
		var data [64]byte
		binary.BigEndian.PutUint32(data[:4], uint32(number))
		binary.BigEndian.PutUint32(data[4:8], unix.AUDIT_ARCH_X86_64)
		got, err := vm.Run(data[:])
		if err != nil || got != want {
			t.Fatalf("syscall %d: result %x err %v want %x", number, got, err, want)
		}
		t.Logf("%s: %x", arch.X86_64.SyscallNumbers[number], got)
	}
	numbers := []int{
		unix.SYS_MEMFD_CREATE, unix.SYS_PTRACE, unix.SYS_BPF, unix.SYS_PROCESS_VM_READV,
		unix.SYS_PROCESS_VM_WRITEV, unix.SYS_IO_URING_SETUP, unix.SYS_USERFAULTFD,
		unix.SYS_PERF_EVENT_OPEN, unix.SYS_SETNS, unix.SYS_UNSHARE, unix.SYS_MOUNT,
		unix.SYS_UMOUNT2, unix.SYS_PIVOT_ROOT, unix.SYS_FSOPEN, unix.SYS_FSCONFIG,
		unix.SYS_FSMOUNT, unix.SYS_FSPICK, unix.SYS_MOVE_MOUNT, unix.SYS_OPEN_TREE,
		unix.SYS_PIDFD_GETFD, unix.SYS_PIDFD_SEND_SIGNAL,
	}
	if len(denied) != len(numbers) {
		t.Fatal("update the expected syscall set")
	}
	for _, n := range numbers {
		run(n, unix.SECCOMP_RET_ERRNO|int(unix.EPERM))
	}
	for _, n := range []int{unix.SYS_READ, unix.SYS_WRITE, unix.SYS_EXECVE, unix.SYS_CONNECT} {
		run(n, unix.SECCOMP_RET_ALLOW)
	}
}
