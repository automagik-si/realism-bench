package eval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/seasons"
)

// Each scene passes the first gate. It also passes the season gate, or fails exactly one check of it.
func TestLiveChromeSeasonGate(t *testing.T) {
	const checks = "zero_asset motion determinism parity"
	for _, tc := range []struct{ name, code, fails, reason string }{
		{name: "good scene"},
		// Two published scenes also depend on the number of frames before. This one passes the first gate for
		// certain, because that never seeks to one other moment three times in a row.
		{"another picture after three other frames", `
let last = -1, others = 0;
api.seek = (t, o) => {
  others = t === last ? others + 1 : t === 2 ? others : 1; // seeks to one and the same other moment
  last = t === 2 ? -1 : t;
  renderer.toneMappingExposure = t === 2 && others >= 3 ? 1.6 : 1.05;
  return seek(t, o);
};`, "determinism", "determinism failed: t=2.00 shows another picture after one more drawn frame: max tile MAE "},
		{name: "async renderer", code: `
api.seek = async (t, o) => { await new Promise((r) => setTimeout(r, 5)); await seek(t, o); };
api.setCamera = async (...pose) => { await new Promise((r) => setTimeout(r, 5)); await setCamera(...pose); };`},
		{name: "refuses calls while it is busy", code: `
let busy = false;
const alone = (draw) => async (...args) => {
  if (busy) throw new Error('concurrent call');
  busy = true;
  try { await draw(...args); } finally { busy = false; }
};
api.seek = alone(seek);
api.setCamera = alone(setCamera);`},
		{name: "draws on the next frame", code: `
const later = (draw) => (...args) => new Promise((done, failed) => requestAnimationFrame(() => draw(...args).then(done, failed)));
api.seek = later(seek);
api.setCamera = later(setCamera);`},
		{name: "temporal antialiasing with a reset", code: `
const flat = document.createElement('canvas'), pen = flat.getContext('2d', { willReadFrequently: true }); // shows the mean of 4 frames
flat.style.cssText = 'position:fixed;inset:0;width:100%;height:100%';
document.body.append(flat);
const mean = (draw) => async (...args) => {
  const [w, h] = [canvas.width, canvas.height];
  Object.assign(flat, { width: w, height: h });
  const sum = new Float32Array(w * h * 4);
  for (const [x, y] of [[-1, -3], [3, -1], [1, 3], [-3, 1]]) {
    camera.setViewOffset(w, h, x / 16, y / 16, w, h);
    const drawn = draw(...args);
    pen.drawImage(canvas, 0, 0);
    pen.getImageData(0, 0, w, h).data.forEach((v, i) => { sum[i] += v / 4; });
    await drawn;
  }
  pen.putImageData(new ImageData(Uint8ClampedArray.from(sum), w, h), 0, 0);
  camera.clearViewOffset();
};
api.seek = mean(seek);
api.setCamera = mean(setCamera);
const copy = () => { // the loop of the scene has drawn before in the same frame
  if (api.info().playing) { pen.drawImage(canvas, 0, 0); requestAnimationFrame(copy); }
};
api.play = (from) => { play(from); requestAnimationFrame(copy); };`},
		// It draws only the last call before a frame. So a check that does not wait for each call sees nothing.
		{"feedback on the next frame", `
let wanted, done, before = 0;
const last = (draw, light) => (...args) => {
  wanted = () => { renderer.toneMappingExposure = 1.05 + before; before = light(...args); return draw(...args); };
  return done ??= new Promise((ready) => requestAnimationFrame(() => { done = undefined; ready(wanted()); }));
};
const third = railData.duration_s / 3;
api.seek = last(seek, (t) => (Math.abs(t - 2 - third) < 1e-3 ? 0.5 : 0)); // a moment that the first gate never draws
api.setCamera = last(setCamera, () => 0);`, "determinism", "determinism failed: t=2.00 shows another picture drawn twice in a row: max tile MAE "},
		{"feedback of a free view", `
let free = false;
api.setCamera = (...pose) => { free = true; return setCamera(...pose); };
api.seek = (t, o) => { renderer.toneMappingExposure = free && t === 2 ? 1.6 : 1.05; free = false; return seek(t, o); };`,
			"determinism", "determinism failed: t=2.00 shows another picture after a frame from beside the path: max tile MAE "},
		{"play hangs", `api.play = (from) => { play(from); const end = performance.now() + 4000; while (performance.now() < end); };`,
			"parity", "live playback against seek(t) could not be measured: play(): cdp Runtime.evaluate timeout"},
		{"play throws", `api.play = (from) => { play(from); throw new Error('no sound'); };`,
			"parity", "live playback against seek(t) could not be measured: play(): js exception: Error: no sound"},
		{"seek one frame further throws", `api.seek = async (t, o) => { if (Math.abs(t - 5 - 1 / 30) < 1e-4) throw new Error('no such frame'); return seek(t, o); };`,
			"motion", "motion could not be measured: one frame after t=5.00: seek(5.03): js exception: Error: no such frame"},
		{"seek one frame further hangs", `api.seek = async (t, o) => { if (Math.abs(t - 5 - 1 / 30) < 1e-4) await new Promise(() => {}); return seek(t, o); };`,
			"motion", "motion could not be measured one frame after t=5.00: seek(5.03): cdp Runtime.evaluate timeout"},
		{"path into another package", `import { customAlphabet } from '../node_modules/nanoid/non-secure/index.js'; api.letters = customAlphabet;`,
			"zero_asset", `import policy violation: src/main.js: code of the package "nanoid" is in the bundle`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, workDir := lossyScene(t, tc.code)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			gates := []int{runstore.FirstGate, runstore.SeasonGate}
			if tc.fails == "" {
				gates = gates[1:] // the season gate has every check of the first
			}
			for _, gate := range gates {
				pol := DefaultPolicy()
				pol.Gate = gate
				if strings.HasPrefix(tc.name, "seek") && strings.HasSuffix(tc.name, "hangs") {
					pol.SeekRandomTimeout = 3 * time.Second
				}
				rep, err := Check(ctx, workDir, CheckOptions{TaskID: task.ID, Width: 640, Height: 360, Policy: &pol})
				if err != nil {
					t.Fatal(err)
				}
				if rep.GateVersion != gate {
					t.Errorf("the report names gate %d, want %d", rep.GateVersion, gate)
				}
				if gate == runstore.FirstGate || tc.fails == "" {
					if !rep.Passed {
						t.Errorf("gate %d: failed: %s", gate, rep.FailureReason)
					}
					continue
				}
				if rep.Passed || !strings.HasPrefix(rep.FailureReason, tc.reason) {
					t.Errorf("gate %d: passed=%v reason=%q, want %q", gate, rep.Passed, rep.FailureReason, tc.reason)
				}
				for i, ok := range []*bool{rep.ZeroAssetOK, rep.MotionOK, rep.DeterminismOK, rep.ParityOK, rep.RailOK, rep.OffRailOK, rep.CounterfactualOK, rep.ReloadOK, rep.SeedSensitiveOK} {
					name := append(strings.Fields(checks), "rail", "offrail", "counterfactual", "reload", "seed")[i]
					ended := strings.Contains(tc.name, "hangs") && ok == nil // a timeout ends the checks
					if !ended && (ok == nil || *ok == (name == tc.fails)) {
						t.Errorf("gate %d: wrong result of %s", gate, name)
					}
				}
			}
		})
	}
}

// The start of a run decides its gate, whenever it is evaluated. Without an opening nothing changes.
func TestRunKeepsTheGateOfItsStart(t *testing.T) {
	old := seasons.Current
	t.Cleanup(func() { seasons.Current = old })
	opens := time.Now().Add(-time.Hour).UTC()
	for _, tc := range []struct {
		name, suite string
		open        bool
		start       time.Time
		gate        int
	}{
		{"no opening", "2.0", false, opens.Add(time.Minute), runstore.FirstGate},
		{"started before it", "2.0", true, opens.Add(-time.Second), runstore.FirstGate},
		{"started at it", "2.0", true, opens, runstore.SeasonGate},
		{"no start time", "2.0", true, time.Time{}, runstore.FirstGate},
		{"suite 1.0", "1.0", true, opens.Add(time.Minute), runstore.FirstGate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seasons.Current.OpensAt = nil
			if tc.open {
				seasons.Current.OpensAt = &opens
			}
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id := "r-rain-window/20261223-000000_h_m"
			dir := filepath.Join(st.Root, "runs", filepath.FromSlash(id))
			if err := os.MkdirAll(filepath.Join(dir, "workspace"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: "r-rain-window", SuiteVersion: tc.suite, StartedAt: tc.start, User: "u", Harness: "h", Model: "m"}); err != nil {
				t.Fatal(err)
			}
			// The settings file is broken, so the evaluation ends at once.
			if err := os.WriteFile(filepath.Join(dir, "workspace", "realism.json"), []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
			rep, err := Run(context.Background(), st, id, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if rep.GateVersion != tc.gate {
				t.Errorf("gate %d, want %d (%s)", rep.GateVersion, tc.gate, rep.FailureReason)
			}
		})
	}
}
