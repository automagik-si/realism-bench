//go:build unix

package runner

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// unlinkNonDirInRoot removes leaf strictly inside root via a single
// descriptor-relative unlinkat(dirfd, leaf, 0) call without AT_REMOVEDIR.
// Unlike os.Root.Remove (which falls back to AT_REMOVEDIR on EISDIR/EPERM),
// this can never remove a directory — even an empty directory created by a
// concurrent type change between Lstat and unlink.
func unlinkNonDirInRoot(root *os.Root, leaf string) error {
	if root == nil {
		return &os.PathError{Op: "unlinkat", Path: leaf, Err: os.ErrInvalid}
	}
	if leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, "/\x00") {
		return fmt.Errorf("invalid unlink leaf %q", leaf)
	}
	dirFile, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()

	rawConn, err := dirFile.SyscallConn()
	if err != nil {
		return err
	}
	var uerr error
	if cerr := rawConn.Control(func(fd uintptr) {
		for {
			uerr = unix.Unlinkat(int(fd), leaf, 0)
			if uerr != unix.EINTR {
				break
			}
		}
	}); cerr != nil {
		return cerr
	}
	if uerr != nil {
		return &os.PathError{Op: "unlinkat", Path: leaf, Err: uerr}
	}
	return nil
}

// isUnlinkDirTypeErr reports whether err is the kernel directory-type rejection
// returned by unlinkat(dirfd, leaf, 0) when leaf is a directory (EISDIR on
// Linux/FreeBSD, EPERM on Darwin/macOS).
func isUnlinkDirTypeErr(err error) bool {
	return errors.Is(err, unix.EISDIR) || errors.Is(err, unix.EPERM)
}
