//go:build !unix

package arena

import (
	"errors"
	"os"
)

// openArenaLeaf opens <root>/arenas/<arenaID>/<rel> through a chain of os.Root handles,
// os.OpenRoot(root) -> OpenRoot("arenas") -> OpenRoot(arenaID) -> ..., so every lookup is
// confined by the kernel-backed root of its parent directory rather than resolved as a full
// pathname. Each directory step is opened first and verified afterwards: the entry must Lstat
// as a plain directory (not a symlink) and be the same file as the opened handle, so a step
// swapped for a symlink at any instant is refused rather than followed. The leaf is opened
// relative to the arena's handle, must Stat as a regular file, and must be the same file as the
// leaf entry. Unix platforms use open_unix.go; this path serves Windows and other non-Unix
// systems.
func openArenaLeaf(root, arenaID, rel string, flag int, perm os.FileMode) (*os.File, error) {
	dirs, leaf, err := arenaComponents(arenaID, rel)
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	for _, seg := range dirs {
		next, err := r.OpenRoot(seg)
		if err != nil {
			r.Close()
			return nil, err
		}
		ok := plainDirEntry(r, next, seg)
		r.Close()
		if !ok {
			next.Close()
			return nil, errNotRegular
		}
		r = next
	}
	defer r.Close()
	f, err := openLeafNoFollow(r, leaf, flag, perm)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, errNotRegular
	}
	if lfi, err := r.Lstat(leaf); err != nil || !lfi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		f.Close()
		return nil, errNotRegular
	}
	return f, nil
}

// plainDirEntry reports whether seg in parent is a plain directory (not a symlink) and is the
// directory that opened refers to.
func plainDirEntry(parent, opened *os.Root, seg string) bool {
	lfi, err := parent.Lstat(seg)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return false
	}
	ofi, err := opened.Stat(".")
	return err == nil && ofi.IsDir() && os.SameFile(lfi, ofi)
}

// openLeafNoFollow opens leaf in r. os.Root follows a symlink that stays inside the root even
// with O_NOFOLLOW, so the caller verifies the opened file against the entry afterwards; and a
// creating open is split into an open of an existing file and an O_EXCL create, which os.Root
// never resolves through a symlink, so a planted dangling symlink cannot create a file elsewhere.
// A leaf that does not open because it is a dangling symlink is errNotRegular, never
// os.ErrNotExist, so it cannot pass for an absent (empty) ledger.
func openLeafNoFollow(r *os.Root, leaf string, flag int, perm os.FileMode) (*os.File, error) {
	if flag&os.O_CREATE == 0 {
		f, err := r.OpenFile(leaf, flag, perm)
		if errors.Is(err, os.ErrNotExist) && isSymlinkEntry(r, leaf) {
			return nil, errNotRegular
		}
		return f, err
	}
	var err error
	for range 3 {
		var f *os.File
		if f, err = r.OpenFile(leaf, flag&^os.O_CREATE, perm); !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
		if isSymlinkEntry(r, leaf) {
			return nil, errNotRegular
		}
		if f, err = r.OpenFile(leaf, flag|os.O_EXCL, perm); !errors.Is(err, os.ErrExist) {
			return f, err
		}
	}
	return nil, err
}

// isSymlinkEntry reports whether leaf in r is a symlink entry.
func isSymlinkEntry(r *os.Root, leaf string) bool {
	lfi, err := r.Lstat(leaf)
	return err == nil && lfi.Mode()&os.ModeSymlink != 0
}
