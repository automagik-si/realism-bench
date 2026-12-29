//go:build unix

package eval

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A real Chrome keeps its temporary folders in its profile folder, so that nothing is left of them.
func TestLiveChromeLeavesNothingInTheTemporaryFolder(t *testing.T) {
	chrome, err := findChrome()
	if err != nil {
		t.Skip("Chrome not installed:", err)
	}
	if runtime.GOOS == "darwin" {
		t.Skip("on a Mac, Chrome does not ask TMPDIR where to put them")
	}
	for _, tc := range []struct {
		name, folder string
		script       string // starts Chrome, "" for Chrome itself
	}{
		{name: "short path", folder: "t"},
		{name: "path too long for a socket", folder: strings.Repeat("long", 30)},
		{name: "script that changes the folder", folder: "t", script: "cd / && exec '" + chrome + "' \"$@\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.script != "" {
				useChrome(t, tc.script)
			}
			base, err := os.MkdirTemp("/tmp", "rb") // t.TempDir is too long for the short paths
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(base) })
			tmp := filepath.Join(base, tc.folder)
			if err := os.Mkdir(tmp, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMPDIR", tmp)

			sess, err := launchSceneChrome(context.Background(), 640, 360, false)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			// Chrome links from its profile to the socket in its temporary folder.
			socket, err := filepath.EvalSymlinks(filepath.Join(sess.userData, "SingletonSocket"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(socket, sess.userData+"/") {
				t.Errorf("Chrome's temporary folder is outside its profile: %s", socket)
			}
			sess.Close()

			left, err := os.ReadDir(tmp)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range left {
				t.Errorf("left behind: %s", f.Name())
			}
		})
	}
}
