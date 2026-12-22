//go:build !unix

package runner

import (
	"fmt"
	"os"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
)

// unlinkNonDirInRoot fails closed for leftover Qwen lock entries on non-Unix
// platforms where descriptor-relative non-directory-only unlinkat(..., 0) is
// unavailable, and falls back to root.Remove for non-lock entries.
func unlinkNonDirInRoot(root *os.Root, leaf string) error {
	if root == nil {
		return &os.PathError{Op: "remove", Path: leaf, Err: os.ErrInvalid}
	}
	if leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, "/\\\x00") {
		return fmt.Errorf("invalid unlink leaf %q", leaf)
	}
	if harness.IsQwenLockDirName(leaf) {
		return fmt.Errorf("leftover Qwen lock entry %q present in workspace; refusing cleanup because atomic non-directory unlink is unavailable on this platform", leaf)
	}
	return root.Remove(leaf)
}

func isUnlinkDirTypeErr(err error) bool {
	return false
}
