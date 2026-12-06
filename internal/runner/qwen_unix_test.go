//go:build unix

package runner

import (
	"os"
	"path/filepath"
	"testing"
	"time"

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
