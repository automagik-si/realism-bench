//go:build !unix

package runner

import "os"

// linkCount reports 1: hard-link counts are not exposed portably on this platform, and the
// content hash and file identity checks still apply.
func linkCount(os.FileInfo) uint64 { return 1 }
