//go:build unix

// Package procgroup starts child processes in their own process group and
// signals the whole group.
package procgroup

import (
	"os"
	"os/exec"
	"syscall"
)

// SetProcAttrs puts the child in its own process group so stop signals reach
// everything it spawned (e.g. the real llama-server behind a wrapper script).
func SetProcAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	setParentDeathSignal(cmd.SysProcAttr)
}

// signalGroup signals the child's whole process group. A group outlives its
// leader while other members remain, and POSIX doesn't reuse a pid while its
// process group exists, so this is safe even after the leader was reaped.
func signalGroup(p *os.Process, sig syscall.Signal) {
	if err := syscall.Kill(-p.Pid, sig); err != nil {
		_ = p.Signal(sig)
	}
}

func TerminateGroup(p *os.Process) { signalGroup(p, syscall.SIGTERM) }

func KillGroup(p *os.Process) { signalGroup(p, syscall.SIGKILL) }

// PgidOf is a process's group, to tell which instance a GPU process belongs
// to. A var so tests can fake the processes of a fake KFD tree.
var PgidOf = syscall.Getpgid
