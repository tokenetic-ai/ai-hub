//go:build !(linux || darwin || freebsd)

package backup

func freeBytes(string) (int64, bool) { return 0, false }

func checkOwner(string) error { return nil }
