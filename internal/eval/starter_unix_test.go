//go:build unix

package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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
		unmod, err := checkStarterSceneUnmodified(dir, task, "", "realism.json", nil)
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
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "checkStarterSceneUnmodified blocked on FIFO at src/main.js")
	}
}

func TestEvalRunAndCheckRejectFIFOConfigAndRailWithoutBlocking(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}

	replaceWithFIFO := func(t *testing.T, path string) {
		t.Helper()
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("remove %s: %v", path, err)
		}
		if err := unix.Mkfifo(path, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", path, err)
		}
	}

	for _, fifoRel := range []string{"realism.json", "rail.json"} {
		t.Run("Check rejects FIFO at "+fifoRel, func(t *testing.T) {
			workDir := t.TempDir()
			if err := task.CopyStarter(workDir); err != nil {
				t.Fatalf("CopyStarter: %v", err)
			}
			// Also place a valid lmark.json to prove realism.json FIFO does NOT fall through!
			if fifoRel == "realism.json" {
				if err := os.WriteFile(filepath.Join(workDir, "lmark.json"), []byte(`{"install":"true","build":"true","serve":"true","port":0,"entry":"/"}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			replaceWithFIFO(t, filepath.Join(workDir, fifoRel))

			type res struct {
				rep runstore.EvalReport
				err error
			}
			ch := make(chan res, 1)
			go func() {
				rep, err := Check(context.Background(), workDir, CheckOptions{TaskID: "r-rain-window", NoBuild: true})
				ch <- res{rep: rep, err: err}
			}()

			select {
			case got := <-ch:
				if got.err == nil && (got.rep.Passed || got.rep.FailureReason == "") {
					t.Fatalf("expected Check to fail on FIFO at %s, got rep=%+v err=%v", fifoRel, got.rep, got.err)
				}
			case <-hangtest.TimedOut():
				hangtest.Fatalf(t, "Check blocked on FIFO at %s", fifoRel)
			}
		})

		t.Run("Run rejects FIFO at "+fifoRel, func(t *testing.T) {
			store, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			runID, runDir, err := store.NewRunDir(task.ID, "qwen", "Qwen/Qwen4-35B-A3B")
			if err != nil {
				t.Fatal(err)
			}
			ws := filepath.Join(runDir, "workspace")
			if err := task.CopyStarter(ws); err != nil {
				t.Fatalf("CopyStarter: %v", err)
			}
			if fifoRel == "realism.json" {
				if err := os.WriteFile(filepath.Join(ws, "lmark.json"), []byte(`{"install":"true","build":"true","serve":"true","port":0,"entry":"/"}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			replaceWithFIFO(t, filepath.Join(ws, fifoRel))
			if err := store.SaveMeta(runDir, runstore.RunMeta{
				ID: runID, Task: task.ID, SuiteVersion: task.SuiteVersion,
				TaskVersion: task.TaskVersion, ProtocolVersion: task.ProtocolVersion,
				User: "test", Harness: "qwen", Model: "Qwen/Qwen4-35B-A3B",
				StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}

			type res struct {
				rep runstore.EvalReport
				err error
			}
			ch := make(chan res, 1)
			go func() {
				rep, err := Run(context.Background(), store, runID, Options{})
				ch <- res{rep: rep, err: err}
			}()

			select {
			case got := <-ch:
				if got.err == nil && (got.rep.Passed || got.rep.FailureReason == "") {
					t.Fatalf("expected eval.Run to fail on FIFO at %s, got rep=%+v err=%v", fifoRel, got.rep, got.err)
				}
			case <-hangtest.TimedOut():
				hangtest.Fatalf(t, "eval.Run blocked on FIFO at %s", fifoRel)
			}
		})
	}
}

func TestCheckStarterExcludedManifestRejectsSymlinkAndFIFOWithoutBlocking(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}

	t.Run("symlink starter_excluded.json fails closed", func(t *testing.T) {
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		target := filepath.Join(t.TempDir(), "real-manifest.json")
		if err := os.WriteFile(target, []byte(`{"version":1,"path_hashes":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(runDir, runstore.StarterExcludedFile)); err != nil {
			t.Fatal(err)
		}
		if _, err := checkStarterSceneUnmodified(workDir, task, "", "realism.json", nil); err == nil {
			t.Fatal("symlink starter_excluded.json = nil error, want fail-closed error")
		}
	})

	t.Run("FIFO starter_excluded.json fails closed without blocking", func(t *testing.T) {
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		if err := unix.Mkfifo(filepath.Join(runDir, runstore.StarterExcludedFile), 0o600); err != nil {
			t.Fatal(err)
		}
		errCh := make(chan error, 1)
		go func() {
			_, err := checkStarterSceneUnmodified(workDir, task, "", "realism.json", nil)
			errCh <- err
		}()
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("FIFO starter_excluded.json = nil error, want fail-closed error")
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "checkStarterSceneUnmodified blocked on FIFO starter_excluded.json")
		}
	})
}

func TestIsNodeDiagnosticArtifactInRootNonBlockingAndIdentity(t *testing.T) {
	validCPUProfile := []byte(`{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":""}}],"startTime":1,"endTime":2}`)
	validTraceEvents := []byte(`{"traceEvents":[{"pid":1,"tid":1,"ts":10,"ph":"X","cat":"v8","name":"V8.Execute"}]}`)
	validV8ProfLog := []byte("v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\ntick,0x1,100,0,0x0,0\n")

	t.Run("FIFO replacement returns false promptly without blocking", func(t *testing.T) {
		dir := t.TempDir()
		leaf := "qwen.prof"
		p := filepath.Join(dir, leaf)
		if err := os.WriteFile(p, validCPUProfile, 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		staleSt, err := root.Lstat(leaf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(p, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}

		done := make(chan bool, 1)
		go func() {
			done <- isNodeDiagnosticArtifactInRoot(root, leaf, staleSt)
		}()
		select {
		case got := <-done:
			if got {
				t.Fatal("isNodeDiagnosticArtifactInRoot on FIFO replacement = true, want false")
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "isNodeDiagnosticArtifactInRoot blocked on FIFO replacement")
		}
	})

	t.Run("symlink replacement returns false", func(t *testing.T) {
		dir := t.TempDir()
		leaf := "timeline.1.log"
		p := filepath.Join(dir, leaf)
		if err := os.WriteFile(p, validTraceEvents, 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		staleSt, err := root.Lstat(leaf)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "real.log")
		if err := os.WriteFile(target, validTraceEvents, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		if isNodeDiagnosticArtifactInRoot(root, leaf, staleSt) {
			t.Fatal("isNodeDiagnosticArtifactInRoot on symlink replacement = true, want false")
		}
	})

	t.Run("replaced regular inode returns false", func(t *testing.T) {
		dir := t.TempDir()
		leaf := "qwen.prof"
		p := filepath.Join(dir, leaf)
		if err := os.WriteFile(p, validCPUProfile, 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		staleSt, err := root.Lstat(leaf)
		if err != nil {
			t.Fatal(err)
		}
		// Keep a temp link so the original inode stays allocated and the new file gets a distinct inode.
		keepInode := filepath.Join(dir, ".keep-old-inode")
		if err := os.Link(p, keepInode); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, validCPUProfile, 0o644); err != nil {
			t.Fatal(err)
		}
		newSt, err := root.Lstat(leaf)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(staleSt, newSt) {
			t.Skip("filesystem reused inode unexpectedly")
		}
		if isNodeDiagnosticArtifactInRoot(root, leaf, staleSt) {
			t.Fatal("isNodeDiagnosticArtifactInRoot on replaced inode = true, want false")
		}
		if !isNodeDiagnosticArtifactInRoot(root, leaf, newSt) {
			t.Fatal("isNodeDiagnosticArtifactInRoot on matching inode = false, want true")
		}
	})

	t.Run("V8 profile log respects nonblocking open and inode identity", func(t *testing.T) {
		dir := t.TempDir()
		leaf := "isolate-0x1234-99-qwen-profile.log"
		p := filepath.Join(dir, leaf)
		if err := os.WriteFile(p, validV8ProfLog, 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		st, err := root.Lstat(leaf)
		if err != nil {
			t.Fatal(err)
		}
		if !isNodeDiagnosticArtifactInRoot(root, leaf, st) {
			t.Fatal("isNodeDiagnosticArtifactInRoot on valid V8 profile log = false, want true")
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(p, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		done := make(chan bool, 1)
		go func() {
			done <- isNodeDiagnosticArtifactInRoot(root, leaf, st)
		}()
		select {
		case got := <-done:
			if got {
				t.Fatal("isNodeDiagnosticArtifactInRoot on V8 log FIFO replacement = true, want false")
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "isNodeDiagnosticArtifactInRoot blocked on V8 log FIFO replacement")
		}
	})
}
