//go:build !unix

package arena

import "testing"

// requireSymlinkLoopErr checks nothing here: off Unix the os.Root path refuses a symlink leaf
// with a platform-specific error, and the caller has already required a non-nil error.
func requireSymlinkLoopErr(*testing.T, string, error) {}
