//go:build freebsd

package arena

import (
	"errors"
	"syscall"
)

// isNoFollowErrno reports whether err is the errno FreeBSD's open(2) returns when O_NOFOLLOW
// meets a symlink: EMLINK rather than ELOOP.
func isNoFollowErrno(err error) bool { return errors.Is(err, syscall.EMLINK) }
