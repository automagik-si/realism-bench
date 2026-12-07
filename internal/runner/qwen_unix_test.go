//go:build unix

package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"automagik.si/lmark/internal/harness"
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
		preDisc, err := harness.DiscoverWorkspaceLocalQwenConfigInRoot(preRoot, preWS)
		if err != nil {
			t.Fatalf("pre-Git Discover: %v", err)
		}
		if err := initGitRepoWithHomes(preWS, preDisc.HomeRelDirs, preDisc.RelPaths); err != nil {
			t.Fatalf("initGitRepoWithHomes(pre-existing link): %v", err)
		}
		if err := scrubWorkspaceRuntimeConfigInRoot(preRoot, preDisc.RelPaths); err != nil {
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

	t.Run("Finding 3: QWEN_HOME=. preserves oauth_creds.md while scrubbing cache, temp file, and empty subscription lock dir", func(t *testing.T) {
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
			if err := os.Mkdir(filepath.Join(opts.WorkDir, "subscription_credentials.json.lock"), 0o700); err != nil {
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
		for _, gone := range []string{"oauth_creds.json", "oauth_creds.json.a1b2c3d4e5f6.tmp", "subscription_credentials.json.lock"} {
			if _, err := os.Lstat(filepath.Join(workDir, gone)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %q scrubbed under QWEN_HOME=., lstat err=%v", gone, err)
			}
		}

		// Non-empty lock directory must fail closed rather than silently leaving or blindly RemoveAlling.
		nonEmptyWS := t.TempDir()
		lockDir := filepath.Join(nonEmptyWS, "subscription_credentials.json.lock")
		if err := os.MkdirAll(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(lockDir, "unexpected.txt"), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := scrubWorkspaceRuntimeConfig(nonEmptyWS, []string{"subscription_credentials.json.lock"}); err == nil {
			t.Fatal("scrubWorkspaceRuntimeConfig on non-empty lock dir = nil error, want refusal error")
		}
		if _, err := os.Stat(filepath.Join(lockDir, "unexpected.txt")); err != nil {
			t.Fatalf("unexpected file inside non-empty lock dir was deleted: %v", err)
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
