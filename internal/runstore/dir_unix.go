//go:build unix

package runstore

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

type dirHandle struct {
	fd int
}

const openDirNoFollowFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// openStoreRoot opens root (the store trust anchor) as a pinned directory descriptor, creating
// root first if it does not yet exist. Every child beneath root is then opened or created
// relative to this descriptor with O_NOFOLLOW so symlinks inside the store are never followed.
func openStoreRoot(root string) (*dirHandle, error) {
	if root == "" {
		root = "."
	}
	const rootFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	fd, err := retryEINTRFD(func() (int, error) { return unix.Open(root, rootFlags, 0) })
	if errors.Is(err, unix.ENOENT) {
		if merr := os.MkdirAll(root, 0o755); merr != nil {
			return nil, merr
		}
		fd, err = retryEINTRFD(func() (int, error) { return unix.Open(root, rootFlags, 0) })
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: root, Err: err}
	}
	return &dirHandle{fd: fd}, nil
}

func (d *dirHandle) Close() error {
	if d == nil || d.fd < 0 {
		return nil
	}
	fd := d.fd
	d.fd = -1
	return unix.Close(fd)
}

// openExistingDirNoFollow opens an existing child directory name relative to d with
// O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC, refusing symlinks (dangling or live) and non-directories
// without creating anything.
func (d *dirHandle) openExistingDirNoFollow(name string) (*dirHandle, error) {
	if err := validateDirComponent(name); err != nil {
		return nil, err
	}
	fd, err := retryEINTRFD(func() (int, error) {
		return unix.Openat(d.fd, name, openDirNoFollowFlags, 0)
	})
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return &dirHandle{fd: fd}, nil
}

// ensureDirNoFollow ensures child directory name exists under d via mkdirat (ignoring EEXIST)
// and then opens it with O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC, refusing any symlink or
// non-directory before any child creation can happen.
func (d *dirHandle) ensureDirNoFollow(name string, perm os.FileMode) (*dirHandle, error) {
	if err := validateDirComponent(name); err != nil {
		return nil, err
	}
	err := retryEINTR(func() error {
		return unix.Mkdirat(d.fd, name, uint32(perm.Perm()))
	})
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, &os.PathError{Op: "mkdirat", Path: name, Err: err}
	}
	return d.openExistingDirNoFollow(name)
}

// createUniqueDirNoFollow atomically creates a new child directory name under d via mkdirat
// (returning an os.ErrExist-wrapping error on collision) and opens it with
// O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC.
func (d *dirHandle) createUniqueDirNoFollow(name string, perm os.FileMode) (*dirHandle, error) {
	if err := validateDirComponent(name); err != nil {
		return nil, err
	}
	err := retryEINTR(func() error {
		return unix.Mkdirat(d.fd, name, uint32(perm.Perm()))
	})
	if err != nil {
		return nil, &os.PathError{Op: "mkdirat", Path: name, Err: err}
	}
	return d.openExistingDirNoFollow(name)
}

// mkdirChild creates child directory name relative to the pinned descriptor d.
func (d *dirHandle) mkdirChild(name string, perm os.FileMode) error {
	if err := validateDirComponent(name); err != nil {
		return err
	}
	err := retryEINTR(func() error {
		return unix.Mkdirat(d.fd, name, uint32(perm.Perm()))
	})
	if err != nil {
		return &os.PathError{Op: "mkdirat", Path: name, Err: err}
	}
	return nil
}

// entryExists reports whether any directory entry (file, directory, or symlink) exists at name
// under d without following symlinks.
func (d *dirHandle) entryExists(name string) (bool, error) {
	if err := validateDirComponent(name); err != nil {
		return false, err
	}
	var st unix.Stat_t
	err := retryEINTR(func() error {
		return unix.Fstatat(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	return false, &os.PathError{Op: "fstatat", Path: name, Err: err}
}

// chmod updates permissions directly on the pinned directory descriptor.
func (d *dirHandle) chmod(perm os.FileMode) error {
	err := retryEINTR(func() error {
		return unix.Fchmod(d.fd, uint32(perm.Perm()))
	})
	if err != nil {
		return &os.PathError{Op: "fchmod", Path: ".", Err: err}
	}
	return nil
}

func retryEINTRFD(fn func() (int, error)) (int, error) {
	for {
		fd, err := fn()
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func retryEINTR(fn func() error) error {
	for {
		err := fn()
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}
