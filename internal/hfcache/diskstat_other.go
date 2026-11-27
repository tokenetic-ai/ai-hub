//go:build !(linux || darwin || freebsd)

package hfcache

import (
	"errors"
	"path/filepath"
)

func fsStat(string) (dev, total, free uint64, err error) {
	return 0, 0, 0, errors.New("disk usage is not supported on this platform")
}

func fileKeyOf(path string) (fileKey, bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fileKey{}, false
	}
	return fileKey{path: real}, true
}
