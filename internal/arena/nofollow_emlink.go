//go:build dragonfly || freebsd

package arena

import (
	"errors"
	"syscall"
)

// isNoFollowErrno reports whether err is the errno FreeBSD's and DragonFly BSD's open(2) return
// when O_NOFOLLOW meets a symlink: EMLINK rather than ELOOP.
func isNoFollowErrno(err error) bool { return errors.Is(err, syscall.EMLINK) }
