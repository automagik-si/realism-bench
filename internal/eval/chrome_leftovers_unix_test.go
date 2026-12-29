//go:build unix

package eval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Nothing of a real Chrome is left in the temporary folder. Its path may be longer than the address of a
// socket (107 bytes on Linux), which Chrome puts there.
func TestLiveChromeLeavesNothingInTheTemporaryFolder(t *testing.T) {
	if _, err := findChrome(); err != nil {
		t.Skip("Chrome not installed:", err)
	}
	tmp := filepath.Join(t.TempDir(), strings.Repeat("long", 30))
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)

	sess, err := launchSceneChrome(context.Background(), 640, 360, false)
	if err != nil {
		t.Fatal(err)
	}
	sess.Close()

	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range left {
		t.Errorf("left behind: %s", f.Name())
	}
}
