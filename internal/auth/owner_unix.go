//go:build linux || darwin || freebsd

package auth

import (
	"fmt"
	"os"
	"os/user"
	"syscall"
)

// checkDBOwner refuses to run -set-password as root on another user's
// database: SQLite would leave root-owned -wal and -shm files the service
// can't write.
func checkDBOwner(path string) error {
	fi, err := os.Stat(path)
	if err != nil || os.Geteuid() != 0 {
		return nil
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return nil
	}
	name := fmt.Sprint(st.Uid)
	if u, err := user.LookupId(name); err == nil {
		name = u.Username
	}
	return fmt.Errorf("%s belongs to %s: run this as that user (sudo -u %s ai-hub ... -set-password NAME), not as root", path, name, name)
}
