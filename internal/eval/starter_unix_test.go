//go:build unix

package eval

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"automagik.si/lmark/internal/tasks"
	"golang.org/x/sys/unix"
)

func TestCheckStarterSceneUnmodifiedRejectsFIFOWithoutBlocking(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}
	dir := t.TempDir()
	if err := task.CopyStarter(dir); err != nil {
		t.Fatalf("CopyStarter: %v", err)
	}
	mainPath := filepath.Join(dir, "src", "main.js")
	if err := os.Remove(mainPath); err != nil {
		t.Fatalf("remove src/main.js: %v", err)
	}
	if err := unix.Mkfifo(mainPath, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", mainPath, err)
	}

	type result struct {
		unmodified bool
		err        error
	}
	ch := make(chan result, 1)
	go func() {
		unmod, err := checkStarterSceneUnmodified(dir, task, "")
		ch <- result{unmodified: unmod, err: err}
	}()

	select {
	case res := <-ch:
		if res.err == nil {
			t.Fatalf("expected non-nil error for FIFO at src/main.js, got (unmodified=%v, err=nil)", res.unmodified)
		}
		if errors.Is(res.err, os.ErrNotExist) {
			t.Fatalf("expected non-ErrNotExist error for FIFO, got %v", res.err)
		}
		if res.unmodified {
			t.Fatalf("expected unmodified=false for FIFO, got true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("checkStarterSceneUnmodified blocked on FIFO at src/main.js")
	}
}
