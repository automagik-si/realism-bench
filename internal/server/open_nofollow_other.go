//go:build !unix

package server

import (
	"fmt"
	"os"
)

// openMediaNoFollow opens runsDir/relRunDir/mediaRel confined to runsDir with os.Root, stepping
// one component at a time and refusing any component that Lstat reports as a symlink (or any
// non-directory step), and requires the leaf to be a regular file. The opened leaf must be the
// same file the Lstat saw. Platforms without openat(2) and O_NOFOLLOW get this best-effort
// check; os.Root still keeps every lookup inside runsDir.
func openMediaNoFollow(runsDir, relRunDir, mediaRel string) (*os.File, error) {
	dirs, leaf, err := mediaComponents(relRunDir, mediaRel)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(runsDir)
	if err != nil {
		return nil, err
	}
	for _, seg := range dirs {
		fi, err := root.Lstat(seg)
		if err != nil {
			root.Close()
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			root.Close()
			return nil, fmt.Errorf("media path component %q is not a plain directory", seg)
		}
		next, err := root.OpenRoot(seg)
		root.Close()
		if err != nil {
			return nil, err
		}
		root = next
	}
	defer root.Close()
	lfi, err := root.Lstat(leaf)
	if err != nil {
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("media %q is not a regular file", mediaRel)
	}
	f, err := root.Open(leaf)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		f.Close()
		return nil, fmt.Errorf("media %q is not a regular file", mediaRel)
	}
	return f, nil
}
