package cli

import (
	"bytes"
	"context"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runner"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/sandbox"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// TestShotAndCheckWorkInsideSandbox has a fake agent touch the starter scene and run both
// authoring commands, and compares the result with the same agent running unsandboxed.
func TestShotAndCheckWorkInsideSandbox(t *testing.T) {
	if testing.Short() {
		t.Skip("SKIP: installs npm packages and renders in Chrome")
	}
	if err := sandbox.Available(); err != nil {
		t.Skipf("SKIP: bubblewrap does not work on this host, shot/check in the sandbox NOT tested: %v", err)
	}
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("SKIP: npm not installed, shot/check in the sandbox NOT tested")
	}
	chrome := false
	for _, name := range []string{os.Getenv("REALISM_BENCH_CHROME"), "google-chrome", "chromium", "chromium-browser"} {
		if _, err := exec.LookPath(name); err == nil {
			chrome = true
		}
	}
	if !chrome {
		t.Skip("SKIP: Chrome not installed, shot/check in the sandbox NOT tested")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("REALISM_BENCH_HOME", "")
	t.Setenv("LMARK_HOME", "")
	t.Setenv(asCLIEnv, "1")
	store, err := runstore.Open(filepath.Join(home, ".realism-bench"))
	if err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	run := func(mode string) string {
		bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task: task, User: "tester", Harness: "custom", Sandbox: mode,
			DisableHUD: true, SkipPower: true, SkipMetrics: true,
			CustomCmd: `echo '// edited' >> src/main.js
npm ci --ignore-scripts >install.txt 2>&1 || exit
realism-bench shot --t 1 >shot.txt 2>&1
realism-bench check >check.txt 2>&1`,
		})
		if err != nil {
			t.Fatalf("Execute(sandbox=%s): %v", mode, err)
		}
		return filepath.Join(bundle.Dir, "workspace")
	}
	read := func(dir, name string) string {
		raw, _ := os.ReadFile(filepath.Join(dir, name))
		return string(raw)
	}

	control := run("off")
	if read(control, "check.txt") == "" {
		t.Skipf("SKIP: npm ci fails without a sandbox too, shot/check in the sandbox NOT tested: %s", read(control, "install.txt"))
	}
	boxed := run("on")
	for name, dir := range map[string]string{"control": control, "sandbox": boxed} {
		shots, _ := filepath.Glob(filepath.Join(dir, ".realism-bench", "shots", "*.png"))
		if len(shots) != 1 {
			t.Fatalf("%s: %d screenshots, want 1\n%s\n%s", name, len(shots), read(dir, "install.txt"), read(dir, "shot.txt"))
		}
		raw, err := os.ReadFile(shots[0])
		if err != nil {
			t.Fatal(err)
		}
		if img, err := png.Decode(bytes.NewReader(raw)); err != nil || img.Bounds().Dx() != 1280 {
			t.Errorf("%s: bad screenshot: %v", name, err)
		}
	}
	// The verdict, the probe results and the GPU in use must not depend on the sandbox.
	for _, prefix := range []string{"Overall Gate:", "Zero-Asset:", "Rail / Motion:", "Counterfactual:", "Runtime:", "Failure Reason:"} {
		want, got := reportLine(read(control, "check.txt"), prefix), reportLine(read(boxed, "check.txt"), prefix)
		if want != got {
			t.Errorf("check differs inside the sandbox:\n got %q\nwant %q", got, want)
		}
	}
	if !strings.Contains(read(boxed, "check.txt"), "http=200") {
		t.Errorf("check did not reach the running scene:\n%s", read(boxed, "check.txt"))
	}
	t.Logf("check inside the sandbox:\n%s", read(boxed, "check.txt"))
}

func reportLine(report, prefix string) string {
	for _, line := range strings.Split(report, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}
