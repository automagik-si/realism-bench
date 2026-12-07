//go:build unix

package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"automagik.si/lmark/internal/hud"
	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/tasks"
	"golang.org/x/sys/unix"
)

func TestQwenTelemetryRejectsFIFOWithoutBlocking(t *testing.T) {
	t.Run("FIFO at child-writable settings.json does not block ResolveEndpointLocality", func(t *testing.T) {
		workDir := t.TempDir()
		relCfg := filepath.Join(workDir, ".qwen-local")
		if err := os.MkdirAll(relCfg, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(filepath.Join(relCfg, "settings.json"), 0o600); err != nil {
			t.Fatalf("mkfifo settings.json: %v", err)
		}
		t.Setenv("QWEN_HOME", "./.qwen-local")
		t.Setenv("QWEN_RUNTIME_DIR", "")
		t.Setenv("QWEN_AUTH_TYPE", "")
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("REALISM_BENCH_METRICS_URL", "")
		t.Setenv("REALISM_BENCH_VLLM_METRICS", "")

		done := make(chan struct{})
		go func() {
			defer close(done)
			ResolveEndpointLocality(TelemetryOpts{
				Harness:     "qwen",
				Model:       "m1",
				RawModel:    "m1",
				RawModelSet: true,
				WorkDir:     workDir,
			})
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ResolveEndpointLocality blocked on FIFO at settings.json")
		}
	})

	t.Run("FIFO at Qwen chat .jsonl does not block qwenFileMatchesWorkDir or CollectUsage/CollectOrchestration", func(t *testing.T) {
		runtimeDir := t.TempDir()
		workDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		chatsDir := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir), "chats")
		if err := os.MkdirAll(chatsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fifoChat := filepath.Join(chatsDir, "sess-fifo.jsonl")
		if err := unix.Mkfifo(fifoChat, 0o600); err != nil {
			t.Fatalf("mkfifo chat jsonl: %v", err)
		}

		// 1. Direct qwenFileMatchesWorkDir must reject FIFO promptly.
		errCh := make(chan error, 1)
		go func() {
			matched, err := qwenFileMatchesWorkDir(fifoChat, canonicalWorkDirs(workDir))
			if matched {
				errCh <- os.ErrInvalid
				return
			}
			errCh <- err
		}()
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected non-nil error from qwenFileMatchesWorkDir on FIFO")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("qwenFileMatchesWorkDir blocked on FIFO")
		}

		// 2. CollectUsage and CollectOrchestration must skip FIFO promptly.
		now := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			opts := TelemetryOpts{Harness: "qwen", WorkDir: workDir, QwenRuntimeDir: runtimeDir}
			_ = CollectUsage(opts, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
			_ = CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 1.0, nil, "", 0)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("CollectUsage/CollectOrchestration blocked on FIFO at Qwen chat .jsonl")
		}
	})

	t.Run("FIFO at Qwen subagent .jsonl does not block and is not counted as spawned subagent", func(t *testing.T) {
		runtimeDir := t.TempDir()
		workDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		projDir := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir))
		chatsDir := filepath.Join(projDir, "chats")
		subDir := filepath.Join(projDir, "subagents", "sess-sub-fifo")
		for _, d := range []string{chatsDir, subDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		topChat := filepath.Join(chatsDir, "sess-sub-fifo.jsonl")
		topLine := `{"type":"assistant","uuid":"top-1","cwd":"` + workDir + `","message":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{}}}]}}` + "\n"
		if err := os.WriteFile(topChat, []byte(topLine), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(filepath.Join(subDir, "agent-fifo.jsonl"), 0o600); err != nil {
			t.Fatalf("mkfifo subagent jsonl: %v", err)
		}

		now := time.Now()
		type orchResult struct {
			subagents int
			maxPar    int
			toolCalls int
			nonNil    bool
		}
		resCh := make(chan orchResult, 1)
		go func() {
			opts := TelemetryOpts{Harness: "qwen", WorkDir: workDir, QwenRuntimeDir: runtimeDir}
			orch := CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 1.0, nil, "", 0)
			if orch == nil {
				resCh <- orchResult{}
				return
			}
			resCh <- orchResult{
				subagents: orch.SubagentsSpawned,
				maxPar:    orch.MaxParallelSubagents,
				toolCalls: orch.ToolCallsTotal,
				nonNil:    true,
			}
		}()
		select {
		case res := <-resCh:
			if !res.nonNil || res.toolCalls != 1 {
				t.Fatalf("expected valid top chat parsed (nonNil=true, toolCalls=1), got %+v", res)
			}
			if res.subagents != 0 || res.maxPar != 0 {
				t.Fatalf("rejected FIFO subagent was counted: SubagentsSpawned=%d MaxParallelSubagents=%d, want 0, 0",
					res.subagents, res.maxPar)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CollectOrchestration blocked on FIFO at Qwen subagent .jsonl")
		}
	})
}

func TestFix15AlternateQwenHomeDiscoveryErrorRefusesPublication(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses POSIX directory permission checks")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", "./.qwen-ws")
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "")
	t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")
	t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
	t.Setenv("REALISM_BENCH_POWER_CMD", "")

	for _, tc := range []struct {
		name     string
		agentErr error
	}{
		{name: "normal completion path", agentErr: nil},
		{name: "agent error path", agentErr: errors.New("agent exited 1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskDir := t.TempDir()
			starterDir := filepath.Join(taskDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			var lockedDir string
			t.Cleanup(func() {
				if lockedDir != "" {
					_ = os.Chmod(lockedDir, 0o700)
				}
			})
			orig := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				lockedDir = filepath.Join(opts.WorkDir, ".qwen-ws")
				if err := os.MkdirAll(lockedDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(lockedDir, ".env.secret"), []byte("TOP_SECRET=1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(lockedDir, 0o111); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, tc.agentErr
			}
			t.Cleanup(func() { runAgent = orig })

			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			_, err = Execute(context.Background(), st, RunRequest{
				Task: tasks.Task{
					ID:         "r-rain-window",
					Dir:        taskDir,
					StarterDir: "starter",
					Prompt:     "build a scene",
				},
				User:       "tester",
				Harness:    "qwen",
				Model:      "test-model",
				Headless:   true,
				DisableHUD: true,
				SkipPower:  true,
			})
			if err == nil {
				t.Fatal("Execute with chmod 0111 .qwen-ws = nil error, want unpublished error")
			}
			runs, lerr := st.List("")
			if lerr != nil {
				t.Fatal(lerr)
			}
			if len(runs) != 0 {
				t.Fatalf("published runs = %d, want 0 (must refuse publication when discovery fails)", len(runs))
			}
		})
	}
}

func TestFix15RootAnchoredScrubSymlinkEscapeAndSpecialFilenames(t *testing.T) {
	t.Run("Finding 7: symlink escape refuses traversal and leaves external file untouched", func(t *testing.T) {
		workDir := t.TempDir()
		extDir := t.TempDir()
		extFile := filepath.Join(extDir, "settings.json")
		if err := os.WriteFile(extFile, []byte(`{"external":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extDir, filepath.Join(workDir, "escape-dir")); err != nil {
			t.Fatal(err)
		}

		err := scrubWorkspaceRuntimeConfig(workDir, []string{"escape-dir/settings.json"})
		if err == nil {
			t.Fatal("scrubWorkspaceRuntimeConfig(escape-dir/settings.json) = nil, want non-nil traversal refusal error")
		}
		raw, rerr := os.ReadFile(extFile)
		if rerr != nil || string(raw) != `{"external":true}` {
			t.Fatalf("external file was modified or removed: err=%v raw=%q", rerr, string(raw))
		}
	})

	t.Run("Finding 7 + 3: os.Root scrubs single-space, trailing-space, and backslash names and prunes empty dirs", func(t *testing.T) {
		workDir := t.TempDir()
		nested := filepath.Join(workDir, "nested", "cfg")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		keepFile := filepath.Join(workDir, "opts.json")
		if err := os.WriteFile(keepFile, []byte(`{"keep":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{" ", "opts.json ", `team\options.json`, "nested/cfg/sys.json"} {
			if err := os.WriteFile(filepath.Join(workDir, rel), []byte(`{"secret":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if err := scrubWorkspaceRuntimeConfig(workDir, []string{" ", "opts.json ", `team\options.json`, "nested/cfg/sys.json"}); err != nil {
			t.Fatalf("scrubWorkspaceRuntimeConfig: %v", err)
		}
		for _, removed := range []string{" ", "opts.json ", `team\options.json`, "nested/cfg/sys.json", "nested/cfg", "nested"} {
			if _, err := os.Lstat(filepath.Join(workDir, removed)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %q to be removed/pruned, lstat err=%v", removed, err)
			}
		}
		if raw, err := os.ReadFile(keepFile); err != nil || string(raw) != `{"keep":true}` {
			t.Fatalf("unrelated opts.json was harmed: err=%v raw=%q", err, string(raw))
		}
	})
}
