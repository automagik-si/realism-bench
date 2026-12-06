//go:build unix

package server

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// openMediaNoFollow opens runsDir/relRunDir/mediaRel one component at a time with openat(2)
// and O_NOFOLLOW, so a symlink anywhere below runsDir (a run directory segment, the media
// subdirectory or the media file itself) is refused, and a component swapped for a symlink
// between checks cannot redirect the open: there is no separate check to race. Directory steps
// also require O_DIRECTORY; the leaf must be a regular file. runsDir itself is the trust anchor
// and is opened as configured.
func openMediaNoFollow(runsDir, relRunDir, mediaRel string) (*os.File, error) {
	dirs, leaf, err := mediaComponents(relRunDir, mediaRel)
	if err != nil {
		return nil, err
	}
	const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_CLOEXEC
	fd, err := openRetry(func() (int, error) { return syscall.Open(runsDir, dirFlags, 0) })
	if err != nil {
		return nil, err
	}
	for _, seg := range dirs {
		next, err := openatRetry(fd, seg, dirFlags|syscall.O_NOFOLLOW)
		syscall.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	// O_NONBLOCK keeps a FIFO planted under an allowlisted name from blocking the open; it is
	// cleared again once the descriptor is known to be a regular file.
	leafFD, err := openatRetry(fd, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK)
	syscall.Close(fd)
	if err != nil {
		return nil, err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(leafFD, &st); err != nil {
		syscall.Close(leafFD)
		return nil, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		syscall.Close(leafFD)
		return nil, fmt.Errorf("media %q is not a regular file", mediaRel)
	}
	if err := syscall.SetNonblock(leafFD, false); err != nil {
		syscall.Close(leafFD)
		return nil, err
	}
	f := os.NewFile(uintptr(leafFD), leaf)
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("media %q is not a regular file", mediaRel)
	}
	return f, nil
}

// openatRetry opens name relative to dirfd with openat(2), retrying on EINTR.
func openatRetry(dirfd int, name string, flags int) (int, error) {
	return openRetry(func() (int, error) { return sysOpenat(dirfd, name, flags) })
}

func openRetry(open func() (int, error)) (int, error) {
	for {
		fd, err := open()
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return fd, err
	}
}
