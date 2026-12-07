//go:build unix

package tasks

import (
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func openNoIntr(path string, mode int, perm uint32) (int, error) {
	for {
		fd, err := unix.Open(path, mode, perm)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func openatNoIntr(dirfd int, path string, mode int, perm uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, path, mode, perm)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func fstatNoIntr(fd int, st *unix.Stat_t) error {
	for {
		err := unix.Fstat(fd, st)
		if err != unix.EINTR {
			return err
		}
	}
}

func validateNativeLeaf(leaf string) error {
	if leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, "/\x00") {
		return fmt.Errorf("invalid file leaf %q", leaf)
	}
	return nil
}

func splitRootRelPath(rel string) ([]string, string, error) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") || strings.ContainsRune(rel, '\x00') {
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

func openRegularFileAtFD(dirFD int, leaf, displayPath string) (*os.File, os.FileInfo, uint64, error) {
	fd, err := openatNoIntr(dirFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, 0, &os.PathError{Op: "openat", Path: displayPath, Err: err}
	}

	var st unix.Stat_t
	if err := fstatNoIntr(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, nil, 0, &os.PathError{Op: "fstat", Path: displayPath, Err: err}
	}
	if (uint32(st.Mode) & unix.S_IFMT) == unix.S_IFIFO {
		_ = unix.Close(fd)
		return nil, nil, 0, fmt.Errorf("file %q is a %w (non-regular)", displayPath, ErrFIFO)
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, nil, 0, fmt.Errorf("file %q is not a regular file", displayPath)
	}

	f := os.NewFile(uintptr(fd), leaf)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, 0, &os.PathError{Op: "fstat", Path: displayPath, Err: err}
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, 0, fmt.Errorf("file %q is not a regular file", displayPath)
	}
	return f, info, uint64(st.Nlink), nil
}

// OpenRegularFileNonBlockInRoot opens rel strictly inside the pinned *os.Root handle using
// atomic kernel directory traversal (O_DIRECTORY|O_NOFOLLOW) and a single nonblocking, no-follow
// openat(O_RDONLY|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC) on the leaf, then verifies via fstat that the
// opened descriptor is a regular file and returns its file handle, os.FileInfo, and link count.
func OpenRegularFileNonBlockInRoot(root *os.Root, rel string) (*os.File, os.FileInfo, uint64, error) {
	if root == nil {
		return nil, nil, 0, os.ErrNotExist
	}
	parentSegs, leaf, err := splitRootRelPath(rel)
	if err != nil {
		return nil, nil, 0, err
	}

	rootDirFile, err := root.Open(".")
	if err != nil {
		return nil, nil, 0, err
	}
	defer rootDirFile.Close()

	curFD := int(rootDirFile.Fd())
	ownedFD := -1
	defer func() {
		if ownedFD >= 0 {
			_ = unix.Close(ownedFD)
		}
	}()

	for _, seg := range parentSegs {
		nextFD, oerr := openatNoIntr(curFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if oerr != nil {
			return nil, nil, 0, &os.PathError{Op: "openat", Path: rel, Err: oerr}
		}
		if ownedFD >= 0 {
			_ = unix.Close(ownedFD)
		}
		ownedFD = nextFD
		curFD = nextFD
	}

	return openRegularFileAtFD(curFD, leaf, rel)
}

// ReadBoundedRegularFileInRoot opens rel strictly inside root using OpenRegularFileNonBlockInRoot
// (nonblocking on FIFOs, refusing symlinks and non-regular files) and reads at most maxBytes.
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

func readBoundedRegularFileAtFD(dirFD int, leaf, displayPath string, maxBytes int64) ([]byte, error) {
	f, info, _, err := openRegularFileAtFD(dirFD, leaf, displayPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", displayPath, maxBytes, info.Size())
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

// ReadBoundedRegularFileInDir opens relPath relative to rootDir without following intermediate
// or leaf symlinks and without blocking on FIFOs (O_NONBLOCK), verifies via fstat that the
// opened descriptor is a regular file within maxBytes, and reads at most maxBytes.
func ReadBoundedRegularFileInDir(rootDir, relPath string, maxBytes int64) ([]byte, error) {
	clean, err := validateStarterRelPath(relPath)
	if err != nil {
		return nil, err
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid byte limit %d", maxBytes)
	}

	curFD, err := openNoIntr(rootDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: rootDir, Err: err}
	}
	defer func() {
		if curFD >= 0 {
			_ = unix.Close(curFD)
		}
	}()

	parts := strings.Split(clean, "/")
	for _, seg := range parts[:len(parts)-1] {
		nextFD, err := openatNoIntr(curFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, &os.PathError{Op: "openat", Path: clean, Err: err}
		}
		_ = unix.Close(curFD)
		curFD = nextFD
	}

	leaf := parts[len(parts)-1]
	return readBoundedRegularFileAtFD(curFD, leaf, clean, maxBytes)
}

// ReadBoundedRegularFileLeafInDir opens a single native filename component leaf directly inside
// dir without following a leaf symlink and without blocking on FIFOs (O_NONBLOCK), verifies via
// fstat that the opened descriptor is a regular file within maxBytes, and reads at most maxBytes.
// Unlike ReadBoundedRegularFileInDir, it permits legal Unix filename characters such as '\'.
func ReadBoundedRegularFileLeafInDir(dir, leaf string, maxBytes int64) ([]byte, error) {
	if err := validateNativeLeaf(leaf); err != nil {
		return nil, err
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid byte limit %d", maxBytes)
	}

	dirFD, err := openNoIntr(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer unix.Close(dirFD)

	return readBoundedRegularFileAtFD(dirFD, leaf, leaf, maxBytes)
}
