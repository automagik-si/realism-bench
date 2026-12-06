//go:build unix && !linux && !darwin

package runstore

import (
	"os"

	"golang.org/x/sys/unix"
)

const atomicNoReplaceSupported = false

// renameAtNoReplace fails closed on Unix targets without an atomic descriptor-relative
// no-replace rename primitive.
func renameAtNoReplace(srcDir *dirHandle, srcName string, dstDir *dirHandle, dstName string) error {
	if err := validateDirComponent(srcName); err != nil {
		return err
	}
	if err := validateDirComponent(dstName); err != nil {
		return err
	}
	return &os.LinkError{Op: "renameat", Old: srcName, New: dstName, Err: unix.ENOSYS}
}
