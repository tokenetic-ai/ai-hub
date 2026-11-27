//go:build linux

package procgroup

import (
	"os/exec"
	"syscall"
	"testing"
)

func TestChildGetsParentDeathSignal(t *testing.T) {
	cmd := exec.Command("true")
	SetProcAttrs(cmd)
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("SysProcAttr = %+v, want Setpgid and Pdeathsig=SIGKILL", cmd.SysProcAttr)
	}
}
