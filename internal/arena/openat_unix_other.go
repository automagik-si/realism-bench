//go:build unix && !linux

package arena

import "golang.org/x/sys/unix"

// sysOpenat is openat(2). The syscall package exports Openat only on Linux, so other Unix
// systems go through x/sys/unix.
func sysOpenat(dirfd int, name string, flags int, mode uint32) (int, error) {
	return unix.Openat(dirfd, name, flags, mode)
}
