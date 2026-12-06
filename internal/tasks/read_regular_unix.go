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
	fd, err := openatNoIntr(curFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: clean, Err: err}
	}

	var st unix.Stat_t
	if err := fstatNoIntr(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "fstat", Path: clean, Err: err}
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("file %q is not a regular file", clean)
	}
	if int64(st.Size) > maxBytes {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", clean, maxBytes, st.Size)
	}

	f := os.NewFile(uintptr(fd), leaf)
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", clean, maxBytes)
	}
	return data, nil
}
