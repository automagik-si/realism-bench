//go:build linux

package server

import "syscall"

// sysOpenat is openat(2) with mode 0; the media opener never creates files.
func sysOpenat(dirfd int, name string, flags int) (int, error) {
	return syscall.Openat(dirfd, name, flags, 0)
}
