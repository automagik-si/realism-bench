//go:build linux

package arena

import (
	"errors"
	"os"
	"syscall"
)

// openArenaFile opens <root>/arenas/<arenaID>/<rel> one component at a time with openat(2) and
// O_NOFOLLOW, so a symlink at any step below root ("arenas", the arena directory, an asset
// subdirectory or the file itself) is refused and a component swapped for a symlink between
// checks cannot redirect the open. Directory steps require O_DIRECTORY; the leaf is opened with
// O_NONBLOCK (so a planted FIFO cannot block) and must be a regular file. root is the trust anchor.
func openArenaFile(root, arenaID, rel string) (*os.File, error) {
	dirs, leaf, err := arenaComponents(arenaID, rel)
	if err != nil {
		return nil, err
	}
	const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_CLOEXEC
	fd, err := retryEINTR(func() (int, error) { return syscall.Open(root, dirFlags, 0) })
	if err != nil {
		return nil, err
	}
	for _, seg := range dirs {
		next, err := retryEINTR(func() (int, error) { return syscall.Openat(fd, seg, dirFlags|syscall.O_NOFOLLOW, 0) })
		syscall.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	leafFD, err := retryEINTR(func() (int, error) {
		return syscall.Openat(fd, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	})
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
		return nil, errNotRegular
	}
	if err := syscall.SetNonblock(leafFD, false); err != nil {
		syscall.Close(leafFD)
		return nil, err
	}
	return os.NewFile(uintptr(leafFD), leaf), nil
}

func retryEINTR(open func() (int, error)) (int, error) {
	for {
		fd, err := open()
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return fd, err
	}
}
