//go:build linux

package arena

import "syscall"

// sysOpenat is openat(2).
func sysOpenat(dirfd int, name string, flags int, mode uint32) (int, error) {
	return syscall.Openat(dirfd, name, flags, mode)
}
