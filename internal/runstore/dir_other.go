//go:build !unix

package runstore

import (
	"errors"
	"fmt"
	"os"
)

const atomicNoReplaceSupported = false

type dirHandle struct {
	root *os.Root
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
	return &dirHandle{root: r}, nil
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
	if err := verifyPlainDirEntry(d.root, next, name); err != nil {
		_ = next.Close()
		return nil, err
	}
	return &dirHandle{root: next}, nil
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

// renameAtNoReplace fails closed on non-Unix platforms where no atomic no-replace rename
// primitive is available through os.Root.
func renameAtNoReplace(srcDir *dirHandle, srcName string, dstDir *dirHandle, dstName string) error {
	if err := validateDirComponent(srcName); err != nil {
		return err
	}
	if err := validateDirComponent(dstName); err != nil {
		return err
	}
	return &os.LinkError{Op: "rename", Old: srcName, New: dstName, Err: errors.ErrUnsupported}
}

func verifyPlainDirEntry(parent, opened *os.Root, seg string) error {
	lfi, err := parent.Lstat(seg)
	if err != nil {
		return err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return fmt.Errorf("%q is not a plain directory", seg)
	}
	ofi, err := opened.Stat(".")
	if err != nil {
		return err
	}
	if !ofi.IsDir() || !os.SameFile(lfi, ofi) {
		return fmt.Errorf("%q is not a plain directory", seg)
	}
	return nil
}
