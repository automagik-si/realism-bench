//go:build linux

package runstore

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameAtNoReplace atomically moves srcName under srcDir to dstName under dstDir using pinned
// directory descriptors, refusing to replace an existing entry at dstName.
func renameAtNoReplace(srcDir *dirHandle, srcName string, dstDir *dirHandle, dstName string) error {
	if err := validateDirComponent(srcName); err != nil {
		return err
	}
	if err := validateDirComponent(dstName); err != nil {
		return err
	}
	err := retryEINTR(func() error {
		return unix.Renameat2(srcDir.fd, srcName, dstDir.fd, dstName, unix.RENAME_NOREPLACE)
	})
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
		exists, eerr := dstDir.entryExists(dstName)
		if eerr != nil {
			return eerr
		}
		if exists {
			return &os.LinkError{Op: "renameat", Old: srcName, New: dstName, Err: unix.EEXIST}
		}
		err = retryEINTR(func() error {
			return unix.Renameat(srcDir.fd, srcName, dstDir.fd, dstName)
		})
		if err == nil {
			return nil
		}
		return &os.LinkError{Op: "renameat", Old: srcName, New: dstName, Err: err}
	}
	return &os.LinkError{Op: "renameat2", Old: srcName, New: dstName, Err: err}
}
