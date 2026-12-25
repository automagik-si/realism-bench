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
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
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
				if strings.Contains(tc.script, "pid") {
					sleeper(t, dir)
				}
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

// Without a way to see an exit before the command is collected, nobody may signal the group once the wait for
// the command has begun. So the program in the background stays. It must not hold us up, and the command itself
// is still ended.
func TestRunShellWithoutWaitExit(t *testing.T) {
	old := watchExit
	t.Cleanup(func() { watchExit = old })
	watchExit = func(*exec.Cmd) error { return errors.ErrUnsupported }
	for _, tc := range []struct {
		name, script string
		code         int
		out          string
	}{
		{"command ends", background + "echo ok", 0, "ok\n"},
		{"command ends with an error", background + "echo no; exit 3", 3, "no\n"},
		{"too slow", background + "echo slow; wait", -1, "slow\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			start := time.Now()
			code, out := runShell(t.Context(), dir, tc.script, 2*time.Second, nil)
			took := time.Since(start)
			pid := sleeper(t, dir)
			if code != tc.code || out != tc.out {
				t.Errorf("got %d %q, want %d %q", code, out, tc.code, tc.out)
			}
			// 2 s are the time limit, and 1 s is for the output, which stays open. A wait for the group takes 5 s more.
			if took > 7*time.Second {
				t.Errorf("it took %v", took)
			}
			if !running(pid) {
				t.Error("somebody signalled the group")
			}
		})
	}
}

// The group is killed while the wait for the exit fails. The helper then counts until this test has collected it, like
// one that is still ending. See TestRunShellWithoutWaitExit for a group that nobody killed.
func TestCollectWaitsForAKilledGroup(t *testing.T) {
	var group processGroup
	old := watchExit
	t.Cleanup(func() { watchExit = old })
	watchExit = func(*exec.Cmd) error {
		if err := group.killGroup(); err != nil {
			t.Error(err)
		}
		return errors.ErrUnsupported
	}
	group.lead(exec.Command("sleep", "1000"))
	if err := group.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	helper := exec.Command("sleep", "1000")
	helper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group.cmd.Process.Pid}
	if err := helper.Start(); err != nil {
		_ = group.killGroup()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		group.awaitExit()
		_ = group.collect()
	}()
	select {
	case <-done:
		t.Error("the helper is not gone yet")
	case <-time.After(time.Second):
	}
	_ = helper.Wait()
	<-done
}

// On Windows, closing the output can wait as long as a program has it open. That must not hold us up.
func TestRunShellDoesNotWaitForTheClose(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("needs setsid")
	}
	old := closeOutput
	t.Cleanup(func() { closeOutput = old })
	ended := make(chan struct{})
	defer close(ended)
	closeOutput = func(f *os.File) error {
		<-ended
		return old(f)
	}
	dir, done := t.TempDir(), make(chan struct{})
	go func() {
		defer close(done)
		script := strings.Replace(background, "sh -c", "setsid sh -c", 1) + "echo ok"
		if code, out := runShell(t.Context(), dir, script, 2*time.Second, nil); code != 0 || out != "ok\n" {
			t.Errorf("got %d %q", code, out)
		}
	}()
	select {
	case <-done:
	case <-hangtest.TimedOut():
		sleeper(t, dir)
		hangtest.Fatalf(t, "it waits for ever")
	}
	sleeper(t, dir)
}

// Without a read in progress, the close cannot wait for anybody.
func TestRunShellClosesTheOutput(t *testing.T) {
	old := closeOutput
	t.Cleanup(func() { closeOutput = old })
	dir := t.TempDir()
	for _, tc := range []struct {
		name, dir string
		code      int
	}{
		{"command ends", dir, 0},
		{"command does not start", filepath.Join(dir, "missing"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var closed atomic.Bool
			closeOutput = func(f *os.File) error {
				time.Sleep(200 * time.Millisecond)
				defer closed.Store(true)
				return old(f)
			}
			if code, out := runShell(t.Context(), tc.dir, "echo ok", time.Minute, nil); code != tc.code {
				t.Errorf("got %d %q, want %d", code, out, tc.code)
			}
			if !closed.Load() {
				t.Error("the output is still open")
			}
		})
	}
}

func TestRunShellWithoutTimeDoesNotStart(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		timeout time.Duration
		want    string
	}{
		{"cancelled", ended, time.Minute, "not started: context canceled"},
		{"no time", t.Context(), 0, "not started: context deadline exceeded"},
		{"less than no time", t.Context(), -time.Millisecond, "not started: context deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for range 20 {
				if code, out := runShell(tc.ctx, dir, "echo ok > ran", tc.timeout, nil); code != -1 || out != tc.want {
					t.Fatalf("got %d %q, want -1 %q", code, out, tc.want)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
				t.Error("the command ran")
			}
		})
	}
}

// Our own time limit keeps the exit code (see "output kept open"), but a caller that gives up gets no success.
func TestRunShellStoppedDuringTheWait(t *testing.T) {
	old := watchExit
	t.Cleanup(func() { watchExit = old })
	for _, tc := range []struct {
		script string
		code   int
		out    string
	}{
		{"echo ok", -1, "ok\n\ncontext canceled"},
		{"echo no; exit 3", 3, "no\n"},
	} {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		watchExit = func(cmd *exec.Cmd) error {
			err := old(cmd)
			time.AfterFunc(200*time.Millisecond, cancel) // the command has ended
			return err
		}
		if code, out := runShell(ctx, dir, background+tc.script, time.Minute, nil); code != tc.code || out != tc.out {
			t.Errorf("%s: got %d %q, want %d %q", tc.script, code, out, tc.code, tc.out)
		}
		if running(sleeper(t, dir)) {
			t.Errorf("%s: the program in the background still runs", tc.script)
		}
	}
}

// The first build ends with 0 just when the time is up.
func TestNoTimeForTheSecondBuild(t *testing.T) {
	oldTimeout, oldWatch := buildTimeout, watchExit
	t.Cleanup(func() { buildTimeout, watchExit = oldTimeout, oldWatch })
	buildTimeout = 2 * time.Second
	watchExit = func(cmd *exec.Cmd) error {
		err := oldWatch(cmd)
		time.Sleep(2 * time.Second)
		return err
	}
	pol := DefaultPolicy()
	pol.Gate = runstore.SeasonGate
	built, err := buildScene(t.Context(), t.TempDir(), app.Config{Build: "mkdir dist && echo x > dist/index.html"}, pol)
	if err != nil {
		t.Fatal(err)
	}
	if built.code != -1 || built.out != "not started: context deadline exceeded" || built.record != nil {
		t.Errorf("got %+v", built)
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
