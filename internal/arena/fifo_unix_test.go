//go:build unix

package arena

import "golang.org/x/sys/unix"

// mkfifo goes through x/sys/unix: the syscall package lacks Mkfifo on Solaris, illumos and AIX.
func mkfifo(path string) error { return unix.Mkfifo(path, 0o600) }
