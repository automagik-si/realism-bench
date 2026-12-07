//go:build !unix

package harness

import (
	"errors"
	"fmt"
	"io"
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

func readBoundedRegularFileRelativeToRoot(_ *os.Root, _, fullPath string, maxBytes int64) ([]byte, error) {
	return readBoundedRegularFileAtPath(fullPath, maxBytes)
}

func readExternalRegularFileFollowingSymlinks(_ *os.Root, _, fullPath string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid byte limit %d", maxBytes)
	}
	if fullPath == "" {
		return nil, os.ErrNotExist
	}
	if strings.ContainsRune(fullPath, '\x00') {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: syscall.EINVAL}
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", fullPath)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", fullPath, maxBytes, fi.Size())
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", fullPath, maxBytes)
	}
	return data, nil
}

func openExternalRegularFileNonBlockFollowingSymlinks(filePath string) (*os.File, error) {
	if filePath == "" {
		return nil, os.ErrNotExist
	}
	if strings.ContainsRune(filePath, '\x00') {
		return nil, &os.PathError{Op: "open", Path: filePath, Err: syscall.EINVAL}
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("file %q is not a regular file", filePath)
	}
	return f, nil
}
