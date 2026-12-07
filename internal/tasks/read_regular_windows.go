//go:build windows

package tasks

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func validateNativeLeaf(leaf string) error {
	if leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, "/\\\x00:") || filepath.VolumeName(leaf) != "" {
		return fmt.Errorf("invalid file leaf %q", leaf)
	}
	return nil
}

func splitRootRelPath(rel string) ([]string, string, error) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") || strings.ContainsAny(rel, "\\\x00") {
		return nil, "", fmt.Errorf("invalid root-relative path %q", rel)
	}
	parts := strings.Split(rel, "/")
	for _, seg := range parts {
		if err := validateNativeLeaf(seg); err != nil {
			return nil, "", fmt.Errorf("invalid root-relative path %q: %w", rel, err)
		}
	}
	return parts[:len(parts)-1], parts[len(parts)-1], nil
}

// OpenRegularFileNonBlockInRoot opens rel strictly inside the pinned *os.Root handle on Windows,
// stepping through verified non-symlink parent directories, refusing symlinks and non-regular
// files, verifying identity via Lstat + Open + f.Stat + os.SameFile, and querying the real NTFS
// hard-link count via syscall.GetFileInformationByHandle.
func OpenRegularFileNonBlockInRoot(root *os.Root, rel string) (*os.File, os.FileInfo, uint64, error) {
	if root == nil {
		return nil, nil, 0, os.ErrNotExist
	}
	parentSegs, leaf, err := splitRootRelPath(rel)
	if err != nil {
		return nil, nil, 0, err
	}

	cur := root
	var opened []*os.Root
	closeAll := func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}
	defer closeAll()

	for _, seg := range parentSegs {
		dirSt, lerr := cur.Lstat(seg)
		if lerr != nil {
			return nil, nil, 0, lerr
		}
		if dirSt.Mode()&os.ModeSymlink != 0 || !dirSt.IsDir() {
			return nil, nil, 0, fmt.Errorf("file %q parent %q is not a directory", rel, seg)
		}
		next, oerr := cur.OpenRoot(seg)
		if oerr != nil {
			return nil, nil, 0, oerr
		}
		opened = append(opened, next)
		nextSt, serr := next.Stat(".")
		if serr != nil {
			return nil, nil, 0, serr
		}
		if !os.SameFile(dirSt, nextSt) {
			return nil, nil, 0, fmt.Errorf("file %q parent %q changed during open", rel, seg)
		}
		cur = next
	}

	fi, err := cur.Lstat(leaf)
	if err != nil {
		return nil, nil, 0, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, nil, 0, fmt.Errorf("file %q is not a regular file", rel)
	}
	f, err := cur.Open(leaf)
	if err != nil {
		return nil, nil, 0, err
	}
	fi2, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, 0, err
	}
	if !fi2.Mode().IsRegular() || !os.SameFile(fi, fi2) {
		_ = f.Close()
		return nil, nil, 0, fmt.Errorf("file %q changed or is not a regular file", rel)
	}
	var bhfi syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &bhfi); err != nil {
		_ = f.Close()
		return nil, nil, 0, fmt.Errorf("query file link count for %q: %w", rel, err)
	}
	return f, fi2, uint64(bhfi.NumberOfLinks), nil
}

// ReadBoundedRegularFileInRoot opens rel strictly inside root using OpenRegularFileNonBlockInRoot
// and reads at most maxBytes.
func ReadBoundedRegularFileInRoot(root *os.Root, rel string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid byte limit %d", maxBytes)
	}
	f, info, _, err := OpenRegularFileNonBlockInRoot(root, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", rel, maxBytes, info.Size())
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", rel, maxBytes)
	}
	return data, nil
}

func readBoundedRegularFileInRoot(rootDir, osRel, displayPath string, maxBytes int64) ([]byte, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	fi, err := root.Lstat(osRel)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", displayPath)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", displayPath, maxBytes, fi.Size())
	}

	f, err := root.Open(osRel)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	fi2, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi2.Mode().IsRegular() || !os.SameFile(fi, fi2) {
		return nil, fmt.Errorf("file %q changed or is not a regular file", displayPath)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", displayPath, maxBytes)
	}
	return data, nil
}

// ReadBoundedRegularFileInDir opens relPath confined inside rootDir via os.OpenRoot,
// verifies it is a regular file matching its Lstat identity within maxBytes, and reads at most maxBytes.
func ReadBoundedRegularFileInDir(rootDir, relPath string, maxBytes int64) ([]byte, error) {
	clean, err := validateStarterRelPath(relPath)
	if err != nil {
		return nil, err
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid byte limit %d", maxBytes)
	}
	return readBoundedRegularFileInRoot(rootDir, filepath.FromSlash(clean), clean, maxBytes)
}

// ReadBoundedRegularFileLeafInDir opens a single native filename component leaf confined inside
// dir via os.OpenRoot, verifies it is a regular file matching its Lstat identity within maxBytes,
// and reads at most maxBytes.
func ReadBoundedRegularFileLeafInDir(dir, leaf string, maxBytes int64) ([]byte, error) {
	if err := validateNativeLeaf(leaf); err != nil {
		return nil, err
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid byte limit %d", maxBytes)
	}
	return readBoundedRegularFileInRoot(dir, leaf, leaf, maxBytes)
}
