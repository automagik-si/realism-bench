//go:build netbsd

package arena

import (
	"errors"
	"syscall"
)

// isNoFollowErrno reports whether err is the errno NetBSD's open(2) returns when O_NOFOLLOW
// meets a symlink: EFTYPE rather than ELOOP.
func isNoFollowErrno(err error) bool { return errors.Is(err, syscall.EFTYPE) }
