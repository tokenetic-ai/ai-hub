//go:build !unix

package procgroup

import (
	"errors"
	"os"
	"os/exec"
)

func SetProcAttrs(*exec.Cmd) {}

func TerminateGroup(p *os.Process) { _ = p.Kill() }

func KillGroup(p *os.Process) { _ = p.Kill() }

var PgidOf = func(int) (int, error) { return 0, errors.New("no process groups") }
