//go:build darwin

package runstore

import (
	"os"

	"golang.org/x/sys/unix"
)

const atomicNoReplaceSupported = true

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
		return unix.RenameatxNp(srcDir.fd, srcName, dstDir.fd, dstName, unix.RENAME_EXCL)
	})
	if err != nil {
		return &os.LinkError{Op: "renameatx_np", Old: srcName, New: dstName, Err: err}
	}
	return nil
}
