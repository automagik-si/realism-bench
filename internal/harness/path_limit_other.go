//go:build !unix

package harness

import (
	"errors"
	"os"
	"strings"
	"syscall"
)

func checkLiteralPathLimitInRoot(_ *os.Root, rawPath string) error {
	if rawPath == "" {
		return nil
	}
	if strings.ContainsRune(rawPath, '\x00') {
		return &os.PathError{Op: "stat", Path: rawPath, Err: syscall.EINVAL}
	}
	return nil
}

func isLiteralPathLimitErr(err error) bool {
	return errors.Is(err, syscall.EINVAL)
}
