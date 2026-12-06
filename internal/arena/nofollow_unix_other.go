//go:build unix && !dragonfly && !freebsd && !netbsd

package arena

// isNoFollowErrno reports whether err is a non-ELOOP errno this platform's open(2) returns when
// O_NOFOLLOW meets a symlink. Here O_NOFOLLOW already fails with ELOOP, so there is none.
func isNoFollowErrno(error) bool { return false }
