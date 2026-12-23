//go:build unix

package eval

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
)

// background starts a program that writes its ID to a file and then sleeps with the output still open.
const background = `sh -c 'echo $$ > pid; exec sleep 1000' & while [ ! -s pid ]; do sleep 0.01; done; `

// sleeper gives the program of background, and ends it after the test in any case.
func sleeper(t *testing.T, dir string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("%q: %v", raw, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func running(pid int) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return false
		}
	}
	return true
}

func TestRunShellDoesNotWaitForEver(t *testing.T) {
	const short, long = 2 * time.Second, 10 * time.Minute // long is never reached
	const stopped = ": stopped; "                         // marks the case that ends after a second
	for _, tc := range []struct {
		name, script string
		timeout      time.Duration
		code         int
		out          string
		left         bool // the program in the background is out of our reach
	}{
		{"nothing left", "echo ok", long, 0, "ok\n", false},
		{"nothing left, with an error", "echo no; exit 3", long, 3, "no\n", false},
		{"output kept open", background + "echo ok", short, 0, "ok\n", false},
		{"output kept open, with an error", background + "echo no; exit 3", short, 3, "no\n", false},
		{"output closed", strings.Replace(background, "' &", "' > /dev/null 2>&1 &", 1) + "echo ok", long, 0, "ok\n", false},
		{"too slow", background + "echo slow; wait", short, -1, "slow\n", false},
		{"stopped from outside", stopped + background + "wait", long, -1, "", false},
		{"work that ends in time", "(sleep 1; echo late) & echo ok", long, 0, "ok\nlate\n", false},
		{"outside of the group", strings.Replace(background, "sh -c", "setsid sh -c", 1) + "echo ok", short, 0, "ok\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath("setsid"); tc.left && err != nil {
				t.Skip("needs setsid")
			}
			dir, ctx := t.TempDir(), t.Context()
			if strings.HasPrefix(tc.script, stopped) {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if code, out := runShell(ctx, dir, tc.script, tc.timeout, nil); code != tc.code || out != tc.out {
					t.Errorf("got %d %q, want %d %q", code, out, tc.code, tc.out)
				}
			}()
			select {
			case <-done:
			case <-hangtest.TimedOut():
				sleeper(t, dir)
				hangtest.Fatalf(t, "it waits for ever")
			}
			if strings.Contains(tc.script, "pid") {
				if pid := sleeper(t, dir); !tc.left && running(pid) {
					t.Error("the program in the background still runs")
				}
			}
		})
	}
}

func TestStoppedServerDoesNotWaitForEver(t *testing.T) {
	for _, name := range []string{"setsid", "node"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip("needs " + name)
		}
	}
	dir := t.TempDir()
	serve := strings.Replace(background, "sh -c", "setsid sh -c", 1) +
		`exec node -e "require('http').createServer((q, s) => s.end('ok')).listen(process.env.PORT, '127.0.0.1')"`
	cmd, _, _, err := startSubmissionServer(t.Context(), dir, app.Config{Serve: serve})
	if err != nil {
		t.Fatal(err)
	}
	sleeper(t, dir)
	done := make(chan struct{})
	go func() {
		defer close(done)
		stopProcessGroupWithGrace(cmd, 0)
	}()
	select {
	case <-done:
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "it waits for ever")
	}
}
