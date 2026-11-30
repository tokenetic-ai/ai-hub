//go:build linux || darwin || freebsd

package backup

import (
	"fmt"
	"os"
	"os/user"
	"syscall"
)

// freeBytes is the space an unprivileged process can still write at dir.
func freeBytes(dir string) (int64, bool) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0, false
	}
	return int64(fs.Bavail) * int64(fs.Bsize), true
}

// checkOwner refuses to restore as root into a folder another user owns:
// AI Hub, running as that user, couldn't then read what root wrote.
func checkOwner(dir string) error {
	fi, err := os.Stat(dir)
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
	return fmt.Errorf("%s belongs to %s: run this as that user (sudo -u %s ai-hub ... -restore FILE), not as root", dir, name, name)
}
