// Package hud wraps any interactive agent CLI in a PTY with a live telemetry status bar.
package hud

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/scenefile"
	"github.com/creack/pty"
	"github.com/muesli/cancelreader"
	"golang.org/x/term"
)

type Options struct {
	WorkDir    string
	Task       string
	User       string
	Harness    string
	Model      string
	Effort     string
	RunID      string
	Env        []string
	BaseEnv    []string // environment Env is laid over; nil means this process's environment
	DisableHUD bool
}

type Result struct {
	ExitCode  int
	StartedAt time.Time
	EndedAt   time.Time
	WallS     float64
}

// Run launches argv inside a PTY wrapped by a live top/bottom telemetry frame when
// attached to an interactive terminal, or directly with inherited stdio otherwise.
func Run(ctx context.Context, argv []string, opts Options) (Result, error) {
	started := time.Now()
	if len(argv) == 0 {
		return Result{StartedAt: started, EndedAt: started}, nil
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = opts.WorkDir
	base := opts.BaseEnv
	if base == nil {
		base = os.Environ()
	}
	cmd.Env = mergeEnv(base, opts.Env)

	isTTY := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	if !isTTY || opts.DisableHUD {
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err := cmd.Run()
		ended := time.Now()
		return Result{
			ExitCode:  exitCodeOf(err),
			StartedAt: started,
			EndedAt:   ended,
			WallS:     ended.Sub(started).Seconds(),
		}, unwrapExitErr(err)
	}

	return runWithPTYHUD(ctx, cmd, opts, started)
}

func runWithPTYHUD(ctx context.Context, cmd *exec.Cmd, opts Options, started time.Time) (Result, error) {
	cols, rows, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || cols < 40 || rows < 8 {
		cols, rows = 100, 30
	}
	innerRows := rows - 2
	if innerRows < 4 {
		innerRows = 4
	}

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Rows: uint16(innerRows),
		Cols: uint16(cols),
	})
	if err != nil {
		return Result{}, fmt.Errorf("start pty: %w", err)
	}
	defer ptmx.Close()

	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return Result{}, fmt.Errorf("raw terminal: %w", err)
	}
	defer func() {
		_ = term.Restore(int(os.Stdin.Fd()), oldState)
		// Exit alternate screen, disable mouse/paste/focus tracking, reset scroll region & cursor
		fmt.Fprint(os.Stdout, "\x1b[?1049l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?2004l\x1b[?1004l\x1b[r\x1b[?25h\x1b[0m\r\n")
	}()

	var outMu sync.Mutex
	curCols, curRows := cols, rows

	setupRegion := func(c, r int) {
		outMu.Lock()
		defer outMu.Unlock()
		curCols, curRows = c, r
		// Clear screen, lock scroll region to rows 2..(r-1), position cursor at row 2 col 1
		fmt.Fprintf(os.Stdout, "\x1b[2J\x1b[2;%dr\x1b[2;1H", r-1)
	}

	drawBars := func(files, loc int, gpuStat string) {
		outMu.Lock()
		defer outMu.Unlock()
		elapsed := formatDuration(time.Since(started))
		modelLabel := opts.Model
		if modelLabel == "" {
			modelLabel = "default"
		}
		if opts.Effort != "" {
			modelLabel += " (" + opts.Effort + ")"
		}
		topLeft := fmt.Sprintf(" realism-bench  |  %s  |  %s · %s · %s", opts.Task, opts.User, opts.Harness, modelLabel)
		topRight := fmt.Sprintf("elapsed %s ", elapsed)
		topBar := padBar(topLeft, topRight, curCols)

		botLeft := fmt.Sprintf(" cwd: %s  |  files: %d  |  LOC: %d", shortPath(opts.WorkDir), files, loc)
		botRight := gpuStat + "  [exit agent to auto-eval] "
		botBar := padBar(botLeft, botRight, curCols)

		// Save cursor -> draw row 1 -> draw bottom row -> restore cursor
		fmt.Fprintf(os.Stdout, "\x1b7\x1b[1;1H\x1b[1;30;46m%s\x1b[0m\x1b[%d;1H\x1b[30;47m%s\x1b[0m\x1b8",
			topBar, curRows, botBar)
	}

	setupRegion(cols, rows)
	drawBars(0, 0, "")

	// Handle terminal resize (SIGWINCH)
	winch := make(chan os.Signal, 2)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	go func() {
		for range winch {
			if c, r, err := term.GetSize(int(os.Stdout.Fd())); err == nil && c >= 40 && r >= 8 {
				outMu.Lock()
				curCols, curRows = c, r
				fmt.Fprintf(os.Stdout, "\x1b[2;%dr", r-1)
				outMu.Unlock()
				_ = pty.Setsize(ptmx, &pty.Winsize{Rows: uint16(r - 2), Cols: uint16(c)})
			}
		}
	}()

	// Periodic telemetry refresher (1s clock, workspace stats every 3s)
	stopHUD := make(chan struct{})
	go func() {
		tick := time.NewTicker(1 * time.Second)
		defer tick.Stop()
		var files, loc int
		var gpuStat string
		n := 0
		for {
			select {
			case <-stopHUD:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				if n%3 == 0 {
					files, loc = quickWorkspaceStats(opts.WorkDir)
					gpuStat = quickGPUStat()
				}
				n++
				drawBars(files, loc, gpuStat)
			}
		}
	}()

	// Pump stdin -> PTY via cancelreader so we cleanly stop reading stdin before huh/Bubbletea resumes!
	stdinDone := make(chan struct{})
	cr, crErr := cancelreader.NewReader(os.Stdin)
	go func() {
		defer close(stdinDone)
		if crErr == nil {
			_, _ = io.Copy(ptmx, cr)
		} else {
			_, _ = io.Copy(ptmx, os.Stdin)
		}
	}()

	// Pump PTY -> stdout (synchronized with HUD draws)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := ptmx.Read(buf)
		if n > 0 {
			outMu.Lock()
			_, _ = os.Stdout.Write(buf[:n])
			outMu.Unlock()
		}
		if rerr != nil {
			break
		}
	}

	close(stopHUD)
	if crErr == nil {
		cr.Cancel()
		<-stdinDone
		_ = cr.Close()
	}
	err = cmd.Wait()
	ended := time.Now()
	return Result{
		ExitCode:  exitCodeOf(err),
		StartedAt: started,
		EndedAt:   ended,
		WallS:     ended.Sub(started).Seconds(),
	}, unwrapExitErr(err)
}

func padBar(left, right string, width int) string {
	if width <= 0 {
		return left
	}
	lr := []rune(left)
	rr := []rune(right)
	if len(lr)+len(rr) >= width {
		if len(rr) >= width-4 {
			if len(lr) > width {
				return string(lr[:width])
			}
			return string(lr) + strings.Repeat(" ", width-len(lr))
		}
		avail := width - len(rr) - 1
		if avail < 0 {
			avail = 0
		}
		if len(lr) > avail {
			lr = lr[:avail]
		}
		return string(lr) + " " + string(rr)
	}
	return string(lr) + strings.Repeat(" ", width-len(lr)-len(rr)) + string(rr)
}

func shortPath(p string) string {
	home, _ := os.UserHomeDir()
	if home != "" && strings.HasPrefix(p, home) {
		p = "~" + strings.TrimPrefix(p, home)
	}
	if len(p) > 42 {
		return "…" + p[len(p)-41:]
	}
	return p
}

func formatDuration(d time.Duration) string {
	s := int(d.Seconds())
	h := s / 3600
	m := (s % 3600) / 60
	sec := s % 60
	if h > 0 {
		return fmt.Sprintf("%02d:%02d:%02d", h, m, sec)
	}
	return fmt.Sprintf("%02d:%02d", m, sec)
}

var sourceExts = map[string]bool{
	".js": true, ".mjs": true, ".ts": true, ".tsx": true, ".jsx": true,
	".wgsl": true, ".glsl": true, ".css": true, ".html": true, ".go": true, ".py": true, ".rs": true,
}

func quickWorkspaceStats(root string) (files int, loc int) {
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "dist" || name == "build" || name == "fixtures" {
				return filepath.SkipDir
			}
			return nil
		}
		if !sourceExts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		files++
		if raw, err := scenefile.Read(path, scenefile.MaxBytes); err == nil {
			for _, b := range raw {
				if b == '\n' {
					loc++
				}
			}
		}
		return nil
	})
	return files, loc
}

func quickGPUStat() string {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=utilization.gpu,power.draw", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return ""
	}
	var parts []string
	for i, ln := range lines {
		f := strings.Split(ln, ",")
		if len(f) >= 2 {
			parts = append(parts, fmt.Sprintf("GPU%d:%s%%/%sW", i, strings.TrimSpace(f[0]), strings.TrimSpace(f[1])))
		}
	}
	return strings.Join(parts, " ")
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if ok := errorsAs(err, &ee); ok {
		return ee.ExitCode()
	}
	return 1
}

func unwrapExitErr(err error) error {
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errorsAs(err, &ee) {
		return nil
	}
	return err
}

func errorsAs(err error, target **exec.ExitError) bool {
	if err == nil {
		return false
	}
	if ee, ok := err.(*exec.ExitError); ok {
		*target = ee
		return true
	}
	return false
}

// mergeEnv overlays key=value overrides onto base without creating duplicate keys.
func mergeEnv(base, overrides []string) []string {
	if len(overrides) == 0 {
		return base
	}
	overKeys := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overKeys[k] = true
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok && overKeys[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, overrides...)
}
