//go:build unix

package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// fakeChrome writes a shell script that takes the place of Chrome.
func fakeChrome(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "chrome")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// startFakeChrome runs startChrome on a shell script that never opens a DevTools endpoint.
func startFakeChrome(t *testing.T, ctx context.Context, script string) error {
	t.Helper()
	bin := fakeChrome(t, script)
	port, err := pickPort()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := startChrome(ctx, bin, nil, port)
		done <- err
	}()
	// The guard is shorter than chromeStartTimeout, so waiting out the full limit fails here.
	select {
	case err := <-done:
		return err
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "startChrome kept waiting for a Chrome that had ended")
		return nil
	}
}

func TestStartChromeEndsWhenChromeExits(t *testing.T) {
	for name, script := range map[string]string{
		"exit": "echo no usable sandbox >&2\nexit 3\n",
		// The background process inherits stderr and outlives the script.
		"exit with a helper left behind": "sleep 90 &\necho no usable sandbox >&2\nexit 3\n",
	} {
		t.Run(name, func(t *testing.T) {
			err := startFakeChrome(t, context.Background(), script)
			if !errors.Is(err, errChromeExited) || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "no usable sandbox") {
				t.Fatalf("want the exit, its status and stderr, got: %v", err)
			}
		})
	}
}

func TestStartChromeEndsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := filepath.Join(t.TempDir(), "started")
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := startFakeChrome(t, ctx, ": >'"+started+"'\nexec sleep 90\n"); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got: %v", err)
	}
}

// A Chrome that does not start says nothing about the submission: Run must return an error and leave the
// run without a verdict, not save a failed one.
func TestRunSavesNoVerdictWhenChromeDoesNotStart(t *testing.T) {
	t.Setenv("REALISM_BENCH_CHROME", fakeChrome(t, "exit 3\n"))
	for _, task := range []string{"viewer", "r-rain-window"} { // an app task and a scene
		t.Run(task, func(t *testing.T) {
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id, dir, err := st.NewRunDir(task, "agy", "neon")
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: task, Harness: "agy", Model: "neon"}); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{
				"index.html": "<!doctype html><canvas></canvas>",
				"lmark.json": `{"serve": "python3 -m http.server $PORT --bind 127.0.0.1", "entry": "/"}`,
				"rail.json":  "{}",
			} {
				if err := os.WriteFile(filepath.Join(dir, "workspace", name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			rep, err := Run(context.Background(), st, id, Options{})
			if !errors.Is(err, errChromeStart) || !strings.Contains(err.Error(), "realism-bench eval "+id) {
				t.Fatalf("want errChromeStart and how to evaluate again, got err=%v report=%+v", err, rep)
			}
			if _, err := os.Stat(filepath.Join(dir, "eval.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a verdict was saved: %v", err)
			}
		})
	}
}
