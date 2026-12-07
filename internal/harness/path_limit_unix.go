//go:build unix

package harness

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// checkLiteralPathLimitInRoot performs a nonblocking OS stat on the exact literal rawPath
// (never prepending cwd/absWS to a relative rawPath, because the kernel checks len(rawPath)
// passed to openat(AT_FDCWD, rawPath) rather than len(cwd + "/" + rawPath)). For relative
// paths with a pinned *os.Root, the check is descriptor-anchored via unix.Fstatat(wsRootFD,
// rawPath, &st, 0) and never opens or blocks on FIFOs.
func checkLiteralPathLimitInRoot(root *os.Root, rawPath string) error {
	if rawPath == "" {
		return nil
	}
	if strings.ContainsRune(rawPath, '\x00') {
		return &os.PathError{Op: "stat", Path: rawPath, Err: unix.EINVAL}
	}

	var (
		st   unix.Stat_t
		serr error
	)
	if filepath.IsAbs(rawPath) || root == nil {
		for {
			serr = unix.Stat(rawPath, &st)
			if serr != unix.EINTR {
				break
			}
		}
	} else {
		dirFile, err := root.Open(".")
		if err != nil {
			return err
		}
		defer dirFile.Close()

		rawConn, err := dirFile.SyscallConn()
		if err != nil {
			return err
		}
		if cerr := rawConn.Control(func(fd uintptr) {
			for {
				serr = unix.Fstatat(int(fd), rawPath, &st, 0)
				if serr != unix.EINTR {
					break
				}
			}
		}); cerr != nil {
			return cerr
		}
	}

	if errors.Is(serr, unix.ENAMETOOLONG) || errors.Is(serr, unix.EINVAL) {
		return &os.PathError{Op: "stat", Path: rawPath, Err: serr}
	}
	return nil
}

func isLiteralPathLimitErr(err error) bool {
	return errors.Is(err, unix.ENAMETOOLONG) || errors.Is(err, unix.EINVAL)
}
