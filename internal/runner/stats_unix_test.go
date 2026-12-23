//go:build unix

package runner

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
)

// The agent can leave a pipe where a script should be.
func TestLinesOfAPipe(t *testing.T) {
	dir := t.TempDir()
	if err := errors.Join(os.WriteFile(filepath.Join(dir, "a.js"), []byte("1\n2\n"), 0o644), syscall.Mkfifo(filepath.Join(dir, "b.js"), 0o644)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if files, lines, _ := collectWorkspaceStats(dir); files != 2 || lines != 2 {
			t.Errorf("%d files with %d lines", files, lines)
		}
	}()
	select {
	case <-done:
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "it waits for the pipe")
	}
}
