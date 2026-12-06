//go:build !linux

package arena

import (
	"os"
)

// openArenaFile opens <root>/arenas/<arenaID>/<rel> confined to root with os.Root, stepping one
// component at a time and refusing any component that Lstat reports as a symlink (or any
// non-directory step). The leaf must be a regular file, is opened with O_NONBLOCK where the
// platform has it, and must be the same file the Lstat saw. Platforms without a portable
// openat(2) in the standard library get this best-effort check; os.Root still keeps every
// lookup inside root.
func openArenaFile(root, arenaID, rel string) (*os.File, error) {
	dirs, leaf, err := arenaComponents(arenaID, rel)
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	for _, seg := range dirs {
		fi, err := r.Lstat(seg)
		if err != nil {
			r.Close()
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			r.Close()
			return nil, errNotRegular
		}
		next, err := r.OpenRoot(seg)
		r.Close()
		if err != nil {
			return nil, err
		}
		r = next
	}
	defer r.Close()
	lfi, err := r.Lstat(leaf)
	if err != nil {
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, errNotRegular
	}
	f, err := r.OpenFile(leaf, os.O_RDONLY|oNonblock, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		f.Close()
		return nil, errNotRegular
	}
	return f, nil
}
