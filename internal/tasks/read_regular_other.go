//go:build !unix

package tasks

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func validateNativeLeaf(leaf string) error {
	if leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, "/\\\x00:") || filepath.VolumeName(leaf) != "" {
		return fmt.Errorf("invalid file leaf %q", leaf)
	}
	return nil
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
