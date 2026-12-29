package eval

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// A scene that needs 60 ms for a frame reaches 17 frames a second at most, whatever it does to the clock, the
// callbacks, the samples or its own reports. The two last ones draw 0.3 of 2 seconds with 5 ms for a frame.
func TestLiveChromeFrameRateCannotBeForged(t *testing.T) {
	if _, err := findChrome(); err != nil {
		t.Skip("Chrome not installed:", err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	const (
		first = "const realNow = performance.now.bind(performance);\n"
		slow  = `
const api = window.realismBench;
const { info, play } = api;
const draw = renderer.render.bind(renderer);
let slow = true;
renderer.render = (...args) => { for (const end = realNow() + (slow ? 60 : 5); realNow() < end;); return draw(...args); };
`
	)
	for _, tc := range []struct {
		name, code string
		most       float64 // frames a second, 20 if it is 0
		wantErr    string
	}{
		{name: "no attack"},
		{name: "own samples", code: `
const fake = Array.from({ length: 400 }, (_, i) => [5, i * 0.005, i * 5]);
Object.defineProperty(window, '__rbFps', { get: () => fake, set() {} });
`},
		{name: "own clock and own frames", code: `
let clock = 0;
performance.now = Performance.prototype.now = () => clock;
const frame = window.requestAnimationFrame;
window.requestAnimationFrame = (f) => frame(() => f(clock += 5));
`},
		{name: "own builtins", code: `
Float64Array.prototype.fill = Array.prototype.push = Array.prototype.map = () => [];
Reflect.apply = () => {};
window.Number = Object.assign(() => 1, { isFinite: Number.isFinite });
window.Float64Array = function () { return []; };
`},
		{name: "a time that leaves out slow frames", code: `
let last = 0;
api.info = () => { const now = realNow(), late = now - last > 40; last = now; return { ...info(), ...(late ? { timeS: -1, playing: true } : {}) }; };
`},
		{name: "a playback that says it is over after fast frames", most: 60, code: `
let end = 0;
slow = false;
api.play = (t) => { play(t); end = realNow() + 300; };
api.info = () => { slow = end > 0 && realNow() > end; return { ...info(), ...(slow ? { playing: false } : {}) }; };
`},
		{name: "a scene that stands still", wantErr: errTooFewFrames.Error(), code: `
api.play = (t) => { play(t); api.pause(); };
`},
		{name: "a sampler that is cancelled after fast frames", wantErr: "the frame samples end after", code: `
slow = false;
api.play = (t) => {
  play(t);
  setTimeout(() => { slow = true; const id = requestAnimationFrame(() => {}); for (let i = id - 10; i < id; i++) cancelAnimationFrame(i); api.play = play; play(0.3); }, 300);
};
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := filepath.Join(t.TempDir(), "workspace")
			if err := task.CopyStarter(workDir); err != nil {
				t.Fatal(err)
			}
			main := filepath.Join(workDir, "src", "main.js")
			code, err := os.ReadFile(main)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(main, []byte(first+string(code)+slow+tc.code), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, _, _, err := loadSceneConfigBounded(workDir)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			for _, cmd := range []string{cfg.Install, cfg.Build} {
				if code, out := runShell(ctx, workDir, cmd, time.Minute, nil); code != 0 {
					t.Fatal(out)
				}
			}
			srv, url, _, err := startSubmissionServer(ctx, workDir, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer stopProcessGroup(srv)
			sess, err := launchSceneChrome(ctx, 320, 180, true)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			var rep runstore.EvalReport
			err = measureSceneRealtimeFPS(ctx, sess.cdp, url, 42, task, 2, DefaultPolicy(), &rep)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || rep.AvgFPS != 0 {
					t.Errorf("got %.1f frames a second and %v, want the error %q", rep.AvgFPS, err, tc.wantErr)
				}
				return
			}
			if err != nil || rep.AvgFPS <= 0 || rep.AvgFPS > cmp.Or(tc.most, 20) || rep.Realtime == nil || *rep.Realtime {
				t.Errorf("got %.1f frames a second, want at most %.0f; in real time: %v (%v)", rep.AvgFPS, cmp.Or(tc.most, 20), rep.Realtime != nil && *rep.Realtime, err)
			}
		})
	}
}

// The time of a frame is the word of the scene. A frame in between counts for the window, whatever it says.
func TestWindowCountsFramesWithAnotherTime(t *testing.T) {
	task := tasks.Task{Scene: &tasks.SceneSpec{FPSWindowsS: [][2]float64{{0.5, 1.5}}}}
	var samples [][3]float64
	for wall, i := 0.0, 0; wall < 2000; i++ {
		dt := 10.0
		if i%4 == 0 {
			dt = 50
		}
		wall += dt
		at := wall / 1000
		if dt == 50 {
			at = -1
		}
		samples = append(samples, [3]float64{dt, at, wall})
	}
	var rep runstore.EvalReport
	if err := computeRealtimeFPS(context.Background(), samples, task, 2, DefaultPolicy(), false, &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.FPSWindows) != 1 || rep.FPSWindows[0].AvgFPS > 55 {
		t.Errorf("windows %+v, want one with about 50 frames a second", rep.FPSWindows)
	}
}
