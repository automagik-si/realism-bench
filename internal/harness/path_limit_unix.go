//go:build unix

package harness

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"automagik.si/lmark/internal/tasks"
	"golang.org/x/sys/unix"
)

// checkLiteralPathLimitInRoot performs a nonblocking OS stat on the exact literal rawPath
// (never prepending cwd/absWS to a relative rawPath, because the kernel checks len(rawPath)
// passed to openat(AT_FDCWD, rawPath) rather than len(cwd + "/" + rawPath)). For relative
// paths with a pinned *os.Root, the check is descriptor-anchored via unix.Fstatat(wsRootFD,
// rawPath, &st, 0) and never opens or blocks on FIFOs. When the target resolves to a named
// pipe (bare FIFO or symlink to FIFO), it returns an error wrapping tasks.ErrFIFO.
func checkLiteralPathLimitInRoot(root *os.Root, rawPath string) error {
	if rawPath == "" {
		return nil
	}
	if strings.ContainsRune(rawPath, '\x00') {
		return &os.PathError{Op: "stat", Path: rawPath, Err: unix.EINVAL}
	}

	var (
		st   unix.Stat_t
		serr error
	)
	if filepath.IsAbs(rawPath) || root == nil {
		for {
			serr = unix.Stat(rawPath, &st)
			if serr != unix.EINTR {
				break
			}
		}
	} else {
		dirFile, err := root.Open(".")
		if err != nil {
			return err
		}
		defer dirFile.Close()

		rawConn, err := dirFile.SyscallConn()
		if err != nil {
			return err
		}
		if cerr := rawConn.Control(func(fd uintptr) {
			for {
				serr = unix.Fstatat(int(fd), rawPath, &st, 0)
				if serr != unix.EINTR {
					break
				}
			}
		}); cerr != nil {
			return cerr
		}
	}

	if serr == nil {
		if (uint32(st.Mode) & unix.S_IFMT) == unix.S_IFIFO {
			return fmt.Errorf("file %q is a %w (non-regular)", rawPath, tasks.ErrFIFO)
		}
		return nil
	}
	if errors.Is(serr, unix.ENAMETOOLONG) || errors.Is(serr, unix.EINVAL) {
		return &os.PathError{Op: "stat", Path: rawPath, Err: serr}
	}
	return nil
}

func isLiteralPathLimitErr(err error) bool {
	return errors.Is(err, unix.ENAMETOOLONG) || errors.Is(err, unix.EINVAL)
}

// readBoundedRegularFileRelativeToRoot reads a relative rawPath anchored directly to the pinned
// *os.Root directory descriptor using unix.Fstatat / unix.Openat with the exact literal rawPath
// (NEVER prepending absWS/cwd). Preserves exact kernel ENOENT/ENOTDIR/ENAMETOOLONG/ELOOP
// semantics for relative paths crossing the workspace boundary below PATH_MAX, refuses symlinks
// and non-regular files, and detects FIFOs (including symlinks to FIFOs) nonblockingly.
func readBoundedRegularFileRelativeToRoot(root *os.Root, rawPath, fullPath string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid byte limit %d", maxBytes)
	}
	if root == nil || rawPath == "" || filepath.IsAbs(rawPath) {
		return readBoundedRegularFileAtPath(fullPath, maxBytes)
	}
	if strings.ContainsRune(rawPath, '\x00') {
		return nil, &os.PathError{Op: "openat", Path: rawPath, Err: unix.EINVAL}
	}

	dirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()

	rawConn, err := dirFile.SyscallConn()
	if err != nil {
		return nil, err
	}

	_, _, hasLeaf := splitUncleanedParentAndLeaf(rawPath)
	openedFD := -1
	var ctrlErr error
	if cerr := rawConn.Control(func(fd uintptr) {
		var (
			st   unix.Stat_t
			serr error
		)
		if !hasLeaf {
			for {
				serr = unix.Fstatat(int(fd), rawPath, &st, 0)
				if serr != unix.EINTR {
					break
				}
			}
			if serr != nil {
				ctrlErr = &os.PathError{Op: "stat", Path: rawPath, Err: serr}
				return
			}
			switch uint32(st.Mode) & unix.S_IFMT {
			case unix.S_IFDIR:
				ctrlErr = fmt.Errorf("file %q is a directory", rawPath)
			case unix.S_IFIFO:
				ctrlErr = fmt.Errorf("file %q is a %w (non-regular)", rawPath, tasks.ErrFIFO)
			default:
				ctrlErr = fmt.Errorf("file %q is not a regular file", rawPath)
			}
			return
		}

		for {
			serr = unix.Fstatat(int(fd), rawPath, &st, 0)
			if serr != unix.EINTR {
				break
			}
		}
		if serr == nil && (uint32(st.Mode)&unix.S_IFMT) == unix.S_IFIFO {
			ctrlErr = fmt.Errorf("file %q is a %w (non-regular)", rawPath, tasks.ErrFIFO)
			return
		}

		var (
			newFD int
			oerr  error
		)
		for {
			newFD, oerr = unix.Openat(int(fd), rawPath, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if oerr != unix.EINTR {
				break
			}
		}
		if oerr != nil {
			ctrlErr = &os.PathError{Op: "openat", Path: rawPath, Err: oerr}
			return
		}

		var ferr error
		for {
			ferr = unix.Fstat(newFD, &st)
			if ferr != unix.EINTR {
				break
			}
		}
		if ferr != nil {
			_ = unix.Close(newFD)
			ctrlErr = &os.PathError{Op: "fstat", Path: rawPath, Err: ferr}
			return
		}
		if (uint32(st.Mode) & unix.S_IFMT) == unix.S_IFIFO {
			_ = unix.Close(newFD)
			ctrlErr = fmt.Errorf("file %q is a %w (non-regular)", rawPath, tasks.ErrFIFO)
			return
		}
		if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFREG {
			_ = unix.Close(newFD)
			ctrlErr = fmt.Errorf("file %q is not a regular file", rawPath)
			return
		}
		openedFD = newFD
	}); cerr != nil {
		if openedFD >= 0 {
			_ = unix.Close(openedFD)
		}
		return nil, cerr
	}
	if ctrlErr != nil {
		if openedFD >= 0 {
			_ = unix.Close(openedFD)
		}
		return nil, ctrlErr
	}

	f := os.NewFile(uintptr(openedFD), rawPath)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, &os.PathError{Op: "fstat", Path: rawPath, Err: err}
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", rawPath)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", rawPath, maxBytes, info.Size())
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", rawPath, maxBytes)
	}
	return data, nil
}
