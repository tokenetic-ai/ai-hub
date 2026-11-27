//go:build !(linux || darwin || freebsd)

package auth

func checkDBOwner(string) error { return nil }
