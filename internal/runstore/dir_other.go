//go:build !unix

package runstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type dirHandle struct {
	root      *os.Root
	storeRoot *os.Root
	rel       string
}

// openStoreRoot opens root (the store trust anchor) as an os.Root handle, creating root first
// if it does not yet exist. Every child step below root is opened through os.Root and verified
// via Lstat + os.SameFile so symlinks inside the store are refused.
func openStoreRoot(root string) (*dirHandle, error) {
	if root == "" {
		root = "."
	}
	r, err := os.OpenRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		if merr := os.MkdirAll(root, 0o755); merr != nil {
			return nil, merr
		}
		r, err = os.OpenRoot(root)
	}
	if err != nil {
		return nil, err
	}
	return &dirHandle{root: r, storeRoot: r}, nil
}

func (d *dirHandle) Close() error {
	if d == nil || d.root == nil {
		return nil
	}
	err := d.root.Close()
	d.root = nil
	return err
}

func (d *dirHandle) openExistingDirNoFollow(name string) (*dirHandle, error) {
	if err := validateDirComponent(name); err != nil {
		return nil, err
	}
	lfi, err := d.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return nil, fmt.Errorf("%q is not a plain directory", name)
	}
	next, err := d.root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if !plainDirEntry(d.root, next, name) {
		_ = next.Close()
		return nil, fmt.Errorf("%q is not a plain directory", name)
	}
	nextRel := name
	if d.rel != "" {
		nextRel = filepath.Join(d.rel, name)
	}
	return &dirHandle{root: next, storeRoot: d.storeRoot, rel: nextRel}, nil
}

func (d *dirHandle) ensureDirNoFollow(name string, perm os.FileMode) (*dirHandle, error) {
	if err := validateDirComponent(name); err != nil {
		return nil, err
	}
	if err := d.root.Mkdir(name, perm.Perm()); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return d.openExistingDirNoFollow(name)
}

func (d *dirHandle) createUniqueDirNoFollow(name string, perm os.FileMode) (*dirHandle, error) {
	if err := validateDirComponent(name); err != nil {
		return nil, err
	}
	if err := d.root.Mkdir(name, perm.Perm()); err != nil {
		return nil, err
	}
	return d.openExistingDirNoFollow(name)
}

func (d *dirHandle) mkdirChild(name string, perm os.FileMode) error {
	if err := validateDirComponent(name); err != nil {
		return err
	}
	return d.root.Mkdir(name, perm.Perm())
}

func (d *dirHandle) entryExists(name string) (bool, error) {
	if err := validateDirComponent(name); err != nil {
		return false, err
	}
	_, err := d.root.Lstat(name)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (d *dirHandle) chmod(perm os.FileMode) error {
	return d.root.Chmod(".", perm.Perm())
}

// renameAtNoReplace moves srcName under srcDir to dstName under dstDir through their shared
// store os.Root handle, refusing symlinks and refusing to replace an existing destination.
func renameAtNoReplace(srcDir *dirHandle, srcName string, dstDir *dirHandle, dstName string) error {
	if err := validateDirComponent(srcName); err != nil {
		return err
	}
	if err := validateDirComponent(dstName); err != nil {
		return err
	}
	lfi, err := srcDir.root.Lstat(srcName)
	if err != nil {
		return err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return fmt.Errorf("%q is not a plain directory", srcName)
	}
	exists, err := dstDir.entryExists(dstName)
	if err != nil {
		return err
	}
	if exists {
		return &os.LinkError{Op: "rename", Old: srcName, New: dstName, Err: os.ErrExist}
	}
	if srcDir.storeRoot == nil || srcDir.storeRoot != dstDir.storeRoot {
		return fmt.Errorf("rename requires handles from the same store root")
	}
	oldRel := filepath.Join(srcDir.rel, srcName)
	newRel := filepath.Join(dstDir.rel, dstName)
	return srcDir.storeRoot.Rename(oldRel, newRel)
}

func plainDirEntry(parent, opened *os.Root, seg string) bool {
	lfi, err := parent.Lstat(seg)
	if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return false
	}
	ofi, err := opened.Stat(".")
	return err == nil && ofi.IsDir() && os.SameFile(lfi, ofi)
}
