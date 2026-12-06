//go:build !unix

package tasks

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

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

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	osRel := filepath.FromSlash(clean)
	fi, err := root.Lstat(osRel)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", clean)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", clean, maxBytes, fi.Size())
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
		return nil, fmt.Errorf("file %q changed or is not a regular file", clean)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", clean, maxBytes)
	}
	return data, nil
}
