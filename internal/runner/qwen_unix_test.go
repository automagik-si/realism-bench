//go:build unix

package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/harness"
	"github.com/automagik-si/realism-bench/v2/internal/hud"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "ResolveEndpointLocality blocked on FIFO at settings.json")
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
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "qwenFileMatchesWorkDir blocked on FIFO")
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
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "CollectUsage/CollectOrchestration blocked on FIFO at Qwen chat .jsonl")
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
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "CollectOrchestration blocked on FIFO at Qwen subagent .jsonl")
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

	t.Run("Finding 7 + 3: os.Root scrubs single-space, trailing-space, and backslash names while preserving empty parent dirs", func(t *testing.T) {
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
		for _, removed := range []string{" ", "opts.json ", `team\options.json`, "nested/cfg/sys.json"} {
			if _, err := os.Lstat(filepath.Join(workDir, removed)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %q to be removed, lstat err=%v", removed, err)
			}
		}
		if entries, err := os.ReadDir(nested); err != nil || len(entries) != 0 {
			t.Fatalf("expected %q to remain an empty directory (0 entries), err=%v entries=%d", nested, err, len(entries))
		}
		if raw, err := os.ReadFile(keepFile); err != nil || string(raw) != `{"keep":true}` {
			t.Fatalf("unrelated opts.json was harmed: err=%v raw=%q", err, string(raw))
		}
	})
}

func TestFix16RunnerWorkspaceConfigExclusionsScrubAndGuards(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_AUTH_TYPE",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL",
			"REALISM_BENCH_METRICS_URL",
			"REALISM_BENCH_VLLM_METRICS",
		} {
			t.Setenv(k, "")
		}
	}

	makeStarter := func(t *testing.T) (taskDir, starterDir string) {
		t.Helper()
		taskDir = t.TempDir()
		starterDir = filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const starter = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(`{"entry":"/index.html"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "lmark.json"), []byte(`{"entry":"/index.html"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return taskDir, starterDir
	}

	t.Run("Finding 1: persistent wildcard Git exclusions in alternate workspace-local home ignore runtime temp & lock variants but not oauth_creds.md", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./.qwen-ws")

		taskDir, starterDir := makeStarter(t)
		if err := os.MkdirAll(filepath.Join(starterDir, ".qwen-ws"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen-ws", "oauth_creds.md"), []byte("# docs\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			// Verify git check-ignore during the run on fixed caches AND later runtime temp/lock variants.
			for _, mustIgnore := range []string{
				".qwen-ws/oauth_creds.json",
				".qwen-ws/mcp-oauth-tokens.json",
				".qwen-ws/subscription_credentials.json",
				".qwen-ws/oauth_creds.json.a1b2c3d4e5f6.tmp",
				".qwen-ws/oauth_creds.json.tmp.4242.550e8400-e29b-41d4-a716-446655440000",
				".qwen-ws/oauth_creds.lock",
				".qwen-ws/oauth_creds.lock.stale.550e8400-e29b-41d4-a716-446655440000",
				".qwen-ws/subscription_credentials.json.lock",
			} {
				cmd := exec.Command("git", "check-ignore", "-q", "--no-index", mustIgnore)
				cmd.Dir = opts.WorkDir
				if err := cmd.Run(); err != nil {
					t.Errorf("git check-ignore %q failed (want exit 0): %v", mustIgnore, err)
				}
			}
			for _, mustNotIgnore := range []string{"oauth_creds.md", ".qwen-ws/oauth_creds.md"} {
				cmd := exec.Command("git", "check-ignore", "-q", "--no-index", mustNotIgnore)
				cmd.Dir = opts.WorkDir
				if err := cmd.Run(); err == nil {
					t.Errorf("git check-ignore %q exited 0, want exit 1 (must NOT be ignored)", mustNotIgnore)
				}
			}
			// Simulate runtime temp write + git add -A: secret must NOT enter Git objects!
			if err := os.WriteFile(filepath.Join(opts.WorkDir, ".qwen-ws", "oauth_creds.json.a1b2c3d4e5f6.tmp"), []byte("RUNTIME_TMP_SECRET_F1"), 0o600); err != nil {
				t.Fatal(err)
			}
			addCmd := exec.Command("git", "add", "-A")
			addCmd.Dir = opts.WorkDir
			_ = addCmd.Run()
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		workDir := filepath.Join(bundle.Dir, "workspace")
		if _, err := os.Stat(filepath.Join(workDir, ".qwen-ws", "oauth_creds.json.a1b2c3d4e5f6.tmp")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("runtime temp variant survived scrub: err=%v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(workDir, ".qwen-ws", "oauth_creds.md")); err != nil || string(raw) != "# docs\n" {
			t.Fatalf("oauth_creds.md harmed: err=%v raw=%q", err, string(raw))
		}
		catCmd := exec.Command("git", "cat-file", "--batch-all-objects", "--batch")
		catCmd.Dir = workDir
		catOut, cerr := catCmd.Output()
		if cerr != nil {
			t.Fatalf("git cat-file: %v", cerr)
		}
		if strings.Contains(string(catOut), "RUNTIME_TMP_SECRET_F1") {
			t.Fatal("git object store leaked runtime temp variant secret")
		}
	})

	t.Run("Finding 2: lexical QWEN_HOME and workspace-internal symlink scrub both link and target while escaping symlink refuses", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())

		// 2a: ./missing/../.qwen-profile
		taskDir, starterDir := makeStarter(t)
		if err := os.MkdirAll(filepath.Join(starterDir, ".qwen-profile"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen-profile", "settings.json"), []byte(`{"env":{"SECRET":"LEX_PROFILE_SECRET"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", "./missing/../.qwen-profile")

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(lexical QWEN_HOME): %v", err)
		}
		if _, err := os.Lstat(filepath.Join(bundle.Dir, "workspace", ".qwen-profile", "settings.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf(".qwen-profile/settings.json survived scrub: err=%v", err)
		}

		// 2b: runtime-created .qwen-link -> real-profile where real-profile/oauth_creds.json was
		// ALREADY committed in HEAD must REFUSE PUBLICATION on BOTH normal and agent-error paths;
		// pre-existing .qwen-link -> real-profile (excluded pre-Git) and runtime-written creds
		// (never in Git) publish cleanly with 0 Git occurrences!
		taskDir2, starterDir2 := makeStarter(t)
		if err := os.MkdirAll(filepath.Join(starterDir2, "real-profile"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir2, "real-profile", "oauth_creds.json"), []byte(`{"tok":"LINK_TARGET_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", "./.qwen-link")
		for _, agentFailed := range []bool{false, true} {
			stRefuse, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				if err := os.Symlink("real-profile", filepath.Join(opts.WorkDir, ".qwen-link")); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				if agentFailed {
					return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.1}, errors.New("agent failed")
				}
				return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
			}
			_, err = Execute(context.Background(), stRefuse, RunRequest{
				Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir2, StarterDir: "starter", Prompt: "build"},
				User:        "tester",
				Harness:     "qwen",
				Model:       "test-model",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if err == nil || !strings.Contains(err.Error(), "present in git") {
				t.Fatalf("Execute(runtime .qwen-link over committed creds, agentFailed=%v) err = %v, want git cleanliness refusal", agentFailed, err)
			}
			runsRefuse, rerr := stRefuse.List("r-rain-window")
			if rerr != nil || len(runsRefuse) != 0 {
				t.Fatalf("expected 0 published runs when runtime symlink overlaps HEAD (agentFailed=%v), got %d (err=%v)", agentFailed, len(runsRefuse), rerr)
			}
		}

		// Runtime-created .qwen-link -> real-profile where oauth_creds.json is created DURING run (0 in Git) publishes cleanly.
		taskDir2Clean, _ := makeStarter(t)
		stCleanLink, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			if err := os.MkdirAll(filepath.Join(opts.WorkDir, "real-profile"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(opts.WorkDir, "real-profile", "oauth_creds.json"), []byte(`{"tok":"RUNTIME_ONLY_SECRET"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real-profile", filepath.Join(opts.WorkDir, ".qwen-link")); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		bundle2, err := Execute(context.Background(), stCleanLink, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir2Clean, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(clean runtime internal symlink): %v", err)
		}
		for _, gone := range []string{".qwen-link", "real-profile/oauth_creds.json"} {
			if _, err := os.Lstat(filepath.Join(bundle2.Dir, "workspace", gone)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %q removed after internal symlink scrub, lstat err=%v", gone, err)
			}
		}

		// Pre-existing .qwen-link -> real-profile BEFORE initGitRepoWithHomes excludes real-profile/oauth_creds.json pre-Git (0 Git occurrences).
		preWS := t.TempDir()
		if err := os.MkdirAll(filepath.Join(preWS, "real-profile"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(preWS, "real-profile", "oauth_creds.json"), []byte(`{"tok":"PRE_GIT_EXCLUDED"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real-profile", filepath.Join(preWS, ".qwen-link")); err != nil {
			t.Fatal(err)
		}
		preRoot, err := os.OpenRoot(preWS)
		if err != nil {
			t.Fatal(err)
		}
		defer preRoot.Close()
		preDisc, err := harness.DiscoverAndPinWorkspaceLocalQwenConfigInRoot(preRoot, preWS)
		if err != nil {
			t.Fatalf("pre-Git Discover: %v", err)
		}
		defer preDisc.Close()
		if err := initGitRepoWithHomes(preWS, preDisc.HomeRelDirs, preDisc.RelPaths); err != nil {
			t.Fatalf("initGitRepoWithHomes(pre-existing link): %v", err)
		}
		if _, err := scrubWorkspaceRuntimeConfigInRoot(preRoot, preDisc.RelPaths, preDisc.HomeRelDirs, preDisc.HomeRoots); err != nil {
			t.Fatalf("scrub(pre-existing link): %v", err)
		}
		if err := verifyNoSensitivePathsInGit(preWS, preDisc.RelPaths, preDisc.HomeRelDirs); err != nil {
			t.Fatalf("verifyNoSensitivePathsInGit(pre-existing link): %v", err)
		}

		// 2c: escaping symlink .qwen-escape -> externalDir must refuse publication and leave external untouched.
		extDir := t.TempDir()
		extSecret := filepath.Join(extDir, "oauth_creds.json")
		if err := os.WriteFile(extSecret, []byte(`{"keep":"EXTERNAL_KEEP"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		st3, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", "./.qwen-escape")
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			if err := os.Symlink(extDir, filepath.Join(opts.WorkDir, ".qwen-escape")); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		if _, err := Execute(context.Background(), st3, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir2, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}); err == nil {
			t.Fatal("Execute(escaping .qwen-escape symlink) = nil error, want refusal error")
		}
		runs3, err := st3.List("r-rain-window")
		if err != nil || len(runs3) != 0 {
			t.Fatalf("expected 0 published runs on escaping symlink, got %d (err=%v)", len(runs3), err)
		}
		if raw, err := os.ReadFile(extSecret); err != nil || string(raw) != `{"keep":"EXTERNAL_KEEP"}` {
			t.Fatalf("external dir was modified: err=%v raw=%q", err, string(raw))
		}
	})

	t.Run("Finding 3: QWEN_HOME=. preserves oauth_creds.md while scrubbing cache and temp files, and refuses publication on leftover lock dirs", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", ".")

		taskDir, starterDir := makeStarter(t)
		if err := os.WriteFile(filepath.Join(starterDir, "oauth_creds.md"), []byte("# keep oauth docs\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "oauth_creds.json"), []byte(`{"tok":"ROOT_OAUTH_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			if err := os.WriteFile(filepath.Join(opts.WorkDir, "oauth_creds.json.a1b2c3d4e5f6.tmp"), []byte("ROOT_TMP_SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(QWEN_HOME=.): %v", err)
		}
		workDir := filepath.Join(bundle.Dir, "workspace")
		if raw, err := os.ReadFile(filepath.Join(workDir, "oauth_creds.md")); err != nil || string(raw) != "# keep oauth docs\n" {
			t.Fatalf("oauth_creds.md was NOT preserved: err=%v raw=%q", err, string(raw))
		}
		for _, gone := range []string{"oauth_creds.json", "oauth_creds.json.a1b2c3d4e5f6.tmp"} {
			if _, err := os.Lstat(filepath.Join(workDir, gone)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %q scrubbed under QWEN_HOME=., lstat err=%v", gone, err)
			}
		}

		// Both empty and non-empty leftover Qwen lock directories must fail closed without racy removal.
		for _, nonEmpty := range []bool{false, true} {
			lockWS := t.TempDir()
			lockDir := filepath.Join(lockWS, "subscription_credentials.json.lock")
			if err := os.MkdirAll(lockDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if nonEmpty {
				if err := os.WriteFile(filepath.Join(lockDir, "unexpected.txt"), []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := scrubWorkspaceRuntimeConfig(lockWS, []string{"subscription_credentials.json.lock"}); err == nil {
				t.Fatalf("scrubWorkspaceRuntimeConfig(nonEmpty=%v) = nil error, want fail-closed refusal", nonEmpty)
			}
			if st, serr := os.Lstat(lockDir); serr != nil || !st.IsDir() {
				t.Fatalf("leftover lock dir (nonEmpty=%v) was removed or altered: err=%v", nonEmpty, serr)
			}
			if nonEmpty {
				if _, err := os.Stat(filepath.Join(lockDir, "unexpected.txt")); err != nil {
					t.Fatalf("unexpected file inside non-empty lock dir was deleted: %v", err)
				}
			}
		}
	})

	t.Run("Finding 4: literal newline in workspace config path fails before Git init", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "line1\nline2.json")

		taskDir, _ := makeStarter(t)
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}); err == nil {
			t.Fatal("Execute(newline config path) = nil error, want refusal before Git init")
		}
		runs, err := st.List("r-rain-window")
		if err != nil || len(runs) != 0 {
			t.Fatalf("expected 0 published runs for newline path, got %d (err=%v)", len(runs), err)
		}

		directDir := t.TempDir()
		if err := initGitRepoWithHomes(directDir, nil, []string{"bad\nname.json"}); err == nil {
			t.Fatal("initGitRepoWithHomes(newline) = nil error, want refusal error")
		}
		if _, err := os.Stat(filepath.Join(directDir, ".git")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("initGitRepoWithHomes created .git despite newline refusal (stat err=%v)", err)
		}
	})

	t.Run("Finding 7: core scene file collisions rejected before Git init and before direct scrub", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		taskDir, _ := makeStarter(t)

		for _, coreRel := range []string{"./src/main.js", "./realism.json", "./lmark.json"} {
			t.Run(coreRel, func(t *testing.T) {
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", coreRel)
				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "test-model",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				}); err == nil {
					t.Fatalf("Execute(%s) = nil error, want core collision refusal", coreRel)
				}
				runs, err := st.List("r-rain-window")
				if err != nil || len(runs) != 0 {
					t.Fatalf("expected 0 published runs on core collision %s, got %d (err=%v)", coreRel, len(runs), err)
				}

				// Direct scrub must also refuse and leave the core file untouched.
				ws := t.TempDir()
				cleanCore := strings.TrimPrefix(coreRel, "./")
				target := filepath.Join(ws, filepath.FromSlash(cleanCore))
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte("CORE_CONTENT"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := scrubWorkspaceRuntimeConfig(ws, []string{cleanCore}); err == nil {
					t.Fatalf("scrubWorkspaceRuntimeConfig(%s) = nil error, want core collision refusal", cleanCore)
				}
				if raw, err := os.ReadFile(target); err != nil || string(raw) != "CORE_CONTENT" {
					t.Fatalf("core file %s was harmed during refused scrub: err=%v raw=%q", cleanCore, err, string(raw))
				}
			})
		}
	})

	t.Run("Finding 8: verifyWorkspaceIdentity detects workspace directory inode swap", func(t *testing.T) {
		parent := t.TempDir()
		ws := filepath.Join(parent, "workspace")
		if err := os.MkdirAll(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		root, info, err := openPinnedWorkspaceRoot(ws)
		if err != nil {
			t.Fatalf("openPinnedWorkspaceRoot: %v", err)
		}
		defer root.Close()
		if err := verifyWorkspaceIdentity(info, ws); err != nil {
			t.Fatalf("verifyWorkspaceIdentity(same dir): %v", err)
		}
		moved := filepath.Join(parent, "workspace-old")
		if err := os.Rename(ws, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := verifyWorkspaceIdentity(info, ws); err == nil {
			t.Fatal("verifyWorkspaceIdentity(swapped inode) = nil error, want identity-mismatch error")
		}
	})

	t.Run("Finding 9: unreadable .qwen-ws/.env inside listable .qwen-ws refuses publication", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses POSIX file permission checks")
		}
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./.qwen-ws")

		taskDir, _ := makeStarter(t)
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			alt := filepath.Join(opts.WorkDir, ".qwen-ws")
			if err := os.MkdirAll(alt, 0o700); err != nil {
				t.Fatal(err)
			}
			envFile := filepath.Join(alt, ".env")
			if err := os.WriteFile(envFile, []byte("SECRET=1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(envFile, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(envFile, 0o600) })
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}); err == nil {
			t.Fatal("Execute(unreadable .qwen-ws/.env) = nil error, want refusal error")
		}
		runs, err := st.List("r-rain-window")
		if err != nil || len(runs) != 0 {
			t.Fatalf("expected 0 published runs on unreadable .qwen-ws/.env, got %d (err=%v)", len(runs), err)
		}
	})
}

func TestFix17RunnerFindingsUnix(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
	}

	makeStarter := func(t *testing.T) (string, string) {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html><html></html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const untouched = true;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(`{"entry":"/index.html"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return taskDir, starterDir
	}

	t.Run("Finding 2: exact git check-ignore precision across .qwen/, .qwen-ws/, and root .", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			home   string
			prefix string
		}{
			{name: "default .qwen", home: ".qwen", prefix: ".qwen/"},
			{name: "alternate .qwen-ws", home: ".qwen-ws", prefix: ".qwen-ws/"},
			{name: "workspace root .", home: ".", prefix: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ws := t.TempDir()
				if err := initGitRepoWithHomes(ws, []string{tc.home}, nil); err != nil {
					t.Fatalf("initGitRepoWithHomes: %v", err)
				}
				notIgnored := []string{
					tc.prefix + "settings.json.notes.tmp",
					tc.prefix + "oauth_creds.json.tmp.notes",
					tc.prefix + "oauth_creds.lock.stale.notes",
					tc.prefix + "oauth_creds.md",
					tc.prefix + "notes.md",
					tc.prefix + "oauth_creds.json.tmp.1abc.12345678-1234-4123-8123-123456789abc",
				}
				for _, rel := range notIgnored {
					cmd := exec.Command("git", "check-ignore", "-q", rel)
					cmd.Dir = ws
					if err := cmd.Run(); err == nil {
						t.Fatalf("git check-ignore(%q) exited 0 (ignored), want exit 1 (NOT ignored)", rel)
					}
				}
				ignored := []string{
					tc.prefix + "settings.json.a1b2c3d4e5f6.tmp",
					tc.prefix + "oauth_creds.json.tmp.4242.12345678-1234-4123-8123-123456789abc",
					tc.prefix + "oauth_creds.lock.stale.12345678-1234-4123-8123-123456789abc",
					tc.prefix + "oauth_creds.lock",
					tc.prefix + "settings.json",
					tc.prefix + ".env",
				}
				for _, rel := range ignored {
					cmd := exec.Command("git", "check-ignore", "-q", rel)
					cmd.Dir = ws
					if err := cmd.Run(); err != nil {
						t.Fatalf("git check-ignore(%q) exited non-zero (%v), want exit 0 (ignored)", rel, err)
					}
				}
			})
		}
	})

	t.Run("Finding 7: QWEN_CODE_SYSTEM_SETTINGS_PATH=./src rejected before Git init and in direct scrub", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./src")

		taskDir, _ := makeStarter(t)
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			t.Fatal("runAgent should not execute when QWEN_CODE_SYSTEM_SETTINGS_PATH=./src collides with src/main.js")
			return hud.Result{}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}); err == nil {
			t.Fatal("Execute(QWEN_CODE_SYSTEM_SETTINGS_PATH=./src) = nil error, want refusal")
		}
		runs, err := st.List("r-rain-window")
		if err != nil || len(runs) != 0 {
			t.Fatalf("expected 0 published runs, got %d (err=%v)", len(runs), err)
		}

		// Direct initGitRepoWithHomes and scrubWorkspaceRuntimeConfig must also refuse "src".
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "src", "main.js"), []byte("CORE_SRC"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := initGitRepoWithHomes(ws, nil, []string{"src"}); err == nil {
			t.Fatal("initGitRepoWithHomes([src]) = nil error, want protected core refusal")
		}
		if _, err := os.Stat(filepath.Join(ws, ".git")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf(".git should not be created on refused core collision (err=%v)", err)
		}
		if err := scrubWorkspaceRuntimeConfig(ws, []string{"src"}); err == nil {
			t.Fatal("scrubWorkspaceRuntimeConfig([src]) = nil error, want protected core refusal")
		}
		if raw, err := os.ReadFile(filepath.Join(ws, "src", "main.js")); err != nil || string(raw) != "CORE_SRC" {
			t.Fatalf("src/main.js harmed during refused scrub: err=%v raw=%q", err, string(raw))
		}
	})

	t.Run("Finding 11: partial CopyStarter failure removes staging run directory cleanly", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses POSIX file permission checks")
		}
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())

		taskDir, starterDir := makeStarter(t)
		// Put a sensitive .qwen/settings.json copied BEFORE an unreadable zz_unreadable.txt.
		if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(`{"env":{"API_KEY":"STAGING_SECRET"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		unreadable := filepath.Join(starterDir, "zz_unreadable.txt")
		if err := os.WriteFile(unreadable, []byte("blocked"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

		storeRoot := t.TempDir()
		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}); err == nil {
			t.Fatal("Execute(partial CopyStarter failure) = nil error, want error")
		}
		stagingTaskDir := filepath.Join(storeRoot, ".staging", "r-rain-window")
		entries, err := os.ReadDir(stagingTaskDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadDir(%s): %v", stagingTaskDir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("partial staging runDir was left behind after CopyStarter failure: %v", entries)
		}
	})
}

func TestFix18RunnerAllFindingsUnix(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL", "QWEN_MODEL",
			"GEMINI_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
		} {
			t.Setenv(k, "")
		}
	}

	makeStarter := func(t *testing.T) (string, string) {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const scene = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "lmark.json"), []byte(`{"id":"r-rain-window"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return taskDir, starterDir
	}

	t.Run("Finding 1: literal trailing-space QWEN_RUNTIME_DIR preserves Child 1 direct 60 tokens", func(t *testing.T) {
		clearEnv(t)
		parent := t.TempDir()
		runtimeDir := filepath.Join(parent, "runtime ")
		workDir1 := filepath.Join(parent, "ws-child1")
		workDir2 := filepath.Join(parent, "ws-child2")
		if err := os.MkdirAll(workDir1, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(workDir2, 0o755); err != nil {
			t.Fatal(err)
		}
		chatsDir1 := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir1), "chats")
		if err := os.MkdirAll(chatsDir1, 0o755); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		sessionLine := `{"type":"assistant","cwd":"` + workDir1 + `","usageMetadata":{"promptTokenCount":40,"candidatesTokenCount":20,"totalTokenCount":60}}` + "\n"
		if err := os.WriteFile(filepath.Join(chatsDir1, "chat1.jsonl"), []byte(sessionLine), 0o600); err != nil {
			t.Fatal(err)
		}

		opts1 := TelemetryOpts{Harness: "qwen", WorkDir: workDir1, QwenRuntimeDir: runtimeDir}
		u1, dm1 := collectUsageWithDirectMeta(opts1, now.Add(-time.Second), now.Add(time.Second), true, vllmSnapshot{}, vllmSnapshot{}, nil)
		if u1 == nil || u1.TotalTokens != 60 || dm1.directTotalTokens != 60 {
			t.Fatalf("Child 1 with literal runtimeDir %q got usage=%+v direct=%+v, want total=60 direct=60", runtimeDir, u1, dm1)
		}
		opts2 := TelemetryOpts{Harness: "qwen", WorkDir: workDir2, QwenRuntimeDir: runtimeDir}
		u2, dm2 := collectUsageWithDirectMeta(opts2, now.Add(-time.Second), now.Add(time.Second), true, vllmSnapshot{}, vllmSnapshot{}, nil)
		if (u2 != nil && u2.TotalTokens != 0) || dm2.directTotalTokens != 0 {
			t.Fatalf("Child 2 without session got usage=%+v direct=%+v, want 0", u2, dm2)
		}
		// With suite total = 100 and Child 1 direct = 60, Child 2 residual = 100 - 60 = 40 (NOT 50/50!).
		suiteTotal := int64(100)
		child1Final := dm1.directTotalTokens
		child2Final := suiteTotal - child1Final
		if child1Final != 60 || child2Final != 40 {
			t.Fatalf("two-child allocation = %d/%d, want 60/40", child1Final, child2Final)
		}
	})

	t.Run("Finding 2: workspace-root QWEN_HOME=. preserves non-UUIDv4/non-canonical-PID scratch notes and scrubs real Qwen files", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", ".")

		taskDir, starterDir := makeStarter(t)
		scratchFiles := map[string]string{
			"oauth_creds.lock.stale.00000000-0000-0000-0000-000000000000":           "NIL_UUID_SCRATCH",
			"oauth_creds.json.tmp.01234.12345678-1234-4123-8123-123456789abc":       "ZERO_PADDED_PID_SCRATCH",
			"oauth_creds.json.tmp.12345678901.12345678-1234-4123-8123-123456789abc": "ELEVEN_DIGIT_PID_SCRATCH",
			"oauth_creds.md": "MARKDOWN_SCRATCH",
		}
		realQwenFiles := []string{
			"oauth_creds.json.tmp.4242.12345678-1234-4123-8123-123456789abc",
			"oauth_creds.lock.stale.12345678-1234-4123-8123-123456789abc",
			"settings.json.a1b2c3d4e5f6.tmp",
		}
		for name, content := range scratchFiles {
			if err := os.WriteFile(filepath.Join(starterDir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			for _, name := range realQwenFiles {
				if err := os.WriteFile(filepath.Join(opts.WorkDir, name), []byte("SECRET_TMP"), 0o600); err != nil {
					return hud.Result{}, err
				}
			}
			// Verify git check-ignore agrees 100% identically with IsQwenSensitiveConfigFileName.
			for name := range scratchFiles {
				cmd := exec.Command("git", "check-ignore", "-q", "--no-index", name)
				cmd.Dir = opts.WorkDir
				if err := cmd.Run(); err == nil {
					t.Errorf("git check-ignore unexpectedly matched scratch file %q", name)
				}
			}
			for _, name := range realQwenFiles {
				cmd := exec.Command("git", "check-ignore", "-q", "--no-index", name)
				cmd.Dir = opts.WorkDir
				if err := cmd.Run(); err != nil {
					t.Errorf("git check-ignore failed to match real Qwen file %q: %v", name, err)
				}
			}
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(QWEN_HOME=.): %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")
		for name, want := range scratchFiles {
			got, rerr := os.ReadFile(filepath.Join(pubWS, name))
			if rerr != nil || string(got) != want {
				t.Fatalf("scratch file %q after publish = (%q, %v), want (%q, nil)", name, string(got), rerr, want)
			}
		}
		for _, name := range realQwenFiles {
			if _, serr := os.Lstat(filepath.Join(pubWS, name)); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("real Qwen file %q was not scrubbed from published workspace (err=%v)", name, serr)
			}
		}
	})

	t.Run("Finding 4: Git verifier refuses historical commit, reflog-only reset commit, and standalone dangling tree", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./real-profile")

		runGit := func(t *testing.T, dir string, args ...string) string {
			t.Helper()
			c := exec.Command("git", args...)
			c.Dir = dir
			out, err := c.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
			return strings.TrimSpace(string(out))
		}

		// Unit check 1: older commit retains sensitive file after `git rm && git commit` (index & HEAD clean).
		wsHist := t.TempDir()
		if err := initGitRepoWithHomes(wsHist, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsHist, "real-profile"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsHist, "real-profile", "oauth_creds.json"), []byte(`{"token":"HIST_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, wsHist, "add", "-f", "real-profile/oauth_creds.json")
		runGit(t, wsHist, "commit", "-m", "leak")
		runGit(t, wsHist, "rm", "-f", "real-profile/oauth_creds.json")
		runGit(t, wsHist, "commit", "-m", "rm")
		if err := verifyNoSensitivePathsInGit(wsHist, []string{"real-profile/oauth_creds.json"}, []string{"real-profile"}); err == nil {
			t.Fatal("verifyNoSensitivePathsInGit(historical commit) = nil error, want refusal")
		}

		// Unit check 2: `git reset --hard HEAD~1` leaves commit ONLY in reflog & .git/objects/ (index, HEAD, rev-list --all ALL clean).
		wsReflog := t.TempDir()
		if err := initGitRepoWithHomes(wsReflog, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsReflog, "real-profile"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsReflog, "real-profile", "oauth_creds.json"), []byte(`{"token":"REFLOG_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, wsReflog, "add", "-f", "real-profile/oauth_creds.json")
		runGit(t, wsReflog, "commit", "-m", "leak")
		runGit(t, wsReflog, "reset", "--hard", "HEAD~1")
		if err := verifyNoSensitivePathsInGit(wsReflog, []string{"real-profile/oauth_creds.json"}, []string{"real-profile"}); err == nil {
			t.Fatal("verifyNoSensitivePathsInGit(reflog-only commit) = nil error, want refusal")
		}

		// Unit check 3: standalone dangling tree from `git write-tree` + `git reset`.
		wsTree := t.TempDir()
		if err := initGitRepoWithHomes(wsTree, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsTree, "real-profile"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsTree, "real-profile", "oauth_creds.json"), []byte(`{"token":"TREE_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, wsTree, "add", "-f", "real-profile/oauth_creds.json")
		_ = runGit(t, wsTree, "write-tree")
		runGit(t, wsTree, "reset")
		if err := verifyNoSensitivePathsInGit(wsTree, []string{"real-profile/oauth_creds.json"}, []string{"real-profile"}); err == nil {
			t.Fatal("verifyNoSensitivePathsInGit(standalone dangling tree) = nil error, want refusal")
		}

		// Control: ordinary non-home sub/settings.json committed with QWEN_HOME=. must NOT false-positive.
		wsCtrl := t.TempDir()
		if err := os.MkdirAll(filepath.Join(wsCtrl, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsCtrl, "sub", "settings.json"), []byte(`{"ok":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := initGitRepoWithHomes(wsCtrl, []string{"."}, nil); err != nil {
			t.Fatal(err)
		}
		if err := verifyNoSensitivePathsInGit(wsCtrl, nil, []string{"."}); err != nil {
			t.Fatalf("verifyNoSensitivePathsInGit false-positived on ordinary sub/settings.json: %v", err)
		}

		// End-to-end Execute check: commit + git reset --hard HEAD~1 refused on BOTH normal and agent-error outcomes!
		taskDir, _ := makeStarter(t)
		for _, agentFailed := range []bool{false, true} {
			orig := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				if err := os.MkdirAll(filepath.Join(opts.WorkDir, "real-profile"), 0o755); err != nil {
					return hud.Result{}, err
				}
				if err := os.WriteFile(filepath.Join(opts.WorkDir, "real-profile", "oauth_creds.json"), []byte(`{"token":"RESET_SECRET"}`), 0o600); err != nil {
					return hud.Result{}, err
				}
				runGit(t, opts.WorkDir, "add", "-f", "real-profile/oauth_creds.json")
				runGit(t, opts.WorkDir, "commit", "-m", "leak")
				runGit(t, opts.WorkDir, "reset", "--hard", "HEAD~1")
				now := time.Now()
				if agentFailed {
					return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.1}, errors.New("agent exited 1")
				}
				return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
			}
			t.Cleanup(func() { runAgent = orig })

			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			_, execErr := Execute(context.Background(), st, RunRequest{
				Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
				User:        "tester",
				Harness:     "qwen",
				Model:       "test-model",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if execErr == nil || !strings.Contains(execErr.Error(), "git commit") {
				t.Fatalf("Execute(reset --hard reflog leak, agentFailed=%v) err = %v, want git commit refusal", agentFailed, execErr)
			}
			runs, err := st.List("r-rain-window")
			if err != nil || len(runs) != 0 {
				t.Fatalf("expected 0 published runs on reflog leak (agentFailed=%v), got %d (err=%v)", agentFailed, len(runs), err)
			}
		}
	})

	t.Run("Finding 5: retargeting effective home from homeA to homeB still scrubs former homeA temp on both outcomes", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())

		// Direct pinned-root check with .qwen-link -> homeA retargeted to homeB mid-run.
		{
			t.Setenv("QWEN_HOME", "./.qwen-link")
			ws := t.TempDir()
			if err := os.MkdirAll(filepath.Join(ws, "homeA"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(ws, "homeB"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws, "homeA", "keep.txt"), []byte("KEEP_A"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("homeA", filepath.Join(ws, ".qwen-link")); err != nil {
				t.Fatal(err)
			}
			wsRoot, err := os.OpenRoot(ws)
			if err != nil {
				t.Fatal(err)
			}
			defer wsRoot.Close()

			preDisc, err := harness.DiscoverAndPinWorkspaceLocalQwenConfigInRoot(wsRoot, ws)
			if err != nil {
				t.Fatalf("pre DiscoverAndPinWorkspaceLocalQwenConfigInRoot: %v", err)
			}
			defer preDisc.Close()
			tempRel := "homeA/oauth_creds.json.a1b2c3d4e5f6.tmp"
			if err := os.WriteFile(filepath.Join(ws, tempRel), []byte(`{"token":"RETARGET_TMP"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(ws, ".qwen-link")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("homeB", filepath.Join(ws, ".qwen-link")); err != nil {
				t.Fatal(err)
			}
			postDisc, err := harness.DiscoverWorkspaceLocalQwenConfigInRoot(wsRoot, ws)
			if err != nil {
				t.Fatalf("post DiscoverWorkspaceLocalQwenConfigInRoot: %v", err)
			}
			allRel := mergeWorkspaceRelPaths(preDisc.RelPaths, postDisc.RelPaths)
			allHomes := mergeWorkspaceHomeRelDirs(preDisc.HomeRelDirs, postDisc.HomeRelDirs)
			scrubbed, err := scrubWorkspaceRuntimeConfigInRoot(wsRoot, allRel, allHomes, preDisc.HomeRoots)
			if err != nil {
				t.Fatalf("scrubWorkspaceRuntimeConfigInRoot: %v", err)
			}
			if _, serr := os.Lstat(filepath.Join(ws, tempRel)); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("retargeted former homeA temp %q survived scrub (err=%v)", tempRel, serr)
			}
			foundScrubbed := false
			for _, p := range scrubbed {
				if p == tempRel {
					foundScrubbed = true
				}
			}
			if !foundScrubbed {
				t.Fatalf("scrubbed paths %v missing %q", scrubbed, tempRel)
			}
			t.Setenv("QWEN_HOME", "")
			_ = os.Unsetenv("QWEN_HOME")
		}

		// End-to-end Execute on BOTH normal and agent-error outcomes: HOME/.qwen/.env sets
		// QWEN_HOME=./homeA at pre-run; during the run the agent writes a temp in homeA and
		// retargets HOME/.qwen/.env to QWEN_HOME=./.qwen-link -> homeB so post-run discovery
		// only sees homeB.
		for _, agentFailed := range []bool{false, true} {
			fakeHome := t.TempDir()
			t.Setenv("HOME", fakeHome)
			_ = os.Unsetenv("QWEN_HOME")
			if err := os.MkdirAll(filepath.Join(fakeHome, ".qwen"), 0o755); err != nil {
				t.Fatal(err)
			}
			homeEnvFile := filepath.Join(fakeHome, ".qwen", ".env")
			if err := os.WriteFile(homeEnvFile, []byte("QWEN_HOME=./homeA\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			taskDir, starterDir := makeStarter(t)
			if err := os.MkdirAll(filepath.Join(starterDir, "homeA"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(starterDir, "homeB"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "homeA", "keep.txt"), []byte("KEEP_A"), 0o644); err != nil {
				t.Fatal(err)
			}

			tempRel := "homeA/oauth_creds.json.a1b2c3d4e5f6.tmp"
			orig := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				if err := os.WriteFile(filepath.Join(opts.WorkDir, tempRel), []byte(`{"token":"FORMER_HOME_TMP"}`), 0o600); err != nil {
					return hud.Result{}, err
				}
				if err := os.Symlink("homeB", filepath.Join(opts.WorkDir, ".qwen-link")); err != nil {
					return hud.Result{}, err
				}
				if err := os.WriteFile(homeEnvFile, []byte("QWEN_HOME=./.qwen-link\n"), 0o600); err != nil {
					return hud.Result{}, err
				}
				now := time.Now()
				if agentFailed {
					return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.1}, errors.New("agent failed")
				}
				return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
			}
			t.Cleanup(func() { runAgent = orig })

			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bundle, execErr := Execute(context.Background(), st, RunRequest{
				Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
				User:        "tester",
				Harness:     "qwen",
				Model:       "test-model",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if agentFailed {
				if execErr == nil {
					t.Fatal("expected agent error")
				}
				runs, lerr := st.List("r-rain-window")
				if lerr != nil || len(runs) != 1 {
					t.Fatalf("expected 1 published run on agent error, got %d (err=%v, execErr=%v)", len(runs), lerr, execErr)
				}
				bundle = runs[0]
			} else if execErr != nil {
				t.Fatalf("Execute(retarget home, agentFailed=false): %v", execErr)
			}

			pubWS := filepath.Join(bundle.Dir, "workspace")
			if _, serr := os.Lstat(filepath.Join(pubWS, tempRel)); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("former home temp %q survived publication (agentFailed=%v, err=%v)", tempRel, agentFailed, serr)
			}
			if raw, rerr := os.ReadFile(filepath.Join(pubWS, "homeA", "keep.txt")); rerr != nil || string(raw) != "KEEP_A" {
				t.Fatalf("non-sensitive homeA/keep.txt harmed (agentFailed=%v): err=%v raw=%q", agentFailed, rerr, string(raw))
			}
			manifestRaw, merr := os.ReadFile(filepath.Join(bundle.Dir, runstore.StarterExcludedFile))
			if merr != nil {
				t.Fatalf("read starter_excluded.json: %v", merr)
			}
			hashes, perr := runstore.ParseStarterExcludedHashes(manifestRaw)
			if perr != nil {
				t.Fatalf("ParseStarterExcludedHashes: %v", perr)
			}
			if !hashes[runstore.HashStarterExcludedRelPath(tempRel)] {
				t.Fatalf("starter_excluded.json missing hash for former-home scrubbed temp %q", tempRel)
			}
		}

		// Former homeA replaced with escaping symlink after effective home switches to homeB must fail closed.
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		if err := os.MkdirAll(filepath.Join(fakeHome, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		homeEnvFile := filepath.Join(fakeHome, ".qwen", ".env")
		if err := os.WriteFile(homeEnvFile, []byte("QWEN_HOME=./homeA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		taskDir, starterDir := makeStarter(t)
		if err := os.MkdirAll(filepath.Join(starterDir, "homeA"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(starterDir, "homeB"), 0o755); err != nil {
			t.Fatal(err)
		}
		extTarget := t.TempDir()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			if err := os.WriteFile(homeEnvFile, []byte("QWEN_HOME=./homeB\n"), 0o600); err != nil {
				return hud.Result{}, err
			}
			if err := os.RemoveAll(filepath.Join(opts.WorkDir, "homeA")); err != nil {
				return hud.Result{}, err
			}
			if err := os.Symlink(extTarget, filepath.Join(opts.WorkDir, "homeA")); err != nil {
				return hud.Result{}, err
			}
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}); err == nil {
			t.Fatal("Execute(former homeA replaced by escaping symlink) = nil error, want refusal")
		}
		runs, err := st.List("r-rain-window")
		if err != nil || len(runs) != 0 {
			t.Fatalf("expected 0 published runs when former home became symlink, got %d (err=%v)", len(runs), err)
		}
	})

	t.Run("Finding 6: case-insensitive core overrides and inode-aliased core files are refused", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		taskDir, _ := makeStarter(t)

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			t.Fatal("runAgent should not execute on case-insensitive protected core collision")
			return hud.Result{}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		for _, override := range []string{"./SRC/MAIN.JS", "./Realism.json", "./SRC"} {
			t.Run(override, func(t *testing.T) {
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", override)
				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "test-model",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				}); err == nil {
					t.Fatalf("Execute(%s) = nil error, want protected core refusal", override)
				}
				runs, err := st.List("r-rain-window")
				if err != nil || len(runs) != 0 {
					t.Fatalf("expected 0 published runs for %s, got %d (err=%v)", override, len(runs), err)
				}

				// Direct scrub must also refuse alternate-case spelling.
				ws := t.TempDir()
				if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(ws, "src", "main.js"), []byte("CORE_MAIN"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(ws, "realism.json"), []byte(`{"core":true}`), 0o644); err != nil {
					t.Fatal(err)
				}
				cleanRel := strings.TrimPrefix(override, "./")
				if err := scrubWorkspaceRuntimeConfig(ws, []string{cleanRel}); err == nil {
					t.Fatalf("scrubWorkspaceRuntimeConfig(%s) = nil error, want refusal", cleanRel)
				}
				if err := initGitRepoWithHomes(ws, nil, []string{cleanRel}); err == nil {
					t.Fatalf("initGitRepoWithHomes(%s) = nil error, want refusal", cleanRel)
				}
				if _, serr := os.Stat(filepath.Join(ws, ".git")); !errors.Is(serr, os.ErrNotExist) {
					t.Fatalf(".git should not be created for refused %s (err=%v)", cleanRel, serr)
				}
			})
		}

		// Inode-based core protection: hardlink alias of src/main.js must be refused by os.SameFile.
		wsAlias := t.TempDir()
		if err := os.MkdirAll(filepath.Join(wsAlias, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		mainJS := filepath.Join(wsAlias, "src", "main.js")
		if err := os.WriteFile(mainJS, []byte("CORE_INODE"), 0o644); err != nil {
			t.Fatal(err)
		}
		aliasPath := filepath.Join(wsAlias, "alias-core.json")
		if err := os.Link(mainJS, aliasPath); err != nil {
			t.Fatal(err)
		}
		if err := scrubWorkspaceRuntimeConfig(wsAlias, []string{"alias-core.json"}); err == nil {
			t.Fatal("scrubWorkspaceRuntimeConfig(hardlink alias of src/main.js) = nil error, want os.SameFile core refusal")
		}
		if raw, err := os.ReadFile(mainJS); err != nil || string(raw) != "CORE_INODE" {
			t.Fatalf("src/main.js damaged: err=%v raw=%q", err, string(raw))
		}
		if raw, err := os.ReadFile(aliasPath); err != nil || string(raw) != "CORE_INODE" {
			t.Fatalf("hardlink alias was removed despite core inode refusal: err=%v raw=%q", err, string(raw))
		}
	})
}

func TestFix19Final6AstraRunnerFindings(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_AUTH_TYPE", "OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL",
			"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "GEMINI_API_KEY",
			"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_GLOBAL",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeStarter := func(t *testing.T) (string, string) {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const starter = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(`{"id":"r-rain-window"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return taskDir, starterDir
	}

	t.Run("Finding 1: wsPathLocalAbsent literal override catches intervening Git commit+removal of absent parent", func(t *testing.T) {
		for _, agentFailed := range []bool{false, true} {
			t.Run(map[bool]string{false: "agent_ok", true: "agent_err"}[agentFailed], func(t *testing.T) {
				clearEnv(t)
				t.Setenv("HOME", t.TempDir())
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "config/team.json")

				taskDir, _ := makeStarter(t)
				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					cfgDir := filepath.Join(opts.WorkDir, "config")
					if err := os.MkdirAll(cfgDir, 0o755); err != nil {
						return hud.Result{}, err
					}
					if err := os.WriteFile(filepath.Join(cfgDir, "team.json"), []byte(`{"apiKey":"LEAK_TEAM_JSON"}`), 0o600); err != nil {
						return hud.Result{}, err
					}
					for _, args := range [][]string{
						{"add", "-f", "config/team.json"},
						{"commit", "-q", "-m", "leak absent parent override"},
						{"rm", "-q", "config/team.json"},
						{"commit", "-q", "-m", "remove team.json"},
					} {
						cmd := exec.Command("git", args...)
						cmd.Dir = opts.WorkDir
						if out, err := cmd.CombinedOutput(); err != nil {
							return hud.Result{}, errors.New(string(out))
						}
					}
					_ = os.RemoveAll(cfgDir)
					now := time.Now()
					if agentFailed {
						return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.1}, errors.New("agent failed")
					}
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				_, execErr := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "test-model",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if execErr == nil {
					t.Fatal("Execute(intervening commit+removal of absent-parent config/team.json) = nil error, want refusal")
				}
				runs, err := st.List("r-rain-window")
				if err != nil || len(runs) != 0 {
					t.Fatalf("expected 0 published runs (agentFailed=%v), got %d (err=%v)", agentFailed, len(runs), err)
				}
			})
		}
	})

	t.Run("Finding 2: Git replace refs hiding sensitive tree are refused by verifier and Execute", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())

		// Direct verifier check.
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "src", "main.js"), []byte("export {};\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := initGitRepoWithHomes(ws, nil, nil); err != nil {
			t.Fatal(err)
		}
		gitRun := func(dir string, args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, string(out))
			}
			return strings.TrimSpace(string(out))
		}
		cleanTree := gitRun(ws, "rev-parse", "HEAD^{tree}")
		if err := os.MkdirAll(filepath.Join(ws, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".qwen", "oauth_creds.json"), []byte(`{"token":"REPLACE_HIDDEN"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		gitRun(ws, "add", "-f", ".qwen/oauth_creds.json")
		gitRun(ws, "commit", "-q", "-m", "add secret")
		secretTree := gitRun(ws, "rev-parse", "HEAD^{tree}")
		gitRun(ws, "rm", "-q", ".qwen/oauth_creds.json")
		gitRun(ws, "commit", "-q", "-m", "remove secret")
		gitRun(ws, "replace", secretTree, cleanTree)

		if err := verifyNoSensitivePathsInGit(ws, []string{".qwen/oauth_creds.json"}, []string{".qwen"}); err == nil {
			t.Fatal("verifyNoSensitivePathsInGit(with git replace hiding secret tree) = nil error, want refusal")
		}

		// End-to-end Execute check.
		taskDir, _ := makeStarter(t)
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			cTree := gitRun(opts.WorkDir, "rev-parse", "HEAD^{tree}")
			if err := os.MkdirAll(filepath.Join(opts.WorkDir, ".qwen"), 0o755); err != nil {
				return hud.Result{}, err
			}
			if err := os.WriteFile(filepath.Join(opts.WorkDir, ".qwen", "oauth_creds.json"), []byte(`{"token":"REPLACE_EXEC"}`), 0o600); err != nil {
				return hud.Result{}, err
			}
			gitRun(opts.WorkDir, "add", "-f", ".qwen/oauth_creds.json")
			gitRun(opts.WorkDir, "commit", "-q", "-m", "secret commit")
			sTree := gitRun(opts.WorkDir, "rev-parse", "HEAD^{tree}")
			gitRun(opts.WorkDir, "rm", "-q", ".qwen/oauth_creds.json")
			gitRun(opts.WorkDir, "commit", "-q", "-m", "rm secret")
			gitRun(opts.WorkDir, "replace", sTree, cTree)
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}); err == nil {
			t.Fatal("Execute(git replace hiding secret tree) = nil error, want refusal")
		}
		runs, err := st.List("r-rain-window")
		if err != nil || len(runs) != 0 {
			t.Fatalf("expected 0 published runs for git replace attack, got %d (err=%v)", len(runs), err)
		}
	})

	t.Run("Finding 3: pre-launch physical home rename or decoy swap refuses publication on both outcomes", func(t *testing.T) {
		for _, mode := range []string{"rename_only", "rename_and_decoy_mkdir"} {
			for _, agentFailed := range []bool{false, true} {
				name := mode + "_" + map[bool]string{false: "agent_ok", true: "agent_err"}[agentFailed]
				t.Run(name, func(t *testing.T) {
					clearEnv(t)
					t.Setenv("HOME", t.TempDir())
					t.Setenv("QWEN_HOME", "./homeA")

					taskDir, starterDir := makeStarter(t)
					if err := os.MkdirAll(filepath.Join(starterDir, "homeA"), 0o755); err != nil {
						t.Fatal(err)
					}

					orig := runAgent
					runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
						homeA := filepath.Join(opts.WorkDir, "homeA")
						if err := os.WriteFile(filepath.Join(homeA, "oauth_creds.json.a1b2c3d4e5f6.tmp"), []byte(`{"token":"RENAMED_HOME_TMP"}`), 0o600); err != nil {
							return hud.Result{}, err
						}
						if err := os.Rename(homeA, filepath.Join(opts.WorkDir, "homeA-moved")); err != nil {
							return hud.Result{}, err
						}
						if mode == "rename_and_decoy_mkdir" {
							if err := os.MkdirAll(homeA, 0o755); err != nil {
								return hud.Result{}, err
							}
						}
						now := time.Now()
						if agentFailed {
							return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.1}, errors.New("agent failed")
						}
						return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
					}
					t.Cleanup(func() { runAgent = orig })

					st, err := runstore.Open(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					_, execErr := Execute(context.Background(), st, RunRequest{
						Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
						User:        "tester",
						Harness:     "qwen",
						Model:       "test-model",
						Headless:    true,
						DisableHUD:  true,
						SkipPower:   true,
						SkipMetrics: true,
					})
					if execErr == nil {
						t.Fatalf("Execute(%s) = nil error, want home identity mismatch refusal", name)
					}
					runs, err := st.List("r-rain-window")
					if err != nil || len(runs) != 0 {
						t.Fatalf("expected 0 published runs for %s, got %d (err=%v)", name, len(runs), err)
					}
				})
			}
		}
	})

	t.Run("Finding 5: core.ignoreCase=false enforced across Git excludes, staging, check-ignore, and change detection", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		globalCfg := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(globalCfg, []byte("[core]\n\tignoreCase = true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "core.ignoreCase")
		t.Setenv("GIT_CONFIG_VALUE_0", "true")

		upperName := "oauth_creds.json.tmp.4242.12345678-1234-4123-8123-123456789ABC"
		lowerName := "oauth_creds.json.tmp.4242.12345678-1234-4123-8123-123456789abc"
		upperRel := ".qwen/" + upperName
		lowerRel := ".qwen/" + lowerName

		// 1. Direct initGitRepoWithHomes test under GIT_CONFIG_COUNT=1 core.ignoreCase=true.
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, upperRel), []byte("UPPER_KEEP"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, lowerRel), []byte("LOWER_SCRUB"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := initGitRepoWithHomes(ws, nil, nil); err != nil {
			t.Fatalf("initGitRepoWithHomes: %v", err)
		}

		// Repo-local core.ignoreCase must be explicitly false (overriding global gitconfig).
		cfgCmd := exec.Command("git", "config", "--local", "--get", "core.ignoreCase")
		cfgCmd.Dir = ws
		if out, err := cfgCmd.Output(); err != nil || strings.TrimSpace(string(out)) != "false" {
			t.Fatalf("local core.ignoreCase = %q (err=%v), want false", strings.TrimSpace(string(out)), err)
		}

		// With -c core.ignoreCase=false (and bare git check-ignore when GIT_CONFIG_COUNT is not overriding local config):
		// uppercase exits 1 (NOT ignored), lowercase exits 0 (ignored).
		chkUpper := exec.Command("git", "-c", "core.ignoreCase=false", "check-ignore", "-q", "--no-index", upperRel)
		chkUpper.Dir = ws
		if err := chkUpper.Run(); err == nil {
			t.Fatalf("expected uppercase scratch %q NOT ignored (exit 1), got exit 0", upperRel)
		}
		chkLower := exec.Command("git", "-c", "core.ignoreCase=false", "check-ignore", "-q", "--no-index", lowerRel)
		chkLower.Dir = ws
		if err := chkLower.Run(); err != nil {
			t.Fatalf("expected lowercase temp %q ignored (exit 0), got %v", lowerRel, err)
		}

		// Verify uppercase IS committed in initial HEAD and lowercase is NOT in HEAD.
		lsCmd := exec.Command("git", "-c", "core.ignoreCase=false", "ls-tree", "-r", "--name-only", "HEAD")
		lsCmd.Dir = ws
		lsOut, err := lsCmd.Output()
		if err != nil {
			t.Fatalf("git ls-tree HEAD: %v", err)
		}
		tracked := string(lsOut)
		if !strings.Contains(tracked, upperRel) {
			t.Fatalf("expected uppercase scratch %q committed in HEAD, got:\n%s", upperRel, tracked)
		}
		if strings.Contains(tracked, lowerRel) {
			t.Fatalf("lowercase Qwen temp %q must NOT be committed in HEAD, got:\n%s", lowerRel, tracked)
		}

		// 2. End-to-end Execute under core.ignoreCase=true: uppercase survives in HEAD and on disk; lowercase scrubbed.
		taskDir, starterDir := makeStarter(t)
		if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, upperRel), []byte("UPPER_KEEP_EXEC"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, lowerRel), []byte("LOWER_SCRUB_EXEC"), 0o600); err != nil {
			t.Fatal(err)
		}
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(core.ignoreCase=true): %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")
		if raw, rerr := os.ReadFile(filepath.Join(pubWS, upperRel)); rerr != nil || string(raw) != "UPPER_KEEP_EXEC" {
			t.Fatalf("uppercase scratch %q did not survive publication: err=%v raw=%q", upperRel, rerr, string(raw))
		}
		if _, serr := os.Lstat(filepath.Join(pubWS, lowerRel)); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("lowercase temp %q survived publication (err=%v)", lowerRel, serr)
		}
		lsExec := exec.Command("git", "-c", "core.ignoreCase=false", "ls-tree", "-r", "--name-only", "HEAD")
		lsExec.Dir = pubWS
		lsExecOut, err := lsExec.Output()
		if err != nil {
			t.Fatalf("git ls-tree pubWS HEAD: %v", err)
		}
		if !strings.Contains(string(lsExecOut), upperRel) {
			t.Fatalf("uppercase scratch %q missing from published HEAD:\n%s", upperRel, string(lsExecOut))
		}
		if HasWorkspaceChanges(pubWS) {
			t.Fatal("HasWorkspaceChanges(pubWS) = true on unmodified starter under core.ignoreCase=true, want false")
		}
	})

	t.Run("Finding 6: pre-Git pinned-root protected-core inode check rejects hardlinks BEFORE initGitRepo and agent launch", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			coreRel  string
			aliasRel string
		}{
			{name: "src_main_js", coreRel: "src/main.js", aliasRel: "cfg/alias.json"},
			{name: "realism_json", coreRel: "realism.json", aliasRel: "cfg/alias-realism.json"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Setenv("HOME", t.TempDir())
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./"+tc.aliasRel)

				// 1. Direct initGitRepoWithHomes must reject BEFORE creating .git.
				directWS := t.TempDir()
				if err := os.MkdirAll(filepath.Join(directWS, "src"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(directWS, "cfg"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(directWS, "src", "main.js"), []byte("CORE_MAIN"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(directWS, "realism.json"), []byte(`{"core":true}`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(filepath.Join(directWS, tc.coreRel), filepath.Join(directWS, tc.aliasRel)); err != nil {
					t.Fatal(err)
				}
				if err := initGitRepoWithHomes(directWS, nil, []string{tc.aliasRel}); err == nil {
					t.Fatalf("initGitRepoWithHomes(%s hardlink) = nil error, want refusal", tc.name)
				}
				if _, serr := os.Lstat(filepath.Join(directWS, ".git")); !errors.Is(serr, os.ErrNotExist) {
					t.Fatalf(".git must NOT be created for hardlink %s (err=%v)", tc.name, serr)
				}

				// 2. End-to-end Execute must reject BEFORE initGitRepo and BEFORE agent runs.
				taskDir, starterDir := makeStarter(t)
				if err := os.MkdirAll(filepath.Join(starterDir, "cfg"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(filepath.Join(starterDir, tc.coreRel), filepath.Join(starterDir, tc.aliasRel)); err != nil {
					t.Fatal(err)
				}
				agentRan := false
				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					agentRan = true
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				storeRoot := t.TempDir()
				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				_, execErr := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "test-model",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if execErr == nil {
					t.Fatalf("Execute(starter hardlink %s) = nil error, want pre-Git refusal", tc.name)
				}
				if agentRan {
					t.Fatalf("agent executed despite pre-Git hardlink refusal for %s", tc.name)
				}
				runs, err := st.List("r-rain-window")
				if err != nil || len(runs) != 0 {
					t.Fatalf("expected 0 published runs for hardlink %s, got %d (err=%v)", tc.name, len(runs), err)
				}
				// Verify no .git directory was created in any staging workspace!
				_ = filepath.WalkDir(storeRoot, func(p string, d os.DirEntry, werr error) error {
					if werr == nil && d.Name() == ".git" {
						t.Fatalf(".git directory created in staging despite pre-Git hardlink refusal: %s", p)
					}
					return nil
				})
			})
		}
	})
}

func assertNoLeakedFDsUnder(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}
	realDir := filepath.Clean(dir)
	if eval, err := filepath.EvalSymlinks(realDir); err == nil && eval != "" {
		realDir = filepath.Clean(eval)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return
	}
	var leaked []string
	for _, e := range entries {
		target, rerr := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if rerr != nil {
			continue
		}
		cleanTarget := strings.TrimSuffix(target, " (deleted)")
		if cleanTarget == realDir || strings.HasPrefix(cleanTarget, realDir+string(filepath.Separator)) ||
			cleanTarget == dir || strings.HasPrefix(cleanTarget, dir+string(filepath.Separator)) {
			leaked = append(leaked, fmt.Sprintf("fd=%s->%s", e.Name(), target))
		}
	}
	if len(leaked) > 0 {
		t.Fatalf("leaked open file descriptors under %s: %v", dir, leaked)
	}
}

func TestFix20AstraFindings(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_AUTH_TYPE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"GIT_CONFIG_GLOBAL",
			"GIT_CONFIG_SYSTEM",
			"GIT_CONFIG_NOSYSTEM",
			"GIT_CONFIG_COUNT",
			"GIT_CONFIG_PARAMETERS",
			"GIT_OBJECT_DIRECTORY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeStarter := func(t *testing.T) (string, string) {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("console.log('starter');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(`{"id":"r-rain-window"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return taskDir, starterDir
	}

	t.Run("Finding 1: pinned *os.Root handles prevent ext4 delete+recreate inode reuse on both outcomes and leak zero fds", func(t *testing.T) {
		for _, agentFailed := range []bool{false, true} {
			name := "normal"
			if agentFailed {
				name = "agent_error"
			}
			t.Run("delete_recreate_"+name, func(t *testing.T) {
				clearEnv(t)
				t.Setenv("HOME", t.TempDir())
				t.Setenv("QWEN_HOME", "./homeA")

				taskDir, starterDir := makeStarter(t)
				if err := os.MkdirAll(filepath.Join(starterDir, "homeA"), 0o755); err != nil {
					t.Fatal(err)
				}

				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					homeAPath := filepath.Join(opts.WorkDir, "homeA")
					// Exact ext4 inode-reuse pattern: delete empty directory and immediately recreate it.
					if err := os.Remove(homeAPath); err != nil {
						t.Fatalf("remove homeA: %v", err)
					}
					if err := os.Mkdir(homeAPath, 0o755); err != nil {
						t.Fatalf("mkdir homeA: %v", err)
					}
					now := time.Now()
					if agentFailed {
						return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.1}, errors.New("simulated agent failure")
					}
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				storeRoot := t.TempDir()
				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				_, execErr := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "test-model",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if execErr == nil || !strings.Contains(execErr.Error(), "directory identity mismatch") {
					t.Fatalf("Execute(delete+recreate, agentFailed=%v) err = %v, want directory identity mismatch refusal", agentFailed, execErr)
				}
				runs, err := st.List("r-rain-window")
				if err != nil || len(runs) != 0 {
					t.Fatalf("expected 0 published runs on delete+recreate (agentFailed=%v), got %d (err=%v)", agentFailed, len(runs), err)
				}
				assertNoLeakedFDsUnder(t, storeRoot)
			})
		}

		t.Run("zero_fd_leak_on_normal_and_rereservation", func(t *testing.T) {
			clearEnv(t)
			fakeHome := t.TempDir()
			t.Setenv("HOME", fakeHome)
			t.Setenv("QWEN_HOME", "./homeA")

			taskDir, starterDir := makeStarter(t)
			homeA := filepath.Join(starterDir, "homeA")
			if err := os.MkdirAll(homeA, 0o755); err != nil {
				t.Fatal(err)
			}
			// Trusted local endpoint inside starter homeA changes effectiveIsLocal so Execute triggers re-reservation!
			// Use a two-component route ("station/weights") so initialPublicModel ("station/weights")
			// differs from finalPublicModel ("local/weights") and the re-reservation branch actually executes.
			if err := os.WriteFile(filepath.Join(homeA, "settings.json"), []byte(`{
				"security": {"auth": {"selectedType": "openai"}},
				"model": {"name": "station/weights"},
				"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "http://127.0.0.1:8311/v1"}]}
			}`), 0o644); err != nil {
				t.Fatal(err)
			}

			orig := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				now := time.Now()
				return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
			}
			t.Cleanup(func() { runAgent = orig })

			storeRoot := t.TempDir()
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := Execute(context.Background(), st, RunRequest{
				Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
				User:        "tester",
				Harness:     "qwen",
				Model:       "station/weights",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if err != nil {
				t.Fatalf("Execute(re-reservation): %v", err)
			}
			if !bundle.Meta.IsLocal {
				t.Fatalf("expected IsLocal=true after re-reservation, got false")
			}
			if bundle.Meta.Model != "local/weights" {
				t.Fatalf("expected re-reserved bundle.Meta.Model = %q, got %q", "local/weights", bundle.Meta.Model)
			}
			if !strings.Contains(bundle.Meta.ID, "local-weights") {
				t.Fatalf("expected re-reserved bundle.Meta.ID %q to contain %q", bundle.Meta.ID, "local-weights")
			}
			assertNoLeakedFDsUnder(t, storeRoot)
		})
	})

	t.Run("Finding 2: deferred cleanup uses live preHomeRoots and never mutates a replacement decoy home on post-run discovery error", func(t *testing.T) {
		for _, agentFailed := range []bool{false, true} {
			name := "normal"
			if agentFailed {
				name = "agent_error"
			}
			t.Run(name, func(t *testing.T) {
				clearEnv(t)
				t.Setenv("HOME", t.TempDir())
				t.Setenv("QWEN_HOME", "./homeA")

				taskDir, starterDir := makeStarter(t)
				if err := os.MkdirAll(filepath.Join(starterDir, "homeA"), 0o755); err != nil {
					t.Fatal(err)
				}
				outsideDir := t.TempDir()

				var stagedWorkDir string
				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					stagedWorkDir = opts.WorkDir
					homeAPath := filepath.Join(opts.WorkDir, "homeA")
					// 1. Delete original empty homeA and recreate decoy homeA containing both sensitive and ordinary files.
					if err := os.Remove(homeAPath); err != nil {
						t.Fatalf("remove homeA: %v", err)
					}
					if err := os.Mkdir(homeAPath, 0o755); err != nil {
						t.Fatalf("mkdir decoy homeA: %v", err)
					}
					if err := os.WriteFile(filepath.Join(homeAPath, "settings.json"), []byte(`{"decoy":true}`), 0o600); err != nil {
						t.Fatalf("write decoy settings.json: %v", err)
					}
					if err := os.WriteFile(filepath.Join(homeAPath, "decoy-keep.txt"), []byte("DO_NOT_DELETE"), 0o644); err != nil {
						t.Fatalf("write decoy-keep.txt: %v", err)
					}
					// 2. Create escaping .qwen symlink so post-run discovery fails and triggers early return with deferred cleanup armed!
					if err := os.Symlink(outsideDir, filepath.Join(opts.WorkDir, ".qwen")); err != nil {
						t.Fatalf("symlink escaping .qwen: %v", err)
					}
					now := time.Now()
					if agentFailed {
						return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.1}, errors.New("simulated agent failure")
					}
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				storeRoot := t.TempDir()
				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				_, execErr := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "test-model",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if execErr == nil {
					t.Fatalf("Execute(post-run discovery error, agentFailed=%v) = nil, want error", agentFailed)
				}
				runs, err := st.List("r-rain-window")
				if err != nil || len(runs) != 0 {
					t.Fatalf("expected 0 published runs, got %d (err=%v)", len(runs), err)
				}
				if stagedWorkDir == "" {
					t.Fatal("stagedWorkDir was not captured")
				}
				if raw, rerr := os.ReadFile(filepath.Join(stagedWorkDir, "homeA", "settings.json")); rerr != nil || string(raw) != `{"decoy":true}` {
					t.Fatalf("deferred cleanup mutated decoy homeA/settings.json: err=%v raw=%q", rerr, string(raw))
				}
				if raw, rerr := os.ReadFile(filepath.Join(stagedWorkDir, "homeA", "decoy-keep.txt")); rerr != nil || string(raw) != "DO_NOT_DELETE" {
					t.Fatalf("deferred cleanup mutated decoy homeA/decoy-keep.txt: err=%v raw=%q", rerr, string(raw))
				}
				assertNoLeakedFDsUnder(t, storeRoot)
			})
		}
	})

	t.Run("Finding 5: checked Git baseline disables GPG signing and hooks, verifies HEAD, and aborts before agent on Git failure", func(t *testing.T) {
		t.Run("host_gpgsign_true_unavailable_signer_and_ignoreCase_true_succeeds_with_valid_HEAD", func(t *testing.T) {
			clearEnv(t)
			t.Setenv("HOME", t.TempDir())
			hooksDir := t.TempDir()
			for _, hookName := range []string{"pre-commit", "prepare-commit-msg"} {
				hookPath := filepath.Join(hooksDir, hookName)
				if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho blocked-"+hookName+" >&2\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			globalCfg := filepath.Join(t.TempDir(), "gitconfig")
			if err := os.WriteFile(globalCfg, []byte(
				"[commit]\n\tgpgsign = true\n"+
					"[gpg]\n\tprogram = /nonexistent-gpg-signer\n"+
					"[core]\n\tignoreCase = true\n\thooksPath = "+hooksDir+"\n",
			), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

			taskDir, starterDir := makeStarter(t)
			upperRel := ".qwen/OAUTH_CREDS.JSON.1234567890AB.TMP"
			lowerRel := ".qwen/oauth_creds.json.1234567890ab.tmp"
			if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, upperRel), []byte("UPPER_GPG_KEEP"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, lowerRel), []byte("LOWER_GPG_SCRUB"), 0o600); err != nil {
				t.Fatal(err)
			}

			orig := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				now := time.Now()
				return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
			}
			t.Cleanup(func() { runAgent = orig })

			storeRoot := t.TempDir()
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := Execute(context.Background(), st, RunRequest{
				Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
				User:        "tester",
				Harness:     "qwen",
				Model:       "test-model",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if err != nil {
				t.Fatalf("Execute(commit.gpgsign=true + unavailable signer): %v", err)
			}
			pubWS := filepath.Join(bundle.Dir, "workspace")
			headCmd := exec.Command("git", "-c", "core.ignoreCase=false", "--no-replace-objects", "rev-parse", "--verify", "HEAD")
			headCmd.Dir = pubWS
			headOut, err := headCmd.Output()
			if err != nil {
				t.Fatalf("git rev-parse --verify HEAD failed on published workspace: %v", err)
			}
			if !isValidGitCommitSHA(strings.TrimSpace(string(headOut))) {
				t.Fatalf("unexpected HEAD SHA %q", strings.TrimSpace(string(headOut)))
			}
			lsCmd := exec.Command("git", "-c", "core.ignoreCase=false", "--no-replace-objects", "ls-tree", "-r", "--name-only", "HEAD")
			lsCmd.Dir = pubWS
			lsOut, err := lsCmd.Output()
			if err != nil {
				t.Fatalf("git ls-tree HEAD: %v", err)
			}
			if !strings.Contains(string(lsOut), upperRel) {
				t.Fatalf("uppercase scratch %q missing from HEAD:\n%s", upperRel, string(lsOut))
			}
			if raw, rerr := os.ReadFile(filepath.Join(pubWS, upperRel)); rerr != nil || string(raw) != "UPPER_GPG_KEEP" {
				t.Fatalf("uppercase scratch %q missing on disk: err=%v raw=%q", upperRel, rerr, string(raw))
			}
			if _, serr := os.Lstat(filepath.Join(pubWS, lowerRel)); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("lowercase sensitive temp %q survived scrub (err=%v)", lowerRel, serr)
			}
			if HasWorkspaceChanges(pubWS) {
				t.Fatal("HasWorkspaceChanges(pubWS) = true on unmodified starter, want false")
			}
			assertNoLeakedFDsUnder(t, storeRoot)
		})

		t.Run("forced_git_failure_aborts_before_agent_and_publishes_zero_runs", func(t *testing.T) {
			clearEnv(t)
			t.Setenv("HOME", t.TempDir())
			// Put a failing git shim first on PATH so isolated Git commands fail deterministically.
			badBinDir := t.TempDir()
			badGit := filepath.Join(badBinDir, "git")
			if err := os.WriteFile(badGit, []byte("#!/bin/sh\necho simulated-git-failure >&2\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", badBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			directWS := t.TempDir()
			if err := os.WriteFile(filepath.Join(directWS, "a.txt"), []byte("hi\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := initGitRepoWithHomes(directWS, nil, nil); err == nil {
				t.Fatal("initGitRepoWithHomes(failing git shim) = nil, want explicit error")
			}

			taskDir, _ := makeStarter(t)
			agentRan := false
			orig := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				agentRan = true
				now := time.Now()
				return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
			}
			t.Cleanup(func() { runAgent = orig })

			storeRoot := t.TempDir()
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			_, execErr := Execute(context.Background(), st, RunRequest{
				Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
				User:        "tester",
				Harness:     "qwen",
				Model:       "test-model",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if execErr == nil {
				t.Fatal("Execute(failing git shim) = nil, want pre-agent git init error")
			}
			if agentRan {
				t.Fatal("agent executed despite failed git baseline initialization")
			}
			runs, err := st.List("r-rain-window")
			if err != nil || len(runs) != 0 {
				t.Fatalf("expected 0 published runs on git baseline failure, got %d (err=%v)", len(runs), err)
			}
			assertNoLeakedFDsUnder(t, storeRoot)
		})
	})
}

func TestFix21AstraFindings(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_AUTH_TYPE",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_COMMON_DIR",
			"GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_TEMPLATE_DIR",
			"GIT_HOOKS_PATH",
			"GIT_CONFIG",
			"GIT_CONFIG_GLOBAL",
			"GIT_CONFIG_SYSTEM",
			"GIT_CONFIG_NOSYSTEM",
			"GIT_CONFIG_PARAMETERS",
			"GIT_CONFIG_COUNT",
			"GIT_CONFIG_KEY_0",
			"GIT_CONFIG_VALUE_0",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeStarter := func(t *testing.T) (taskDir, starterDir string) {
		t.Helper()
		taskDir = t.TempDir()
		starterDir = filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("console.log('starter');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return taskDir, starterDir
	}

	t.Run("Finding 1: external GIT_OBJECT_DIRECTORY and Git storage overrides are isolated so bundle .git/objects is self-contained", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		extObjs := t.TempDir()
		t.Setenv("GIT_OBJECT_DIRECTORY", extObjs)
		t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", extObjs)
		t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "bogus-git-dir"))
		t.Setenv("GIT_WORK_TREE", t.TempDir())
		t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "bogus-index"))
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgsign")
		t.Setenv("GIT_CONFIG_VALUE_0", "true")

		taskDir, _ := makeStarter(t)
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		storeRoot := t.TempDir()
		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(external GIT_OBJECT_DIRECTORY): %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")
		objSt, err := os.Stat(filepath.Join(pubWS, ".git", "objects"))
		if err != nil || !objSt.IsDir() {
			t.Fatalf("published workspace missing .git/objects directory: err=%v", err)
		}
		extEntries, err := os.ReadDir(extObjs)
		if err != nil {
			t.Fatal(err)
		}
		if len(extEntries) != 0 {
			t.Fatalf("runner wrote %d entries into external GIT_OBJECT_DIRECTORY %q, want 0", len(extEntries), extObjs)
		}
		// Clean-env consumer verification (all GIT_* removed).
		cleanEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
		for _, args := range [][]string{
			{"rev-parse", "--verify", "HEAD"},
			{"cat-file", "-e", "HEAD^{tree}"},
			{"show", "HEAD:src/main.js"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = pubWS
			cmd.Env = cleanEnv
			out, cerr := cmd.CombinedOutput()
			if cerr != nil {
				t.Fatalf("clean-env git %v failed: %v\n%s", args, cerr, string(out))
			}
			if args[0] == "show" && !strings.Contains(string(out), "starter") {
				t.Fatalf("unexpected HEAD:src/main.js content: %q", string(out))
			}
		}
		if HasWorkspaceChanges(pubWS) {
			t.Fatal("HasWorkspaceChanges(pubWS) = true on unmodified starter with external GIT_OBJECT_DIRECTORY set, want false")
		}
		assertNoLeakedFDsUnder(t, storeRoot)
	})

	t.Run("Finding 2: host prepare-commit-msg, pre-commit, template hooks, and GIT_HOOKS_PATH cannot stop runner Git init", func(t *testing.T) {
		clearEnv(t)
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		hooksDir := t.TempDir()
		tmplDir := t.TempDir()
		tmplHooks := filepath.Join(tmplDir, "hooks")
		if err := os.MkdirAll(tmplHooks, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, hookName := range []string{"prepare-commit-msg", "pre-commit", "commit-msg", "post-commit"} {
			body := []byte("#!/bin/sh\necho host-hook-fired-" + hookName + " >&2\nexit 1\n")
			if err := os.WriteFile(filepath.Join(hooksDir, hookName), body, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tmplHooks, hookName), body, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		globalCfg := filepath.Join(t.TempDir(), "gitconfig")
		cfgBody := "[core]\n\thooksPath = " + hooksDir + "\n\tignoreCase = true\n[init]\n\ttemplateDir = " + tmplDir + "\n[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = /nonexistent-gpg-signer\n"
		if err := os.WriteFile(globalCfg, []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeHome, ".gitconfig"), []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
		t.Setenv("GIT_HOOKS_PATH", hooksDir)
		t.Setenv("GIT_TEMPLATE_DIR", tmplDir)

		taskDir, starterDir := makeStarter(t)
		upperRel := ".qwen/OAUTH_CREDS.JSON.1234567890AB.TMP"
		if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, upperRel), []byte("UPPER_HOOK_KEEP"), 0o644); err != nil {
			t.Fatal(err)
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		storeRoot := t.TempDir()
		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(host prepare-commit-msg + pre-commit + template hooks): %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")
		cleanEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
		lsCmd := exec.Command("git", "ls-tree", "-r", "--name-only", "HEAD")
		lsCmd.Dir = pubWS
		lsCmd.Env = cleanEnv
		lsOut, err := lsCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("clean-env git ls-tree HEAD: %v\n%s", err, string(lsOut))
		}
		if !strings.Contains(string(lsOut), upperRel) {
			t.Fatalf("uppercase scratch %q missing from HEAD:\n%s", upperRel, string(lsOut))
		}
		if hookEntries, herr := os.ReadDir(filepath.Join(pubWS, ".git", "hooks")); herr != nil || len(hookEntries) != 0 {
			t.Fatalf("expected published .git/hooks to be empty, err=%v entries=%d", herr, len(hookEntries))
		}
		assertNoLeakedFDsUnder(t, storeRoot)
	})

	t.Run("Finding 6: empty workspace homes are preserved without early pin release while scrubbing all sensitive files", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./homeA")

		taskDir, starterDir := makeStarter(t)
		for _, dir := range []string{".qwen", "homeA"} {
			if err := os.MkdirAll(filepath.Join(starterDir, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, dir, "settings.json"), []byte(`{"secret":"scrub-me"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		storeRoot := t.TempDir()
		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(empty home preservation): %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")
		for _, dir := range []string{".qwen", "homeA"} {
			if _, serr := os.Lstat(filepath.Join(pubWS, dir, "settings.json")); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("expected %s/settings.json scrubbed, err=%v", dir, serr)
			}
			entries, rerr := os.ReadDir(filepath.Join(pubWS, dir))
			if rerr != nil {
				t.Fatalf("expected empty directory %s preserved, err=%v", dir, rerr)
			}
			if len(entries) != 0 {
				t.Fatalf("expected %s to have 0 remaining entries, got %d", dir, len(entries))
			}
		}
		if HasWorkspaceChanges(pubWS) {
			t.Fatal("HasWorkspaceChanges(pubWS) = true on unmodified starter with empty preserved home dirs, want false")
		}
		assertNoLeakedFDsUnder(t, storeRoot)
	})
}

func TestFix22RunnerGitExcludesAttributesPathspecsAndLockRefusal(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"XDG_CONFIG_HOME",
			"GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_INDEX_FILE",
			"GIT_HOOKS_PATH",
			"GIT_TEMPLATE_DIR",
			"GIT_CONFIG",
			"GIT_CONFIG_GLOBAL",
			"GIT_CONFIG_SYSTEM",
			"GIT_CONFIG_NOSYSTEM",
			"GIT_CONFIG_PARAMETERS",
			"GIT_CONFIG_COUNT",
			"GIT_ATTR_NOSYSTEM",
			"GIT_GLOB_PATHSPECS",
			"GIT_LITERAL_PATHSPECS",
			"GIT_NOGLOB_PATHSPECS",
			"GIT_ICASE_PATHSPECS",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeStarter := func(t *testing.T) (taskDir, starterDir string) {
		t.Helper()
		taskDir = t.TempDir()
		starterDir = filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n<!-- $Id$ -->\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("console.log('starter');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return taskDir, starterDir
	}

	t.Run("Finding 1: per-user Git ignore and attributes are disabled while workspace-local rules remain active", func(t *testing.T) {
		clearEnv(t)
		fakeHome := t.TempDir()
		xdgDir := filepath.Join(t.TempDir(), "xdg")
		for _, dir := range []string{filepath.Join(xdgDir, "git"), filepath.Join(fakeHome, ".config", "git")} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "ignore"), []byte("index.html\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "attributes"), []byte("index.html ident\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("HOME", fakeHome)
		t.Setenv("XDG_CONFIG_HOME", xdgDir)

		taskDir, starterDir := makeStarter(t)
		// Workspace-local .gitignore and .gitattributes must remain active.
		if err := os.WriteFile(filepath.Join(starterDir, ".gitignore"), []byte("local-ignored.tmp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "local-ignored.tmp"), []byte("do not commit\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".gitattributes"), []byte("attr-check.txt binary\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "attr-check.txt"), []byte("hello\r\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		storeRoot := t.TempDir()
		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute(user git ignore+attributes): %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")

		// Verify HEAD:index.html exists with exact unmodified $Id$ bytes.
		freshEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
		showCmd := exec.Command("git", "show", "HEAD:index.html")
		showCmd.Dir = pubWS
		showCmd.Env = freshEnv
		showOut, err := showCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git show HEAD:index.html: %v\n%s", err, string(showOut))
		}
		wantHTML := "<!doctype html>\n<!-- $Id$ -->\n"
		if string(showOut) != wantHTML {
			t.Fatalf("HEAD:index.html = %q, want unmodified %q", string(showOut), wantHTML)
		}

		// Verify workspace-local .gitignore excluded local-ignored.tmp from HEAD.
		lsCmd := exec.Command("git", "ls-tree", "-r", "--name-only", "HEAD")
		lsCmd.Dir = pubWS
		lsCmd.Env = freshEnv
		lsOut, err := lsCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git ls-tree HEAD: %v\n%s", err, string(lsOut))
		}
		if strings.Contains(string(lsOut), "local-ignored.tmp") {
			t.Fatalf("workspace-local .gitignore failed to exclude local-ignored.tmp:\n%s", string(lsOut))
		}

		// Verify workspace-local .gitattributes remains active while user ident attr is disabled.
		attrLocalCmd := exec.Command("git", "check-attr", "binary", "--", "attr-check.txt")
		attrLocalCmd.Dir = pubWS
		attrLocalCmd.Env = freshEnv
		attrLocalOut, err := attrLocalCmd.CombinedOutput()
		if err != nil || !strings.Contains(string(attrLocalOut), "binary: set") {
			t.Fatalf("workspace-local .gitattributes not active: err=%v out=%q", err, string(attrLocalOut))
		}
		attrUserCmd := exec.Command("git", "check-attr", "ident", "--", "index.html")
		attrUserCmd.Dir = pubWS
		attrUserCmd.Env = os.Environ()
		attrUserOut, err := attrUserCmd.CombinedOutput()
		if err != nil || !strings.Contains(string(attrUserOut), "ident: unspecified") {
			t.Fatalf("user git attributes leaked into workspace: err=%v out=%q", err, string(attrUserOut))
		}

		// Verify git status is clean in BOTH producer env (with XDG ignore/attr) and fresh-HOME reader env.
		for label, env := range map[string][]string{
			"producer": os.Environ(),
			"fresh":    freshEnv,
		} {
			stCmd := exec.Command("git", "status", "--porcelain")
			stCmd.Dir = pubWS
			stCmd.Env = env
			stOut, err := stCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git status (%s): %v\n%s", label, err, string(stOut))
			}
			if strings.TrimSpace(string(stOut)) != "" {
				t.Fatalf("git status (%s) not clean:\n%s", label, string(stOut))
			}
		}
		if HasWorkspaceChanges(pubWS) {
			t.Fatal("HasWorkspaceChanges(pubWS) = true on unmodified starter, want false")
		}
		assertNoLeakedFDsUnder(t, storeRoot)
	})

	t.Run("Finding 2: universal GIT_* strip neutralizes host pathspec env vars on glob-metacharacter starters", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("GIT_CUSTOM_SENTINEL", "must-be-stripped")
		t.Setenv("git_lower_sentinel", "must-be-stripped-ci")
		t.Setenv("GIT_GLOB_PATHSPECS", "1")
		envList := isolatedGitEnv()
		wantExact := map[string]string{
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_GLOBAL":   os.DevNull,
			"GIT_ATTR_NOSYSTEM":   "1",
		}
		seenGit := map[string]string{}
		for _, kv := range envList {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			if strings.HasPrefix(strings.ToUpper(k), "GIT_") {
				seenGit[k] = v
			}
		}
		if len(seenGit) != len(wantExact) {
			t.Fatalf("isolatedGitEnv() GIT_* vars = %v, want exact %v", seenGit, wantExact)
		}
		for k, wantV := range wantExact {
			if seenGit[k] != wantV {
				t.Fatalf("isolatedGitEnv()[%q] = %q, want %q", k, seenGit[k], wantV)
			}
		}

		for _, envKey := range []string{"GIT_GLOB_PATHSPECS", "GIT_ICASE_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_LITERAL_PATHSPECS"} {
			t.Run(envKey, func(t *testing.T) {
				clearEnv(t)
				t.Setenv("HOME", t.TempDir())
				t.Setenv(envKey, "1")

				taskDir, starterDir := makeStarter(t)
				globName := "app[1]*?.txt"
				if err := os.WriteFile(filepath.Join(starterDir, globName), []byte("glob-literal-body\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				storeRoot := t.TempDir()
				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "test-model",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(%s=1): %v", envKey, err)
				}
				runs, err := st.List("r-rain-window")
				if err != nil || len(runs) != 1 {
					t.Fatalf("List(%s=1) = (%d, %v), want 1 published run", envKey, len(runs), err)
				}
				pubWS := filepath.Join(bundle.Dir, "workspace")
				lsCmd := exec.Command("git", "ls-tree", "-r", "--name-only", "-z", "HEAD")
				lsCmd.Dir = pubWS
				lsCmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
				lsOut, err := lsCmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git ls-tree HEAD: %v\n%s", err, string(lsOut))
				}
				found := false
				for _, entry := range strings.Split(string(lsOut), "\x00") {
					if entry == globName {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("glob-metacharacter file %q missing verbatim from HEAD under %s=1: %q", globName, envKey, string(lsOut))
				}
			})
		}
	})

	t.Run("Finding 5: leftover empty and non-empty Qwen lock directories refuse publication on both exit-0 and exit-1", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			nonEmpty bool
			exitErr  bool
		}{
			{name: "empty_exit0", nonEmpty: false, exitErr: false},
			{name: "empty_exit1", nonEmpty: false, exitErr: true},
			{name: "nonempty_exit0", nonEmpty: true, exitErr: false},
			{name: "nonempty_exit1", nonEmpty: true, exitErr: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Setenv("HOME", t.TempDir())
				t.Setenv("QWEN_HOME", "./.qwen")

				taskDir, starterDir := makeStarter(t)
				if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}

				var stagedLockPath string
				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					stagedLockPath = filepath.Join(opts.WorkDir, ".qwen", "subscription_credentials.json.lock")
					if err := os.MkdirAll(stagedLockPath, 0o700); err != nil {
						t.Fatal(err)
					}
					if tc.nonEmpty {
						if err := os.WriteFile(filepath.Join(stagedLockPath, "marker.txt"), []byte("keep"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					now := time.Now()
					if tc.exitErr {
						return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.1}, errors.New("simulated exit 1")
					}
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				storeRoot := t.TempDir()
				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				_, err = Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "test-model",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err == nil {
					t.Fatalf("Execute(%s) = nil, want fail-closed refusal error", tc.name)
				}
				if !strings.Contains(err.Error(), "leftover Qwen lock directory") {
					t.Fatalf("Execute(%s) err = %q, want leftover Qwen lock directory refusal", tc.name, err.Error())
				}
				runs, lerr := st.List("r-rain-window")
				if lerr != nil {
					t.Fatalf("List(%s): %v", tc.name, lerr)
				}
				if len(runs) != 0 {
					t.Fatalf("List(%s) = %d published runs, want 0", tc.name, len(runs))
				}
				// Verify leftover lock directory was NOT removed via racy pathname removal.
				if lst, serr := os.Lstat(stagedLockPath); serr != nil || !lst.IsDir() {
					t.Fatalf("staged lock dir %q was removed or altered: err=%v", stagedLockPath, serr)
				}
				assertNoLeakedFDsUnder(t, storeRoot)
			})
		}
	})
}

func TestFix23RunnerAtomicUnlinkAndSystemGitAttributes(t *testing.T) {
	t.Run("Finding 2: unlinkNonDirInRoot rejects empty directory via unlinkat(0) and removes regular file and dangling symlink", func(t *testing.T) {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		lockName := "subscription_credentials.json.lock"

		// 1. Empty directory must be rejected with EISDIR/EPERM and MUST remain on disk.
		lockDir := filepath.Join(dir, lockName)
		if err := os.Mkdir(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		uerr := unlinkNonDirInRoot(root, lockName)
		if uerr == nil {
			t.Fatalf("unlinkNonDirInRoot(empty dir %q) = nil, want directory-type error", lockName)
		}
		if !isUnlinkDirTypeErr(uerr) {
			t.Fatalf("unlinkNonDirInRoot(empty dir %q) err = %v, want EISDIR/EPERM (isUnlinkDirTypeErr=true)", lockName, uerr)
		}
		if lst, lerr := root.Lstat(lockName); lerr != nil || !lst.IsDir() {
			t.Fatalf("empty directory %q was removed or altered after unlinkNonDirInRoot: err=%v", lockName, lerr)
		}
		if err := os.Remove(lockDir); err != nil {
			t.Fatal(err)
		}

		// 2. Regular file with lock name must succeed and be removed.
		if err := os.WriteFile(lockDir, []byte("lock-file"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := unlinkNonDirInRoot(root, lockName); err != nil {
			t.Fatalf("unlinkNonDirInRoot(regular file %q) = %v, want nil", lockName, err)
		}
		if _, lerr := root.Lstat(lockName); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("regular file %q still exists after unlinkNonDirInRoot: err=%v", lockName, lerr)
		}

		// 3. Dangling symlink with lock name must succeed and be removed.
		if err := os.Symlink("/nonexistent/target/does-not-exist", lockDir); err != nil {
			t.Fatal(err)
		}
		if err := unlinkNonDirInRoot(root, lockName); err != nil {
			t.Fatalf("unlinkNonDirInRoot(dangling symlink %q) = %v, want nil", lockName, err)
		}
		if _, lerr := root.Lstat(lockName); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("dangling symlink %q still exists after unlinkNonDirInRoot: err=%v", lockName, lerr)
		}

		// 4. Missing leaf must map to os.ErrNotExist / isWorkspaceNotExistOrNotDir.
		if merr := unlinkNonDirInRoot(root, lockName); !isWorkspaceNotExistOrNotDir(merr) {
			t.Fatalf("unlinkNonDirInRoot(missing %q) = %v, want ENOENT matching isWorkspaceNotExistOrNotDir", lockName, merr)
		}

		// 5. Invalid leaves must be rejected.
		for _, bad := range []string{"", ".", "..", "a/b", "a\x00b"} {
			if berr := unlinkNonDirInRoot(root, bad); berr == nil {
				t.Fatalf("unlinkNonDirInRoot(invalid %q) = nil, want error", bad)
			}
		}
	})

	t.Run("Finding 3: reset-attributes neutralizes system /etc/gitattributes and user attributes while preserving workspace .gitattributes", func(t *testing.T) {
		for _, k := range []string{
			"QWEN_HOME", "QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH", "XDG_CONFIG_HOME",
			"GIT_DIR", "GIT_WORK_TREE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_INDEX_FILE", "GIT_HOOKS_PATH", "GIT_TEMPLATE_DIR", "GIT_CONFIG",
			"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
			"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_ATTR_NOSYSTEM",
			"GIT_GLOB_PATHSPECS", "GIT_LITERAL_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}

		producerHome := t.TempDir()
		xdgDir := filepath.Join(t.TempDir(), "xdg")
		for _, dir := range []string{filepath.Join(xdgDir, "git"), filepath.Join(producerHome, ".config", "git")} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "attributes"), []byte("index.html ident\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("HOME", producerHome)
		t.Setenv("XDG_CONFIG_HOME", xdgDir)

		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		wantHTML := "<!doctype html>\n<!-- $Id: 0000000000000000000000000000000000000000 $ -->\n"
		if err := os.WriteFile(filepath.Join(starterDir, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte(wantHTML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "sub", "nested.html"), []byte(wantHTML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".gitattributes"), []byte("attr-check.txt binary\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "attr-check.txt"), []byte("hello\r\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		storeRoot := t.TempDir()
		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")

		// Unconditional assertions: .git/info/reset-attributes exists with expected content
		// and core.attributesFile points to .git/info/reset-attributes.
		resetBytes, err := os.ReadFile(filepath.Join(pubWS, ".git", "info", "reset-attributes"))
		if err != nil {
			t.Fatalf("read .git/info/reset-attributes: %v", err)
		}
		wantReset := buildWorkspaceGitResetAttributesContent(nil)
		if string(resetBytes) != wantReset {
			t.Fatalf(".git/info/reset-attributes = %q, want %q", string(resetBytes), wantReset)
		}
		freshHome := t.TempDir()
		freshEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + freshHome}
		cfgCmd := exec.Command("git", "config", "--local", "--get", "core.attributesFile")
		cfgCmd.Dir = pubWS
		cfgCmd.Env = freshEnv
		cfgOut, err := cfgCmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(cfgOut)) != workspaceGitResetAttributesRelPath {
			t.Fatalf("git config core.attributesFile = (%q, %v), want %q", strings.TrimSpace(string(cfgOut)), err, workspaceGitResetAttributesRelPath)
		}

		// Verify workspace .gitattributes stays active and user attributes stay disabled.
		chkLocal := exec.Command("git", "check-attr", "binary", "--", "attr-check.txt")
		chkLocal.Dir = pubWS
		chkLocal.Env = freshEnv
		if out, err := chkLocal.CombinedOutput(); err != nil || !strings.Contains(string(out), "binary: set") {
			t.Fatalf("workspace .gitattributes not active: err=%v out=%q", err, string(out))
		}
		chkUser := exec.Command("git", "check-attr", "ident", "--", "index.html")
		chkUser.Dir = pubWS
		chkUser.Env = os.Environ()
		if out, err := chkUser.CombinedOutput(); err != nil || !strings.Contains(string(out), "ident: unspecified") {
			t.Fatalf("user attributes leaked: err=%v out=%q", err, string(out))
		}

		// Live mounted /etc/gitattributes check via bwrap (skip only if bwrap userns unavailable).
		bwrapPath, lookErr := exec.LookPath("bwrap")
		if lookErr != nil {
			t.Logf("bwrap not installed; skipping mounted /etc/gitattributes sub-check")
			return
		}
		sysAttrFile := filepath.Join(t.TempDir(), "sys-gitattributes")
		sysAttrContent := strings.Join([]string{
			"index.html ident",
			"[attr]evil ident text eol=crlf filter=bogus working-tree-encoding=UTF-16",
			"sub/nested.html evil",
			"*.bin binary",
			"",
		}, "\n")
		if err := os.WriteFile(sysAttrFile, []byte(sysAttrContent), 0o644); err != nil {
			t.Fatal(err)
		}

		runInBwrap := func(cwd string, env []string, gitArgs ...string) (string, error) {
			args := []string{
				"--bind", "/", "/",
				"--dev", "/dev",
				"--proc", "/proc",
				"--overlay-src", "/etc",
				"--tmp-overlay", "/etc",
				"--ro-bind", sysAttrFile, "/etc/gitattributes",
				"--chdir", cwd,
				"git",
			}
			args = append(args, gitArgs...)
			cmd := exec.Command(bwrapPath, args...)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			return string(out), err
		}

		// Probe bwrap capability with a positive-control git repo.
		ctrlRepo := t.TempDir()
		if out, err := runInBwrap(ctrlRepo, freshEnv, "init", "-q"); err != nil {
			t.Logf("bwrap userns unavailable (%v: %s); skipping mounted /etc/gitattributes sub-check", err, strings.TrimSpace(out))
			return
		}
		ctrlOut, err := runInBwrap(ctrlRepo, freshEnv, "check-attr", "ident", "--", "index.html")
		if err != nil || !strings.Contains(ctrlOut, "index.html: ident: set") {
			t.Fatalf("positive control under mounted /etc/gitattributes failed: err=%v out=%q", err, ctrlOut)
		}

		// Plain git status --porcelain (NO GIT_ATTR_NOSYSTEM=1) must be EMPTY across
		// producer env, fresh env, subdir, outside --git-dir/--work-tree, and moved path.
		outsideDir := t.TempDir()
		for _, tc := range []struct {
			name string
			cwd  string
			env  []string
			args []string
		}{
			{name: "producer_root", cwd: pubWS, env: os.Environ(), args: []string{"status", "--porcelain"}},
			{name: "fresh_root", cwd: pubWS, env: freshEnv, args: []string{"status", "--porcelain"}},
			{name: "fresh_subdir", cwd: filepath.Join(pubWS, "sub"), env: freshEnv, args: []string{"status", "--porcelain"}},
			{name: "fresh_git_dir_work_tree", cwd: outsideDir, env: freshEnv, args: []string{"--git-dir=" + filepath.Join(pubWS, ".git"), "--work-tree=" + pubWS, "status", "--porcelain"}},
		} {
			out, err := runInBwrap(tc.cwd, tc.env, tc.args...)
			if err != nil {
				t.Fatalf("bwrap git %s failed: %v\n%s", tc.name, err, out)
			}
			if strings.TrimSpace(out) != "" {
				t.Fatalf("bwrap git %s reported dirty status under /etc/gitattributes:\n%s", tc.name, out)
			}
		}

		// Check attributes under mounted /etc/gitattributes: system rules reset, workspace rule active.
		if out, err := runInBwrap(pubWS, freshEnv, "check-attr", "ident", "--", "index.html"); err != nil || !strings.Contains(out, "ident: unspecified") {
			t.Fatalf("bwrap check-attr index.html = (%q, %v), want ident: unspecified", out, err)
		}
		if out, err := runInBwrap(pubWS, freshEnv, "check-attr", "ident", "text", "eol", "filter", "working-tree-encoding", "--", "sub/nested.html"); err != nil {
			t.Fatalf("bwrap check-attr sub/nested.html: %v\n%s", err, out)
		} else {
			for _, attr := range []string{"ident", "text", "eol", "filter", "working-tree-encoding"} {
				if !strings.Contains(out, attr+": unspecified") {
					t.Fatalf("bwrap check-attr sub/nested.html missing %s: unspecified:\n%s", attr, out)
				}
			}
		}
		if out, err := runInBwrap(pubWS, freshEnv, "check-attr", "binary", "--", "attr-check.txt"); err != nil || !strings.Contains(out, "binary: set") {
			t.Fatalf("bwrap check-attr attr-check.txt = (%q, %v), want binary: set", out, err)
		}

		// Verify moved bundle path still reports empty status under mounted /etc/gitattributes.
		movedWS := filepath.Join(t.TempDir(), "moved-workspace")
		if err := os.Rename(pubWS, movedWS); err != nil {
			t.Fatal(err)
		}
		if out, err := runInBwrap(movedWS, freshEnv, "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("bwrap git status after move = (%q, %v), want empty", out, err)
		}
	})

	t.Run("Finding 1: CR and CRLF trustedFolders.json comments publish identical local model and locality while malformed JSONC falls back to remote", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			trustBody    func(storeRoot string) string
			wantModel    string
			wantLocal    bool
			wantLocality string
		}{
			{
				name:         "cr_only",
				trustBody:    func(s string) string { return fmt.Sprintf("// CR comment\r{%q:\"TRUST_FOLDER\",}", s) },
				wantModel:    "local/weights",
				wantLocal:    true,
				wantLocality: "local",
			},
			{
				name:         "crlf",
				trustBody:    func(s string) string { return fmt.Sprintf("// CRLF comment\r\n{%q:\"TRUST_FOLDER\",}", s) },
				wantModel:    "local/weights",
				wantLocal:    true,
				wantLocality: "local",
			},
			{
				name:         "unclosed_block_comment",
				trustBody:    func(s string) string { return fmt.Sprintf("{%q:\"TRUST_FOLDER\"} /*/", s) },
				wantModel:    "station/weights",
				wantLocal:    false,
				wantLocality: "remote",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, k := range []string{
					"QWEN_HOME", "QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
					"QWEN_CODE_TRUSTED_FOLDERS_PATH", "OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL",
				} {
					t.Setenv(k, "")
					_ = os.Unsetenv(k)
				}
				homeDir := t.TempDir()
				t.Setenv("HOME", homeDir)
				if err := os.MkdirAll(filepath.Join(homeDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "settings.json"), []byte(`{
					"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
					"model": {"name": "station/weights"},
					"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "https://station.example.com/v1"}]}
				}`), 0o600); err != nil {
					t.Fatal(err)
				}

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(`{
					"security": {"auth": {"selectedType": "openai"}},
					"model": {"name": "station/weights"},
					"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "http://127.0.0.1:8241/v1"}]}
				}`), 0o600); err != nil {
					t.Fatal(err)
				}

				storeRoot := t.TempDir()
				if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "trustedFolders.json"), []byte(tc.trustBody(storeRoot)), 0o600); err != nil {
					t.Fatal(err)
				}

				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(%s): %v", tc.name, err)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("Execute(%s) meta = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						tc.name, bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantLocal, tc.wantLocality)
				}
			})
		}
	})
}

func TestFix24SettingsFallbackCorruptedScrubAndCrossFileGitAttrMacros(t *testing.T) {
	clearQwenEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL", "QWEN_AUTH_TYPE",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	t.Run("Finding 1: runner publishes exact model and locality for all 5 Astra workspace settings.json fixtures", func(t *testing.T) {
		wsBase := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8241/v1"}]}}`
		wsTrailingObj := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8241/v1"}]},}`
		wsTrailingArr := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8241/v1"},]}}`

		for _, tc := range []struct {
			name         string
			wsBody       string
			wantModel    string
			wantLocal    bool
			wantLocality string
		}{
			{name: "ordinary_json", wsBody: wsBase, wantModel: "local/weights", wantLocal: true, wantLocality: "local"},
			{name: "lf_comment", wsBody: "// note\n" + wsBase, wantModel: "local/weights", wantLocal: true, wantLocality: "local"},
			{name: "crlf_comment", wsBody: "// note\r\n" + wsBase, wantModel: "local/weights", wantLocal: true, wantLocality: "local"},
			{name: "bare_cr_comment", wsBody: "// note\r" + wsBase, wantModel: "station/weights", wantLocal: false, wantLocality: "remote"},
			{name: "trailing_comma_obj", wsBody: wsTrailingObj, wantModel: "station/weights", wantLocal: false, wantLocality: "remote"},
			{name: "trailing_comma_arr", wsBody: wsTrailingArr, wantModel: "station/weights", wantLocal: false, wantLocality: "remote"},
			{name: "unclosed_block_comment", wsBody: wsBase + " /* unclosed", wantModel: "local/weights", wantLocal: true, wantLocality: "local"},
			{name: "slash_star_slash", wsBody: wsBase + " /*/", wantModel: "local/weights", wantLocal: true, wantLocality: "local"},
			{name: "malformed_comma_only", wsBody: `{,}`, wantModel: "station/weights", wantLocal: false, wantLocality: "remote"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearQwenEnv(t)
				homeDir := t.TempDir()
				t.Setenv("HOME", homeDir)
				if err := os.MkdirAll(filepath.Join(homeDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "settings.json"), []byte(`{
					"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
					"model": {"name": "station/weights"},
					"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "https://station.example.com/v1"}]}
				}`), 0o600); err != nil {
					t.Fatal(err)
				}

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(tc.wsBody), 0o600); err != nil {
					t.Fatal(err)
				}

				storeRoot := t.TempDir()
				if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "trustedFolders.json"), []byte(fmt.Sprintf("{%q:\"TRUST_FOLDER\"}", storeRoot)), 0o600); err != nil {
					t.Fatal(err)
				}

				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(%s): %v", tc.name, err)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("Execute(%s) meta = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						tc.name, bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantLocal, tc.wantLocality)
				}
			})
		}
	})

	t.Run("Finding 2: settings.json.corrupted excluded from baseline, scrubbed post-run, rejected in git history, unrelated files kept", func(t *testing.T) {
		clearQwenEnv(t)
		homeDir := t.TempDir()
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", "./custom-qwen-home")

		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		for _, sub := range []string{".qwen", "custom-qwen-home"} {
			if err := os.MkdirAll(filepath.Join(starterDir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for rel, body := range map[string]string{
			"package.json":                             `{"name":"demo"}`,
			"index.html":                               "<!doctype html>\n",
			"app.corrupted":                            "preserve-app",
			"notes.json.corrupted":                     "preserve-notes-json",
			".qwen/notes.corrupted":                    "preserve-qwen-notes",
			".qwen/settings.json.corrupted":            `{"pre":"existing-recovery-fixture",}`,
			"custom-qwen-home/settings.json.corrupted": `{"pre":"custom-home-recovery",}`,
		} {
			if err := os.WriteFile(filepath.Join(starterDir, rel), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			// Simulate Qwen 0.29.5 creating settings.json.corrupted during the run in both homes.
			for _, rel := range []string{".qwen/settings.json.corrupted", "custom-qwen-home/settings.json.corrupted"} {
				if err := os.WriteFile(filepath.Join(opts.WorkDir, rel), []byte(`{"runtime":"recovery-copy",}`), 0o600); err != nil {
					t.Fatalf("write runtime %s: %v", rel, err)
				}
			}
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")

		// Both pre-existing and agent-created settings.json.corrupted must be absent from workspace & git.
		for _, scrubbed := range []string{".qwen/settings.json.corrupted", "custom-qwen-home/settings.json.corrupted"} {
			if _, err := os.Lstat(filepath.Join(pubWS, scrubbed)); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be scrubbed, lstat err=%v", scrubbed, err)
			}
		}
		// Unrelated *.corrupted files must be preserved untouched!
		for rel, want := range map[string]string{
			"app.corrupted":         "preserve-app",
			"notes.json.corrupted":  "preserve-notes-json",
			".qwen/notes.corrupted": "preserve-qwen-notes",
		} {
			got, err := os.ReadFile(filepath.Join(pubWS, rel))
			if err != nil || string(got) != want {
				t.Fatalf("unrelated file %s = (%q, %v), want (%q, nil)", rel, string(got), err, want)
			}
		}
		// Verify Git history/objects contain neither recovery copy.
		if err := verifyNoSensitivePathsInGit(pubWS, nil, []string{"custom-qwen-home"}); err != nil {
			t.Fatalf("verifyNoSensitivePathsInGit on clean published bundle: %v", err)
		}

		// Negative control: if settings.json.corrupted is force-committed into git, verifyNoSensitivePathsInGit MUST refuse.
		badWS := t.TempDir()
		if err := os.MkdirAll(filepath.Join(badWS, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := initGitRepoWithHomes(badWS, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badWS, ".qwen", "settings.json.corrupted"), []byte(`{,}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runGitChecked(badWS, "add", "-f", ".qwen/settings.json.corrupted"); err != nil {
			t.Fatal(err)
		}
		if err := verifyNoSensitivePathsInGit(badWS, nil, nil); err == nil {
			t.Fatal("verifyNoSensitivePathsInGit accepted .qwen/settings.json.corrupted in git index, want error")
		}
		if err := runGitChecked(badWS, "commit", "-q", "-m", "leak", "--no-verify"); err != nil {
			t.Fatal(err)
		}
		if err := runGitChecked(badWS, "rm", "-q", "--cached", ".qwen/settings.json.corrupted"); err != nil {
			t.Fatal(err)
		}
		if err := verifyNoSensitivePathsInGit(badWS, nil, nil); err == nil {
			t.Fatal("verifyNoSensitivePathsInGit accepted .qwen/settings.json.corrupted in git history, want error")
		}
	})

	t.Run("Finding 3: cross-file /etc/gitattributes macros, nested .gitattributes, post-run refresh, hijacked binary, and workspace-owned macros", func(t *testing.T) {
		clearQwenEnv(t)
		homeDir := t.TempDir()
		t.Setenv("HOME", homeDir)

		idBlob := "$Id: 0000000000000000000000000000000000000000 $\n"
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		rootGitAttrs := strings.Join([]string{
			"[attr]ws-owned ident",
			"attr-check.txt binary",
			"index.html release-id",
			"ws-macro.txt ws-owned",
			"\"spaced file.html\" quoted-macro",
			"",
		}, "\n")
		subGitAttrs := "nested.html release-id\n"
		starterFiles := map[string]string{
			"package.json":       `{"name":"demo"}`,
			"index.html":         idBlob,
			"sub/nested.html":    idBlob,
			"attr-check.txt":     idBlob,
			"ws-macro.txt":       "hello\n",
			"spaced file.html":   idBlob,
			".gitattributes":     rootGitAttrs,
			"sub/.gitattributes": subGitAttrs,
		}
		for rel, body := range starterFiles {
			if err := os.WriteFile(filepath.Join(starterDir, rel), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			// Also exercise post-run refresh: agent adds a nested .gitattributes referencing a new custom macro.
			if err := os.MkdirAll(filepath.Join(opts.WorkDir, "agentdir"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(opts.WorkDir, "agentdir", ".gitattributes"), []byte("added.html agent-macro\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(opts.WorkDir, "agentdir", "added.html"), []byte(idBlob), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := runGitChecked(opts.WorkDir, "add", "agentdir/.gitattributes", "agentdir/added.html"); err != nil {
				t.Fatal(err)
			}
			if err := runGitChecked(opts.WorkDir, "commit", "-q", "-m", "agent adds nested gitattributes", "--no-verify"); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")

		// Verify .git/info/reset-attributes includes [attr]binary -diff -merge -text and all workspace + post-run custom macro shadows.
		resetBytes, err := os.ReadFile(filepath.Join(pubWS, ".git", "info", "reset-attributes"))
		if err != nil {
			t.Fatalf("read reset-attributes: %v", err)
		}
		resetText := string(resetBytes)
		for _, wantLine := range []string{
			"[attr]binary -diff -merge -text\n",
			"[attr]agent-macro\n",
			"[attr]quoted-macro\n",
			"[attr]release-id\n",
			"[attr]ws-owned\n",
			workspaceGitResetAttributesContent,
		} {
			if !strings.Contains(resetText, wantLine) {
				t.Fatalf("reset-attributes missing %q:\n%s", wantLine, resetText)
			}
		}

		// Verify starter blobs are byte-exact in HEAD~1 (baseline commit).
		for _, rel := range []string{"index.html", "sub/nested.html", "attr-check.txt", "spaced file.html"} {
			gotBlob, err := runGitCheckedOutput(pubWS, "show", "HEAD~1:"+rel)
			if err != nil || gotBlob != idBlob {
				t.Fatalf("baseline blob %s = (%q, %v), want exact %q", rel, gotBlob, err, idBlob)
			}
		}

		bwrapPath, lookErr := exec.LookPath("bwrap")
		if lookErr != nil {
			t.Logf("bwrap not installed; skipping mounted /etc/gitattributes cross-file macro check")
			return
		}
		sysAttrFile := filepath.Join(t.TempDir(), "sys-gitattributes")
		sysAttrContent := strings.Join([]string{
			"index.html ident",
			"[attr]release-id ident",
			"[attr]quoted-macro ident",
			"[attr]agent-macro ident",
			"[attr]binary ident",
			"[attr]text ident",
			"[attr]ws-owned text",
			"",
		}, "\n")
		if err := os.WriteFile(sysAttrFile, []byte(sysAttrContent), 0o644); err != nil {
			t.Fatal(err)
		}
		freshHome := t.TempDir()
		freshEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + freshHome}

		runInBwrap := func(cwd string, env []string, gitArgs ...string) (string, error) {
			args := []string{
				"--bind", "/", "/",
				"--dev", "/dev",
				"--proc", "/proc",
				"--overlay-src", "/etc",
				"--tmp-overlay", "/etc",
				"--ro-bind", sysAttrFile, "/etc/gitattributes",
				"--chdir", cwd,
				"git",
			}
			args = append(args, gitArgs...)
			cmd := exec.Command(bwrapPath, args...)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			return string(out), err
		}

		// Positive control: unisolated repo sees system macro [attr]release-id ident.
		ctrlRepo := t.TempDir()
		if out, err := runInBwrap(ctrlRepo, freshEnv, "init", "-q"); err != nil {
			t.Logf("bwrap userns unavailable (%v: %s); skipping mounted /etc/gitattributes sub-check", err, strings.TrimSpace(out))
			return
		}
		if err := os.WriteFile(filepath.Join(ctrlRepo, ".gitattributes"), []byte("index.html release-id\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if ctrlOut, err := runInBwrap(ctrlRepo, freshEnv, "check-attr", "ident", "--", "index.html"); err != nil || !strings.Contains(ctrlOut, "index.html: ident: set") {
			t.Fatalf("positive control cross-file system macro failed: err=%v out=%q", err, ctrlOut)
		}

		// Immediate fresh-HOME git status --porcelain (before any mtime touch) MUST be empty!
		if out, err := runInBwrap(pubWS, freshEnv, "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("immediate fresh-HOME bwrap git status = (%q, %v), want empty", out, err)
		}

		// Check attributes under mounted /etc/gitattributes!
		checkAttrExpectations := []struct {
			file  string
			attrs []string
			wants []string
		}{
			{
				file:  "index.html",
				attrs: []string{"ident", "release-id"},
				wants: []string{"ident: unspecified", "release-id: set"},
			},
			{
				file:  "sub/nested.html",
				attrs: []string{"ident", "release-id"},
				wants: []string{"ident: unspecified", "release-id: set"},
			},
			{
				file:  "spaced file.html",
				attrs: []string{"ident", "quoted-macro"},
				wants: []string{"ident: unspecified", "quoted-macro: set"},
			},
			{
				file:  "agentdir/added.html",
				attrs: []string{"ident", "agent-macro"},
				wants: []string{"ident: unspecified", "agent-macro: set"},
			},
			{
				file:  "attr-check.txt",
				attrs: []string{"binary", "ident", "diff", "merge", "text"},
				wants: []string{"binary: set", "ident: unspecified", "diff: unset", "merge: unset", "text: unset"},
			},
			{
				file:  "ws-macro.txt",
				attrs: []string{"ident", "text", "ws-owned"},
				wants: []string{"ident: set", "text: unspecified", "ws-owned: set"},
			},
		}
		for _, tc := range checkAttrExpectations {
			args := append([]string{"check-attr"}, tc.attrs...)
			args = append(args, "--", tc.file)
			out, err := runInBwrap(pubWS, freshEnv, args...)
			if err != nil {
				t.Fatalf("bwrap check-attr %s: %v\n%s", tc.file, err, out)
			}
			for _, want := range tc.wants {
				if !strings.Contains(out, want) {
					t.Fatalf("bwrap check-attr %s missing %q:\n%s", tc.file, want, out)
				}
			}
		}

		// Touch timestamps so Git re-examines file contents, then verify status across all 5 views!
		future := time.Now().Add(2 * time.Second)
		for _, rel := range []string{"index.html", "sub/nested.html", "attr-check.txt", "ws-macro.txt", "spaced file.html", "agentdir/added.html"} {
			if err := os.Chtimes(filepath.Join(pubWS, rel), future, future); err != nil {
				t.Fatal(err)
			}
		}
		outsideDir := t.TempDir()
		for _, tc := range []struct {
			name string
			cwd  string
			env  []string
			args []string
		}{
			{name: "producer_root", cwd: pubWS, env: os.Environ(), args: []string{"status", "--porcelain"}},
			{name: "fresh_root", cwd: pubWS, env: freshEnv, args: []string{"status", "--porcelain"}},
			{name: "fresh_subdir", cwd: filepath.Join(pubWS, "sub"), env: freshEnv, args: []string{"status", "--porcelain"}},
			{name: "fresh_git_dir_work_tree", cwd: outsideDir, env: freshEnv, args: []string{"--git-dir=" + filepath.Join(pubWS, ".git"), "--work-tree=" + pubWS, "status", "--porcelain"}},
		} {
			out, err := runInBwrap(tc.cwd, tc.env, tc.args...)
			if err != nil || strings.TrimSpace(out) != "" {
				t.Fatalf("bwrap git %s after mtime refresh = (%q, %v), want empty", tc.name, out, err)
			}
		}

		movedWS := filepath.Join(t.TempDir(), "moved-bundle-ws")
		if err := os.Rename(pubWS, movedWS); err != nil {
			t.Fatal(err)
		}
		if out, err := runInBwrap(movedWS, freshEnv, "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("bwrap git status after move = (%q, %v), want empty", out, err)
		}
	})
}

func TestFix25OperatorErrGitAttrStreamingBlankAndAtomicReset(t *testing.T) {
	clearQwenEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL", "QWEN_AUTH_TYPE",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	t.Run("Finding 1: malformed operator layers across all 6 placements never claim local endpoint", func(t *testing.T) {
		loopbackJSON := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8241/v1"}]}}`

		type tcSpec struct {
			name           string
			scope          string
			workspaceLocal bool
		}
		cases := []tcSpec{
			{name: "user_external", scope: "user", workspaceLocal: false},
			{name: "user_workspace_local", scope: "user", workspaceLocal: true},
			{name: "system_external", scope: "system", workspaceLocal: false},
			{name: "system_workspace_local", scope: "system", workspaceLocal: true},
			{name: "system_defaults_external", scope: "systemDefaults", workspaceLocal: false},
			{name: "system_defaults_workspace_local", scope: "systemDefaults", workspaceLocal: true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearQwenEnv(t)
				extDir := t.TempDir()
				t.Setenv("HOME", extDir)
				extUserDir := filepath.Join(extDir, "user-home")
				extSysDir := filepath.Join(extDir, "sys")
				for _, d := range []string{extUserDir, extSysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				extSysPath := filepath.Join(extSysDir, "settings.json")
				extDefPath := filepath.Join(extSysDir, "system-defaults.json")

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(starterDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				t.Setenv("QWEN_HOME", extUserDir)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", extSysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", extDefPath)

				switch tc.scope {
				case "user":
					if tc.workspaceLocal {
						t.Setenv("QWEN_HOME", "./ws-user")
						if err := os.MkdirAll(filepath.Join(starterDir, "ws-user"), 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(starterDir, "ws-user", "settings.json"), []byte(`{,}`), 0o600); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := os.WriteFile(filepath.Join(extUserDir, "settings.json"), []byte(`{,}`), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(extSysPath, []byte(loopbackJSON), 0o600); err != nil {
						t.Fatal(err)
					}
				case "system":
					if tc.workspaceLocal {
						t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./ws-sys/settings.json")
						if err := os.MkdirAll(filepath.Join(starterDir, "ws-sys"), 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(starterDir, "ws-sys", "settings.json"), []byte(`{,}`), 0o600); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := os.WriteFile(extSysPath, []byte(`{,}`), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(filepath.Join(extUserDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
						t.Fatal(err)
					}
				case "systemDefaults":
					if tc.workspaceLocal {
						t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "./ws-sys/system-defaults.json")
						if err := os.MkdirAll(filepath.Join(starterDir, "ws-sys"), 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(starterDir, "ws-sys", "system-defaults.json"), []byte(`{,}`), 0o600); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := os.WriteFile(extDefPath, []byte(`{,}`), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(filepath.Join(extUserDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					if tc.scope == "user" && tc.workspaceLocal {
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "ws-user", "settings.json.corrupted"), []byte(`{,}`), 0o600)
					}
					now := time.Now()
					return hud.Result{ExitCode: 52, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(%s): %v", tc.name, err)
				}
				if bundle.Meta.ExitCode != 52 || bundle.Meta.Model != "station/weights" || bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "" {
					t.Fatalf("Execute(%s) meta = (ExitCode=%d, Model=%q, IsLocal=%v, EndpointLocality=%q), want (52, station/weights, false, \"\")",
						tc.name, bundle.Meta.ExitCode, bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
				}
				if tc.workspaceLocal {
					for _, scrubbed := range []string{"ws-user/settings.json", "ws-user/settings.json.corrupted", "ws-sys/settings.json", "ws-sys/system-defaults.json"} {
						if _, lerr := os.Lstat(filepath.Join(bundle.Dir, "workspace", scrubbed)); !os.IsNotExist(lerr) {
							t.Fatalf("%s: expected %s scrubbed from published workspace, lstat err=%v", tc.name, scrubbed, lerr)
						}
					}
				}
			})
		}

		// Control: ResolveEndpointLocalityWithSettings refuses snapshot with LoadErr != nil.
		if isLoc, expRem, mURL := ResolveEndpointLocalityWithSettings(
			TelemetryOpts{Harness: "qwen", Model: "station/weights", RawModel: "station/weights", RawModelSet: true},
			harness.QwenSettings{LoadErr: errors.New("bad operator json")},
		); isLoc || expRem || mURL != "" {
			t.Fatalf("ResolveEndpointLocalityWithSettings(LoadErr!=nil) = (%v, %v, %q), want (false, false, \"\")", isLoc, expRem, mURL)
		}
	})

	t.Run("Finding 2 & 3: gitattributes 100 MiB streaming, BLANK tokenization, and error propagation", func(t *testing.T) {
		got := map[string]struct{}{}
		parseGitAttributesCustomNames([]byte(
			"nested.html nested-id\n"+
				"nested.html\rnested-cr\n"+
				"[attr]m1\rm2\n"+
				"\"index.html\"\rrelease-id\n"+
				"\rindex.html\rlead-cr\n"+
				"a.txt\vnot-blank\n"+
				"b.txt\fnot-blank2\n",
		), got)
		for _, want := range []string{"nested-id", "nested-cr", "m2", "release-id", "lead-cr"} {
			if _, ok := got[want]; !ok {
				t.Fatalf("parseGitAttributesCustomNames missing %q; got=%v", want, got)
			}
		}
		for _, unwanted := range []string{"not-blank", "not-blank2"} {
			if _, ok := got[unwanted]; ok {
				t.Fatalf("parseGitAttributesCustomNames unexpectedly split on \\v/\\f and extracted %q", unwanted)
			}
		}

		// 1.05 MiB file (66,000 comment lines + rule) streams cleanly and extracts nested-id.
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		var bigBuf strings.Builder
		bigBuf.WriteString("nested.html nested-id\n")
		for i := 0; i < 66000; i++ {
			bigBuf.WriteString("# comment line!\n")
		}
		if bigBuf.Len() <= 1<<20 {
			t.Fatalf("expected fixture > 1 MiB, got %d bytes", bigBuf.Len())
		}
		if err := os.WriteFile(filepath.Join(ws, "sub", ".gitattributes"), []byte(bigBuf.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		attrs, err := collectWorkspaceGitAttributeNames(nil, ws)
		if err != nil {
			t.Fatalf("collectWorkspaceGitAttributeNames(1.05 MiB): %v", err)
		}
		if len(attrs) != 1 || attrs[0] != "nested-id" {
			t.Fatalf("collectWorkspaceGitAttributeNames(1.05 MiB) = %v, want [nested-id]", attrs)
		}

		// Directory named .gitattributes is ignored (matching Git).
		wsDirAttr := t.TempDir()
		if err := os.MkdirAll(filepath.Join(wsDirAttr, ".gitattributes"), 0o755); err != nil {
			t.Fatal(err)
		}
		if attrs, err := collectWorkspaceGitAttributeNames(nil, wsDirAttr); err != nil || len(attrs) != 0 {
			t.Fatalf("collectWorkspaceGitAttributeNames(dir .gitattributes) = (%v, %v), want ([], nil)", attrs, err)
		}

		// Symlink .gitattributes fails closed!
		wsSym := t.TempDir()
		target := filepath.Join(t.TempDir(), "ext")
		if err := os.WriteFile(target, []byte("*.html leak-attr\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(wsSym, ".gitattributes")); err != nil {
			t.Fatal(err)
		}
		if _, err := collectWorkspaceGitAttributeNames(nil, wsSym); err == nil {
			t.Fatal("collectWorkspaceGitAttributeNames(symlink .gitattributes) = nil, want error")
		}

		// FIFO .gitattributes fails closed immediately without blocking!
		wsFIFO := t.TempDir()
		if err := unix.Mkfifo(filepath.Join(wsFIFO, ".gitattributes"), 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := collectWorkspaceGitAttributeNames(nil, wsFIFO)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("collectWorkspaceGitAttributeNames(FIFO .gitattributes) = nil, want error")
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "collectWorkspaceGitAttributeNames blocked on FIFO .gitattributes")
		}

		// Unreadable .git/info/attributes fails closed (non-root)!
		if os.Geteuid() != 0 {
			wsInfo := t.TempDir()
			if err := os.MkdirAll(filepath.Join(wsInfo, ".git", "info"), 0o755); err != nil {
				t.Fatal(err)
			}
			infoAttr := filepath.Join(wsInfo, ".git", "info", "attributes")
			if err := os.WriteFile(infoAttr, []byte("*.html secret-attr\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(infoAttr, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(infoAttr, 0o600) })
			if _, err := collectWorkspaceGitAttributeNames(nil, wsInfo); err == nil {
				t.Fatal("collectWorkspaceGitAttributeNames(chmod 0000 .git/info/attributes) = nil, want error")
			}
		}
	})

	t.Run("Finding 4: writeWorkspaceGitResetAttributesInRoot replaces atomically without mutating hardlink or symlink canary", func(t *testing.T) {
		ws := t.TempDir()
		infoDir := filepath.Join(ws, ".git", "info")
		if err := os.MkdirAll(infoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		canaryPath := filepath.Join(t.TempDir(), "canary.txt")
		canaryBytes := []byte("DO-NOT-TOUCH-CANARY-BYTES\n")
		if err := os.WriteFile(canaryPath, canaryBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		resetPath := filepath.Join(infoDir, "reset-attributes")
		if err := os.Link(canaryPath, resetPath); err != nil {
			t.Fatalf("hardlink reset-attributes -> canary: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ws, ".gitattributes"), []byte("index.html\rrelease-id\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		root, err := os.OpenRoot(ws)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		if err := writeWorkspaceGitResetAttributesInRoot(root, ws, false); err != nil {
			t.Fatalf("writeWorkspaceGitResetAttributesInRoot(hardlinked): %v", err)
		}

		// 1. Canary bytes must be 100% unchanged!
		gotCanary, err := os.ReadFile(canaryPath)
		if err != nil || !bytes.Equal(gotCanary, canaryBytes) {
			t.Fatalf("hardlink canary mutated! got=%q err=%v want=%q", string(gotCanary), err, string(canaryBytes))
		}
		// 2. reset-attributes must be a brand-new inode with nlink == 1 and expected content!
		canarySt, err := os.Lstat(canaryPath)
		if err != nil {
			t.Fatal(err)
		}
		resetSt, err := os.Lstat(resetPath)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(canarySt, resetSt) {
			t.Fatal("reset-attributes still shares inode with hardlink canary after atomic replacement")
		}
		var rawSt unix.Stat_t
		if err := unix.Lstat(resetPath, &rawSt); err != nil {
			t.Fatal(err)
		}
		if rawSt.Nlink != 1 {
			t.Fatalf("reset-attributes nlink = %d, want 1", rawSt.Nlink)
		}
		gotReset, err := os.ReadFile(resetPath)
		if err != nil || !strings.Contains(string(gotReset), "[attr]release-id\n") {
			t.Fatalf("reset-attributes content missing [attr]release-id: %q (err=%v)", string(gotReset), err)
		}
		// 3. No leftover temp files in .git/info.
		infoEntries, err := os.ReadDir(infoDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range infoEntries {
			if strings.HasSuffix(e.Name(), ".tmp") {
				t.Fatalf("leftover temp file in .git/info: %s", e.Name())
			}
		}

		// 4. Symlink at reset-attributes is refused without mutating target.
		if err := os.Remove(resetPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(canaryPath, resetPath); err != nil {
			t.Fatal(err)
		}
		if err := writeWorkspaceGitResetAttributesInRoot(root, ws, false); err == nil {
			t.Fatal("writeWorkspaceGitResetAttributesInRoot(symlink) = nil, want refusal")
		}
		gotCanary, err = os.ReadFile(canaryPath)
		if err != nil || !bytes.Equal(gotCanary, canaryBytes) {
			t.Fatalf("symlink canary mutated! got=%q err=%v", string(gotCanary), err)
		}

		// 5. Directory at reset-attributes is refused.
		if err := os.Remove(resetPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(resetPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeWorkspaceGitResetAttributesInRoot(root, ws, false); err == nil {
			t.Fatal("writeWorkspaceGitResetAttributesInRoot(dir) = nil, want refusal")
		}
	})

	t.Run("Finding 2 & 3 live bwrap: 1.05 MiB and CR-separated nested .gitattributes stay clean under /etc/gitattributes", func(t *testing.T) {
		bwrapPath, lookErr := exec.LookPath("bwrap")
		if lookErr != nil {
			t.Skip("bwrap not installed")
		}
		sysAttrFile := filepath.Join(t.TempDir(), "sys-gitattributes")
		if err := os.WriteFile(sysAttrFile, []byte("[attr]nested-id ident\n[attr]release-id ident\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		freshHome := t.TempDir()
		freshEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + freshHome}
		runInBwrap := func(cwd string, gitArgs ...string) (string, error) {
			args := []string{
				"--bind", "/", "/",
				"--dev", "/dev",
				"--proc", "/proc",
				"--overlay-src", "/etc",
				"--tmp-overlay", "/etc",
				"--ro-bind", sysAttrFile, "/etc/gitattributes",
				"--chdir", cwd,
				"git",
			}
			args = append(args, gitArgs...)
			cmd := exec.Command(bwrapPath, args...)
			cmd.Env = freshEnv
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		probeDir := t.TempDir()
		if out, err := runInBwrap(probeDir, "init", "-q"); err != nil {
			t.Skipf("bwrap userns unavailable: %v (%s)", err, strings.TrimSpace(out))
		}

		idBlob := "<!-- $Id: 0123456789abcdef0123456789abcdef01234567$ -->\n"
		var bigNested strings.Builder
		bigNested.WriteString("nested.html nested-id\n")
		for i := 0; i < 66000; i++ {
			bigNested.WriteString("# comment line!\n")
		}

		for _, tc := range []struct {
			name      string
			nestedRaw string
		}{
			{name: "space_control", nestedRaw: "nested.html nested-id\n"},
			{name: "over_1mib_66k_comments", nestedRaw: bigNested.String()},
			{name: "cr_separator", nestedRaw: "nested.html\rnested-id\n"},
			{name: "cr_quoted_and_leading", nestedRaw: "\r\"nested.html\"\rnested-id\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearQwenEnv(t)
				homeDir := t.TempDir()
				t.Setenv("HOME", homeDir)
				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(filepath.Join(starterDir, "sub"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte(idBlob), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "sub", "nested.html"), []byte(idBlob), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "sub", ".gitattributes"), []byte(tc.nestedRaw), 0o644); err != nil {
					t.Fatal(err)
				}

				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
					User:        "tester",
					Harness:     "custom",
					Model:       "station/weights",
					CustomCmd:   "true",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(%s): %v", tc.name, err)
				}
				pubWS := filepath.Join(bundle.Dir, "workspace")
				// Verify byte-exact baseline blob.
				gotBlob, err := runGitCheckedOutput(pubWS, "show", "HEAD:sub/nested.html")
				if err != nil || gotBlob != idBlob {
					t.Fatalf("%s baseline blob = (%q, %v), want exact %q", tc.name, gotBlob, err, idBlob)
				}
				// Verify ident is unspecified under mounted /etc/gitattributes!
				attrOut, err := runInBwrap(pubWS, "check-attr", "ident", "nested-id", "--", "sub/nested.html")
				if err != nil || !strings.Contains(attrOut, "ident: unspecified") || !strings.Contains(attrOut, "nested-id: set") {
					t.Fatalf("%s bwrap check-attr = (%q, %v), want ident: unspecified and nested-id: set", tc.name, attrOut, err)
				}
				// Verify immediate and post-mtime-refresh plain fresh-HOME git status --porcelain is empty!
				if statusOut, err := runInBwrap(pubWS, "status", "--porcelain"); err != nil || strings.TrimSpace(statusOut) != "" {
					t.Fatalf("%s immediate bwrap status = (%q, %v), want empty", tc.name, statusOut, err)
				}
				future := time.Now().Add(2 * time.Second)
				if err := os.Chtimes(filepath.Join(pubWS, "sub", "nested.html"), future, future); err != nil {
					t.Fatal(err)
				}
				if statusOut, err := runInBwrap(pubWS, "status", "--porcelain"); err != nil || strings.TrimSpace(statusOut) != "" {
					t.Fatalf("%s post-chtimes bwrap status = (%q, %v), want empty", tc.name, statusOut, err)
				}
			})
		}
	})
}

func TestFix26GitAttributesCUnquoteFallbackAndDirDescent(t *testing.T) {
	t.Run("Finding 3 unit: skipGitCQuotedPattern and parseGitAttributesLine match Git 2.53.0", func(t *testing.T) {
		lines := []struct {
			line string
			want []string
		}{
			{line: `"chapter.html nested-id`, want: []string{"nested-id"}},
			{line: `"a b"extra nested-id`, want: []string{"extra", "nested-id"}},
			{line: `"a\qb" nested-id`, want: []string{"nested-id"}},
			{line: `"\042chapter.html" nested-id`, want: []string{"nested-id"}},
			{line: `"a\777b" nested-id`, want: []string{"nested-id"}},
			{line: `"a b\nc" nested-id`, want: []string{"nested-id"}},
		}
		for _, tc := range lines {
			got := map[string]struct{}{}
			parseGitAttributesLine(tc.line, got)
			for _, w := range tc.want {
				if _, ok := got[w]; !ok {
					t.Fatalf("parseGitAttributesLine(%q) missing %q; got=%v", tc.line, w, got)
				}
			}
		}
	})

	t.Run("Finding 4 unit: collectWorkspaceGitAttributeNames descends into directories named .gitattributes", func(t *testing.T) {
		ws := t.TempDir()
		innerDir := filepath.Join(ws, "sub", ".gitattributes", "inner")
		if err := os.MkdirAll(innerDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(innerDir, ".gitattributes"), []byte("nested.html nested-id\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := collectWorkspaceGitAttributeNames(nil, ws)
		if err != nil {
			t.Fatalf("collectWorkspaceGitAttributeNames: %v", err)
		}
		found := false
		for _, n := range got {
			if n == "nested-id" {
				found = true
			}
		}
		if !found {
			t.Fatalf("collectWorkspaceGitAttributeNames = %v, want nested-id from sub/.gitattributes/inner/.gitattributes", got)
		}
	})

	t.Run("Findings 3 & 4 live bwrap /etc/gitattributes end-to-end", func(t *testing.T) {
		bwrapPath, lookErr := exec.LookPath("bwrap")
		if lookErr != nil {
			t.Skip("bwrap not installed")
		}
		sysAttrFile := filepath.Join(t.TempDir(), "sys-gitattributes")
		if err := os.WriteFile(sysAttrFile, []byte("[attr]nested-id ident\n[attr]extra ident\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		freshHome := t.TempDir()
		freshEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + freshHome}
		runInBwrap := func(cwd string, gitArgs ...string) (string, error) {
			args := []string{
				"--bind", "/", "/",
				"--dev", "/dev",
				"--proc", "/proc",
				"--overlay-src", "/etc",
				"--tmp-overlay", "/etc",
				"--ro-bind", sysAttrFile, "/etc/gitattributes",
				"--chdir", cwd,
				"git",
			}
			args = append(args, gitArgs...)
			cmd := exec.Command(bwrapPath, args...)
			cmd.Env = freshEnv
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		ctrlRepo := t.TempDir()
		if out, err := runInBwrap(ctrlRepo, "init", "-q"); err != nil {
			t.Skipf("bwrap userns unavailable (%v: %s)", err, strings.TrimSpace(out))
		}

		idBlob := "$Id: 1234567890abcdef1234567890abcdef12345678 $\n"
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		innerDir := filepath.Join(starterDir, "sub", ".gitattributes", "inner")
		if err := os.MkdirAll(innerDir, 0o755); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{
			"package.json":   `{"name":"demo"}`,
			"index.html":     idBlob,
			`"chapter.html`:  idBlob,
			"a b":            idBlob,
			".gitattributes": "\"chapter.html nested-id\n\"a b\"extra nested-id\n\"a\\qb\" nested-id\n\"\\042chapter.html\" nested-id\n",
			"sub/.gitattributes/inner/.gitattributes": "nested.html nested-id\n",
			"sub/.gitattributes/inner/nested.html":    idBlob,
		}
		for rel, body := range files {
			if err := os.WriteFile(filepath.Join(starterDir, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build"},
			User:        "tester",
			Harness:     "custom",
			Model:       "station/weights",
			CustomCmd:   "true",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		pubWS := filepath.Join(bundle.Dir, "workspace")

		resetBytes, err := os.ReadFile(filepath.Join(pubWS, ".git", "info", "reset-attributes"))
		if err != nil {
			t.Fatalf("read reset-attributes: %v", err)
		}
		for _, want := range []string{"[attr]nested-id\n", "[attr]extra\n"} {
			if !strings.Contains(string(resetBytes), want) {
				t.Fatalf("reset-attributes missing %q:\n%s", want, string(resetBytes))
			}
		}

		checkFiles := []struct {
			rel   string
			attrs []string
			wants []string
		}{
			{rel: `"chapter.html`, attrs: []string{"ident", "nested-id"}, wants: []string{"ident: unspecified", "nested-id: set"}},
			{rel: "a b", attrs: []string{"ident", "extra", "nested-id"}, wants: []string{"ident: unspecified", "extra: set", "nested-id: set"}},
			{rel: "sub/.gitattributes/inner/nested.html", attrs: []string{"ident", "nested-id"}, wants: []string{"ident: unspecified", "nested-id: set"}},
		}
		for _, cf := range checkFiles {
			gotBlob, err := runGitCheckedOutput(pubWS, "show", "HEAD:"+cf.rel)
			if err != nil || gotBlob != idBlob {
				t.Fatalf("HEAD:%s = (%q, %v), want exact %q", cf.rel, gotBlob, err, idBlob)
			}
			args := append([]string{"check-attr"}, cf.attrs...)
			args = append(args, "--", cf.rel)
			attrOut, err := runInBwrap(pubWS, args...)
			if err != nil {
				t.Fatalf("bwrap check-attr %s: %v\n%s", cf.rel, err, attrOut)
			}
			for _, w := range cf.wants {
				if !strings.Contains(attrOut, w) {
					t.Fatalf("bwrap check-attr %s missing %q:\n%s", cf.rel, w, attrOut)
				}
			}
		}

		// Immediate status MUST be empty.
		if out, err := runInBwrap(pubWS, "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("immediate bwrap status = (%q, %v), want empty", out, err)
		}
		// Touch timestamps and verify across subdir, --git-dir/--work-tree, and relocated workspace.
		future := time.Now().Add(2 * time.Second)
		for _, cf := range checkFiles {
			if err := os.Chtimes(filepath.Join(pubWS, filepath.FromSlash(cf.rel)), future, future); err != nil {
				t.Fatal(err)
			}
		}
		outsideDir := t.TempDir()
		for _, view := range []struct {
			name string
			cwd  string
			args []string
		}{
			{name: "root", cwd: pubWS, args: []string{"status", "--porcelain"}},
			{name: "subdir", cwd: filepath.Join(pubWS, "sub", ".gitattributes", "inner"), args: []string{"status", "--porcelain"}},
			{name: "git_dir_work_tree", cwd: outsideDir, args: []string{"--git-dir=" + filepath.Join(pubWS, ".git"), "--work-tree=" + pubWS, "status", "--porcelain"}},
		} {
			if out, err := runInBwrap(view.cwd, view.args...); err != nil || strings.TrimSpace(out) != "" {
				t.Fatalf("post-chtimes bwrap status (%s) = (%q, %v), want empty", view.name, out, err)
			}
		}
		movedWS := filepath.Join(t.TempDir(), "moved-fix26-ws")
		if err := os.Rename(pubWS, movedWS); err != nil {
			t.Fatal(err)
		}
		if out, err := runInBwrap(movedWS, "status", "--porcelain"); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("moved bwrap status = (%q, %v), want empty", out, err)
		}
	})
}

func TestFix28PostSetupOperatorSettingsConvergenceAndPathLimits(t *testing.T) {
	const loopbackStationJSON = `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`
	const loopbackOpenAIJSON = `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"openai/weights"},"modelProviders":{"openai":[{"id":"openai/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_AUTH_TYPE", "QWEN_MODEL",
			"OPENAI_MODEL", "OPENAI_BASE_URL", "OPENAI_API_KEY",
			"ANTHROPIC_MODEL", "ANTHROPIC_BASE_URL", "GEMINI_MODEL", "GOOGLE_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"REALISM_BENCH_METRICS_URL", "REALISM_BENCH_VLLM_METRICS",
		} {
			t.Setenv(k, "")
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	scopes := []struct {
		name   string
		envKey string
		other  string
	}{
		{name: "system_settings", envKey: "QWEN_CODE_SYSTEM_SETTINGS_PATH", other: "QWEN_CODE_SYSTEM_DEFAULTS_PATH"},
		{name: "system_defaults", envKey: "QWEN_CODE_SYSTEM_DEFAULTS_PATH", other: "QWEN_CODE_SYSTEM_SETTINGS_PATH"},
	}

	// Finding 1: evaluate authoritative Qwen settings & endpoint locality AFTER PROMPT.md and .git exist.
	t.Run("finding1_post_setup_prompt_and_git_paths", func(t *testing.T) {
		cases := []struct {
			name         string
			rawPath      string
			wantModel    string
			wantLocal    bool
			wantLocality string
		}{
			{name: "prompt_trailing_slash", rawPath: "./PROMPT.md/", wantModel: "station/weights", wantLocal: false, wantLocality: ""},
			{name: "git_dir_trailing_slash", rawPath: "./.git/", wantModel: "station/weights", wantLocal: false, wantLocality: ""},
			{name: "git_head_trailing_slash", rawPath: "./.git/HEAD/", wantModel: "station/weights", wantLocal: false, wantLocality: ""},
			{name: "prompt_file", rawPath: "./PROMPT.md", wantModel: "station/weights", wantLocal: false, wantLocality: ""},
			{name: "missing_trailing_slash_control", rawPath: "./missing/", wantModel: "local/weights", wantLocal: true, wantLocality: "local"},
		}

		for _, sc := range scopes {
			for _, tc := range cases {
				t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
					clearEnv(t)
					homeDir := t.TempDir()
					qwenHome := filepath.Join(homeDir, "qwen-home")
					if err := os.MkdirAll(qwenHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(loopbackStationJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qwenHome)
					t.Setenv(sc.envKey, tc.rawPath)
					t.Setenv(sc.other, filepath.Join(homeDir, "absent-other.json"))

					orig := runAgent
					runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
						if _, err := os.Stat(filepath.Join(opts.WorkDir, "PROMPT.md")); err != nil {
							t.Errorf("PROMPT.md missing in child WorkDir: %v", err)
						}
						if _, err := os.Stat(filepath.Join(opts.WorkDir, ".git", "HEAD")); err != nil {
							t.Errorf(".git/HEAD missing in child WorkDir: %v", err)
						}
						now := time.Now()
						return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
					}
					t.Cleanup(func() { runAgent = orig })

					st, err := runstore.Open(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					bundle, err := Execute(context.Background(), st, RunRequest{
						Task:        makeMinimalTask(t, "alpha"),
						User:        "tester",
						Harness:     "qwen",
						Model:       "station/weights",
						CustomCmd:   "true",
						Headless:    true,
						DisableHUD:  true,
						SkipPower:   true,
						SkipMetrics: true,
					})
					if err != nil {
						t.Fatalf("Execute: %v", err)
					}
					if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
						t.Fatalf("meta = (model=%q, is_local=%v, locality=%q), want (%q, %v, %q)",
							bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
							tc.wantModel, tc.wantLocal, tc.wantLocality)
					}
				})
			}
		}
	})

	// Finding 2: exact initial staging workspace path converges cleanly without reusing discarded dirs.
	t.Run("finding2_exact_staging_workspace_convergence", func(t *testing.T) {
		waitFreshSecond := func() string {
			for {
				now := time.Now()
				if now.Nanosecond() < int(400*time.Millisecond) {
					return now.Format("20060102-150405")
				}
				time.Sleep(20 * time.Millisecond)
			}
		}

		for _, sc := range scopes {
			for _, trailing := range []string{"", "/"} {
				suffixName := "no_slash"
				if trailing != "" {
					suffixName = "trailing_slash"
				}

				t.Run(sc.name+"/local_slug_converges/"+suffixName, func(t *testing.T) {
					clearEnv(t)
					homeDir := t.TempDir()
					qwenHome := filepath.Join(homeDir, "qwen-home")
					if err := os.MkdirAll(qwenHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(loopbackStationJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qwenHome)
					t.Setenv(sc.other, filepath.Join(homeDir, "absent-other.json"))

					storeRoot := t.TempDir()
					st, err := runstore.Open(storeRoot)
					if err != nil {
						t.Fatal(err)
					}
					ts := waitFreshSecond()
					collidingWS := filepath.Join(storeRoot, ".staging", "alpha", ts+"_qwen_local-weights", "workspace")
					t.Setenv(sc.envKey, collidingWS+trailing)

					var childWorkDir string
					var collidingExistsAtLaunch bool
					orig := runAgent
					runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
						childWorkDir = opts.WorkDir
						_, serr := os.Lstat(collidingWS)
						collidingExistsAtLaunch = serr == nil
						now := time.Now()
						return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
					}
					t.Cleanup(func() { runAgent = orig })

					bundle, err := Execute(context.Background(), st, RunRequest{
						Task:        makeMinimalTask(t, "alpha"),
						User:        "tester",
						Harness:     "qwen",
						Model:       "station/weights",
						CustomCmd:   "true",
						Headless:    true,
						DisableHUD:  true,
						SkipPower:   true,
						SkipMetrics: true,
					})
					if err != nil {
						t.Fatalf("Execute: %v", err)
					}
					if collidingExistsAtLaunch {
						t.Fatalf("colliding initial staging workspace %q still existed when child launched in %q", collidingWS, childWorkDir)
					}
					if childWorkDir == collidingWS {
						t.Fatalf("child launched in colliding initial workspace %q; expected fresh converged workspace", childWorkDir)
					}
					if bundle.Meta.Model != "local/weights" || !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" {
						t.Fatalf("meta = (model=%q, is_local=%v, locality=%q), want (local/weights, true, local)",
							bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
					}
					if !strings.Contains(bundle.Meta.ID, "_qwen_local-weights") {
						t.Fatalf("runID = %q, want _qwen_local-weights slug", bundle.Meta.ID)
					}
					entries, rerr := os.ReadDir(filepath.Join(storeRoot, ".staging", "alpha"))
					if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
						t.Fatalf("ReadDir staging: %v", rerr)
					}
					if len(entries) != 0 {
						t.Fatalf("leftover staging directories: %v", entries)
					}
				})

				t.Run(sc.name+"/stable_openai_slug_control/"+suffixName, func(t *testing.T) {
					clearEnv(t)
					homeDir := t.TempDir()
					qwenHome := filepath.Join(homeDir, "qwen-home")
					if err := os.MkdirAll(qwenHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(loopbackOpenAIJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qwenHome)
					t.Setenv(sc.other, filepath.Join(homeDir, "absent-other.json"))

					storeRoot := t.TempDir()
					st, err := runstore.Open(storeRoot)
					if err != nil {
						t.Fatal(err)
					}
					ts := waitFreshSecond()
					collidingWS := filepath.Join(storeRoot, ".staging", "alpha", ts+"_qwen_openai-weights", "workspace")
					t.Setenv(sc.envKey, collidingWS+trailing)

					var childWorkDir string
					orig := runAgent
					runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
						childWorkDir = opts.WorkDir
						now := time.Now()
						return hud.Result{ExitCode: 52, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
					}
					t.Cleanup(func() { runAgent = orig })

					bundle, err := Execute(context.Background(), st, RunRequest{
						Task:        makeMinimalTask(t, "alpha"),
						User:        "tester",
						Harness:     "qwen",
						Model:       "openai/weights",
						CustomCmd:   "true",
						Headless:    true,
						DisableHUD:  true,
						SkipPower:   true,
						SkipMetrics: true,
					})
					if err != nil {
						t.Fatalf("Execute: %v", err)
					}
					if childWorkDir != collidingWS {
						t.Fatalf("childWorkDir = %q, want exact colliding workspace %q", childWorkDir, collidingWS)
					}
					if bundle.Meta.Model != "openai/weights" || bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "" {
						t.Fatalf("meta = (model=%q, is_local=%v, locality=%q), want (openai/weights, false, \"\")",
							bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
					}
					entries, rerr := os.ReadDir(filepath.Join(storeRoot, ".staging", "alpha"))
					if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
						t.Fatalf("ReadDir staging: %v", rerr)
					}
					if len(entries) != 0 {
						t.Fatalf("leftover staging directories: %v", entries)
					}
				})
			}
		}
	})

	// Finding 3: Linux PATH_MAX / NAME_MAX boundary parity through runner.Execute.
	t.Run("finding3_overlong_operator_paths_in_execute", func(t *testing.T) {
		cases := []struct {
			name         string
			rawPath      string
			wantModel    string
			wantLocal    bool
			wantLocality string
			linuxOnly    bool
		}{
			{
				name:         "rel_4094_missing_slash",
				rawPath:      strings.Repeat("./", 2043) + "missing/",
				wantModel:    "local/weights",
				wantLocal:    true,
				wantLocality: "local",
				linuxOnly:    true,
			},
			{
				name:         "rel_4095_missing_double_slash",
				rawPath:      strings.Repeat("./", 2043) + "missing//",
				wantModel:    "local/weights",
				wantLocal:    true,
				wantLocality: "local",
				linuxOnly:    true,
			},
			{
				name:         "rel_4096_missing_slash",
				rawPath:      strings.Repeat("./", 2044) + "missing/",
				wantModel:    "station/weights",
				wantLocal:    false,
				wantLocality: "",
			},
			{
				name:         "rel_4101_settings_json",
				rawPath:      strings.Repeat("./", 2044) + "settings.json",
				wantModel:    "station/weights",
				wantLocal:    false,
				wantLocality: "",
			},
			{
				name:         "rel_258_name_max",
				rawPath:      "./" + strings.Repeat("a", 256),
				wantModel:    "station/weights",
				wantLocal:    false,
				wantLocality: "",
			},
		}

		for _, sc := range scopes {
			for _, tc := range cases {
				t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
					if tc.linuxOnly && runtime.GOOS != "linux" {
						t.Skip("exact 4096-byte PATH_MAX boundary control is Linux-specific")
					}
					clearEnv(t)
					homeDir := t.TempDir()
					qwenHome := filepath.Join(homeDir, "qwen-home")
					if err := os.MkdirAll(qwenHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(loopbackStationJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qwenHome)
					t.Setenv(sc.envKey, tc.rawPath)
					t.Setenv(sc.other, filepath.Join(homeDir, "absent-other.json"))

					orig := runAgent
					runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
						now := time.Now()
						return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
					}
					t.Cleanup(func() { runAgent = orig })

					st, err := runstore.Open(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					bundle, err := Execute(context.Background(), st, RunRequest{
						Task:        makeMinimalTask(t, "alpha"),
						User:        "tester",
						Harness:     "qwen",
						Model:       "station/weights",
						CustomCmd:   "true",
						Headless:    true,
						DisableHUD:  true,
						SkipPower:   true,
						SkipMetrics: true,
					})
					if err != nil {
						t.Fatalf("Execute: %v", err)
					}
					if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
						t.Fatalf("meta = (model=%q, is_local=%v, locality=%q), want (%q, %v, %q)",
							bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
							tc.wantModel, tc.wantLocal, tc.wantLocality)
					}
				})
			}
		}
	})
}

func TestFix29RunnerOwnedFilesExternalRelativePathsAndFIFORefusal(t *testing.T) {
	const loopbackStationJSON = `{"$version":4,"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_AUTH_TYPE", "QWEN_MODEL",
			"OPENAI_MODEL", "OPENAI_BASE_URL", "OPENAI_API_KEY",
			"ANTHROPIC_MODEL", "ANTHROPIC_BASE_URL", "GEMINI_MODEL", "GOOGLE_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"REALISM_BENCH_METRICS_URL", "REALISM_BENCH_VLLM_METRICS",
		} {
			t.Setenv(k, "")
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	scopes := []struct {
		name   string
		envKey string
		other  string
	}{
		{name: "system_settings", envKey: "QWEN_CODE_SYSTEM_SETTINGS_PATH", other: "QWEN_CODE_SYSTEM_DEFAULTS_PATH"},
		{name: "system_defaults", envKey: "QWEN_CODE_SYSTEM_DEFAULTS_PATH", other: "QWEN_CODE_SYSTEM_SETTINGS_PATH"},
	}

	// Finding 1: <fresh-store>/bin/realism-bench and ../meta.json are materialized BEFORE
	// the authoritative Qwen settings snapshot on a fresh store.
	t.Run("finding1_fresh_store_meta_and_isolated_cli", func(t *testing.T) {
		type runnerOwnedCase struct {
			name         string
			makePath     func(storeRoot string) string
			wantModel    string
			wantLocal    bool
			wantLocality string
		}
		cases := []runnerOwnedCase{
			{
				name:         "parent_meta_json_trailing_slash",
				makePath:     func(_ string) string { return "../meta.json/" },
				wantModel:    "station/weights",
				wantLocal:    false,
				wantLocality: "",
			},
			{
				name:         "fresh_store_bin_realism_bench_trailing_slash",
				makePath:     func(storeRoot string) string { return filepath.Join(storeRoot, "bin", "realism-bench") + "/" },
				wantModel:    "station/weights",
				wantLocal:    false,
				wantLocality: "",
			},
			{
				name:         "parent_no_such_json_trailing_slash_control",
				makePath:     func(_ string) string { return "../no-such.json/" },
				wantModel:    "local/weights",
				wantLocal:    true,
				wantLocality: "local",
			},
		}

		for _, sc := range scopes {
			for _, tc := range cases {
				t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
					clearEnv(t)
					homeDir := t.TempDir()
					qwenHome := filepath.Join(homeDir, "qwen-home")
					if err := os.MkdirAll(qwenHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(loopbackStationJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					freshStoreRoot := t.TempDir()
					st, err := runstore.Open(freshStoreRoot)
					if err != nil {
						t.Fatal(err)
					}

					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qwenHome)
					t.Setenv(sc.envKey, tc.makePath(freshStoreRoot))
					t.Setenv(sc.other, filepath.Join(homeDir, "absent-other.json"))

					orig := runAgent
					runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
						if _, err := os.Stat(filepath.Join(filepath.Dir(opts.WorkDir), "meta.json")); err != nil {
							t.Errorf("../meta.json missing at child launch: %v", err)
						}
						if _, err := os.Stat(filepath.Join(freshStoreRoot, "bin", "realism-bench")); err != nil {
							t.Errorf("<store>/bin/realism-bench missing at child launch: %v", err)
						}
						now := time.Now()
						return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
					}
					t.Cleanup(func() { runAgent = orig })

					bundle, err := Execute(context.Background(), st, RunRequest{
						Task:        makeMinimalTask(t, "alpha"),
						User:        "tester",
						Harness:     "qwen",
						Model:       "station/weights",
						CustomCmd:   "true",
						Headless:    true,
						DisableHUD:  true,
						SkipPower:   true,
						SkipMetrics: true,
					})
					if err != nil {
						t.Fatalf("Execute: %v", err)
					}
					if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
						t.Fatalf("meta = (model=%q, is_local=%v, locality=%q), want (%q, %v, %q)",
							bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
							tc.wantModel, tc.wantLocal, tc.wantLocality)
					}
				})
			}
		}
	})

	// Finding 2: external relative paths crossing workspace boundary below PATH_MAX retain
	// loopback attribution through runner.Execute while 4096B still fails with ENAMETOOLONG.
	t.Run("finding2_external_relative_paths_in_execute", func(t *testing.T) {
		cases := []struct {
			name         string
			rawPath      string
			wantModel    string
			wantLocal    bool
			wantLocality string
			linuxOnly    bool
		}{
			{
				name:         "rel_ext_4094_missing",
				rawPath:      "../" + strings.Repeat("./", 2042) + "missing",
				wantModel:    "local/weights",
				wantLocal:    true,
				wantLocality: "local",
				linuxOnly:    true,
			},
			{
				name:         "rel_ext_4095_slash_missing",
				rawPath:      "../" + strings.Repeat("./", 2042) + "/missing",
				wantModel:    "local/weights",
				wantLocal:    true,
				wantLocality: "local",
				linuxOnly:    true,
			},
			{
				name:         "rel_ext_4095_missing_slash",
				rawPath:      "../" + strings.Repeat("./", 2042) + "missing/",
				wantModel:    "local/weights",
				wantLocal:    true,
				wantLocality: "local",
				linuxOnly:    true,
			},
			{
				name:         "rel_ext_4096_missing_enametoolong",
				rawPath:      "../" + strings.Repeat("./", 2043) + "missing",
				wantModel:    "station/weights",
				wantLocal:    false,
				wantLocality: "",
			},
		}

		for _, sc := range scopes {
			for _, tc := range cases {
				t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
					if tc.linuxOnly && runtime.GOOS != "linux" {
						t.Skip("exact Linux PATH_MAX (4096) boundary test")
					}
					clearEnv(t)
					homeDir := t.TempDir()
					qwenHome := filepath.Join(homeDir, "qwen-home")
					if err := os.MkdirAll(qwenHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(loopbackStationJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qwenHome)
					t.Setenv(sc.envKey, tc.rawPath)
					t.Setenv(sc.other, filepath.Join(homeDir, "absent-other.json"))

					orig := runAgent
					runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
						now := time.Now()
						return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
					}
					t.Cleanup(func() { runAgent = orig })

					st, err := runstore.Open(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					bundle, err := Execute(context.Background(), st, RunRequest{
						Task:        makeMinimalTask(t, "alpha"),
						User:        "tester",
						Harness:     "qwen",
						Model:       "station/weights",
						CustomCmd:   "true",
						Headless:    true,
						DisableHUD:  true,
						SkipPower:   true,
						SkipMetrics: true,
					})
					if err != nil {
						t.Fatalf("Execute: %v", err)
					}
					if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
						t.Fatalf("meta = (model=%q, is_local=%v, locality=%q), want (%q, %v, %q)",
							bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
							tc.wantModel, tc.wantLocal, tc.wantLocality)
					}
				})
			}
		}
	})

	// Finding 3: refuse to launch Qwen on bare FIFOs and symlinks-to-FIFOs with clean
	// staging cleanup, 0 published runs, 0 leftover staging dirs, and clear diagnostic.
	t.Run("finding3_refuse_blocking_fifo_before_launch", func(t *testing.T) {
		fifoDir := t.TempDir()
		bareFIFO := filepath.Join(fifoDir, "pipe.fifo")
		if err := unix.Mkfifo(bareFIFO, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		symFIFO := filepath.Join(fifoDir, "sym_to_fifo")
		if err := os.Symlink(bareFIFO, symFIFO); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		for _, sc := range scopes {
			for _, tc := range []struct {
				name     string
				makePath func(storeRoot string) string
			}{
				{
					name:     "abs_bare_fifo",
					makePath: func(_ string) string { return bareFIFO },
				},
				{
					name:     "abs_symlink_to_fifo",
					makePath: func(_ string) string { return symFIFO },
				},
				{
					name: "rel_external_bare_fifo",
					makePath: func(storeRoot string) string {
						stagingDir := filepath.Join(storeRoot, ".staging")
						if err := os.MkdirAll(stagingDir, 0o700); err != nil {
							t.Fatal(err)
						}
						p := filepath.Join(stagingDir, "rel_pipe.fifo")
						if err := unix.Mkfifo(p, 0o600); err != nil {
							t.Fatal(err)
						}
						return "../../../rel_pipe.fifo"
					},
				},
			} {
				t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
					clearEnv(t)
					homeDir := t.TempDir()
					qwenHome := filepath.Join(homeDir, "qwen-home")
					if err := os.MkdirAll(qwenHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(loopbackStationJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					storeRoot := t.TempDir()
					st, err := runstore.Open(storeRoot)
					if err != nil {
						t.Fatal(err)
					}
					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qwenHome)
					t.Setenv(sc.envKey, tc.makePath(storeRoot))
					t.Setenv(sc.other, filepath.Join(homeDir, "absent-other.json"))

					agentCalled := false
					orig := runAgent
					runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
						agentCalled = true
						now := time.Now()
						return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
					}
					t.Cleanup(func() { runAgent = orig })

					done := make(chan error, 1)
					go func() {
						_, err := Execute(context.Background(), st, RunRequest{
							Task:        makeMinimalTask(t, "alpha"),
							User:        "tester",
							Harness:     "qwen",
							Model:       "station/weights",
							Headless:    true,
							DisableHUD:  true,
							SkipPower:   true,
							SkipMetrics: true,
						})
						done <- err
					}()
					select {
					case err := <-done:
						if err == nil {
							t.Fatal("Execute with FIFO config = nil error, want refusal")
						}
						if !errors.Is(err, tasks.ErrFIFO) {
							t.Fatalf("Execute err = %v, want errors.Is(_, tasks.ErrFIFO)", err)
						}
						if !strings.Contains(err.Error(), "FIFO") {
							t.Fatalf("Execute err = %q, want diagnostic mentioning FIFO", err.Error())
						}
					case <-hangtest.TimedOut():
						hangtest.Fatalf(t, "Execute blocked on unopened FIFO")
					}
					if agentCalled {
						t.Fatal("runAgent was invoked despite blocking FIFO config path")
					}
					runs, lerr := st.List("")
					if lerr != nil {
						t.Fatal(lerr)
					}
					if len(runs) != 0 {
						t.Fatalf("published runs = %d, want 0", len(runs))
					}
					entries, rerr := os.ReadDir(filepath.Join(storeRoot, ".staging", "alpha"))
					if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
						t.Fatalf("ReadDir staging: %v", rerr)
					}
					if len(entries) != 0 {
						t.Fatalf("leftover staging directories: %v", entries)
					}
				})
			}

			// Control: trailing slash on FIFO still proceeds (ENOTDIR, not blocking FIFO).
			t.Run(sc.name+"/fifo_trailing_slash_enotdir_control", func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qwenHome := filepath.Join(homeDir, "qwen-home")
				if err := os.MkdirAll(qwenHome, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(loopbackStationJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				storeRoot := t.TempDir()
				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qwenHome)
				t.Setenv(sc.envKey, bareFIFO+"/")
				t.Setenv(sc.other, filepath.Join(homeDir, "absent-other.json"))

				agentCalled := false
				orig := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					agentCalled = true
					now := time.Now()
					return hud.Result{ExitCode: 52, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
				}
				t.Cleanup(func() { runAgent = orig })

				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        makeMinimalTask(t, "alpha"),
					User:        "tester",
					Harness:     "qwen",
					Model:       "station/weights",
					CustomCmd:   "true",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(fifo/): %v", err)
				}
				if !agentCalled {
					t.Fatal("expected runAgent to be invoked for trailing-slash ENOTDIR control")
				}
				if bundle.Meta.Model != "station/weights" || bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "" {
					t.Fatalf("meta = (model=%q, is_local=%v, locality=%q), want (station/weights, false, \"\")",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
				}
			})
		}

		// Also verify QWEN_HOME/settings.json FIFO refuses launch cleanly.
		t.Run("qwen_home_settings_fifo_refuses_launch", func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qwenHome := filepath.Join(homeDir, "qwen-home")
			if err := os.MkdirAll(qwenHome, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(qwenHome, "settings.json"), 0o600); err != nil {
				t.Fatal(err)
			}
			storeRoot := t.TempDir()
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qwenHome)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

			agentCalled := false
			orig := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				agentCalled = true
				now := time.Now()
				return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
			}
			t.Cleanup(func() { runAgent = orig })

			_, err = Execute(context.Background(), st, RunRequest{
				Task:        makeMinimalTask(t, "alpha"),
				User:        "tester",
				Harness:     "qwen",
				Model:       "station/weights",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if err == nil || !errors.Is(err, tasks.ErrFIFO) {
				t.Fatalf("Execute(QWEN_HOME/settings.json FIFO) = %v, want tasks.ErrFIFO", err)
			}
			if agentCalled {
				t.Fatal("runAgent was invoked despite FIFO QWEN_HOME/settings.json")
			}
			runs, _ := st.List("")
			if len(runs) != 0 {
				t.Fatalf("published runs = %d, want 0", len(runs))
			}
			entries, rerr := os.ReadDir(filepath.Join(storeRoot, ".staging", "alpha"))
			if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				t.Fatalf("ReadDir staging: %v", rerr)
			}
			if len(entries) != 0 {
				t.Fatalf("leftover staging directories: %v", entries)
			}
		})
	})
}

func TestFix30RunnerFIFOPreflightParity(t *testing.T) {
	const (
		trustDisabledJSON = `{"$version":4,"security":{"auth":{"selectedType":"openai"},"folderTrust":{"enabled":false}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`
		trustEnabledJSON  = `{"$version":4,"security":{"auth":{"selectedType":"openai"},"folderTrust":{"enabled":true}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`
	)

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	assertRefused := func(t *testing.T, st *runstore.Store, storeRoot string, req RunRequest) {
		t.Helper()
		agentCalled := false
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			agentCalled = true
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		done := make(chan error, 1)
		go func() {
			_, err := Execute(context.Background(), st, req)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !errors.Is(err, tasks.ErrFIFO) {
				t.Fatalf("Execute = %v, want errors.Is(_, tasks.ErrFIFO)", err)
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked on FIFO")
		}
		if agentCalled {
			t.Fatal("runAgent was invoked despite blocking FIFO")
		}
		runs, lerr := st.List("")
		if lerr != nil {
			t.Fatal(lerr)
		}
		if len(runs) != 0 {
			t.Fatalf("published runs = %d, want 0", len(runs))
		}
		entries, rerr := os.ReadDir(filepath.Join(storeRoot, ".staging", "alpha"))
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			t.Fatalf("ReadDir staging: %v", rerr)
		}
		if len(entries) != 0 {
			t.Fatalf("leftover staging directories: %v", entries)
		}
	}

	assertAllowed := func(t *testing.T, st *runstore.Store, req RunRequest) {
		t.Helper()
		agentCalled := false
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			agentCalled = true
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		done := make(chan error, 1)
		go func() {
			_, err := Execute(context.Background(), st, req)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked on unused FIFO")
		}
		if !agentCalled {
			t.Fatal("expected runAgent to be invoked")
		}
		runs, lerr := st.List("")
		if lerr != nil {
			t.Fatal(lerr)
		}
		if len(runs) != 1 {
			t.Fatalf("published runs = %d, want 1", len(runs))
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	makeReq := func(t *testing.T, customCmd string) RunRequest {
		t.Helper()
		return RunRequest{
			Task:        makeMinimalTask(t, "alpha"),
			User:        "tester",
			Harness:     "qwen",
			Model:       "station/weights",
			CustomCmd:   customCmd,
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	t.Run("finding1_regular_override_shadows_unused_default_fifo", func(t *testing.T) {
		clearEnv(t)
		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, "qwen-home")
		storeRoot := t.TempDir()
		if err := os.MkdirAll(qHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(filepath.Join(qHome, "trustedFolders.json"), 0o600); err != nil {
			t.Fatal(err)
		}
		overrideTF := filepath.Join(t.TempDir(), "override-tf.json")
		if err := os.WriteFile(overrideTF, []byte(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, storeRoot)), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", overrideTF)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

		assertAllowed(t, st, makeReq(t, ""))
	})

	t.Run("finding1_folder_trust_disabled_allows_both_trust_fifos", func(t *testing.T) {
		clearEnv(t)
		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, "qwen-home")
		storeRoot := t.TempDir()
		if err := os.MkdirAll(qHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustDisabledJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(filepath.Join(qHome, "trustedFolders.json"), 0o600); err != nil {
			t.Fatal(err)
		}
		overrideFIFO := filepath.Join(t.TempDir(), "override.fifo")
		if err := unix.Mkfifo(overrideFIFO, 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", overrideFIFO)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

		assertAllowed(t, st, makeReq(t, ""))
	})

	t.Run("finding1_active_trust_fifos_refused", func(t *testing.T) {
		for _, kind := range []string{"active_override_fifo", "active_default_fifo"} {
			t.Run(kind, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				storeRoot := t.TempDir()
				if err := os.MkdirAll(qHome, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if kind == "active_override_fifo" {
					f := filepath.Join(t.TempDir(), "override.fifo")
					if err := unix.Mkfifo(f, 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", f)
				} else {
					if err := unix.Mkfifo(filepath.Join(qHome, "trustedFolders.json"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

				assertRefused(t, st, storeRoot, makeReq(t, ""))
			})
		}
	})

	t.Run("finding2_external_qwen_home_dotenv_fifo_and_symlink_refused_before_child", func(t *testing.T) {
		for _, kind := range []string{"bare", "symlink"} {
			t.Run(kind, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				storeRoot := t.TempDir()
				if err := os.MkdirAll(qHome, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustDisabledJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				dst := filepath.Join(qHome, ".env")
				if kind == "bare" {
					if err := unix.Mkfifo(dst, 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					target := filepath.Join(t.TempDir(), "dotenv.fifo")
					if err := unix.Mkfifo(target, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, dst); err != nil {
						t.Fatal(err)
					}
				}
				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

				sentinel := filepath.Join(t.TempDir(), "sentinel.txt")
				assertRefused(t, st, storeRoot, makeReq(t, fmt.Sprintf("touch %s", sentinel)))
				if _, serr := os.Stat(sentinel); !errors.Is(serr, os.ErrNotExist) {
					t.Fatalf("sentinel file exists or unexpected stat error: %v", serr)
				}
			})
		}
	})

	t.Run("finding2_home_and_ancestor_dotenv_fifo_parity", func(t *testing.T) {
		t.Run("home_dotenv_fifo_refused_when_qwen_home_unset", func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			storeRoot := t.TempDir()
			if err := os.MkdirAll(filepath.Join(homeDir, ".qwen"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "settings.json"), []byte(trustDisabledJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(homeDir, ".env"), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

			assertRefused(t, st, storeRoot, makeReq(t, ""))
		})

		t.Run("home_dotenv_fifo_refused_when_qwen_home_set_matching_findEnvFiles", func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qHome := filepath.Join(t.TempDir(), "custom-qwen")
			storeRoot := t.TempDir()
			if err := os.MkdirAll(qHome, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustDisabledJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(homeDir, ".env"), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

			assertRefused(t, st, storeRoot, makeReq(t, ""))
		})

		t.Run("unused_dirname_qwen_home_dotenv_fifo_allowed", func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qParent := t.TempDir()
			qHome := filepath.Join(qParent, "custom-qwen")
			storeRoot := t.TempDir()
			if err := os.MkdirAll(qHome, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustDisabledJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(qParent, ".env"), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

			assertAllowed(t, st, makeReq(t, ""))
		})

		t.Run("trusted_ancestor_dotenv_fifo_refused", func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qHome := filepath.Join(homeDir, "qwen-home")
			storeRoot := t.TempDir()
			if err := os.MkdirAll(qHome, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "trustedFolders.json"), []byte(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, storeRoot)), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(storeRoot, ".env"), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

			assertRefused(t, st, storeRoot, makeReq(t, ""))
		})

		t.Run("untrusted_ancestor_dotenv_fifo_allowed", func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qHome := filepath.Join(homeDir, "qwen-home")
			storeRoot := t.TempDir()
			if err := os.MkdirAll(qHome, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(storeRoot, ".env"), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

			assertAllowed(t, st, makeReq(t, ""))
		})
	})
}

func TestFix31RunnerQwenMigrationDanglingDotEnvAndTrustSymlinks(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		return RunRequest{
			Task:        makeMinimalTask(t, "alpha"),
			User:        "tester",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked on FIFO")
			return runstore.RunBundle{}, nil
		}
	}

	assertLocalAttribution := func(t *testing.T, bundle runstore.RunBundle) {
		t.Helper()
		if bundle.Meta.Model != "local/weights" {
			t.Fatalf("manifest Model = %q, want local/weights", bundle.Meta.Model)
		}
		if !bundle.Meta.IsLocal {
			t.Fatalf("manifest IsLocal = false, want true")
		}
		if bundle.Meta.EndpointLocality != "local" {
			t.Fatalf("manifest EndpointLocality = %q, want local", bundle.Meta.EndpointLocality)
		}
	}

	t.Run("Finding 1: legacy v1 folderTrust skips untrusted ancestor FIFO and publishes local run", func(t *testing.T) {
		sysLoopbackJSON := `{
			"security": {"auth": {"selectedType": "openai"}},
			"model": {"name": "station/weights"},
			"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "http://127.0.0.1:8251/v1"}]}
		}`

		for _, tc := range []struct {
			name        string
			userJSON    string
			wantRefused bool
		}{
			{name: "v1_explicit", userJSON: `{"$version":1,"folderTrust":true}`, wantRefused: false},
			{name: "v1_no_version", userJSON: `{"folderTrust":true}`, wantRefused: false},
			{name: "v4_nested", userJSON: `{"$version":4,"security":{"folderTrust":{"enabled":true}}}`, wantRefused: false},
			{name: "v4_top_level_unmigrated_refuses_fifo", userJSON: `{"$version":4,"folderTrust":true}`, wantRefused: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "trustedFolders.json"), []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := unix.Mkfifo(filepath.Join(storeRoot, ".env"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t))
				if tc.wantRefused {
					if err == nil || !errors.Is(err, tasks.ErrFIFO) {
						t.Fatalf("Execute = %v, want errors.Is(_, tasks.ErrFIFO)", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				assertLocalAttribution(t, bundle)
			})
		}
	})

	t.Run("Finding 2: dangling staging .env symlink does not hide regular ancestor store/.env locality", func(t *testing.T) {
		clearEnv(t)
		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, "qwen-home")
		storeRoot := t.TempDir()
		if err := os.MkdirAll(qHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(storeRoot, ".staging"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":false},"auth":{"selectedType":"openai"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing-sibling", filepath.Join(storeRoot, ".staging", ".env")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("OPENAI_BASE_URL=http://127.0.0.1:8252/v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

		st, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := runStubbed(t, st, makeReq(t))
		if err != nil {
			t.Fatalf("Execute = %v, want nil", err)
		}
		assertLocalAttribution(t, bundle)
	})

	t.Run("Finding 3: external trustedFolders.json symlink publishes local attribution and rejects FIFO targets", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			mode        string
			targetFIFO  bool
			wantRefused bool
		}{
			{name: "override_abs_regular", mode: "override_abs"},
			{name: "override_rel_ext_regular", mode: "override_rel_ext"},
			{name: "default_home_regular", mode: "default_home"},
			{name: "override_abs_fifo", mode: "override_abs", targetFIFO: true, wantRefused: true},
			{name: "default_home_fifo", mode: "default_home", targetFIFO: true, wantRefused: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				storeRoot := t.TempDir()
				if err := os.MkdirAll(qHome, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":true},"auth":{"selectedType":"openai"}}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("OPENAI_BASE_URL=http://127.0.0.1:8253/v1\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				targetPath := filepath.Join(t.TempDir(), "real-trust.json")
				if tc.targetFIFO {
					if err := unix.Mkfifo(targetPath, 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.WriteFile(targetPath, []byte(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, storeRoot)), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				switch tc.mode {
				case "override_abs":
					sym := filepath.Join(homeDir, "override-trust.json")
					if err := os.Symlink(targetPath, sym); err != nil {
						t.Fatal(err)
					}
					t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", sym)
				case "override_rel_ext":
					sym := filepath.Join(storeRoot, "rel-trust.json")
					if err := os.Symlink(targetPath, sym); err != nil {
						t.Fatal(err)
					}
					// Staging workspace is <store>/.staging/<taskID>/<runID>/workspace (4 levels below storeRoot).
					t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "../../../../rel-trust.json")
				case "default_home":
					if err := os.Symlink(targetPath, filepath.Join(qHome, "trustedFolders.json")); err != nil {
						t.Fatal(err)
					}
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t))
				if tc.wantRefused {
					if err == nil || !errors.Is(err, tasks.ErrFIFO) {
						t.Fatalf("Execute = %v, want errors.Is(_, tasks.ErrFIFO)", err)
					}
					runs, _ := st.List("")
					if len(runs) != 0 {
						t.Fatalf("published runs = %d, want 0", len(runs))
					}
					return
				}
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				assertLocalAttribution(t, bundle)
			})
		}
	})
}

func TestFix32RunnerQwenConvergenceSchedulerAndOverflowVersion(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		return RunRequest{
			Task:        makeMinimalTask(t, "alpha"),
			User:        "tester",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked")
			return runstore.RunBundle{}, nil
		}
	}

	sysOpenAIJSON := `{"security":{"auth":{"selectedType":"openai"}}}`

	t.Run("Finding 1: CONVERGENCE_MIGRATIONS scheduler order publishes exact locality", func(t *testing.T) {
		fallbackURL := "http://127.0.0.1:8263/v1/fallback"
		cases := []struct {
			name         string
			userJSON     string
			wantModel    string
			wantIsLocal  bool
			wantLocality string
		}{
			{
				name:         "versionless_gitCoAuthor_false_keeps_wrapped_provider_uses_loopback",
				userJSON:     `{"general":{"gitCoAuthor":false},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "explicit_v5_unwraps_remote_provider",
				userJSON:     `{"$version":5,"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "remote",
			},
			{
				name:         "versionless_wrapped_without_gitCoAuthor_unwraps_remote_provider",
				userJSON:     `{"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "remote",
			},
			{
				name:         "versionless_wrapped_with_object_gitCoAuthor_unwraps_remote_provider",
				userJSON:     `{"general":{"gitCoAuthor":{"commit":true,"pr":false}},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "remote",
			},
			{
				name:         "versionless_v1_folderTrust_chains_to_v4_keeps_wrapped_provider_uses_loopback",
				userJSON:     `{"folderTrust":true,"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysOpenAIJSON), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("OPENAI_BASE_URL", fallbackURL)

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t))
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantIsLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantIsLocal, tc.wantLocality)
				}
			})
		}
	})

	t.Run("Finding 2: overflowing and underflowing $version preserves IEEE-754 locality parity", func(t *testing.T) {
		ancURL := "http://127.0.0.1:8264/v1"
		cases := []struct {
			name         string
			userJSON     string
			wantModel    string
			wantIsLocal  bool
			wantLocality string
		}{
			{
				name:         "positive_overflow_1e309_suppresses_v1_publishes_local",
				userJSON:     `{"$version":1e309,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "finite_v4_control_publishes_local",
				userJSON:     `{"$version":4,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "negative_overflow_neg1e309_runs_v1_drops_ancestor_url",
				userJSON:     `{"$version":-1e309,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "",
			},
			{
				name:         "underflow_1e_minus_400_runs_v1_drops_ancestor_url",
				userJSON:     `{"$version":1e-400,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysOpenAIJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("OPENAI_BASE_URL="+ancURL+"\nD15_MARKER=loaded\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t))
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantIsLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantIsLocal, tc.wantLocality)
				}
			})
		}
	})
}

func TestFix33RunnerQwenDotEnvWhitespaceAndMixedExcludedEnvVars(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"D15_MARKER",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		return RunRequest{
			Task:        makeMinimalTask(t, "alpha"),
			User:        "tester",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked")
			return runstore.RunBundle{}, nil
		}
	}

	t.Run("Finding 1: ECMAScript whitespace in ancestor dotenv publishes exact locality", func(t *testing.T) {
		sysRemoteJSON := `{"security":{"auth":{"selectedType":"openai","baseUrl":"https://unused.invalid/v1"}}}`
		userJSON := `{"$version":1e309,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`
		ancURL := "http://127.0.0.1:8333/v1/ancestor"

		cases := []struct {
			name         string
			dotEnv       string
			wantModel    string
			wantIsLocal  bool
			wantLocality string
		}{
			{
				name:         "leading_u00a0_key_publishes_local",
				dotEnv:       "D15_MARKER=loaded\n\u00a0OPENAI_BASE_URL=" + ancURL + "\n",
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "surrounding_uFEFF_value_publishes_local",
				dotEnv:       "D15_MARKER=loaded\nOPENAI_BASE_URL=\ufeff" + ancURL + "\ufeff\n",
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "leading_u0085_key_not_matched_publishes_remote",
				dotEnv:       "D15_MARKER=loaded\n\u0085OPENAI_BASE_URL=" + ancURL + "\n",
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "remote",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysRemoteJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(tc.dotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t))
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantIsLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantIsLocal, tc.wantLocality)
				}
			})
		}
	})

	t.Run("Finding 2: mixed non-string excludedEnvVars preserves string exclusions for locality", func(t *testing.T) {
		fallbackURL := "http://127.0.0.1:8334/v1/fallback"
		sysLoopbackJSON := `{"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}}}`
		remoteDotEnv := "OPENAI_BASE_URL=https://unused.invalid/v1\nD15_MARKER=loaded\n"

		cases := []struct {
			name         string
			userJSON     string
			wantModel    string
			wantIsLocal  bool
			wantLocality string
		}{
			{
				name:         "v1_mixed_array_with_int_excludes_remote_uses_loopback",
				userJSON:     `{"$version":1,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER",7]}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "v4_mixed_array_with_int_and_null_excludes_remote_uses_loopback",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":["OPENAI_BASE_URL","D15_MARKER",7,null]}}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "v4_non_string_only_array_does_not_exclude_remote",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":[7,true,null]}}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "remote",
			},
			{
				name:         "v4_empty_array_does_not_exclude_remote",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":[]}}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "remote",
			},
			{
				name:         "v4_null_does_not_exclude_remote",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":null}}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "remote",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(remoteDotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t))
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantIsLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantIsLocal, tc.wantLocality)
				}
			})
		}
	})
}

func TestFix34RunnerQwenDotEnvAndStringExcludedEnvVars(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"D15_MARKER",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		return RunRequest{
			Task:        makeMinimalTask(t, "alpha"),
			User:        "tester",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked")
			return runstore.RunBundle{}, nil
		}
	}

	t.Run("Findings 1 & 2: newline before quoted URL and Unicode line terminators after comment publish exact locality", func(t *testing.T) {
		sysRemoteJSON := `{"security":{"auth":{"selectedType":"openai","baseUrl":"https://unused.invalid/v1"}}}`
		userJSON := `{"$version":4}`
		ancURL := "http://127.0.0.1:8345/v1/ancestor"

		cases := []struct {
			name         string
			dotEnv       string
			wantModel    string
			wantIsLocal  bool
			wantLocality string
		}{
			{
				name:         "lf_before_quoted_url_publishes_local",
				dotEnv:       "OPENAI_BASE_URL=\n\"" + ancURL + "\"\n",
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "crlf_before_quoted_url_publishes_local",
				dotEnv:       "OPENAI_BASE_URL=\r\n\"" + ancURL + "\"\r\n",
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "u2028_after_comment_publishes_local",
				dotEnv:       "D15_MARKER=loaded # note\u2028OPENAI_BASE_URL=" + ancURL + "\n",
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "u2029_after_comment_publishes_local",
				dotEnv:       "D15_MARKER=loaded # note\u2029OPENAI_BASE_URL=" + ancURL + "\n",
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "empty_value_lf_control_preserves_subsequent_local_assignment",
				dotEnv:       "K=\nOPENAI_BASE_URL=" + ancURL + "\n",
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysRemoteJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(tc.dotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t))
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantIsLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantIsLocal, tc.wantLocality)
				}
			})
		}
	})

	t.Run("Finding 3: string-valued excludedEnvVars excludes remote ancestor URL and publishes local", func(t *testing.T) {
		fallbackURL := "http://127.0.0.1:8346/v1/fallback"
		sysLoopbackJSON := `{"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}}}`
		remoteDotEnv := "OPENAI_BASE_URL=https://unused.invalid/v1\nD15_MARKER=loaded\n"

		cases := []struct {
			name         string
			userJSON     string
			wantModel    string
			wantIsLocal  bool
			wantLocality string
		}{
			{
				name:         "scalar_string_excludes_remote_uses_loopback",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":"OPENAI_BASE_URL"}}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "containing_string_substring_excludes_remote_uses_loopback",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":"prefix_OPENAI_BASE_URL_suffix"}}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "single_element_array_excludes_remote_uses_loopback",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":["OPENAI_BASE_URL"]}}`,
				wantModel:    "local/weights",
				wantIsLocal:  true,
				wantLocality: "local",
			},
			{
				name:         "empty_string_falsy_falls_back_to_default_publishes_remote",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":""}}`,
				wantModel:    "station/weights",
				wantIsLocal:  false,
				wantLocality: "remote",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(remoteDotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t))
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantIsLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantIsLocal, tc.wantLocality)
				}
			})
		}
	})
}

func TestFix35RunnerQwenInvalidTruthyExcludedEnvVars(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"DEBUG",
			"DEBUG_MODE",
			"D15_MARKER",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		return RunRequest{
			Task:        makeMinimalTask(t, "alpha"),
			User:        "tester",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest, exitCode int) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: exitCode, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked")
			return runstore.RunBundle{}, nil
		}
	}

	ancestorURL := "http://127.0.0.1:8355/v1/ancestor"
	fallbackURL := "http://127.0.0.1:8356/v1/fallback"
	sysLoopbackJSON := `{"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}}}`

	t.Run("Truthy non-array non-string excludedEnvVars preserves station/weights and omits locality", func(t *testing.T) {
		cases := []struct {
			name     string
			userJSON string
		}{
			{name: "bool_true", userJSON: `{"$version":4,"advanced":{"excludedEnvVars":true}}`},
			{name: "int_1", userJSON: `{"$version":4,"advanced":{"excludedEnvVars":1}}`},
			{name: "empty_object", userJSON: `{"$version":4,"advanced":{"excludedEnvVars":{}}}`},
			{name: "overflow_1e309", userJSON: `{"$version":4,"advanced":{"excludedEnvVars":1e309}}`},
			{name: "v1_legacy_true", userJSON: `{"excludedProjectEnvVars":true}`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("OPENAI_BASE_URL="+ancestorURL+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				probeWS := filepath.Join(storeRoot, ".staging", "alpha", "probe", "workspace")
				if err := os.MkdirAll(probeWS, 0o755); err != nil {
					t.Fatal(err)
				}
				snap, lerr := harness.LoadEffectiveQwenSettings(probeWS)
				if lerr == nil || snap.LoadErr == nil {
					t.Fatalf("LoadEffectiveQwenSettings = (lerr=%v, LoadErr=%v), want non-nil", lerr, snap.LoadErr)
				}
				isLocal, explicitRemote, metricsURL := ResolveEndpointLocalityWithSettings(TelemetryOpts{
					Harness: "qwen",
					Model:   "station/weights",
				}, snap)
				if isLocal || explicitRemote || metricsURL != "" {
					t.Fatalf("ResolveEndpointLocalityWithSettings = (%v, %v, %q), want (false, false, \"\")", isLocal, explicitRemote, metricsURL)
				}
				_ = os.RemoveAll(filepath.Join(storeRoot, ".staging"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t), 1)
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != "station/weights" || bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "" || bundle.Meta.ExitCode != 1 {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (\"station/weights\", false, \"\", 1)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode)
				}
				metaBytes, err := os.ReadFile(filepath.Join(bundle.Dir, "meta.json"))
				if err != nil {
					t.Fatalf("read meta.json: %v", err)
				}
				var rawMeta map[string]any
				if err := json.Unmarshal(metaBytes, &rawMeta); err != nil {
					t.Fatalf("unmarshal meta.json: %v", err)
				}
				if _, ok := rawMeta["is_local"]; ok {
					t.Fatalf("meta.json unexpectedly included is_local: %s", string(metaBytes))
				}
				if _, ok := rawMeta["endpoint_locality"]; ok {
					t.Fatalf("meta.json unexpectedly included endpoint_locality: %s", string(metaBytes))
				}
			})
		}
	})

	t.Run("Passing controls with true and falsy excludedEnvVars still publish local", func(t *testing.T) {
		cases := []struct {
			name        string
			userJSON    string
			storeDotEnv string
			qHomeDotEnv string
		}{
			{
				name:        "true_comment_only_store_dotenv_reaches_system_loopback",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				storeDotEnv: "# comment only\n",
			},
			{
				name:        "true_url_only_in_qwen_home_dotenv_reaches_home_loopback",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				qHomeDotEnv: "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:        "false_admits_store_dotenv_loopback",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false}}`,
				storeDotEnv: "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:        "zero_admits_store_dotenv_loopback",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":0}}`,
				storeDotEnv: "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.storeDotEnv != "" {
					if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(tc.storeDotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.qHomeDotEnv != "" {
					if err := os.WriteFile(filepath.Join(qHome, ".env"), []byte(tc.qHomeDotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t), 0)
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != "local/weights" || !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (\"local/weights\", true, \"local\")",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
				}
			})
		}
	})
}

func TestFix36RunnerQwenExclusionTablesAndProtoDotEnv(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "NPM_LIFECYCLE_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" || uk == "SANDBOX" || uk == "SANDBOX_ENFORCEMENT" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	makeMinimalTask := func(t *testing.T, id string) tasks.Task {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n<h1>starter</h1>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tasks.Task{
			ID:         id,
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "Build a small demo without JSON.\n",
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		return RunRequest{
			Task:        makeMinimalTask(t, "alpha"),
			User:        "tester",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest, exitCode int) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: exitCode, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked")
			return runstore.RunBundle{}, nil
		}
	}

	fallbackURL := "http://127.0.0.1:8367/v1/fallback"
	sysLoopbackJSON := `{"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}}}`
	userExcludedTrue := `{"$version":4,"advanced":{"excludedEnvVars":true}}`

	t.Run("Non-excluded dotenv keys trigger LoadErr and preserve station/weights with omitted locality", func(t *testing.T) {
		cases := []struct {
			name        string
			storeDotEnv string
		}{
			{
				name:        "npm_lifecycle_event",
				storeDotEnv: "npm_lifecycle_event=build\n",
			},
			{
				name:        "three_line_loader_hardcoded_and_unrecognized_conversations_runtime",
				storeDotEnv: "NODE_OPTIONS=\nQWEN_HOME=/unused\nQWEN_CODE_CONVERSATIONS_RUNTIME=1\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userExcludedTrue), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(tc.storeDotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				probeWS := filepath.Join(storeRoot, ".staging", "alpha", "probe", "workspace")
				if err := os.MkdirAll(probeWS, 0o755); err != nil {
					t.Fatal(err)
				}
				snap, lerr := harness.LoadEffectiveQwenSettings(probeWS)
				if lerr == nil || snap.LoadErr == nil {
					t.Fatalf("LoadEffectiveQwenSettings = (lerr=%v, LoadErr=%v), want non-nil", lerr, snap.LoadErr)
				}
				isLocal, explicitRemote, metricsURL := ResolveEndpointLocalityWithSettings(TelemetryOpts{
					Harness: "qwen",
					Model:   "station/weights",
				}, snap)
				if isLocal || explicitRemote || metricsURL != "" {
					t.Fatalf("ResolveEndpointLocalityWithSettings = (%v, %v, %q), want (false, false, \"\")", isLocal, explicitRemote, metricsURL)
				}
				_ = os.RemoveAll(filepath.Join(storeRoot, ".staging"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t), 1)
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != "station/weights" || bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "" || bundle.Meta.ExitCode != 1 {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (\"station/weights\", false, \"\", 1)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode)
				}
				metaBytes, err := os.ReadFile(filepath.Join(bundle.Dir, "meta.json"))
				if err != nil {
					t.Fatalf("read meta.json: %v", err)
				}
				var rawMeta map[string]any
				if err := json.Unmarshal(metaBytes, &rawMeta); err != nil {
					t.Fatalf("unmarshal meta.json: %v", err)
				}
				if _, ok := rawMeta["is_local"]; ok {
					t.Fatalf("meta.json unexpectedly included is_local: %s", string(metaBytes))
				}
				if _, ok := rawMeta["endpoint_locality"]; ok {
					t.Fatalf("meta.json unexpectedly included endpoint_locality: %s", string(metaBytes))
				}
			})
		}
	})

	t.Run("Aligned exclusion keys and __proto__ reach loopback fallback and publish local", func(t *testing.T) {
		cases := []struct {
			name        string
			storeDotEnv string
		}{
			{
				name:        "qwen_code_npm_runtime_context",
				storeDotEnv: "QWEN_CODE_NPM_RUNTIME_CONTEXT=\n",
			},
			{
				name:        "qwen_code_memory_extract_noop_skip_turns",
				storeDotEnv: "QWEN_CODE_MEMORY_EXTRACT_NOOP_SKIP_TURNS=\n",
			},
			{
				name:        "qwen_code_private_conversations_runtime",
				storeDotEnv: "QWEN_CODE_PRIVATE_CONVERSATIONS_RUNTIME=1\n",
			},
			{
				name:        "proto_only_dotenv",
				storeDotEnv: "__proto__=ordinary-text\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userExcludedTrue), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(tc.storeDotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				probeWS := filepath.Join(storeRoot, ".staging", "alpha", "probe", "workspace")
				if err := os.MkdirAll(probeWS, 0o755); err != nil {
					t.Fatal(err)
				}
				snap, lerr := harness.LoadEffectiveQwenSettings(probeWS)
				if lerr != nil || snap.LoadErr != nil {
					t.Fatalf("LoadEffectiveQwenSettings = (lerr=%v, LoadErr=%v), want nil", lerr, snap.LoadErr)
				}
				isLocal, explicitRemote, metricsURL := ResolveEndpointLocalityWithSettings(TelemetryOpts{
					Harness: "qwen",
					Model:   "station/weights",
				}, snap)
				wantMetricsURL := fallbackURL + "/metrics"
				if !isLocal || explicitRemote || metricsURL != wantMetricsURL {
					t.Fatalf("ResolveEndpointLocalityWithSettings = (%v, %v, %q), want (true, false, %q)", isLocal, explicitRemote, metricsURL, wantMetricsURL)
				}
				_ = os.RemoveAll(filepath.Join(storeRoot, ".staging"))

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runStubbed(t, st, makeReq(t), 0)
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if bundle.Meta.Model != "local/weights" || !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" || bundle.Meta.ExitCode != 0 {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (\"local/weights\", true, \"local\", 0)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode)
				}
			})
		}
	})
}

func TestFix37RunnerQwenProcessEnvNULTruncation(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || (strings.HasPrefix(uk, "REALISM_BENCH_") && uk != "REALISM_BENCH_SANDBOX") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return RunRequest{
			Task: tasks.Task{
				ID:         "alpha",
				Dir:        taskDir,
				StarterDir: "starter",
				Prompt:     "alpha",
			},
			User:        "d15",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked")
			return runstore.RunBundle{}, nil
		}
	}

	loopbackURL := "http://127.0.0.1:8379"
	cases := []struct {
		name         string
		userSettings string
		storeDotEnv  string
	}{
		{
			name:         "dotenv_nul_truncated",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false}}`,
			storeDotEnv:  "OPENAI_BASE_URL=" + loopbackURL + "\x00suffix\n",
		},
		{
			name:         "dotenv_no_nul_control",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false}}`,
			storeDotEnv:  "OPENAI_BASE_URL=" + loopbackURL + "\n",
		},
		{
			name:         "settings_env_nul_truncated",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"` + loopbackURL + `\u0000suffix"}}`,
			storeDotEnv:  "# comment-only dotenv\n",
		},
		{
			name:         "settings_env_no_nul_control",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"` + loopbackURL + `"}}`,
			storeDotEnv:  "# comment-only dotenv\n",
		},
		{
			name:         "leading_nul_dotenv_falls_back_to_settings_env",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"` + loopbackURL + `"}}`,
			storeDotEnv:  "OPENAI_BASE_URL=\x00suffix\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			storeRoot := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettings), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(tc.storeDotEnv), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("OPENAI_API_KEY", "dummy-key")
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

			probeWS := filepath.Join(storeRoot, ".staging", "alpha", "probe", "workspace")
			if err := os.MkdirAll(probeWS, 0o755); err != nil {
				t.Fatal(err)
			}
			snap, lerr := harness.LoadEffectiveQwenSettings(probeWS)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettings = (lerr=%v, LoadErr=%v), want nil", lerr, snap.LoadErr)
			}
			isLocal, explicitRemote, metricsURL := ResolveEndpointLocalityWithSettings(TelemetryOpts{
				Harness: "qwen",
				Model:   "station/weights",
			}, snap)
			wantMetricsURL := loopbackURL + "/metrics"
			if !isLocal || explicitRemote || metricsURL != wantMetricsURL {
				t.Fatalf("ResolveEndpointLocalityWithSettings = (%v, %v, %q), want (true, false, %q)", isLocal, explicitRemote, metricsURL, wantMetricsURL)
			}
			_ = os.RemoveAll(filepath.Join(storeRoot, ".staging"))

			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := runStubbed(t, st, makeReq(t))
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
			if bundle.Meta.Model != "local/weights" || !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" || bundle.Meta.ExitCode != 0 {
				t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (\"local/weights\", true, \"local\", 0)",
					bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode)
			}
		})
	}
}

func TestFix38RunnerQwenInterpolationNULProcessEnvKey(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || (strings.HasPrefix(uk, "REALISM_BENCH_") && uk != "REALISM_BENCH_SANDBOX") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "D15_ROUTE" || uk == "HOME_ONLY" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return RunRequest{
			Task: tasks.Task{
				ID:         "alpha",
				Dir:        taskDir,
				StarterDir: "starter",
				Prompt:     "alpha",
			},
			User:        "d15",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked")
			return runstore.RunBundle{}, nil
		}
	}

	loopbackURL := "http://127.0.0.1:8389"
	cases := []struct {
		name         string
		userSettings string
	}{
		{
			name:         "settings_env_nul_suffixed_process_env",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE\u0000suffix}"}}`,
		},
		{
			name:         "settings_env_plain_process_env_control",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
		},
		{
			name:         "security_auth_baseUrl_nul_suffixed_process_env",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"security":{"auth":{"selectedType":"openai","baseUrl":"${D15_ROUTE\u0000suffix}"}}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			storeRoot := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettings), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("# comment-only dotenv\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("OPENAI_API_KEY", "dummy-key")
			t.Setenv("D15_ROUTE", loopbackURL)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

			probeWS := filepath.Join(storeRoot, ".staging", "alpha", "probe", "workspace")
			if err := os.MkdirAll(probeWS, 0o755); err != nil {
				t.Fatal(err)
			}
			snap, lerr := harness.LoadEffectiveQwenSettings(probeWS)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettings = (lerr=%v, LoadErr=%v), want nil", lerr, snap.LoadErr)
			}
			isLocal, explicitRemote, metricsURL := ResolveEndpointLocalityWithSettings(TelemetryOpts{
				Harness: "qwen",
				Model:   "station/weights",
			}, snap)
			wantMetricsURL := loopbackURL + "/metrics"
			if !isLocal || explicitRemote || metricsURL != wantMetricsURL {
				t.Fatalf("ResolveEndpointLocalityWithSettings = (%v, %v, %q), want (true, false, %q)", isLocal, explicitRemote, metricsURL, wantMetricsURL)
			}
			_ = os.RemoveAll(filepath.Join(storeRoot, ".staging"))

			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := runStubbed(t, st, makeReq(t))
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
			if bundle.Meta.Model != "local/weights" || !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" || bundle.Meta.ExitCode != 0 {
				t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (\"local/weights\", true, \"local\", 0)",
					bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode)
			}
		})
	}
}

func TestFix39RunnerQwenInterpolationEqualsProcessEnv(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || (strings.HasPrefix(uk, "REALISM_BENCH_") && uk != "REALISM_BENCH_SANDBOX") ||
				strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "HOME_ONLY" || uk == "HOME_PAIR" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	makeReq := func(t *testing.T) RunRequest {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return RunRequest{
			Task: tasks.Task{
				ID:         "alpha",
				Dir:        taskDir,
				StarterDir: "starter",
				Prompt:     "alpha",
			},
			User:        "d15",
			Harness:     "qwen",
			Model:       "station/weights",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}
	}

	runStubbed := func(t *testing.T, st *runstore.Store, req RunRequest) (runstore.RunBundle, error) {
		t.Helper()
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		type res struct {
			b   runstore.RunBundle
			err error
		}
		ch := make(chan res, 1)
		go func() {
			b, err := Execute(context.Background(), st, req)
			ch <- res{b: b, err: err}
		}()
		select {
		case r := <-ch:
			return r.b, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "Execute blocked")
			return runstore.RunBundle{}, nil
		}
	}

	loopbackURL := "http://127.0.0.1:36673"
	activeEqualsMode := "R"
	switch runtime.GOOS {
	case "darwin":
		activeEqualsMode = "B"
	case "linux":
		if nodePath, err := exec.LookPath("node"); err == nil {
			cmd := exec.Command(nodePath, "-e",
				`process.stdout.write(process.env["LMARK_P=a"]===undefined?"R":process.env["LMARK_P=a"]==="b"?"V":process.env["LMARK_P=a"]==="a=b"?"B":"U")`)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LMARK_P=a=b"}
			if out, err := cmd.Output(); err == nil {
				activeEqualsMode = strings.TrimSpace(string(out))
			}
		} else {
			activeEqualsMode = "V"
		}
	}
	wantPrefixLocal := activeEqualsMode == "V"
	wantBaseKeyLocal := activeEqualsMode == "B"
	cases := []struct {
		name           string
		userSettings   string
		extraEnv       map[string]string
		wantLocal      bool
		wantMetricsURL string
		wantModel      string
		wantLocality   string
	}{
		{
			name:         "matching_equals_prefix_local",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			extraEnv:     map[string]string{"D15_PAIR": "west=" + loopbackURL},
			wantLocal:    wantPrefixLocal,
			wantMetricsURL: func() string {
				if wantPrefixLocal {
					return loopbackURL + "/metrics"
				}
				return ""
			}(),
			wantModel: func() string {
				if wantPrefixLocal {
					return "local/weights"
				}
				return "station/weights"
			}(),
			wantLocality: func() string {
				if wantPrefixLocal {
					return "local"
				}
				return ""
			}(),
		},
		{
			name:         "matching_equals_prefix_nul_suffix_local",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west\u0000suffix}"}}`,
			extraEnv:     map[string]string{"D15_PAIR": "west=" + loopbackURL},
			wantLocal:    wantPrefixLocal,
			wantMetricsURL: func() string {
				if wantPrefixLocal {
					return loopbackURL + "/metrics"
				}
				return ""
			}(),
			wantModel: func() string {
				if wantPrefixLocal {
					return "local/weights"
				}
				return "station/weights"
			}(),
			wantLocality: func() string {
				if wantPrefixLocal {
					return "local"
				}
				return ""
			}(),
		},
		{
			name:         "base_key_equals_darwin_control",
			userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE=east}"}}`,
			extraEnv:     map[string]string{"D15_ROUTE": loopbackURL},
			wantLocal:    wantBaseKeyLocal,
			wantMetricsURL: func() string {
				if wantBaseKeyLocal {
					return loopbackURL + "/metrics"
				}
				return ""
			}(),
			wantModel: func() string {
				if wantBaseKeyLocal {
					return "local/weights"
				}
				return "station/weights"
			}(),
			wantLocality: func() string {
				if wantBaseKeyLocal {
					return "local"
				}
				return ""
			}(),
		},
		{
			name:           "plain_process_env_control_local",
			userSettings:   `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			extraEnv:       map[string]string{"D15_ROUTE": loopbackURL},
			wantLocal:      true,
			wantMetricsURL: loopbackURL + "/metrics",
			wantModel:      "local/weights",
			wantLocality:   "local",
		},
		{
			name:           "nonmatching_equals_prefix_unknown_locality",
			userSettings:   `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=east}"}}`,
			extraEnv:       map[string]string{"D15_PAIR": "west=" + loopbackURL},
			wantLocal:      false,
			wantMetricsURL: "",
			wantModel:      "station/weights",
			wantLocality:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			storeRoot := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettings), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("# comment-only dotenv\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("OPENAI_API_KEY", "dummy-key")
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
			for k, v := range tc.extraEnv {
				t.Setenv(k, v)
			}

			probeWS := filepath.Join(storeRoot, ".staging", "alpha", "probe", "workspace")
			if err := os.MkdirAll(probeWS, 0o755); err != nil {
				t.Fatal(err)
			}
			snap, lerr := harness.LoadEffectiveQwenSettings(probeWS)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettings = (lerr=%v, LoadErr=%v), want nil", lerr, snap.LoadErr)
			}
			isLocal, explicitRemote, metricsURL := ResolveEndpointLocalityWithSettings(TelemetryOpts{
				Harness: "qwen",
				Model:   "station/weights",
			}, snap)
			if isLocal != tc.wantLocal || explicitRemote || metricsURL != tc.wantMetricsURL {
				t.Fatalf("ResolveEndpointLocalityWithSettings = (%v, %v, %q), want (%v, false, %q)",
					isLocal, explicitRemote, metricsURL, tc.wantLocal, tc.wantMetricsURL)
			}
			_ = os.RemoveAll(filepath.Join(storeRoot, ".staging"))

			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := runStubbed(t, st, makeReq(t))
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
			if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality || bundle.Meta.ExitCode != 0 {
				t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (%q, %v, %q, 0)",
					bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode,
					tc.wantModel, tc.wantLocal, tc.wantLocality)
			}
		})
	}
}

func writeRunnerMinimalELF64WithInterp(t *testing.T, path, interp string) {
	t.Helper()
	interpBytes := append([]byte(interp), 0)
	const (
		ehdrSize = 64
		phdrSize = 56
		dataOff  = ehdrSize + phdrSize
	)
	buf := make([]byte, dataOff+len(interpBytes))
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(elf.ET_DYN))
	binary.LittleEndian.PutUint16(buf[18:20], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint64(buf[32:40], ehdrSize)
	binary.LittleEndian.PutUint16(buf[52:54], ehdrSize)
	binary.LittleEndian.PutUint16(buf[54:56], phdrSize)
	binary.LittleEndian.PutUint16(buf[56:58], 1)

	ph := buf[ehdrSize : ehdrSize+phdrSize]
	binary.LittleEndian.PutUint32(ph[0:4], uint32(elf.PT_INTERP))
	binary.LittleEndian.PutUint32(ph[4:8], uint32(elf.PF_R))
	binary.LittleEndian.PutUint64(ph[8:16], dataOff)
	binary.LittleEndian.PutUint64(ph[16:24], dataOff)
	binary.LittleEndian.PutUint64(ph[24:32], dataOff)
	binary.LittleEndian.PutUint64(ph[32:40], uint64(len(interpBytes)))
	binary.LittleEndian.PutUint64(ph[40:48], uint64(len(interpBytes)))
	binary.LittleEndian.PutUint64(ph[48:56], 1)

	copy(buf[dataOff:], interpBytes)
	if err := os.WriteFile(path, buf, 0o755); err != nil {
		t.Fatalf("write synthetic ELF %s: %v", path, err)
	}
}

func writeRunnerMinimalELF64HeaderOnly(t *testing.T, path string, typ elf.Type) {
	t.Helper()
	const ehdrSize = 64
	buf := make([]byte, ehdrSize)
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(typ))
	binary.LittleEndian.PutUint16(buf[18:20], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(buf[52:54], ehdrSize)
	if err := os.WriteFile(path, buf, 0o755); err != nil {
		t.Fatalf("write synthetic ELF %s: %v", path, err)
	}
}

func TestFix40RunnerQwenRuntimeLibcMetricsAndLocality(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runtime libc wrapper detection test")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || (strings.HasPrefix(uk, "REALISM_BENCH_") && uk != "REALISM_BENCH_SANDBOX") ||
				strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	glibcNodeForTest := func(t *testing.T) string {
		t.Helper()
		if hostNode, err := exec.LookPath("node"); err == nil {
			if ef, eerr := elf.Open(hostNode); eerr == nil {
				defer ef.Close()
				for _, p := range ef.Progs {
					if p.Type == elf.PT_INTERP && p.Filesz > 0 && p.Filesz <= 4096 {
						buf := make([]byte, p.Filesz)
						if n, rerr := p.Open().Read(buf); rerr == nil && n > 0 {
							lower := strings.ToLower(strings.TrimRight(string(buf[:n]), "\x00"))
							if strings.Contains(lower, "ld-linux") || strings.Contains(lower, "ld64.so") {
								return hostNode
							}
						}
					}
				}
			}
		}
		p := filepath.Join(t.TempDir(), "node-glibc")
		writeRunnerMinimalELF64WithInterp(t, p, "/lib64/ld-linux-x86-64.so.2")
		return p
	}

	makeHostGlibcBinDir := func(t *testing.T, _ string) string {
		t.Helper()
		dir := t.TempDir()
		hostNode := glibcNodeForTest(t)
		if err := os.Symlink(hostNode, filepath.Join(dir, "node")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	makeMuslLauncherBinDir := func(t *testing.T, _ string) string {
		t.Helper()
		dir := t.TempDir()
		ldMusl := filepath.Join(dir, "ld-musl-x86_64.so.1")
		writeRunnerMinimalELF64HeaderOnly(t, ldMusl, elf.ET_DYN)
		muslNode := filepath.Join(dir, "node-musl")
		writeRunnerMinimalELF64WithInterp(t, muslNode, "/lib/ld-musl-x86_64.so.1")
		script := fmt.Sprintf("#!/bin/sh\nexec %q %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode)
		if err := os.WriteFile(filepath.Join(dir, "qwen"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	makeHomeConditionalShimBinDir := func(t *testing.T, homeDir string) string {
		t.Helper()
		dir := t.TempDir()
		hostNode := glibcNodeForTest(t)
		// Place a synthetic musl ELF at $HOME/node so the fixture mirrors Astra's HIGH 1 setup.
		writeRunnerMinimalELF64WithInterp(t, filepath.Join(homeDir, "node"), "/lib/ld-musl-x86_64.so.1")
		shim := fmt.Sprintf("#!/bin/sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(dir, "node"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	makeCommentedGlibcLauncherBinDir := func(t *testing.T, _ string) string {
		t.Helper()
		dir := t.TempDir()
		hostNode := glibcNodeForTest(t)
		script := fmt.Sprintf("#!/bin/sh\n# On Alpine the loader is ld-musl.\nexec %q /opt/qwen/cli.js \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(dir, "qwen"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	cases := []struct {
		name            string
		setupBinDir     func(t *testing.T, homeDir string) string
		userSettings    string
		childExitCode   int
		wantLoadErr     bool
		wantLocal       bool
		wantModel       string
		wantLocality    string
		wantMetricsHits int64
	}{
		{
			name:            "host_glibc_node_equals_prefix_resolves_local_and_fetches_metrics",
			setupBinDir:     makeHostGlibcBinDir,
			userSettings:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:   0,
			wantLoadErr:     false,
			wantLocal:       true,
			wantModel:       "local/weights",
			wantLocality:    "local",
			wantMetricsHits: 2,
		},
		{
			name:            "musl_loader_launcher_equals_prefix_stays_literal_zero_metrics_and_non_local",
			setupBinDir:     makeMuslLauncherBinDir,
			userSettings:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:   1,
			wantLoadErr:     false,
			wantLocal:       false,
			wantModel:       "station/weights",
			wantLocality:    "",
			wantMetricsHits: 0,
		},
		{
			name:            "musl_loader_launcher_plain_route_control_resolves_local_and_fetches_metrics",
			setupBinDir:     makeMuslLauncherBinDir,
			userSettings:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			childExitCode:   0,
			wantLoadErr:     false,
			wantLocal:       true,
			wantModel:       "local/weights",
			wantLocality:    "local",
			wantMetricsHits: 2,
		},
		{
			name:            "home_selected_conditional_shim_equals_prefix_fails_closed_zero_metrics_and_unclassified",
			setupBinDir:     makeHomeConditionalShimBinDir,
			userSettings:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:   1,
			wantLoadErr:     false,
			wantLocal:       false,
			wantModel:       "station/weights",
			wantLocality:    "",
			wantMetricsHits: 0,
		},
		{
			name:            "home_selected_conditional_shim_plain_route_control_resolves_local_and_fetches_metrics",
			setupBinDir:     makeHomeConditionalShimBinDir,
			userSettings:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			childExitCode:   0,
			wantLoadErr:     false,
			wantLocal:       true,
			wantModel:       "local/weights",
			wantLocality:    "local",
			wantMetricsHits: 2,
		},
		{
			name:            "commented_glibc_shell_launcher_equals_prefix_resolves_local_and_fetches_metrics",
			setupBinDir:     makeCommentedGlibcLauncherBinDir,
			userSettings:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:   0,
			wantLoadErr:     false,
			wantLocal:       true,
			wantModel:       "local/weights",
			wantLocality:    "local",
			wantMetricsHits: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)

			var metricsHits atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					metricsHits.Add(1)
					w.Header().Set("Content-Type", "text/plain; version=0.0.4")
					_, _ = w.Write([]byte("# TYPE vllm_num_requests_running gauge\nvllm_num_requests_running 0\n"))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			homeDir := t.TempDir()
			binDir := tc.setupBinDir(t, homeDir)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			storeRoot := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettings), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("# comment-only dotenv\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("OPENAI_API_KEY", "dummy-key")
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
			t.Setenv("D15_PAIR", "west="+srv.URL)
			t.Setenv("D15_ROUTE", srv.URL)

			probeWS := filepath.Join(storeRoot, ".staging", "alpha", "probe", "workspace")
			if err := os.MkdirAll(probeWS, 0o755); err != nil {
				t.Fatal(err)
			}
			snap, lerr := harness.LoadEffectiveQwenSettings(probeWS)
			if tc.wantLoadErr {
				if lerr == nil || snap.LoadErr == nil {
					t.Fatalf("LoadEffectiveQwenSettings = (%v, %v), want non-nil LoadErr", lerr, snap.LoadErr)
				}
				if snap.BlockingIOErr != nil || snap.WorkspaceDiscoveryErr != nil {
					t.Fatalf("ambiguous LoadErr unexpectedly set BlockingIOErr=%v or WorkspaceDiscoveryErr=%v",
						snap.BlockingIOErr, snap.WorkspaceDiscoveryErr)
				}
			} else if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettings = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			wantMetricsURL := ""
			if tc.wantLocal {
				wantMetricsURL = srv.URL + "/metrics"
			}
			isLocal, explicitRemote, metricsURL := ResolveEndpointLocalityWithSettings(TelemetryOpts{
				Harness: "qwen",
				Model:   "station/weights",
			}, snap)
			if isLocal != tc.wantLocal || explicitRemote || metricsURL != wantMetricsURL {
				t.Fatalf("ResolveEndpointLocalityWithSettings = (%v, %v, %q), want (%v, false, %q)",
					isLocal, explicitRemote, metricsURL, tc.wantLocal, wantMetricsURL)
			}
			_ = os.RemoveAll(filepath.Join(storeRoot, ".staging"))

			taskDir := t.TempDir()
			starterDir := filepath.Join(taskDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			origRunAgent := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				now := time.Now()
				return hud.Result{ExitCode: tc.childExitCode, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
			}
			t.Cleanup(func() { runAgent = origRunAgent })

			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := Execute(context.Background(), st, RunRequest{
				Task: tasks.Task{
					ID:         "alpha",
					Dir:        taskDir,
					StarterDir: "starter",
					Prompt:     "alpha",
				},
				User:        "d15",
				Harness:     "qwen",
				Model:       "station/weights",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: false,
			})
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
			if gotHits := metricsHits.Load(); gotHits != tc.wantMetricsHits {
				t.Fatalf("/metrics requests = %d, want %d", gotHits, tc.wantMetricsHits)
			}
			if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal ||
				bundle.Meta.EndpointLocality != tc.wantLocality || bundle.Meta.ExitCode != tc.childExitCode {
				t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (%q, %v, %q, %d)",
					bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode,
					tc.wantModel, tc.wantLocal, tc.wantLocality, tc.childExitCode)
			}
		})
	}
}

func TestFix42RunnerQwenLauncherAmbiguityAndShebangMetricsLocality(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux launcher/merge/shebang runner parity test")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || (strings.HasPrefix(uk, "REALISM_BENCH_") && uk != "REALISM_BENCH_SANDBOX") ||
				strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	glibcNodeForTest := func(t *testing.T) string {
		t.Helper()
		if hostNode, err := exec.LookPath("node"); err == nil {
			if ef, eerr := elf.Open(hostNode); eerr == nil {
				defer ef.Close()
				for _, p := range ef.Progs {
					if p.Type == elf.PT_INTERP && p.Filesz > 0 && p.Filesz <= 4096 {
						buf := make([]byte, p.Filesz)
						if n, rerr := p.Open().Read(buf); rerr == nil && n > 0 {
							lower := strings.ToLower(strings.TrimRight(string(buf[:n]), "\x00"))
							if strings.Contains(lower, "ld-linux") || strings.Contains(lower, "ld64.so") {
								return hostNode
							}
						}
					}
				}
			}
		}
		p := filepath.Join(t.TempDir(), "node-glibc")
		writeRunnerMinimalELF64WithInterp(t, p, "/lib64/ld-linux-x86-64.so.2")
		return p
	}

	makeNiceMuslBinDir := func(t *testing.T, _ string) string {
		t.Helper()
		dir := t.TempDir()
		niceBin, err := exec.LookPath("nice")
		if err != nil {
			niceBin = filepath.Join(dir, "nice")
			writeRunnerMinimalELF64WithInterp(t, niceBin, "/lib64/ld-linux-x86-64.so.2")
		}
		muslNode := filepath.Join(dir, "node-musl")
		writeRunnerMinimalELF64WithInterp(t, muslNode, "/lib/ld-musl-x86_64.so.1")
		script := fmt.Sprintf("#!/bin/sh\nexec %q -n 5 %q /opt/qwen/cli.js \"$@\"\n", niceBin, muslNode)
		if err := os.WriteFile(filepath.Join(dir, "qwen"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	makeHomeConditionalShimBinDir := func(t *testing.T, homeDir string) string {
		t.Helper()
		dir := t.TempDir()
		hostNode := glibcNodeForTest(t)
		writeRunnerMinimalELF64WithInterp(t, filepath.Join(homeDir, "node"), "/lib/ld-musl-x86_64.so.1")
		shim := fmt.Sprintf("#!/bin/sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(dir, "node"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	makeShebangBinDir := func(shebang string) func(t *testing.T, _ string) string {
		return func(t *testing.T, _ string) string {
			t.Helper()
			dir := t.TempDir()
			hostNode := glibcNodeForTest(t)
			if err := os.Symlink(hostNode, filepath.Join(dir, "node")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "qwen"), []byte(shebang+"\nconsole.log('stub');\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			return dir
		}
	}

	cases := []struct {
		name               string
		setupBinDir        func(t *testing.T, homeDir string) string
		systemDefaultsJSON string
		userSettingsJSON   string
		childExitCode      int
		wantLoadErr        bool
		wantLocal          bool
		wantModel          string
		wantLocality       string
		wantMetricsHits    int64
	}{
		{
			name:             "HIGH_1_nice_wrapped_musl_equals_fails_closed_zero_metrics_unclassified",
			setupBinDir:      makeNiceMuslBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    1,
			wantLoadErr:      false,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH_1_nice_wrapped_musl_plain_route_resolves_local",
			setupBinDir:      makeNiceMuslBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			childExitCode:    0,
			wantLoadErr:      false,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:               "HIGH_2_overridden_system_defaults_equals_by_user_plain_fetches_metrics_and_local",
			setupBinDir:        makeHomeConditionalShimBinDir,
			systemDefaultsJSON: `{"$version":4,"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			userSettingsJSON:   `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			childExitCode:      0,
			wantLoadErr:        false,
			wantLocal:          true,
			wantModel:          "local/weights",
			wantLocality:       "local",
			wantMetricsHits:    2,
		},
		{
			name:               "HIGH_2_winning_user_equals_over_plain_default_fails_closed_zero_metrics",
			setupBinDir:        makeHomeConditionalShimBinDir,
			systemDefaultsJSON: `{"$version":4,"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			userSettingsJSON:   `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:      1,
			wantLoadErr:        false,
			wantLocal:          false,
			wantModel:          "station/weights",
			wantLocality:       "",
			wantMetricsHits:    0,
		},
		{
			name:             "HIGH_3_unsplit_env_node_no_warnings_exit_127_zero_metrics_unclassified",
			setupBinDir:      makeShebangBinDir("#!/usr/bin/env node --no-warnings"),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    127,
			wantLoadErr:      true,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH_3_attached_Snode_no_warnings_fetches_metrics_and_local",
			setupBinDir:      makeShebangBinDir("#!/usr/bin/env -Snode --no-warnings"),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLoadErr:      false,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)

			var metricsHits atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					metricsHits.Add(1)
					w.Header().Set("Content-Type", "text/plain; version=0.0.4")
					_, _ = w.Write([]byte("# TYPE vllm_num_requests_running gauge\nvllm_num_requests_running 0\n"))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			homeDir := t.TempDir()
			binDir := tc.setupBinDir(t, homeDir)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			storeRoot := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettingsJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			sysDefPath := filepath.Join(sysDir, "absent-def.json")
			if tc.systemDefaultsJSON != "" {
				sysDefPath = filepath.Join(sysDir, "system-defaults.json")
				if err := os.WriteFile(sysDefPath, []byte(tc.systemDefaultsJSON), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("# comment-only dotenv\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("OPENAI_API_KEY", "dummy-key")
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", sysDefPath)
			t.Setenv("D15_PAIR", "west="+srv.URL)
			t.Setenv("D15_ROUTE", srv.URL)

			probeWS := filepath.Join(storeRoot, ".staging", "alpha", "probe", "workspace")
			if err := os.MkdirAll(probeWS, 0o755); err != nil {
				t.Fatal(err)
			}
			snap, lerr := harness.LoadEffectiveQwenSettings(probeWS)
			if tc.wantLoadErr {
				if lerr == nil || snap.LoadErr == nil {
					t.Fatalf("LoadEffectiveQwenSettings = (%v, %v), want non-nil LoadErr", lerr, snap.LoadErr)
				}
			} else if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettings = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			wantMetricsURL := ""
			if tc.wantLocal {
				wantMetricsURL = srv.URL + "/metrics"
			}
			isLocal, explicitRemote, metricsURL := ResolveEndpointLocalityWithSettings(TelemetryOpts{
				Harness: "qwen",
				Model:   "station/weights",
			}, snap)
			if isLocal != tc.wantLocal || explicitRemote || metricsURL != wantMetricsURL {
				t.Fatalf("ResolveEndpointLocalityWithSettings = (%v, %v, %q), want (%v, false, %q)",
					isLocal, explicitRemote, metricsURL, tc.wantLocal, wantMetricsURL)
			}
			_ = os.RemoveAll(filepath.Join(storeRoot, ".staging"))

			taskDir := t.TempDir()
			starterDir := filepath.Join(taskDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			origRunAgent := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				now := time.Now()
				return hud.Result{ExitCode: tc.childExitCode, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
			}
			t.Cleanup(func() { runAgent = origRunAgent })

			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := Execute(context.Background(), st, RunRequest{
				Task: tasks.Task{
					ID:         "alpha",
					Dir:        taskDir,
					StarterDir: "starter",
					Prompt:     "alpha",
				},
				User:        "d15",
				Harness:     "qwen",
				Model:       "station/weights",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: false,
			})
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
			if gotHits := metricsHits.Load(); gotHits != tc.wantMetricsHits {
				t.Fatalf("/metrics requests = %d, want %d", gotHits, tc.wantMetricsHits)
			}
			if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal ||
				bundle.Meta.EndpointLocality != tc.wantLocality || bundle.Meta.ExitCode != tc.childExitCode {
				t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (%q, %v, %q, %d)",
					bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode,
					tc.wantModel, tc.wantLocal, tc.wantLocality, tc.childExitCode)
			}
		})
	}
}

func TestFix43RunnerQwenPerFieldAmbiguityNodeFlagsAndDiagnostics(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux per-field ambiguity, Node option, CRLF shebang, and diagnostic runner parity test")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || (strings.HasPrefix(uk, "REALISM_BENCH_") && uk != "REALISM_BENCH_SANDBOX") ||
				strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	glibcNodeForTest := func(t *testing.T) string {
		t.Helper()
		if hostNode, err := exec.LookPath("node"); err == nil {
			if ef, eerr := elf.Open(hostNode); eerr == nil {
				defer ef.Close()
				for _, p := range ef.Progs {
					if p.Type == elf.PT_INTERP && p.Filesz > 0 && p.Filesz <= 4096 {
						buf := make([]byte, p.Filesz)
						if n, rerr := p.Open().Read(buf); rerr == nil && n > 0 {
							lower := strings.ToLower(strings.TrimRight(string(buf[:n]), "\x00"))
							if strings.Contains(lower, "ld-linux") || strings.Contains(lower, "ld64.so") {
								return hostNode
							}
						}
					}
				}
			}
		}
		p := filepath.Join(t.TempDir(), "node-glibc")
		writeRunnerMinimalELF64WithInterp(t, p, "/lib64/ld-linux-x86-64.so.2")
		return p
	}

	ldLinuxForTest := func(t *testing.T) string {
		t.Helper()
		const hostLD = "/lib64/ld-linux-x86-64.so.2"
		if _, err := os.Stat(hostLD); err == nil {
			return hostLD
		}
		p := filepath.Join(t.TempDir(), "ld-linux-x86-64.so.2")
		writeRunnerMinimalELF64HeaderOnly(t, p, elf.ET_DYN)
		return p
	}

	makeHomeConditionalShimBinDir := func(t *testing.T, homeDir string) string {
		t.Helper()
		dir := t.TempDir()
		hostNode := glibcNodeForTest(t)
		writeRunnerMinimalELF64WithInterp(t, filepath.Join(homeDir, "node"), "/lib/ld-musl-x86_64.so.1")
		shim := fmt.Sprintf("#!/bin/sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(dir, "node"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	makeScriptBinDir := func(makeContent func(hostNode, ldLinux string) []byte) func(t *testing.T, _ string) string {
		return func(t *testing.T, _ string) string {
			t.Helper()
			dir := t.TempDir()
			hostNode := glibcNodeForTest(t)
			ldLinux := ldLinuxForTest(t)
			if err := os.Symlink(hostNode, filepath.Join(dir, "node")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "qwen"), makeContent(hostNode, ldLinux), 0o755); err != nil {
				t.Fatal(err)
			}
			return dir
		}
	}

	cases := []struct {
		name              string
		setupBinDir       func(t *testing.T, homeDir string) string
		userSettingsJSON  string
		inheritOpenAIBase bool
		childExitCode     int
		wantLocal         bool
		wantModel         string
		wantLocality      string
		wantMetricsHits   int64
	}{
		{
			name:              "HIGH1a_inherited_OPENAI_BASE_URL_shadows_ambiguous_user_env",
			setupBinDir:       makeHomeConditionalShimBinDir,
			userSettingsJSON:  `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			inheritOpenAIBase: true,
			childExitCode:     0,
			wantLocal:         true,
			wantModel:         "local/weights",
			wantLocality:      "local",
			wantMetricsHits:   2,
		},
		{
			name:             "HIGH1b_unrelated_bugCommand_and_env_ambiguity_do_not_suppress_local",
			setupBinDir:      makeHomeConditionalShimBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false,"bugCommand":{"urlTemplate":"${D15_PAIR=west}"}},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}","UNRELATED_KEY":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH1c_winning_ambiguous_user_env_fails_closed_zero_metrics",
			setupBinDir:      makeHomeConditionalShimBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    1,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name: "HIGH2a_qwen_short_o_eq_text_after_script_fetches_metrics_and_local",
			setupBinDir: makeScriptBinDir(func(hostNode, _ string) []byte {
				return []byte(fmt.Sprintf("#!/bin/sh\nexec %q /opt/qwen/cli.js -o=text \"$@\"\n", hostNode))
			}),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name: "HIGH2b_qwen_long_output_format_control_fetches_metrics_and_local",
			setupBinDir: makeScriptBinDir(func(hostNode, _ string) []byte {
				return []byte(fmt.Sprintf("#!/bin/sh\nexec %q /opt/qwen/cli.js --output-format=text \"$@\"\n", hostNode))
			}),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name: "HIGH3a_crlf_Snode_no_warnings_fetches_metrics_and_local",
			setupBinDir: makeScriptBinDir(func(_, _ string) []byte {
				return []byte("#!/usr/bin/env -Snode --no-warnings\r\nconsole.log('stub');\r\n")
			}),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name: "HIGH3b_crlf_unsplit_env_node_zero_metrics_unclassified",
			setupBinDir: makeScriptBinDir(func(_, _ string) []byte {
				return []byte("#!/usr/bin/env node\r\nconsole.log('stub');\r\n")
			}),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    127,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name: "HIGH4a_loader_verify_diagnostic_zero_metrics_unclassified",
			setupBinDir: makeScriptBinDir(func(hostNode, ldLinux string) []byte {
				return []byte(fmt.Sprintf("#!/bin/sh\nexec %q --verify %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode))
			}),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name: "HIGH4b_loader_list_diagnostic_zero_metrics_unclassified",
			setupBinDir: makeScriptBinDir(func(hostNode, ldLinux string) []byte {
				return []byte(fmt.Sprintf("#!/bin/sh\nexec %q --list %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode))
			}),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    127,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name: "HIGH4c_env_Snode_version_diagnostic_zero_metrics_unclassified",
			setupBinDir: makeScriptBinDir(func(_, _ string) []byte {
				return []byte("#!/usr/bin/env -Snode --version\nconsole.log('stub');\n")
			}),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name: "HIGH4d_loader_library_path_normal_control_fetches_metrics_and_local",
			setupBinDir: makeScriptBinDir(func(hostNode, ldLinux string) []byte {
				return []byte(fmt.Sprintf("#!/bin/sh\nexec %q --library-path /lib64 %q --no-warnings /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode))
			}),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)

			var metricsHits atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					metricsHits.Add(1)
					w.Header().Set("Content-Type", "text/plain; version=0.0.4")
					_, _ = w.Write([]byte("# TYPE vllm_num_requests_running gauge\nvllm_num_requests_running 0\n"))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			homeDir := t.TempDir()
			binDir := tc.setupBinDir(t, homeDir)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			storeRoot := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettingsJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte("# comment-only dotenv\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("OPENAI_API_KEY", "dummy-key")
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
			t.Setenv("D15_PAIR", "west="+srv.URL+"/v1")
			t.Setenv("D15_ROUTE", srv.URL+"/v1")
			if tc.inheritOpenAIBase {
				t.Setenv("OPENAI_BASE_URL", srv.URL+"/v1")
			}

			taskDir := t.TempDir()
			starterDir := filepath.Join(taskDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			origRunAgent := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				now := time.Now()
				return hud.Result{ExitCode: tc.childExitCode, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
			}
			t.Cleanup(func() { runAgent = origRunAgent })

			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := Execute(context.Background(), st, RunRequest{
				Task: tasks.Task{
					ID:         "alpha",
					Dir:        taskDir,
					StarterDir: "starter",
					Prompt:     "alpha",
				},
				User:        "d15",
				Harness:     "qwen",
				Model:       "station/weights",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: false,
			})
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
			if gotHits := metricsHits.Load(); gotHits != tc.wantMetricsHits {
				t.Fatalf("/metrics requests = %d, want %d", gotHits, tc.wantMetricsHits)
			}
			if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal ||
				bundle.Meta.EndpointLocality != tc.wantLocality || bundle.Meta.ExitCode != tc.childExitCode {
				t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (%q, %v, %q, %d)",
					bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode,
					tc.wantModel, tc.wantLocal, tc.wantLocality, tc.childExitCode)
			}
		})
	}
}

func TestFix44RunnerQwenCounterfactualDiagnosticsAndSessionUsage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux launcher classification runner test")
	}

	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found on PATH")
	}
	ldLinux := "/lib64/ld-linux-x86-64.so.2"
	if _, err := os.Stat(ldLinux); err != nil {
		t.Skip("/lib64/ld-linux-x86-64.so.2 not available")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "REALISM_BENCH_METRICS_URL" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	makeOpaqueShimBinDir := func(t *testing.T) string {
		t.Helper()
		binDir := t.TempDir()
		shim := fmt.Sprintf("#!/bin/sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(binDir, "node"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return binDir
	}

	makeScriptBinDir := func(script string) func(t *testing.T) string {
		return func(t *testing.T) string {
			t.Helper()
			binDir := t.TempDir()
			if err := os.Symlink(hostNode, filepath.Join(binDir, "node")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			return binDir
		}
	}

	type testCase struct {
		name             string
		setupBinDir      func(t *testing.T) string
		userSettingsJSON string
		storeDotEnv      string
		extraEnv         map[string]string
		childExitCode    int
		wantLocal        bool
		wantModel        string
		wantLocality     string
		wantMetricsHits  int64
	}

	cases := []testCase{
		{
			name:             "HIGH1a_version_with_ordinary_D15_ROUTE_zero_metrics_unclassified",
			setupBinDir:      makeScriptBinDir("#!/usr/bin/env -Snode --version\nconsole.log('stub');\n"),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			childExitCode:    0,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH1b_loader_verify_with_ordinary_D15_ROUTE_zero_metrics_unclassified",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --verify %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode)),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			childExitCode:    0,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH1c_loader_list_with_ordinary_D15_ROUTE_zero_metrics_unclassified",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --list %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode)),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			childExitCode:    127,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH2a_max_old_space_space_separated_zero_metrics_unclassified",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --max-old-space-size 512 /opt/qwen/cli.js \"$@\"\n", hostNode)),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    9,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH2b_max_old_space_equals_fetches_metrics_and_local",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --max-old-space-size=512 /opt/qwen/cli.js \"$@\"\n", hostNode)),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH2c_input_type_bogus_zero_metrics_unclassified",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --input-type=bogus /opt/qwen/cli.js \"$@\"\n", hostNode)),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    9,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH3a_glibc_library_path_eq_zero_metrics_unclassified",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --library-path=/lib64 %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode)),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    1,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH3b_glibc_library_path_space_fetches_metrics_and_local",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --library-path /lib64 %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode)),
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH4a_opaque_shim_unrelated_provider_id_fetches_metrics_and_local",
			setupBinDir:      makeOpaqueShimBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"modelProviders":{"openai":[{"id":"unrelated-${D15_PAIR=west}","baseUrl":"${D15_ROUTE}"}]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH4b_opaque_shim_diverging_provider_id_zero_metrics_unclassified",
			setupBinDir:      makeOpaqueShimBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":false},"modelProviders":{"openai":[{"id":"${D15_ID=west}","baseUrl":"https://remote.example/v1"}]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			extraEnv:         map[string]string{"D15_ID": "west=station/weights"},
			childExitCode:    0,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH5a_opaque_shim_unrelated_excludedEnvVars_with_store_dotenv_fetches_metrics_and_local",
			setupBinDir:      makeOpaqueShimBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":["unrelated-${D15_PAIR=west}"]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			storeDotEnv:      "BENCH_NOTE=ok\n",
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH5b_opaque_shim_diverging_excludedEnvVars_zero_metrics_unclassified",
			setupBinDir:      makeOpaqueShimBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":["${D15_EXCL=west}"]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			storeDotEnv:      "OPENAI_BASE_URL=https://remote.example/v1\n",
			extraEnv:         map[string]string{"D15_EXCL": "west=OPENAI_BASE_URL"},
			childExitCode:    0,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)

			var metricsHits atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					metricsHits.Add(1)
					w.Header().Set("Content-Type", "text/plain; version=0.0.4")
					_, _ = w.Write([]byte("# TYPE vllm_num_requests_running gauge\nvllm_num_requests_running 0\n"))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			homeDir := t.TempDir()
			binDir := tc.setupBinDir(t)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			storeRoot := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettingsJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			dotEnvContent := tc.storeDotEnv
			if dotEnvContent == "" {
				dotEnvContent = "# comment-only dotenv\n"
			}
			if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(dotEnvContent), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("OPENAI_API_KEY", "dummy-key")
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
			t.Setenv("D15_PAIR", "west="+srv.URL+"/v1")
			t.Setenv("D15_ROUTE", srv.URL+"/v1")
			for k, v := range tc.extraEnv {
				t.Setenv(k, v)
			}

			taskDir := t.TempDir()
			starterDir := filepath.Join(taskDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			origRunAgent := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				now := time.Now()
				return hud.Result{ExitCode: tc.childExitCode, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
			}
			t.Cleanup(func() { runAgent = origRunAgent })

			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := Execute(context.Background(), st, RunRequest{
				Task: tasks.Task{
					ID:         "alpha",
					Dir:        taskDir,
					StarterDir: "starter",
					Prompt:     "alpha",
				},
				User:        "d15",
				Harness:     "qwen",
				Model:       "station/weights",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: false,
			})
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
			if gotHits := metricsHits.Load(); gotHits != tc.wantMetricsHits {
				t.Fatalf("/metrics requests = %d, want %d", gotHits, tc.wantMetricsHits)
			}
			if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal ||
				bundle.Meta.EndpointLocality != tc.wantLocality || bundle.Meta.ExitCode != tc.childExitCode {
				t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (%q, %v, %q, %d)",
					bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode,
					tc.wantModel, tc.wantLocal, tc.wantLocality, tc.childExitCode)
			}
		})
	}

	t.Run("HIGH6_candidate_runtime_dirs_collect_unique_session_and_fail_closed_on_two_live_dirs", func(t *testing.T) {
		writeQwenSession := func(t *testing.T, rtDir, workDir, uuid string, inTok, outTok, totTok int64) {
			t.Helper()
			chatsDir := filepath.Join(rtDir, "projects", encodeQwenDir(workDir), "chats")
			if err := os.MkdirAll(chatsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			rec := map[string]any{
				"type": "assistant",
				"uuid": uuid,
				"cwd":  workDir,
				"usageMetadata": map[string]int64{
					"promptTokenCount":     inTok,
					"candidatesTokenCount": outTok,
					"totalTokenCount":      totTok,
				},
			}
			b, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(chatsDir, "session-1.jsonl"), append(b, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		for _, bothLive := range []bool{false, true} {
			name := "unique_glibc_runtime_dir_records_exact_tokens"
			if bothLive {
				name = "two_live_candidate_runtime_dirs_fail_closed_zero_tokens"
			}
			t.Run(name, func(t *testing.T) {
				clearEnv(t)

				var metricsHits atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/metrics" {
						metricsHits.Add(1)
						w.Header().Set("Content-Type", "text/plain; version=0.0.4")
						// Intentionally omit Prometheus token counters so tokens must come from Qwen session JSONL.
						_, _ = w.Write([]byte("# TYPE vllm_num_requests_running gauge\nvllm_num_requests_running 0\n"))
						return
					}
					http.NotFound(w, r)
				}))
				t.Cleanup(srv.Close)

				homeDir := t.TempDir()
				binDir := makeOpaqueShimBinDir(t)
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				absRuntimeDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false,"runtimeOutputDir":"${D15_DIR=west}"},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_DIR", "west="+absRuntimeDir)
				t.Setenv("D15_ROUTE", srv.URL+"/v1")

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(starterDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					started := time.Now()
					writeQwenSession(t, absRuntimeDir, opts.WorkDir, "u-glibc", 24, 4, 28)
					if bothLive {
						writeQwenSession(t, filepath.Join(opts.WorkDir, "${D15_DIR=west}"), opts.WorkDir, "u-musl", 99, 1, 100)
					}
					ended := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: started, EndedAt: ended, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task: tasks.Task{
						ID:         "alpha",
						Dir:        taskDir,
						StarterDir: "starter",
						Prompt:     "alpha",
					},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: false,
				})
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if gotHits := metricsHits.Load(); gotHits != 2 {
					t.Fatalf("/metrics requests = %d, want 2", gotHits)
				}
				if bundle.Meta.Model != "local/weights" || !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want local/weights",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
				}
				if bundle.Meta.Usage == nil {
					t.Fatalf("bundle.Meta.Usage = nil, want non-nil UsageInfo")
				}
				if bothLive {
					if bundle.Meta.Usage.InputTokens != 0 || bundle.Meta.Usage.OutputTokens != 0 || bundle.Meta.Usage.TotalTokens != 0 {
						t.Fatalf("two-live-dirs Usage = %+v, want 0 tokens (fail closed)", bundle.Meta.Usage)
					}
				} else {
					if bundle.Meta.Usage.InputTokens != 24 || bundle.Meta.Usage.OutputTokens != 4 || bundle.Meta.Usage.TotalTokens != 28 {
						t.Fatalf("Usage = %+v, want {Input:24 Output:4 Total:28}", bundle.Meta.Usage)
					}
				}
			})
		}
	})
}

func TestFix45RunnerQwenHeapInteractiveMuslTitleAuthAndBracketRuntimeDir(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher and telemetry tests")
	}
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found on PATH")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
			}
		}
	}

	makeScriptBinDir := func(script string) func(t *testing.T) string {
		return func(t *testing.T) string {
			t.Helper()
			d := t.TempDir()
			if err := os.Symlink(hostNode, filepath.Join(d, "node")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			return d
		}
	}

	makeOpaqueShimBinDir := func(t *testing.T) string {
		t.Helper()
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "node"), []byte("#!/bin/sh\necho opaque\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}

	makeMuslLoaderBinDir := func(loaderArg string) func(t *testing.T) string {
		return func(t *testing.T) string {
			t.Helper()
			d := t.TempDir()
			ldMusl := filepath.Join(d, "ld-musl-x86_64.so.1")
			writeRunnerMinimalELF64HeaderOnly(t, ldMusl, elf.ET_DYN)
			muslNode := filepath.Join(d, "node")
			writeRunnerMinimalELF64WithInterp(t, muslNode, "/lib/ld-musl-x86_64.so.1")
			script := fmt.Sprintf("#!/bin/sh\nexec %q %s %q /opt/qwen/cli.js \"$@\"\n", ldMusl, loaderArg, muslNode)
			if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			return d
		}
	}

	const ordinarySettings = `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`

	type testCase struct {
		name             string
		setupBinDir      func(t *testing.T) string
		userSettingsJSON string
		storeDotEnv      string
		extraEnv         map[string]string
		childExitCode    int
		wantLocal        bool
		wantModel        string
		wantLocality     string
		wantMetricsHits  int64
	}

	cases := []testCase{
		{
			name:             "HIGH1_max_old_space_abc_nonexec_zero_metrics",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --max-old-space-size=abc /opt/qwen/cli.js \"$@\"\n", hostNode)),
			userSettingsJSON: ordinarySettings,
			childExitCode:    9,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH1_max_old_space_empty_reset_local_two_metrics",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --max-old-space-size= /opt/qwen/cli.js \"$@\"\n", hostNode)),
			userSettingsJSON: ordinarySettings,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH1_max_old_space_512_local_two_metrics",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --max-old-space-size=512 /opt/qwen/cli.js \"$@\"\n", hostNode)),
			userSettingsJSON: ordinarySettings,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH2_node_interactive_with_script_local_two_metrics",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --interactive /opt/qwen/cli.js \"$@\"\n", hostNode)),
			userSettingsJSON: ordinarySettings,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH2_node_short_i_with_script_local_two_metrics",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q -i /opt/qwen/cli.js \"$@\"\n", hostNode)),
			userSettingsJSON: ordinarySettings,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH2_bare_node_interactive_nonexec_zero_metrics",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --interactive\n", hostNode)),
			userSettingsJSON: ordinarySettings,
			childExitCode:    0,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH3_musl_library_path_eq_valid_local_two_metrics",
			setupBinDir:      makeMuslLoaderBinDir("--library-path=/lib"),
			userSettingsJSON: ordinarySettings,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH3_musl_inhibit_cache_nonexec_zero_metrics",
			setupBinDir:      makeMuslLoaderBinDir("--inhibit-cache"),
			userSettingsJSON: ordinarySettings,
			childExitCode:    1,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH4_direct_node_shebang_title_space_local_two_metrics",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!%s --title=Qwen Code\nconsole.log('ok');\n", hostNode)),
			userSettingsJSON: ordinarySettings,
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH4_direct_node_shebang_no_warnings_crlf_nonexec_zero_metrics",
			setupBinDir:      makeScriptBinDir(fmt.Sprintf("#!%s --no-warnings\r\nconsole.log('no');\r\n", hostNode)),
			userSettingsJSON: ordinarySettings,
			childExitCode:    9,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
		{
			name:             "HIGH5_opaque_shim_committed_auth_type_openai_local_two_metrics",
			setupBinDir:      makeOpaqueShimBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":["${D15_KEY=west}"]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
			storeDotEnv:      "QWEN_AUTH_TYPE=anthropic\n",
			extraEnv:         map[string]string{"D15_KEY": "west=QWEN_AUTH_TYPE"},
			childExitCode:    0,
			wantLocal:        true,
			wantModel:        "local/weights",
			wantLocality:     "local",
			wantMetricsHits:  2,
		},
		{
			name:             "HIGH5_opaque_shim_diverging_openai_base_url_fails_closed",
			setupBinDir:      makeOpaqueShimBinDir,
			userSettingsJSON: `{"$version":4,"advanced":{"excludedEnvVars":["${D15_KEY=west}"]},"env":{"OPENAI_BASE_URL":"${D15_BASE=west}"}}`,
			storeDotEnv:      "QWEN_AUTH_TYPE=anthropic\n",
			extraEnv:         map[string]string{"D15_KEY": "west=QWEN_AUTH_TYPE", "D15_BASE": "west=https://remote.example/v1"},
			childExitCode:    0,
			wantLocal:        false,
			wantModel:        "station/weights",
			wantLocality:     "",
			wantMetricsHits:  0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)

			var metricsHits atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					metricsHits.Add(1)
					w.Header().Set("Content-Type", "text/plain; version=0.0.4")
					_, _ = w.Write([]byte("# TYPE vllm_num_requests_running gauge\nvllm_num_requests_running 0\n"))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			homeDir := t.TempDir()
			binDir := tc.setupBinDir(t)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			storeRoot := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettingsJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			dotEnvContent := tc.storeDotEnv
			if dotEnvContent == "" {
				dotEnvContent = "# comment-only dotenv\n"
			}
			if err := os.WriteFile(filepath.Join(storeRoot, ".env"), []byte(dotEnvContent), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("OPENAI_API_KEY", "dummy-key")
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
			t.Setenv("D15_ROUTE", srv.URL+"/v1")
			for k, v := range tc.extraEnv {
				t.Setenv(k, v)
			}

			taskDir := t.TempDir()
			starterDir := filepath.Join(taskDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			origRunAgent := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				now := time.Now()
				return hud.Result{ExitCode: tc.childExitCode, StartedAt: now, EndedAt: now, WallS: 0.01}, nil
			}
			t.Cleanup(func() { runAgent = origRunAgent })

			st, err := runstore.Open(storeRoot)
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := Execute(context.Background(), st, RunRequest{
				Task: tasks.Task{
					ID:         "alpha",
					Dir:        taskDir,
					StarterDir: "starter",
					Prompt:     "alpha",
				},
				User:        "d15",
				Harness:     "qwen",
				Model:       "station/weights",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: false,
			})
			if err != nil {
				t.Fatalf("Execute = %v, want nil", err)
			}
			if gotHits := metricsHits.Load(); gotHits != tc.wantMetricsHits {
				t.Fatalf("/metrics requests = %d, want %d", gotHits, tc.wantMetricsHits)
			}
			if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal ||
				bundle.Meta.EndpointLocality != tc.wantLocality || bundle.Meta.ExitCode != tc.childExitCode {
				t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q, ExitCode=%d), want (%q, %v, %q, %d)",
					bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality, bundle.Meta.ExitCode,
					tc.wantModel, tc.wantLocal, tc.wantLocality, tc.childExitCode)
			}
		})
	}

	t.Run("HIGH6_literal_glob_metacharacters_in_runtime_dir_preserve_exact_usage", func(t *testing.T) {
		for _, dirName := range []string{"runtime[west]", "runtime*q?"} {
			t.Run(dirName, func(t *testing.T) {
				clearEnv(t)

				var metricsHits atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/metrics" {
						metricsHits.Add(1)
						w.Header().Set("Content-Type", "text/plain; version=0.0.4")
						_, _ = w.Write([]byte("# TYPE vllm_num_requests_running gauge\nvllm_num_requests_running 0\n"))
						return
					}
					http.NotFound(w, r)
				}))
				t.Cleanup(srv.Close)

				homeDir := t.TempDir()
				binDir := makeOpaqueShimBinDir(t)
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeRoot := t.TempDir()
				absRuntimeDir := filepath.Join(t.TempDir(), dirName)
				for _, d := range []string{qHome, sysDir, absRuntimeDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false,"runtimeOutputDir":"${D15_DIR=west}"},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_DIR", "west="+absRuntimeDir)
				t.Setenv("D15_ROUTE", srv.URL+"/v1")

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(starterDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					started := time.Now()
					chatsDir := filepath.Join(absRuntimeDir, "projects", encodeQwenDir(opts.WorkDir), "chats")
					if err := os.MkdirAll(chatsDir, 0o755); err != nil {
						t.Fatal(err)
					}
					rec := map[string]any{
						"type": "assistant",
						"uuid": "u-bracket",
						"cwd":  opts.WorkDir,
						"usageMetadata": map[string]int64{
							"promptTokenCount":     24,
							"candidatesTokenCount": 4,
							"totalTokenCount":      28,
						},
					}
					b, err := json.Marshal(rec)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(chatsDir, "session-1.jsonl"), append(b, '\n'), 0o600); err != nil {
						t.Fatal(err)
					}
					ended := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: started, EndedAt: ended, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task: tasks.Task{
						ID:         "alpha",
						Dir:        taskDir,
						StarterDir: "starter",
						Prompt:     "alpha",
					},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: false,
				})
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if gotHits := metricsHits.Load(); gotHits != 2 {
					t.Fatalf("/metrics requests = %d, want 2", gotHits)
				}
				if bundle.Meta.Model != "local/weights" || !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want local/weights",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
				}
				if bundle.Meta.Usage == nil || bundle.Meta.Usage.InputTokens != 24 || bundle.Meta.Usage.OutputTokens != 4 || bundle.Meta.Usage.TotalTokens != 28 {
					t.Fatalf("Usage = %+v, want {Input:24 Output:4 Total:28}", bundle.Meta.Usage)
				}
			})
		}

		// Also verify fallback scan via literal os.ReadDir(projectsDir) when directory name has brackets.
		t.Run("fallback_scan_with_bracket_runtime_dir", func(t *testing.T) {
			rtDir := filepath.Join(t.TempDir(), "runtime[west]")
			workDir := filepath.Join(t.TempDir(), "alpha", "run-123", "workspace")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// Put chats under a fallback-named project dir (not exact encodeQwenDir) containing taskSlug-runSlug.
			chatsDir := filepath.Join(rtDir, "projects", "alt-alpha-run-123-ws", "chats")
			if err := os.MkdirAll(chatsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			rec := map[string]any{
				"type": "assistant",
				"uuid": "u-fallback",
				"cwd":  workDir,
				"usageMetadata": map[string]int64{
					"promptTokenCount":     24,
					"candidatesTokenCount": 4,
					"totalTokenCount":      28,
				},
			}
			b, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(chatsDir, "session-fb.jsonl"), append(b, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			ended := time.Now()
			top, sub := findQwenSessionFiles(workDir, rtDir, started, ended)
			if len(top) != 1 || len(sub) != 0 {
				t.Fatalf("findQwenSessionFiles(fallback bracket dir) = (%v, %v), want 1 top file", top, sub)
			}
		})
	})
}

func TestFix46RunnerQwenUTF16SessionAndLauncherFixtures(t *testing.T) {
	t.Run("HIGH 1: encodeQwenDir UTF-16 parity with Qwen sanitizeCwd", func(t *testing.T) {
		cases := []struct {
			input string
			want  string
		}{
			{
				input: "/tmp/store🌧/runs/r_1/20261207_142000_ab12cd/workspace",
				want:  "-tmp-store---runs-r-1-20261207-142000-ab12cd-workspace",
			},
			{
				input: "/tmp/rocket🚀dir/runtime[west]/café/run_2026_ab",
				want:  "-tmp-rocket--dir-runtime-west--caf--run-2026-ab",
			},
			{
				input: "/a/b-c_d.e[0]/f",
				want:  "-a-b-c-d-e-0--f",
			},
		}
		for _, tc := range cases {
			if got := encodeQwenDir(tc.input); got != tc.want {
				t.Fatalf("encodeQwenDir(%q) = %q, want %q", tc.input, got, tc.want)
			}
		}

		// Live differential check against installed Qwen 0.29.5 chunk-XXELGAWW.js sanitizeCwd when present.
		t.Run("differential_against_installed_qwen_sanitizeCwd", func(t *testing.T) {
			nodePath, err := exec.LookPath("node")
			if err != nil {
				t.Skip("node not on PATH")
			}
			qwenPath, err := exec.LookPath("qwen")
			if err != nil {
				t.Skip("qwen not on PATH")
			}
			realQwen, err := filepath.EvalSymlinks(qwenPath)
			if err != nil {
				t.Skipf("cannot resolve qwen symlink: %v", err)
			}
			chunksDir := filepath.Join(filepath.Dir(realQwen), "chunks")
			entries, err := os.ReadDir(chunksDir)
			if err != nil {
				t.Skipf("qwen chunks dir unavailable: %v", err)
			}
			var chunkFile string
			for _, e := range entries {
				if !strings.HasPrefix(e.Name(), "chunk-") || !strings.HasSuffix(e.Name(), ".js") {
					continue
				}
				fp := filepath.Join(chunksDir, e.Name())
				data, rerr := os.ReadFile(fp)
				if rerr == nil && bytes.Contains(data, []byte("function sanitizeCwd(")) {
					chunkFile = fp
					break
				}
			}
			if chunkFile == "" {
				t.Skip("sanitizeCwd chunk not found in installed qwen")
			}

			samples := []string{
				"/tmp/store🌧/runs/r_1/20261207_142000_ab12cd/workspace",
				"/tmp/rocket🚀/runtime[west]/café/a_b-c.d/workspace",
				"/var/tmp/plain-ascii/20261207_142000_ab12cd/ws",
				"/tmp/multi🌧🚀🌧/sub[1]/é_ñ/workspace",
			}
			samplesJSON, err := json.Marshal(samples)
			if err != nil {
				t.Fatal(err)
			}
			js := `import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const inputs = JSON.parse(process.argv[2]);
const out = inputs.map((p) => mod.sanitizeCwd(p));
process.stdout.write(JSON.stringify(out));
`
			out, err := exec.Command(nodePath, "--input-type=module", "-e", js, chunkFile, string(samplesJSON)).CombinedOutput()
			if err != nil {
				t.Fatalf("node sanitizeCwd failed: %v (out=%q)", err, string(out))
			}
			var jsResults []string
			if err := json.Unmarshal(out, &jsResults); err != nil {
				t.Fatalf("unmarshal JS results %q: %v", string(out), err)
			}
			if len(jsResults) != len(samples) {
				t.Fatalf("got %d JS results, want %d", len(jsResults), len(samples))
			}
			for i, p := range samples {
				if got := encodeQwenDir(p); got != jsResults[i] {
					t.Fatalf("encodeQwenDir(%q) = %q, Qwen sanitizeCwd = %q", p, got, jsResults[i])
				}
			}
		})
	})

	t.Run("HIGH 1: findQwenSessionFiles direct and encoded fallback with hardcoded UTF-16 dirs", func(t *testing.T) {
		// Independent ASCII-only helper that mirrors JS UTF-16 encoding WITHOUT calling encodeQwenDir.
		// Replace every non-[A-Za-z0-9] ASCII char with '-', and literal "🌧" with "--".
		manualQwenUTF16 := func(p string) string {
			var b strings.Builder
			for _, r := range p {
				switch {
				case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
					b.WriteRune(r)
				case r > 0xFFFF:
					b.WriteString("--")
				default:
					b.WriteByte('-')
				}
			}
			return b.String()
		}

		writeChat := func(t *testing.T, chatsDir, cwd string) {
			t.Helper()
			if err := os.MkdirAll(chatsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			rec := map[string]any{
				"type": "assistant",
				"uuid": "u-utf16",
				"cwd":  cwd,
				"usageMetadata": map[string]int64{
					"promptTokenCount":     24,
					"candidatesTokenCount": 4,
					"totalTokenCount":      28,
				},
			}
			b, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(chatsDir, "session-1.jsonl"), append(b, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		t.Run("direct_lookup_supplementary_store_and_underscore_run_id", func(t *testing.T) {
			base := t.TempDir()
			rtDir := filepath.Join(base, "runtime[west]")
			workDir := filepath.Join(base, "store🌧", "runs", "r_rain_window", "20261207_142000_ab12cd", "workspace")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			hardcodedDir := manualQwenUTF16(workDir)
			if !strings.Contains(hardcodedDir, "store---runs-r-rain-window-20261207-142000-ab12cd-workspace") {
				t.Fatalf("unexpected manual UTF-16 dir %q", hardcodedDir)
			}
			started := time.Now()
			writeChat(t, filepath.Join(rtDir, "projects", hardcodedDir, "chats"), workDir)
			ended := time.Now()

			top, sub := findQwenSessionFiles(workDir, rtDir, started, ended)
			if len(top) != 1 || len(sub) != 0 {
				t.Fatalf("findQwenSessionFiles(direct UTF-16) = (%v, %v), want 1 top file", top, sub)
			}
			usage := parseQwenSessionUsageWithRuntimeDir(workDir, rtDir, started, ended)
			if usage == nil || usage.InputTokens != 24 || usage.OutputTokens != 4 || usage.TotalTokens != 28 {
				t.Fatalf("parseQwenSessionUsageWithRuntimeDir = %+v, want 24/4/28", usage)
			}
		})

		t.Run("fallback_lookup_via_encoded_task_and_underscore_run_slug", func(t *testing.T) {
			base := t.TempDir()
			rtDir := filepath.Join(base, "runtime[west]")
			workDir := filepath.Join(base, "store🌧", "runs", "r_rain_window", "20261207_142000_ab12cd", "workspace")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// Simulate symlinked/remapped prefix so direct lookup misses, forcing fallback
			// to match encoded taskSlug ("r-rain-window") + "-" + encoded runSlug ("20261207-142000-ab12cd").
			fallbackDir := "-alt-mount-store---runs-r-rain-window-20261207-142000-ab12cd-workspace"
			started := time.Now()
			writeChat(t, filepath.Join(rtDir, "projects", fallbackDir, "chats"), workDir)
			ended := time.Now()

			top, sub := findQwenSessionFiles(workDir, rtDir, started, ended)
			if len(top) != 1 || len(sub) != 0 {
				t.Fatalf("findQwenSessionFiles(fallback task+run) = (%v, %v), want 1 top file", top, sub)
			}
		})

		t.Run("fallback_lookup_via_encoded_run_slug_only", func(t *testing.T) {
			base := t.TempDir()
			rtDir := filepath.Join(base, "runtime[west]")
			workDir := filepath.Join(base, "store🌧", "runs", "r_rain_window", "20261207_142000_ab12cd", "workspace")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			fallbackDir := "-alt-other-task-20261207-142000-ab12cd-workspace"
			started := time.Now()
			writeChat(t, filepath.Join(rtDir, "projects", fallbackDir, "chats"), workDir)
			ended := time.Now()

			top, sub := findQwenSessionFiles(workDir, rtDir, started, ended)
			if len(top) != 1 || len(sub) != 0 {
				t.Fatalf("findQwenSessionFiles(fallback run only) = (%v, %v), want 1 top file", top, sub)
			}
		})
	})

	t.Run("HIGH 1-6: Execute integration for store🌧 usage, direct shebang, Node options, and loader preload", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("Linux-only launcher tests")
		}
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not found on PATH")
		}
		ldLinux := "/lib64/ld-linux-x86-64.so.2"
		if _, err := os.Stat(ldLinux); err != nil {
			t.Skip("glibc ld-linux-x86-64.so.2 not found")
		}
		dispatchFile := filepath.Join(t.TempDir(), "dispatch.cjs")
		if err := os.WriteFile(dispatchFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		clearEnv := func(t *testing.T) {
			t.Helper()
			for _, kv := range os.Environ() {
				k, _, _ := strings.Cut(kv, "=")
				uk := strings.ToUpper(k)
				if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
					strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
					strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
					uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
					t.Setenv(k, "")
				}
			}
		}

		makeScriptBinDir := func(script string) func(t *testing.T) string {
			return func(t *testing.T) string {
				t.Helper()
				d := t.TempDir()
				if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				return d
			}
		}

		manualQwenUTF16 := func(p string) string {
			var b strings.Builder
			for _, r := range p {
				switch {
				case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
					b.WriteRune(r)
				case r > 0xFFFF:
					b.WriteString("--")
				default:
					b.WriteByte('-')
				}
			}
			return b.String()
		}

		cases := []struct {
			name            string
			storeSuffix     string
			setupBinDir     func(t *testing.T) string
			settingsJSON    string
			childExitCode   int
			writeSession    bool
			wantLocal       bool
			wantModel       string
			wantLocality    string
			wantMetricsHits int32
			wantTokens      bool
		}{
			{
				name:            "HIGH1_store_rain_emoji_and_bracket_runtime_dir_saves_tokens",
				storeSuffix:     "store🌧",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!%s %s\n", hostNode, dispatchFile)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false,"runtimeOutputDir":"${D15_DIR=west}"},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				childExitCode:   0,
				writeSession:    true,
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
				wantTokens:      true,
			},
			{
				name:            "HIGH2_direct_node_shebang_dispatch_ordinary_endpoint_local",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!%s %s\n", hostNode, dispatchFile)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				childExitCode:   0,
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "HIGH3a_direct_shebang_title_eq_empty_zero_metrics",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!%s --title=\n", hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				childExitCode:   9,
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "HIGH3b_shell_pct_101_zero_metrics",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --max-old-space-size-percentage=101 /opt/qwen/cli.js \"$@\"\n", hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				childExitCode:   9,
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "HIGH3c_shell_disable_proto_typo_zero_metrics",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --disable-proto=typo /opt/qwen/cli.js \"$@\"\n", hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				childExitCode:   12,
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "HIGH4a_underscore_max_old_space_abc_zero_metrics",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --max_old_space_size=abc /opt/qwen/cli.js \"$@\"\n", hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				childExitCode:   9,
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "HIGH4b_underscore_max_old_space_512_glibc_local",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --max_old_space_size=512 /opt/qwen/cli.js \"$@\"\n", hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
				childExitCode:   0,
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "HIGH5a_interactive_eq_true_glibc_local",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --interactive=true /opt/qwen/cli.js \"$@\"\n", hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
				childExitCode:   0,
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "HIGH5b_no_warnings_underscore_eq_true_glibc_local",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --no_warnings=true /opt/qwen/cli.js \"$@\"\n", hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
				childExitCode:   0,
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "HIGH5c_v8_bool_expose_gc_eq_true_zero_metrics",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --expose-gc=true /opt/qwen/cli.js \"$@\"\n", hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				childExitCode:   9,
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "HIGH6a_glibc_empty_preload_then_list_zero_metrics",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --preload '' --list %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				childExitCode:   127,
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "HIGH6b_glibc_empty_preload_valid_glibc_local",
				setupBinDir:     makeScriptBinDir(fmt.Sprintf("#!/bin/sh\nexec %q --preload '' %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode)),
				settingsJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
				childExitCode:   0,
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Chdir(t.TempDir())
				var metricsHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/metrics" {
						metricsHits.Add(1)
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("# EOF\n"))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}))
				t.Cleanup(srv.Close)

				homeDir := t.TempDir()
				binDir := tc.setupBinDir(t)
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				absRuntimeDir := filepath.Join(t.TempDir(), "runtime[west]")
				storeRoot := t.TempDir()
				if tc.storeSuffix != "" {
					storeRoot = filepath.Join(storeRoot, tc.storeSuffix)
				}
				for _, d := range []string{qHome, sysDir, absRuntimeDir, storeRoot} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.settingsJSON), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_ROUTE", srv.URL+"/v1")
				t.Setenv("D15_PAIR", "west="+srv.URL+"/v1")
				t.Setenv("D15_DIR", "west="+absRuntimeDir)

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(starterDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					started := time.Now()
					if tc.writeSession {
						// Write to the UTF-16 directory name independently of encodeQwenDir.
						chatsDir := filepath.Join(absRuntimeDir, "projects", manualQwenUTF16(opts.WorkDir), "chats")
						if err := os.MkdirAll(chatsDir, 0o755); err != nil {
							t.Fatal(err)
						}
						rec := map[string]any{
							"type": "assistant",
							"uuid": "u-fix46",
							"cwd":  opts.WorkDir,
							"usageMetadata": map[string]int64{
								"promptTokenCount":     24,
								"candidatesTokenCount": 4,
								"totalTokenCount":      28,
							},
						}
						b, err := json.Marshal(rec)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(chatsDir, "session-1.jsonl"), append(b, '\n'), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					ended := time.Now()
					return hud.Result{ExitCode: tc.childExitCode, StartedAt: started, EndedAt: ended, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task: tasks.Task{
						ID:         "r-rain-window",
						Dir:        taskDir,
						StarterDir: "starter",
						Prompt:     "alpha",
					},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: false,
				})
				if err != nil {
					t.Fatalf("Execute = %v, want nil", err)
				}
				if got := metricsHits.Load(); got != tc.wantMetricsHits {
					t.Fatalf("/metrics hits = %d, want %d", got, tc.wantMetricsHits)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantLocal, tc.wantLocality)
				}
				if tc.wantTokens {
					if bundle.Meta.Usage == nil || bundle.Meta.Usage.InputTokens != 24 || bundle.Meta.Usage.OutputTokens != 4 || bundle.Meta.Usage.TotalTokens != 28 {
						t.Fatalf("Usage = %+v, want 24/4/28", bundle.Meta.Usage)
					}
				}
			})
		}
	})
}

func TestFix50RunnerDiagnosticProvenanceAndLauncherAttribution(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher tests")
	}
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found on PATH")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	t.Run("HIGH 1: custom CPU profile recorded in starter_excluded.json without scrubbing, never excludes symlinks or starter files", func(t *testing.T) {
		for _, agentFailed := range []bool{false, true} {
			name := "agent_ok"
			if agentFailed {
				name = "agent_err"
			}
			t.Run(name, func(t *testing.T) {
				clearEnv(t)
				t.Chdir(t.TempDir())
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				binDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				wrapper := fmt.Sprintf("#!/bin/sh\nexec %q --cpu-prof --cpu-prof-name=qwen-profile.json --heap-prof --heap-prof-name=index.html --redirect-warnings=link.log --tls-keylog=missing.log /opt/qwen/cli.js \"$@\"\n", hostNode)
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"$version":4}`), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const x = 1;\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(`{"serve":"node s.js","port":0,"entry":"/"}`), 0o644); err != nil {
					t.Fatal(err)
				}

				const validCPUProfile = `{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":""}}],"startTime":1,"endTime":2,"samples":[1]}`
				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					// Write real regular diagnostic file qwen-profile.json AND a symlink link.log.
					if err := os.WriteFile(filepath.Join(opts.WorkDir, "qwen-profile.json"), []byte(validCPUProfile), 0o644); err != nil {
						return hud.Result{}, err
					}
					if err := os.Symlink("src/main.js", filepath.Join(opts.WorkDir, "link.log")); err != nil {
						return hud.Result{}, err
					}
					// Commit qwen-profile.json in Git to prove verifyNoSensitivePathsInGit NEVER rejects diagnostic outputs.
					for _, gargs := range [][]string{{"add", "qwen-profile.json"}, {"commit", "-q", "-m", "diag"}} {
						cmd := exec.Command("git", gargs...)
						cmd.Dir = opts.WorkDir
						if out, err := cmd.CombinedOutput(); err != nil {
							return hud.Result{}, fmt.Errorf("git %v: %v (%s)", gargs, err, string(out))
						}
					}
					now := time.Now()
					if agentFailed {
						return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now, WallS: 0.05}, errors.New("agent failed")
					}
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, execErr := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				var runDir string
				if agentFailed {
					if execErr == nil {
						t.Fatal("Execute(agentFailed) = nil, want agent error")
					}
					runs, lerr := st.List("r-rain-window")
					if lerr != nil || len(runs) != 1 {
						t.Fatalf("expected 1 published failed run, got %d (err=%v)", len(runs), lerr)
					}
					runDir = runs[0].Dir
				} else {
					if execErr != nil {
						t.Fatalf("Execute(ok) = %v, want nil", execErr)
					}
					runDir = bundle.Dir
				}

				// Diagnostic file qwen-profile.json MUST remain intact on disk (never scrubbed/deleted).
				if raw, rerr := os.ReadFile(filepath.Join(runDir, "workspace", "qwen-profile.json")); rerr != nil || string(raw) != validCPUProfile {
					t.Fatalf("qwen-profile.json missing or modified: err=%v raw=%q", rerr, string(raw))
				}

				// starter_excluded.json MUST record qwen-profile.json in diagnostic_entries (NOT path_hashes),
				// and MUST NOT record index.html (starter), link.log (symlink), or missing.log (non-existent).
				manifestRaw, merr := os.ReadFile(filepath.Join(runDir, runstore.StarterExcludedFile))
				if merr != nil {
					t.Fatalf("read starter_excluded.json: %v", merr)
				}
				hashes, diagHashes, perr := runstore.ParseStarterExcludedManifest(manifestRaw)
				if perr != nil {
					t.Fatalf("ParseStarterExcludedManifest: %v", perr)
				}
				profPathHash := runstore.HashStarterExcludedRelPath("qwen-profile.json")
				profSum := sha256.Sum256([]byte(validCPUProfile))
				profContentHash := "sha256:" + hex.EncodeToString(profSum[:])
				if hashes[profPathHash] {
					t.Fatalf("starter_excluded.json leaked qwen-profile.json into path_hashes")
				}
				if !diagHashes[profPathHash][profContentHash] {
					t.Fatalf("starter_excluded.json missing content-bound diagnostic entry for qwen-profile.json")
				}
				for _, forbidden := range []string{"index.html", "link.log", "missing.log", "src/main.js"} {
					fh := runstore.HashStarterExcludedRelPath(forbidden)
					if hashes[fh] || len(diagHashes[fh]) > 0 {
						t.Fatalf("starter_excluded.json unexpectedly contains entry for %q", forbidden)
					}
				}
			})
		}
	})

	t.Run("HIGH 2, HIGH 3, HIGH 4: Execute attribution for expose-wasm, secure-heap-min clamping, and no-inspect", func(t *testing.T) {
		cases := []struct {
			name            string
			flags           string
			settingsExpr    string
			wantLocal       bool
			wantModel       string
			wantLocality    string
			wantMetricsHits int32
		}{
			{
				name:            "H2a_no_expose_wasm_unclassified",
				flags:           "--no-expose-wasm",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "H2b_no_expose_wasm_restored_local",
				flags:           "--no-expose-wasm --expose-wasm",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "H3a_secure_heap_min_4097_clamped_local",
				flags:           "--secure-heap=4096 --secure-heap-min=4097",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "H3b_secure_heap_min_4095_unclassified",
				flags:           "--secure-heap=4096 --secure-heap-min=4095",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "H4a_no_inspect_local",
				flags:           "--no-inspect",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "H4b_inspect_0_no_inspect_local",
				flags:           "--inspect=0 --no-inspect",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "H4c_no_inspect_eq_true_unclassified",
				flags:           "--no-inspect=true",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "H4c_inspect_65536_no_inspect_unclassified",
				flags:           "--inspect=65536 --no-inspect",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Chdir(t.TempDir())
				var metricsHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/metrics" {
						metricsHits.Add(1)
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("# EOF\n"))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}))
				t.Cleanup(srv.Close)

				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				binDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				wrapper := fmt.Sprintf("#!/bin/sh\nexec %q %s /opt/qwen/cli.js \"$@\"\n", hostNode, tc.flags)
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				settingsJSON := fmt.Sprintf(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":%q}}`, tc.settingsExpr)
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(settingsJSON), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_ROUTE", srv.URL+"/v1")
				t.Setenv("D15_PAIR", "west="+srv.URL+"/v1")

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(starterDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: false,
				})
				if err != nil {
					t.Fatalf("Execute(%s) = %v, want nil", tc.name, err)
				}
				if got := metricsHits.Load(); got != tc.wantMetricsHits {
					t.Fatalf("%s /metrics hits = %d, want %d", tc.name, got, tc.wantMetricsHits)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("%s manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						tc.name, bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantLocal, tc.wantLocality)
				}
			})
		}
	})
}

func TestFix51RunnerMultilineTraceCompactWasmAndSecureHeapPersist(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher tests")
	}
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found on PATH")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	t.Run("HIGH 1 + HIGH 2: multiline wrapper and trace-event-file-pattern recorded in starter_excluded.json without scrubbing", func(t *testing.T) {
		cases := []struct {
			name    string
			wrapper string
			files   map[string]string
		}{
			{
				name:    "multiline_export_cpu_prof_and_warnings",
				wrapper: fmt.Sprintf("#!/bin/sh\nexport NO_COLOR=1\nexec %q --cpu-prof --cpu-prof-name=qwen-profile.json --redirect-warnings=warn.log /opt/qwen/cli.js \"$@\"\n", hostNode),
				files: map[string]string{
					"qwen-profile.json": `{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":""}}],"startTime":1,"endTime":2}`,
					"warn.log":          "(node:12345) Warning: test warning\n",
				},
			},
			{
				name:    "trace_event_categories_timeline_json",
				wrapper: fmt.Sprintf("#!/bin/sh\nexec %q --trace-event-categories=v8 --trace-event-file-pattern=timeline.json /opt/qwen/cli.js \"$@\"\n", hostNode),
				files: map[string]string{
					"timeline.json": `{"traceEvents":[]}`,
				},
			},
			{
				name:    "trace_events_enabled_timeline_json",
				wrapper: fmt.Sprintf("#!/bin/sh\nexec %q --trace-events-enabled --trace-event-file-pattern=timeline.json /opt/qwen/cli.js \"$@\"\n", hostNode),
				files: map[string]string{
					"timeline.json": `{"traceEvents":[]}`,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Chdir(t.TempDir())
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				binDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(tc.wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"$version":4}`), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const x = 1;\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					for rel, body := range tc.files {
						if err := os.WriteFile(filepath.Join(opts.WorkDir, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
							return hud.Result{}, err
						}
					}
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(%s) = %v, want nil", tc.name, err)
				}
				manifestRaw, err := os.ReadFile(filepath.Join(bundle.Dir, runstore.StarterExcludedFile))
				if err != nil {
					t.Fatalf("read starter_excluded.json: %v", err)
				}
				hashes, diagHashes, err := runstore.ParseStarterExcludedManifest(manifestRaw)
				if err != nil {
					t.Fatalf("ParseStarterExcludedManifest: %v", err)
				}
				for rel, wantBody := range tc.files {
					gotBody, rerr := os.ReadFile(filepath.Join(bundle.Dir, "workspace", filepath.FromSlash(rel)))
					if rerr != nil || string(gotBody) != wantBody {
						t.Fatalf("diagnostic file %q scrubbed or modified: err=%v body=%q", rel, rerr, string(gotBody))
					}
					ph := runstore.HashStarterExcludedRelPath(rel)
					sum := sha256.Sum256([]byte(wantBody))
					ch := "sha256:" + hex.EncodeToString(sum[:])
					if hashes[ph] {
						t.Fatalf("starter_excluded.json leaked diagnostic %q into path_hashes", rel)
					}
					if !diagHashes[ph][ch] {
						t.Fatalf("starter_excluded.json missing diagnostic_entries for %q", rel)
					}
				}
			})
		}
	})

	t.Run("HIGH 2c, HIGH 3, HIGH 4: Execute attribution for no-trace-events-enabled, compact V8 negation, and persisted secure-heap-min clamp", func(t *testing.T) {
		cases := []struct {
			name            string
			nodeOpts        string
			flags           string
			settingsExpr    string
			wantLocal       bool
			wantModel       string
			wantLocality    string
			wantMetricsHits int32
		}{
			{
				name:            "H2c_no_trace_events_enabled_unclassified",
				flags:           "--no-trace-events-enabled",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "H3a_compact_noexpose_wasm_unclassified",
				flags:           "--noexpose-wasm",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "H3b_compact_noexpose_wasm_restored_local",
				flags:           "--noexpose-wasm --expose-wasm",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "H3c_compact_jitless_nojitless_local",
				flags:           "--jitless --nojitless",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "H3c_node_options_noexpose_wasm_unclassified",
				nodeOpts:        "--noexpose-wasm",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "H4a_secure_heap_stage1_clamped_stage2_8192_local",
				nodeOpts:        "--secure-heap=4096 --secure-heap-min=4097",
				flags:           "--secure-heap=8192",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "H4b_secure_heap_stage1_clamped_stage2_reoverride_4097_unclassified",
				nodeOpts:        "--secure-heap=4096 --secure-heap-min=4097",
				flags:           "--secure-heap=8192 --secure-heap-min=4097",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Chdir(t.TempDir())
				var metricsHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/metrics" {
						metricsHits.Add(1)
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("# EOF\n"))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}))
				t.Cleanup(srv.Close)

				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				binDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				wrapper := fmt.Sprintf("#!/bin/sh\nexec %q %s /opt/qwen/cli.js \"$@\"\n", hostNode, tc.flags)
				if tc.flags == "" {
					wrapper = fmt.Sprintf("#!/bin/sh\nexec %q /opt/qwen/cli.js \"$@\"\n", hostNode)
				}
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				settingsJSON := fmt.Sprintf(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":%q}}`, tc.settingsExpr)
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(settingsJSON), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_ROUTE", srv.URL+"/v1")
				t.Setenv("D15_PAIR", "west="+srv.URL+"/v1")
				if tc.nodeOpts != "" {
					t.Setenv("NODE_OPTIONS", tc.nodeOpts)
				}

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(starterDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: false,
				})
				if err != nil {
					t.Fatalf("Execute(%s) = %v, want nil", tc.name, err)
				}
				if got := metricsHits.Load(); got != tc.wantMetricsHits {
					t.Fatalf("%s /metrics hits = %d, want %d", tc.name, got, tc.wantMetricsHits)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("%s manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						tc.name, bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantLocal, tc.wantLocality)
				}
			})
		}
	})
}

func TestFix52RunnerTracePatternContinuationsAndValuedTraceEventsBoundary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher tests")
	}
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found on PATH")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	t.Run("HIGH 1 + HIGH 2: rotated trace pattern and backslash-newline wrapper recorded in starter_excluded.json without scrubbing", func(t *testing.T) {
		cases := []struct {
			name        string
			wrapper     string
			files       map[string]string
			wantPresent []string
			wantAbsent  []string
			makeSymlink string
		}{
			{
				name:    "rotated_trace_log_pattern",
				wrapper: fmt.Sprintf("#!/bin/sh\nexec %q --trace-event-categories=v8 '--trace-event-file-pattern=timeline.${rotation}.log' /opt/qwen/cli.js \"$@\"\n", hostNode),
				files: map[string]string{
					"timeline.1.log": `{"traceEvents":[]}`,
					"rain.mjs":       "export const drops = 20;\n",
				},
				wantPresent: []string{"timeline.1.log"},
				wantAbsent:  []string{"rain.mjs", "timeline.2.log"},
				makeSymlink: "timeline.2.log",
			},
			{
				name:    "nested_pid_rotation_trace_pattern",
				wrapper: fmt.Sprintf("#!/bin/sh\nexec %q --trace-events-enabled '--trace-event-file-pattern=traces/t-${pid}-${rotation}.log' /opt/qwen/cli.js \"$@\"\n", hostNode),
				files: map[string]string{
					"traces/t-4321-1.log": `{"traceEvents":[]}`,
					"traces/notes.log":    "hello\n",
				},
				wantPresent: []string{"traces/t-4321-1.log"},
				wantAbsent:  []string{"traces/notes.log"},
			},
			{
				name:    "backslash_newline_cpu_prof_qwen_prof",
				wrapper: fmt.Sprintf("#!/bin/sh\nexec %q \\\n  --cpu-prof --cpu-prof-name=qwen.prof /opt/qwen/cli.js \"$@\"\n", hostNode),
				files: map[string]string{
					"qwen.prof": `{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":""}}],"startTime":1,"endTime":2}`,
				},
				wantPresent: []string{"qwen.prof"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Chdir(t.TempDir())
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				binDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(tc.wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"$version":4}`), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const x = 1;\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				extTarget := filepath.Join(t.TempDir(), "ext.log")
				if err := os.WriteFile(extTarget, []byte(`{"traceEvents":[]}`), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					for rel, body := range tc.files {
						full := filepath.Join(opts.WorkDir, filepath.FromSlash(rel))
						if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
							return hud.Result{}, err
						}
						if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
							return hud.Result{}, err
						}
					}
					if tc.makeSymlink != "" {
						if err := os.Symlink(extTarget, filepath.Join(opts.WorkDir, filepath.FromSlash(tc.makeSymlink))); err != nil {
							return hud.Result{}, err
						}
					}
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(%s) = %v, want nil", tc.name, err)
				}
				manifestRaw, err := os.ReadFile(filepath.Join(bundle.Dir, runstore.StarterExcludedFile))
				if err != nil {
					t.Fatalf("read starter_excluded.json: %v", err)
				}
				hashes, diagHashes, err := runstore.ParseStarterExcludedManifest(manifestRaw)
				if err != nil {
					t.Fatalf("ParseStarterExcludedManifest: %v", err)
				}
				for _, rel := range tc.wantPresent {
					gotBody, rerr := os.ReadFile(filepath.Join(bundle.Dir, "workspace", filepath.FromSlash(rel)))
					if rerr != nil || string(gotBody) != tc.files[rel] {
						t.Fatalf("diagnostic file %q scrubbed or modified: err=%v body=%q", rel, rerr, string(gotBody))
					}
					ph := runstore.HashStarterExcludedRelPath(rel)
					sum := sha256.Sum256([]byte(tc.files[rel]))
					ch := "sha256:" + hex.EncodeToString(sum[:])
					if hashes[ph] {
						t.Fatalf("starter_excluded.json leaked diagnostic %q into path_hashes", rel)
					}
					if !diagHashes[ph][ch] {
						t.Fatalf("starter_excluded.json missing diagnostic_entries for %q", rel)
					}
				}
				for _, rel := range tc.wantAbsent {
					ph := runstore.HashStarterExcludedRelPath(rel)
					if hashes[ph] || len(diagHashes[ph]) > 0 {
						t.Fatalf("starter_excluded.json unexpectedly contains entry for %q", rel)
					}
				}
			})
		}
	})

	t.Run("HIGH 3: Execute attribution for valued --trace-events-enabled=<val> boundary", func(t *testing.T) {
		cases := []struct {
			name            string
			flags           string
			settingsExpr    string
			wantLocal       bool
			wantModel       string
			wantLocality    string
			wantMetricsHits int32
		}{
			{
				name:            "H3a_valued_before_pattern_unclassified",
				flags:           "--trace-events-enabled=true --trace-event-file-pattern=timeline.json",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "H3b_pattern_before_valued_local",
				flags:           "--trace-event-file-pattern=timeline.json --trace-events-enabled=true",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
			{
				name:            "H3c_valued_before_no_warnings_unclassified",
				flags:           "--trace-events-enabled=true --no-warnings",
				settingsExpr:    "${D15_ROUTE}",
				wantLocal:       false,
				wantModel:       "station/weights",
				wantLocality:    "",
				wantMetricsHits: 0,
			},
			{
				name:            "H3c_bare_before_pattern_local",
				flags:           "--trace-events-enabled --trace-event-file-pattern=timeline.json",
				settingsExpr:    "${D15_PAIR=west}",
				wantLocal:       true,
				wantModel:       "local/weights",
				wantLocality:    "local",
				wantMetricsHits: 2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Chdir(t.TempDir())
				var metricsHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/metrics" {
						metricsHits.Add(1)
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("# EOF\n"))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}))
				t.Cleanup(srv.Close)

				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				binDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				wrapper := fmt.Sprintf("#!/bin/sh\nexec %q %s /opt/qwen/cli.js \"$@\"\n", hostNode, tc.flags)
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				settingsJSON := fmt.Sprintf(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":%q}}`, tc.settingsExpr)
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(settingsJSON), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_ROUTE", srv.URL+"/v1")
				t.Setenv("D15_PAIR", "west="+srv.URL+"/v1")

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(starterDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: false,
				})
				if err != nil {
					t.Fatalf("Execute(%s) = %v, want nil", tc.name, err)
				}
				if got := metricsHits.Load(); got != tc.wantMetricsHits {
					t.Fatalf("%s /metrics hits = %d, want %d", tc.name, got, tc.wantMetricsHits)
				}
				if bundle.Meta.Model != tc.wantModel || bundle.Meta.IsLocal != tc.wantLocal || bundle.Meta.EndpointLocality != tc.wantLocality {
					t.Fatalf("%s manifest = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (%q, %v, %q)",
						tc.name, bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality,
						tc.wantModel, tc.wantLocal, tc.wantLocality)
				}
			})
		}
	})
}

func TestFix53RunnerStrictDiagnosticVerificationAndCRLF(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only runner launcher test")
	}
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("host node not available")
	}
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	validV8Log := "v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\ntick,0x1,100,0,0x0,0\n"
	validTrace := `{"traceEvents":[{"pid":1,"tid":1,"ts":10,"ph":"X","cat":"v8","name":"V8.Execute"}]}`

	cases := []struct {
		name        string
		wrapper     string
		files       map[string]string
		fifoPath    string
		wantPresent []string
		wantAbsent  []string
	}{
		{
			name:    "H1_prof_custom_logfile_verifies_content",
			wrapper: fmt.Sprintf("#!/bin/sh\nexec %q --prof --logfile=qwen-profile.log /opt/qwen/cli.js \"$@\"\n", hostNode),
			files: map[string]string{
				"isolate-0x15082000-1234-qwen-profile.log": validV8Log,
				"isolate-0x15082000-9999-qwen-profile.log": `{"frame":2,"rain":0.8}`,
			},
			wantPresent: []string{"isolate-0x15082000-1234-qwen-profile.log"},
			wantAbsent:  []string{"isolate-0x15082000-9999-qwen-profile.log"},
		},
		{
			name:    "H1_prof_no_per_isolate_single_log",
			wrapper: fmt.Sprintf("#!/bin/sh\nexec %q --prof --no-logfile-per-isolate --logfile=single.log /opt/qwen/cli.js \"$@\"\n", hostNode),
			files: map[string]string{
				"single.log": validV8Log,
			},
			wantPresent: []string{"single.log"},
		},
		{
			name:    "H2_rotated_trace_excludes_only_verified_trace_never_scene_asset_or_fifo",
			wrapper: fmt.Sprintf("#!/bin/sh\nexec %q --trace-event-categories=v8 '--trace-event-file-pattern=frame.${rotation}.json' /opt/qwen/cli.js \"$@\"\n", hostNode),
			files: map[string]string{
				"frame.1.json": validTrace,
				"frame.2.json": `{"frame":2,"rain":0.8}`,
			},
			fifoPath:    "frame.3.json",
			wantPresent: []string{"frame.1.json"},
			wantAbsent:  []string{"frame.2.json", "frame.3.json"},
		},
		{
			name:    "H3_double_quoted_backslash_crlf_excludes_literal_trace_never_timeline_json",
			wrapper: fmt.Sprintf("#!/bin/sh\nexec %q --trace-event-categories=v8 --trace-event-file-pattern=\"time\\\r\nline.json\" /opt/qwen/cli.js \"$@\"\n", hostNode),
			files: map[string]string{
				"time\\\r\nline.json": validTrace,
				"timeline.json":       `{"scene":"rain","drops":20}`,
			},
			wantPresent: []string{"time\\\r\nline.json"},
			wantAbsent:  []string{"timeline.json"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			t.Chdir(t.TempDir())
			homeDir := t.TempDir()
			qHome := filepath.Join(homeDir, "qwen-home")
			sysDir := filepath.Join(homeDir, "sys")
			binDir := t.TempDir()
			for _, d := range []string{qHome, sysDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(tc.wrapper), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"$version":4}`), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

			taskDir := t.TempDir()
			starterDir := filepath.Join(taskDir, "starter")
			if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const x = 1;\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			origRunAgent := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				for rel, body := range tc.files {
					full := filepath.Join(opts.WorkDir, filepath.FromSlash(rel))
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						return hud.Result{}, err
					}
					if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
						return hud.Result{}, err
					}
				}
				if tc.fifoPath != "" {
					if err := unix.Mkfifo(filepath.Join(opts.WorkDir, filepath.FromSlash(tc.fifoPath)), 0o600); err != nil {
						return hud.Result{}, err
					}
				}
				now := time.Now()
				return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
			}
			t.Cleanup(func() { runAgent = origRunAgent })

			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := Execute(context.Background(), st, RunRequest{
				Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
				User:        "d15",
				Harness:     "qwen",
				Model:       "station/weights",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if err != nil {
				t.Fatalf("Execute(%s) = %v, want nil", tc.name, err)
			}
			manifestRaw, err := os.ReadFile(filepath.Join(bundle.Dir, runstore.StarterExcludedFile))
			if err != nil {
				t.Fatalf("read starter_excluded.json: %v", err)
			}
			hashes, diagHashes, err := runstore.ParseStarterExcludedManifest(manifestRaw)
			if err != nil {
				t.Fatalf("ParseStarterExcludedManifest: %v", err)
			}
			for _, rel := range tc.wantPresent {
				ph := runstore.HashStarterExcludedRelPath(rel)
				sum := sha256.Sum256([]byte(tc.files[rel]))
				ch := "sha256:" + hex.EncodeToString(sum[:])
				if hashes[ph] {
					t.Fatalf("starter_excluded.json leaked diagnostic %q into path_hashes", rel)
				}
				if !diagHashes[ph][ch] {
					t.Fatalf("starter_excluded.json missing diagnostic_entries for %q", rel)
				}
			}
			for _, rel := range tc.wantAbsent {
				ph := runstore.HashStarterExcludedRelPath(rel)
				if hashes[ph] || len(diagHashes[ph]) > 0 {
					t.Fatalf("starter_excluded.json unexpectedly contains entry for %q", rel)
				}
			}
		})
	}
}

func TestFix54RunnerLogICAttributionWebStorageAndContentBoundDiagnostics(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only runner launcher test")
	}
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("host node not available")
	}
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	t.Run("HIGH 2: --prof --log-ic preserves glibc locality, local/weights, and 2 metrics scrapes on ${D15_PAIR=west}", func(t *testing.T) {
		clearEnv(t)
		t.Chdir(t.TempDir())
		var metricsHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/metrics" {
				metricsHits.Add(1)
				_, _ = w.Write([]byte("vllm:prompt_tokens_total 100\nvllm:generation_tokens_total 50\n"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		binDir := t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		scriptFile := filepath.Join(homeDir, "qwen-entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		wrapper := fmt.Sprintf("#!/bin/sh\nexec %q --prof --log-ic %q \"$@\"\n", hostNode, scriptFile)
		if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
		settingsJSON := `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(settingsJSON), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		t.Setenv("OPENAI_API_KEY", "test-key")
		t.Setenv("D15_PAIR", "west="+srv.URL+"/v1")

		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const x = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var largeLogHash string
		logName := "isolate-0x15082000-4242-v8.log"
		origRunAgent := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			// Write a >32 MiB (~36 MiB) genuine V8 --prof --log-ic log.
			f, err := os.Create(filepath.Join(opts.WorkDir, logName))
			if err != nil {
				return hud.Result{}, err
			}
			h := sha256.New()
			writeChunk := func(s string) error {
				if _, err := f.WriteString(s); err != nil {
					return err
				}
				_, _ = h.Write([]byte(s))
				return nil
			}
			if err := writeChunk("v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\ntick,0x1,100,0,0x0,0\n"); err != nil {
				_ = f.Close()
				return hud.Result{}, err
			}
			icBlock := strings.Repeat("LoadIC,0x1,10,1,0x2,0,0,prop,1,1\nStoreIC,0x1,10,1,0x2,0,0,prop,1,1\nKeyedLoadIC,0x1,10,1,0x2,0,0,0,1,1\n", 1024)
			for i := 0; i < 350; i++ {
				if err := writeChunk(icBlock); err != nil {
					_ = f.Close()
					return hud.Result{}, err
				}
			}
			if err := f.Close(); err != nil {
				return hud.Result{}, err
			}
			largeLogHash = "sha256:" + hex.EncodeToString(h.Sum(nil))
			now := time.Now()
			return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
		}
		t.Cleanup(func() { runAgent = origRunAgent })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task:       tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
			User:       "d15",
			Harness:    "qwen",
			Model:      "station/weights",
			Headless:   true,
			DisableHUD: true,
			SkipPower:  true,
		})
		if err != nil {
			t.Fatalf("Execute(--prof --log-ic): %v", err)
		}
		if bundle.Meta.Model != "local/weights" || !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" {
			t.Fatalf("meta = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (local/weights, true, local)",
				bundle.Meta.Model, bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
		}
		if metricsHits.Load() != 2 {
			t.Fatalf("metricsHits = %d, want 2", metricsHits.Load())
		}
		manifestRaw, err := os.ReadFile(filepath.Join(bundle.Dir, runstore.StarterExcludedFile))
		if err != nil {
			t.Fatal(err)
		}
		pathHashes, diagHashes, err := runstore.ParseStarterExcludedManifest(manifestRaw)
		if err != nil {
			t.Fatalf("ParseStarterExcludedManifest: %v", err)
		}
		logPathHash := runstore.HashStarterExcludedRelPath(logName)
		if pathHashes[logPathHash] {
			t.Fatalf("starter_excluded.json leaked %s into path_hashes", logName)
		}
		if !diagHashes[logPathHash][largeLogHash] {
			t.Fatalf("starter_excluded.json missing >32 MiB diagnostic_entries hash for %s", logName)
		}
	})

	t.Run("HIGH 3: runner excludes only genuine Node WebStorage SQLite when --experimental-webstorage is active", func(t *testing.T) {
		pyPath, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 not available")
		}
		realLSPath := filepath.Join(t.TempDir(), "real-ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+realLSPath, "-e", `localStorage.setItem("k","v")`).CombinedOutput(); err != nil {
			t.Fatalf("node webstorage failed: %v (%s)", err, string(out))
		}
		realLSBytes, err := os.ReadFile(realLSPath)
		if err != nil {
			t.Fatal(err)
		}
		sceneDBPath := filepath.Join(t.TempDir(), "scene.sqlite")
		if out, err := exec.Command(pyPath, "-c", fmt.Sprintf(`import sqlite3; c=sqlite3.connect(%q); c.execute("CREATE TABLE keyframes(frame INT, rain REAL)"); c.execute("INSERT INTO keyframes VALUES (2, 0.8)"); c.commit(); c.close()`, sceneDBPath)).CombinedOutput(); err != nil {
			t.Fatalf("create scene sqlite failed: %v (%s)", err, string(out))
		}
		sceneDBBytes, err := os.ReadFile(sceneDBPath)
		if err != nil {
			t.Fatal(err)
		}

		subcases := []struct {
			name         string
			flags        string
			rel          string
			body         []byte
			wantRecorded bool
		}{
			{
				name:         "H3a_without_experimental_webstorage_scene_db_never_excluded",
				flags:        "--localstorage-file=rain.sqlite",
				rel:          "rain.sqlite",
				body:         sceneDBBytes,
				wantRecorded: false,
			},
			{
				name:         "H3b_with_experimental_webstorage_scene_db_fails_schema_check",
				flags:        "--experimental-webstorage --localstorage-file=rain.sqlite",
				rel:          "rain.sqlite",
				body:         sceneDBBytes,
				wantRecorded: false,
			},
			{
				name:         "H3c_with_experimental_webstorage_real_webstorage_db_recorded_in_diagnostic_entries",
				flags:        "--experimental-webstorage --localstorage-file=ls.sqlite",
				rel:          "ls.sqlite",
				body:         realLSBytes,
				wantRecorded: true,
			},
		}
		for _, sc := range subcases {
			t.Run(sc.name, func(t *testing.T) {
				clearEnv(t)
				t.Chdir(t.TempDir())
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				binDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				wrapper := fmt.Sprintf("#!/bin/sh\nexec %q %s /opt/qwen/cli.js \"$@\"\n", hostNode, sc.flags)
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"$version":4}`), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				taskDir := t.TempDir()
				starterDir := filepath.Join(taskDir, "starter")
				if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const x = 1;\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				origRunAgent := runAgent
				runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
					if err := os.WriteFile(filepath.Join(opts.WorkDir, sc.rel), sc.body, 0o644); err != nil {
						return hud.Result{}, err
					}
					now := time.Now()
					return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now, WallS: 0.05}, nil
				}
				t.Cleanup(func() { runAgent = origRunAgent })

				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Execute(context.Background(), st, RunRequest{
					Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "alpha"},
					User:        "d15",
					Harness:     "qwen",
					Model:       "station/weights",
					Headless:    true,
					DisableHUD:  true,
					SkipPower:   true,
					SkipMetrics: true,
				})
				if err != nil {
					t.Fatalf("Execute(%s): %v", sc.name, err)
				}
				manifestRaw, err := os.ReadFile(filepath.Join(bundle.Dir, runstore.StarterExcludedFile))
				if err != nil {
					t.Fatal(err)
				}
				parsedMan, err := runstore.ParseStarterExcludedManifestWithVersion(manifestRaw)
				if err != nil {
					t.Fatalf("ParseStarterExcludedManifestWithVersion: %v", err)
				}
				if parsedMan.Version != runstore.StarterExcludedManifestVersion {
					t.Fatalf("%s: manifest version = %d, want %d", sc.name, parsedMan.Version, runstore.StarterExcludedManifestVersion)
				}
				ph := runstore.HashStarterExcludedRelPath(sc.rel)
				sum := sha256.Sum256(sc.body)
				ch := "sha256:" + hex.EncodeToString(sum[:])
				if parsedMan.PathHashes[ph] {
					t.Fatalf("%s: %s leaked into path_hashes", sc.name, sc.rel)
				}
				gotRecorded := false
				gotKind := ""
				for _, de := range parsedMan.DiagnosticEntries[ph] {
					if de.ContentHash == ch {
						gotRecorded = true
						gotKind = de.Kind
					}
				}
				if gotRecorded != sc.wantRecorded {
					t.Fatalf("%s: diagnostic_entries recorded=%v, want %v", sc.name, gotRecorded, sc.wantRecorded)
				}
				if sc.wantRecorded && gotKind != "localstorage" {
					t.Fatalf("%s: diagnostic_entries kind=%q, want %q", sc.name, gotKind, "localstorage")
				}
			})
		}
	})
}

func TestFix56RunnerWebStorageWALVerification(t *testing.T) {
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	t.Run("brand-new process.exit(0) WebStorage DB+WAL is verified and recorded while keyframes-tainted WAL is rejected", func(t *testing.T) {
		// 1. Brand-new 4 KiB DB + WAL from process.exit(0) -> verified & recorded!
		brandDir := t.TempDir()
		brandDB := filepath.Join(brandDir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+brandDB, "-e", `localStorage.getItem("x"); process.exit(0)`).CombinedOutput(); err != nil {
			t.Skipf("node --experimental-webstorage unavailable: %v (%s)", err, string(out))
		}
		brandDBBytes, err := os.ReadFile(brandDB)
		if err != nil {
			t.Fatal(err)
		}
		brandRoot, err := os.OpenRoot(brandDir)
		if err != nil {
			t.Fatal(err)
		}
		defer brandRoot.Close()
		brandSt, err := brandRoot.Lstat("ls.sqlite")
		if err != nil {
			t.Fatal(err)
		}
		gotHash, valid := verifyDiagnosticLeafHashInRoot(brandRoot, "ls.sqlite", brandSt, harness.NodeDiagLocalStorage)
		wantSum := sha256.Sum256(brandDBBytes)
		wantHash := "sha256:" + hex.EncodeToString(wantSum[:])
		if !valid || gotHash != wantHash {
			t.Fatalf("verifyDiagnosticLeafHashInRoot(brand-new DB+WAL) = (%q, %v), want (%q, true)", gotHash, valid, wantHash)
		}

		// 2. Smuggled keyframes table in -wal while main DB has clean WebStorage schema -> rejected!
		taintedDir := t.TempDir()
		taintedDB := filepath.Join(taintedDir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+taintedDB, "-e", `localStorage.setItem("k","v1")`).CombinedOutput(); err != nil {
			t.Fatalf("taintedDB setup failed: %v (%s)", err, string(out))
		}
		smuggleJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('PRAGMA journal_mode=WAL; CREATE TABLE keyframes(id INTEGER);'); process.exit(0);`, taintedDB)
		if out, err := exec.Command(hostNode, "-e", smuggleJS).CombinedOutput(); err != nil {
			t.Fatalf("node:sqlite WAL smuggle failed: %v (%s)", err, string(out))
		}
		taintedRoot, err := os.OpenRoot(taintedDir)
		if err != nil {
			t.Fatal(err)
		}
		defer taintedRoot.Close()
		taintedSt, err := taintedRoot.Lstat("ls.sqlite")
		if err != nil {
			t.Fatal(err)
		}
		if h, ok := verifyDiagnosticLeafHashInRoot(taintedRoot, "ls.sqlite", taintedSt, harness.NodeDiagLocalStorage); ok {
			t.Fatalf("verifyDiagnosticLeafHashInRoot(keyframes-tainted DB+WAL) = (%q, true), want rejection", h)
		}

		// 3. FIFO at ls.sqlite-wal -> nonblocking rejection!
		fifoDir := t.TempDir()
		fifoDB := filepath.Join(fifoDir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+fifoDB, "-e", `localStorage.setItem("k","v1")`).CombinedOutput(); err != nil {
			t.Fatalf("fifoDB setup failed: %v (%s)", err, string(out))
		}
		if err := unix.Mkfifo(fifoDB+"-wal", 0o600); err != nil {
			t.Fatal(err)
		}
		fifoRoot, err := os.OpenRoot(fifoDir)
		if err != nil {
			t.Fatal(err)
		}
		defer fifoRoot.Close()
		fifoSt, err := fifoRoot.Lstat("ls.sqlite")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan bool, 1)
		go func() {
			_, ok := verifyDiagnosticLeafHashInRoot(fifoRoot, "ls.sqlite", fifoSt, harness.NodeDiagLocalStorage)
			done <- ok
		}()
		select {
		case ok := <-done:
			if ok {
				t.Fatal("verifyDiagnosticLeafHashInRoot(FIFO -wal) = true, want false")
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "verifyDiagnosticLeafHashInRoot blocked on FIFO -wal")
		}
	})
}
