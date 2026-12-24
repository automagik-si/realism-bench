package eval_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/eval"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func TestEndToEndEvalCapturesScreenshotsAndShowcaseMP4(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, dir, err := st.NewRunDir("viewer", "agy", "neon")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{
		ID:        id,
		Task:      "viewer",
		User:      "felipe",
		Harness:   "agy",
		Model:     "neon",
		StartedAt: time.Now().UTC(),
		EndedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	work := filepath.Join(dir, "workspace")
	// Minimal self-contained app with animated canvas, step mode, unit test, and lmark.json
	if err := os.WriteFile(filepath.Join(work, "index.html"), []byte(`<!doctype html>
<html><body style="margin:0;background:#101828;color:#fff;font-family:sans-serif">
<canvas id="c" width="1280" height="720" style="display:block;width:100vw;height:100vh"></canvas>
<script>
const c = document.getElementById('c');
const ctx = c.getContext('2d');
let tick = 0;
function draw() {
  tick++;
  const g = ctx.createLinearGradient(0, 0, 0, 720);
  g.addColorStop(0, '#f59e0b');
  g.addColorStop(0.5, '#1e3a8a');
  g.addColorStop(1, '#0f172a');
  ctx.fillStyle = g;
  ctx.fillRect(0, 0, 1280, 720);
  ctx.fillStyle = '#fff';
  ctx.beginPath();
  ctx.arc(200 + (tick * 6) % 800, 420 + Math.sin(tick * 0.2) * 20, 30, 0, Math.PI * 2);
  ctx.fill();
  requestAnimationFrame(draw);
}
draw();
window.lmark = {
  step(frames, input) {
    tick += frames;
    return { tick, heading: 0.2, speed: 5.5, next_buoy: 1, input };
  }
};
</script></body></html>`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(work, "lmark.json"), []byte(`{
		"install": "",
		"build": "echo build-ok",
		"test": "echo '# pass 4' && echo '# fail 0'",
		"serve": "python3 -m http.server $PORT --bind 127.0.0.1",
		"port": 0,
		"entry": "/"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rep, err := eval.Run(ctx, st, id, eval.Options{VideoSeconds: 2})
	if err != nil {
		t.Fatalf("eval.Run failed: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("expected eval PASS, got FAIL: %+v", rep)
	}
	if rep.TestsPassed != 4 || rep.TestsFailed != 0 {
		t.Fatalf("unexpected test counts: %+v", rep)
	}
	if rep.NonBlankRatio < 0.1 {
		t.Fatalf("expected non-blank pixels, got %v", rep.NonBlankRatio)
	}
	if rep.VideoFile != "showcase.mp4" {
		t.Fatalf("expected showcase.mp4 recorded, got %+v", rep)
	}
	stVid, err := os.Stat(filepath.Join(dir, "showcase.mp4"))
	if err != nil || stVid.Size() < 1024 {
		t.Fatalf("showcase.mp4 missing or empty: err=%v size=%v", err, stVid)
	}
	var files []string
	for _, pattern := range []string{"*", "*/*.png", "../.eval-*"} {
		found, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, f := range found {
			rel, _ := filepath.Rel(dir, f)
			files = append(files, rel)
		}
	}
	if want := []string{"eval.json", "meta.json", "offrail", "screenshots", "segments", "showcase.mp4", "workspace", "screenshots/desktop-1440.png", "screenshots/mobile-390.png"}; !slices.Equal(files, want) {
		t.Errorf("the run has %q, want %q", files, want)
	}
}
