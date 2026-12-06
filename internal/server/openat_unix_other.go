//go:build unix && !linux

package server

import "golang.org/x/sys/unix"

// sysOpenat is openat(2) with mode 0; the media opener never creates files. The syscall
// package exports Openat only on Linux, so other Unix systems go through x/sys/unix.
func sysOpenat(dirfd int, name string, flags int) (int, error) {
	return unix.Openat(dirfd, name, flags, 0)
}
