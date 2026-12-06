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
}
