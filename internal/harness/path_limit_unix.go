//go:build unix

package harness

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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

// readExternalRegularFileFollowingSymlinks reads an external operator file (such as
// trustedFolders.json or an external .env file) following symlinks to a verified regular file
// without blocking on FIFOs. When root != nil and rawPath is a non-empty relative path, the
// open is anchored directly to root's directory descriptor via unix.Openat using the literal
// rawPath (preserving exact kernel PATH_MAX semantics); otherwise it opens fullPath directly.
// Opens use O_RDONLY|O_NONBLOCK|O_CLOEXEC (without O_NOFOLLOW) and immediately verify via
// fstat that the descriptor is S_IFREG (returning tasks.ErrFIFO on S_IFIFO).
func readExternalRegularFileFollowingSymlinks(root *os.Root, rawPath, fullPath string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid byte limit %d", maxBytes)
	}
	useRootRel := root != nil && rawPath != "" && !filepath.IsAbs(rawPath)
	targetPath := fullPath
	if useRootRel {
		targetPath = rawPath
	}
	if targetPath == "" {
		return nil, os.ErrNotExist
	}
	if strings.ContainsRune(targetPath, '\x00') {
		op := "open"
		if useRootRel {
			op = "openat"
		}
		return nil, &os.PathError{Op: op, Path: targetPath, Err: unix.EINVAL}
	}

	_, _, hasLeaf := splitUncleanedParentAndLeaf(targetPath)
	openedFD := -1
	openFromFD := func(dirFD int, useAt bool) error {
		var st unix.Stat_t
		statTarget := func() error {
			for {
				var err error
				if useAt {
					err = unix.Fstatat(dirFD, targetPath, &st, 0)
				} else {
					err = unix.Stat(targetPath, &st)
				}
				if err != unix.EINTR {
					return err
				}
			}
		}

		if !hasLeaf {
			if serr := statTarget(); serr != nil {
				return &os.PathError{Op: "stat", Path: targetPath, Err: serr}
			}
			switch uint32(st.Mode) & unix.S_IFMT {
			case unix.S_IFDIR:
				return fmt.Errorf("file %q is a directory", targetPath)
			case unix.S_IFIFO:
				return fmt.Errorf("file %q is a %w (non-regular)", targetPath, tasks.ErrFIFO)
			default:
				return fmt.Errorf("file %q is not a regular file", targetPath)
			}
		}

		if serr := statTarget(); serr == nil && (uint32(st.Mode)&unix.S_IFMT) == unix.S_IFIFO {
			return fmt.Errorf("file %q is a %w (non-regular)", targetPath, tasks.ErrFIFO)
		}

		var (
			newFD int
			oerr  error
		)
		for {
			if useAt {
				newFD, oerr = unix.Openat(dirFD, targetPath, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			} else {
				newFD, oerr = unix.Open(targetPath, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			}
			if oerr != unix.EINTR {
				break
			}
		}
		if oerr != nil {
			op := "open"
			if useAt {
				op = "openat"
			}
			return &os.PathError{Op: op, Path: targetPath, Err: oerr}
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
			return &os.PathError{Op: "fstat", Path: targetPath, Err: ferr}
		}
		if (uint32(st.Mode) & unix.S_IFMT) == unix.S_IFIFO {
			_ = unix.Close(newFD)
			return fmt.Errorf("file %q is a %w (non-regular)", targetPath, tasks.ErrFIFO)
		}
		if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFREG {
			_ = unix.Close(newFD)
			return fmt.Errorf("file %q is not a regular file", targetPath)
		}
		openedFD = newFD
		return nil
	}

	if useRootRel {
		dirFile, err := root.Open(".")
		if err != nil {
			return nil, err
		}
		defer dirFile.Close()

		rawConn, err := dirFile.SyscallConn()
		if err != nil {
			return nil, err
		}
		var ctrlErr error
		if cerr := rawConn.Control(func(fd uintptr) {
			ctrlErr = openFromFD(int(fd), true)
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
	} else {
		if err := openFromFD(-1, false); err != nil {
			if openedFD >= 0 {
				_ = unix.Close(openedFD)
			}
			return nil, err
		}
	}

	f := os.NewFile(uintptr(openedFD), targetPath)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, &os.PathError{Op: "fstat", Path: targetPath, Err: err}
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", targetPath)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", targetPath, maxBytes, info.Size())
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", targetPath, maxBytes)
	}
	return data, nil
}

// openExternalRegularFileNonBlockFollowingSymlinks opens filePath following symlinks using
// O_RDONLY|O_NONBLOCK|O_CLOEXEC (never blocking on FIFOs or special files) and verifies via
// fstat on the opened descriptor that the file is a regular file (S_IFREG), returning an
// error wrapping tasks.ErrFIFO on S_IFIFO. Callers operate directly on the returned *os.File
// without any stat-before-open TOCTOU window.
func openExternalRegularFileNonBlockFollowingSymlinks(filePath string) (*os.File, error) {
	if filePath == "" {
		return nil, os.ErrNotExist
	}
	if strings.ContainsRune(filePath, '\x00') {
		return nil, &os.PathError{Op: "open", Path: filePath, Err: unix.EINVAL}
	}

	var (
		fd   int
		oerr error
	)
	for {
		fd, oerr = unix.Open(filePath, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if oerr != unix.EINTR {
			break
		}
	}
	if oerr != nil {
		return nil, &os.PathError{Op: "open", Path: filePath, Err: oerr}
	}

	var (
		st   unix.Stat_t
		ferr error
	)
	for {
		ferr = unix.Fstat(fd, &st)
		if ferr != unix.EINTR {
			break
		}
	}
	if ferr != nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "fstat", Path: filePath, Err: ferr}
	}
	if (uint32(st.Mode) & unix.S_IFMT) == unix.S_IFIFO {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("file %q is a %w (non-regular)", filePath, tasks.ErrFIFO)
	}
	if (uint32(st.Mode) & unix.S_IFMT) != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("file %q is not a regular file", filePath)
	}
	return os.NewFile(uintptr(fd), filePath), nil
}
