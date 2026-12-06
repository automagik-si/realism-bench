package cli

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestActiveRunBlockedCommand(t *testing.T) {
	activeEnvs := map[string]map[string]string{
		"REALISM_BENCH_ACTIVE_RUN": {"REALISM_BENCH_ACTIVE_RUN": "1"},
		"REALISM_BENCH_RUN_ID":     {"REALISM_BENCH_RUN_ID": "r-rain-window/20261205-120000_claude_x"},
		"LMARK_RUN_ID":             {"LMARK_RUN_ID": "r-rain-window/20261205-120000_claude_x"},
	}
	blocked := []string{"judge", "submit", "run", "eval", "serve", "view", "list", "ls", "login", "config", "frobnicate"}
	allowed := []string{"shot", "check", "-h", "--help", "help", "-v", "--version", "version"}

	for envName, env := range activeEnvs {
		getenv := envFrom(env)
		for _, cmd := range blocked {
			name, ok := activeRunBlockedCommand([]string{"realism-bench", cmd, "some-run"}, getenv)
			if !ok || !strings.Contains(name, cmd) {
				t.Errorf("%s: %q not blocked (name=%q ok=%v)", envName, cmd, name, ok)
			}
		}
		if name, ok := activeRunBlockedCommand([]string{"realism-bench"}, getenv); !ok || !strings.Contains(name, "wizard") {
			t.Errorf("%s: wizard not blocked (name=%q ok=%v)", envName, name, ok)
		}
		for _, cmd := range allowed {
			if name, ok := activeRunBlockedCommand([]string{"realism-bench", cmd}, getenv); ok {
				t.Errorf("%s: %q blocked as %q, want allowed", envName, cmd, name)
			}
		}
	}
}

func TestActiveRunBlockedCommandInactiveEnv(t *testing.T) {
	for _, env := range []map[string]string{
		{},
		{"REALISM_BENCH_ACTIVE_RUN": "  ", "REALISM_BENCH_RUN_ID": "", "LMARK_RUN_ID": "\t"},
	} {
		getenv := envFrom(env)
		for _, cmd := range []string{"judge", "run", "eval", "submit", "serve", "view", "list", "shot", "check"} {
			if name, ok := activeRunBlockedCommand([]string{"lmark", cmd}, getenv); ok {
				t.Errorf("env %v: %q blocked as %q outside an active run", env, cmd, name)
			}
		}
		if _, ok := activeRunBlockedCommand([]string{"lmark"}, getenv); ok {
			t.Errorf("env %v: wizard blocked outside an active run", env)
		}
	}
}

func TestCmdJudgeNonInteractiveRequiresHarness(t *testing.T) {
	orig := stdinIsTTY
	stdinIsTTY = func() bool { return false }
	defer func() { stdinIsTTY = orig }()
	t.Setenv("HOME", t.TempDir())

	done := make(chan error, 1)
	go func() { done <- cmdJudge(context.Background(), []string{"some-run"}) }()
	select {
	case err := <-done:
		if err == nil || err.Error() != "judge requires --harness <name> (or --cmd) in non-interactive mode" {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cmdJudge blocked without a TTY")
	}
}

func TestStdinIsTTYFalseForPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	orig := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = orig }()
	if stdinIsTTY() {
		t.Fatal("a pipe on stdin reported as a TTY")
	}
}

// TestStdinIsTTYFalseForDevNull checks that a character device that is not a terminal
// (/dev/null) is not taken for one, and that cmdJudge then refuses at once instead of reaching
// the run lookup or the interactive harness picker.
func TestStdinIsTTYFalseForDevNull(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Skipf("no %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	orig := os.Stdin
	os.Stdin = devNull
	defer func() { os.Stdin = orig }()
	if stdinIsTTY() {
		t.Fatalf("%s on stdin reported as a TTY", os.DevNull)
	}
	t.Setenv("HOME", t.TempDir())
	done := make(chan error, 1)
	go func() { done <- cmdJudge(context.Background(), nil) }()
	select {
	case err := <-done:
		if err == nil || err.Error() != "judge requires --harness <name> (or --cmd) in non-interactive mode" {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cmdJudge blocked with /dev/null on stdin")
	}
}

func TestResolveJudgeRequestHeadlessNonTTY(t *testing.T) {
	pick := func(context.Context) (string, error) {
		t.Fatal("interactive picker called for --headless")
		return "", nil
	}
	// --headless never implies --yolo: omitted and --yolo=false both parse to Yolo false.
	for _, tc := range []struct {
		name string
		yolo bool
	}{
		{"--headless", false},
		{"--headless --yolo=false", false},
		{"--headless --yolo", true},
	} {
		req, err := resolveJudgeRequest(context.Background(), "run-1", judgeFlags{Headless: true, Yolo: tc.yolo}, false, pick)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if req.RunID != "run-1" || req.JudgeHarness != "agy" || req.JudgeModel != "gemini-4-neon-medium" ||
			req.Effort != "medium" || !req.Headless || req.Yolo != tc.yolo {
			t.Fatalf("%s: req = %+v, want Yolo %v", tc.name, req, tc.yolo)
		}
	}

	req, err := resolveJudgeRequest(context.Background(), "run-1", judgeFlags{Headless: true, Harness: "claude"}, false, pick)
	if err != nil {
		t.Fatal(err)
	}
	if req.JudgeHarness != "claude" || req.JudgeModel != "" || req.Effort != "" || !req.Headless {
		t.Fatalf("explicit harness req = %+v", req)
	}
}

func TestResolveJudgeRequestBareNonTTY(t *testing.T) {
	pick := func(context.Context) (string, error) {
		t.Fatal("interactive picker called without a TTY")
		return "", nil
	}
	_, err := resolveJudgeRequest(context.Background(), "run-1", judgeFlags{}, false, pick)
	if !errors.Is(err, errJudgeNonInteractive) || err.Error() != "judge requires --harness <name> (or --cmd) in non-interactive mode" {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveJudgeRequestInteractivePick(t *testing.T) {
	req, err := resolveJudgeRequest(context.Background(), "run-1", judgeFlags{}, true,
		func(context.Context) (string, error) { return "agy", nil })
	if err != nil {
		t.Fatal(err)
	}
	if req.JudgeHarness != "agy" || req.JudgeModel != "gemini-4-neon-medium" || req.Effort != "medium" || req.Headless || req.Yolo {
		t.Fatalf("req = %+v", req)
	}
}
