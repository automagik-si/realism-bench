//go:build unix

package arena

import (
	"errors"
	"syscall"
	"testing"
)

// requireSymlinkLoopErr fails the test unless err is ELOOP, which openArenaLeaf returns for a
// symlink leaf on every Unix (FreeBSD's EMLINK and NetBSD's EFTYPE are normalized to it).
func requireSymlinkLoopErr(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("%s must fail with ELOOP, got %v", what, err)
	}
}
