//go:build unix

package arena

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openDirNoFollow opens root (the trust anchor) and then each of components below it one step
// at a time with openat(dirfd, part, O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC), so a symlink
// or non-directory at any step is refused and a component swapped for a symlink between steps
// cannot redirect the walk. O_DIRECTORY makes a FIFO at any step fail with ENOTDIR before the
// open could block. It returns the descriptor of the final directory.
func openDirNoFollow(root string, components ...string) (int, error) {
	const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_CLOEXEC
	fd, err := retryEINTR(func() (int, error) { return syscall.Open(root, dirFlags, 0) })
	if err != nil {
		return -1, err
	}
	for _, seg := range components {
		next, err := retryEINTR(func() (int, error) { return sysOpenat(fd, seg, dirFlags|syscall.O_NOFOLLOW, 0) })
		err = normalizeNoFollowErr(fd, seg, err)
		syscall.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

// openArenaLeaf opens <root>/arenas/<arenaID>/<rel> relative to the pinned descriptor of its
// parent directory (see openDirNoFollow), with flag plus O_NOFOLLOW, O_NONBLOCK (so a planted
// FIFO cannot block) and O_CLOEXEC. A symlink leaf, dangling or not, fails with ELOOP on every
// Unix (see normalizeNoFollowErr) rather than reading as a missing file, and a creating open
// never creates its target. The opened descriptor must fstat as a regular file; it is then
// switched back to blocking mode.
func openArenaLeaf(root, arenaID, rel string, flag int, perm os.FileMode) (*os.File, error) {
	dirs, leaf, err := arenaComponents(arenaID, rel)
	if err != nil {
		return nil, err
	}
	dirFD, err := openDirNoFollow(root, dirs...)
	if err != nil {
		return nil, err
	}
	leafFD, err := retryEINTR(func() (int, error) {
		return sysOpenat(dirFD, leaf, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, uint32(perm.Perm()))
	})
	err = normalizeNoFollowErr(dirFD, leaf, err)
	syscall.Close(dirFD)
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

// normalizeNoFollowErr maps the errno an O_NOFOLLOW openat(dirFD, name) returns for a symlink
// to ELOOP, so errors.Is(err, syscall.ELOOP) holds on every Unix: FreeBSD returns EMLINK and
// NetBSD EFTYPE instead. The mapping applies only when name is confirmed to be a symlink by
// fstatat(dirFD, name, AT_SYMLINK_NOFOLLOW), so an EMLINK or EFTYPE with another cause is
// returned unchanged. ELOOP itself, nil and every other error pass through.
func normalizeNoFollowErr(dirFD int, name string, err error) error {
	if err == nil || errors.Is(err, syscall.ELOOP) || !isNoFollowErrno(err) {
		return err
	}
	var st unix.Stat_t
	if unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return err
	}
	return fmt.Errorf("%w: %v", syscall.ELOOP, err)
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
