//go:build !(linux && (amd64 || arm64))

package supervisor

import (
	"context"
	"errors"
)

// SysRAM elsewhere: the tier needs Linux's page cache controls.
type SysRAM struct{}

var errRAMUnsupported = errors.New("keeping models in RAM needs Linux")

func (SysRAM) Supported() (bool, string) {
	return false, "keeping models in RAM needs Linux (it reads the page cache with mincore and pins files with mlock)"
}

func (SysRAM) MemInfo() (int64, int64, error) { return 0, 0, errRAMUnsupported }
func (SysRAM) Resident(string) (int64, error) { return 0, errRAMUnsupported }
func (SysRAM) Warm(context.Context, string, func(context.Context) error) error {
	return errRAMUnsupported
}
func (SysRAM) Lock(context.Context, string, func(context.Context) error) (RamLock, error) {
	return nil, errRAMUnsupported
}
