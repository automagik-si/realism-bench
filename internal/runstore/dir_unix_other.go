//go:build unix && !linux

package runstore

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameAtNoReplace moves srcName under srcDir to dstName under dstDir using pinned directory
// descriptors, refusing to replace an existing entry at dstName.
func renameAtNoReplace(srcDir *dirHandle, srcName string, dstDir *dirHandle, dstName string) error {
	if err := validateDirComponent(srcName); err != nil {
		return err
	}
	if err := validateDirComponent(dstName); err != nil {
		return err
	}
	exists, err := dstDir.entryExists(dstName)
	if err != nil {
		return err
	}
	if exists {
		return &os.LinkError{Op: "renameat", Old: srcName, New: dstName, Err: unix.EEXIST}
	}
	err = retryEINTR(func() error {
		return unix.Renameat(srcDir.fd, srcName, dstDir.fd, dstName)
	})
	if err != nil {
		return &os.LinkError{Op: "renameat", Old: srcName, New: dstName, Err: err}
	}
	return nil
}
