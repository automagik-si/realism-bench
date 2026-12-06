//go:build linux

package runstore

import (
	"os"

	"golang.org/x/sys/unix"
)

const atomicNoReplaceSupported = true

var linuxRenameat2 = unix.Renameat2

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
		return linuxRenameat2(srcDir.fd, srcName, dstDir.fd, dstName, unix.RENAME_NOREPLACE)
	})
	if err != nil {
		return &os.LinkError{Op: "renameat2", Old: srcName, New: dstName, Err: err}
	}
	return nil
}
