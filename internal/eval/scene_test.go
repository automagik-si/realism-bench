package eval

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

func TestTileCompareCatchesLocalizedDiff(t *testing.T) {
	a := image.NewNRGBA(image.Rect(0, 0, 400, 400))
	b := image.NewNRGBA(image.Rect(0, 0, 400, 400))
	// Identical except one 20x20 patch differs by 60/255 (~0.25% of image -> global mean < 0.2, but 1 tile MAE = 15!)
	for y := 0; y < 20; y++ {
		for x := 0; x < 20; x++ {
			b.SetNRGBA(x, y, color.NRGBA{R: 60, G: 60, B: 60, A: 255})
		}
	}
	diff := CompareTiles(a, b, 40)
	if diff.MeanMAE >= 1.0 {
		t.Fatalf("expected global mean MAE < 1.0, got %.3f", diff.MeanMAE)
	}
	if diff.MaxTileMAE < 14.0 {
		t.Fatalf("expected localized 40x40 tile MAE >= 14.0 to catch small glitch, got %.3f", diff.MaxTileMAE)
	}
}

func TestRailSampleAndOffRailPoses(t *testing.T) {
	task, err := tasks.Load("last-call")
	if err != nil {
		t.Fatalf("load last-call: %v", err)
	}
	rail, err := ParseRail(task.RailBytes)
	if err != nil {
		t.Fatalf("parse rail: %v", err)
	}
	s := SampleRail(rail, 20.0)
	ok, reason := CompareCameraPose(s.Pos, s.Target, s.VFovDeg, s, DefaultPolicy())
	if !ok {
		t.Fatalf("expected exact rail match, got %s", reason)
	}
	poses := ComputeOffRailPoses(s.Pos, s.Target, s.VFovDeg)
	if len(poses) != 4 {
		t.Fatalf("expected 4 off-rail poses, got %d", len(poses))
	}
}

func TestAuditSceneCatchesCheats(t *testing.T) {
	pol := DefaultPolicy()
	makeWorkspace := func(t *testing.T) string {
		dir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(dir, "src"), 0o755)
		_ = os.MkdirAll(filepath.Join(dir, "dist"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{
  "name": "test-scene",
  "dependencies": { "three": "0.187.0" },
  "devDependencies": { "vite": "8.4.1" }
}`), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "src", "main.js"), []byte(`import * as THREE from 'three'; console.log(THREE.REVISION);`), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "dist", "index.html"), []byte(`<!doctype html><script type="module" src="/app.js"></script>`), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "dist", "app.js"), []byte(`console.log("ok");`), 0o644)
		return dir
	}

	// 1. Clean workspace passes
	clean := makeWorkspace(t)
	res := AuditScene(clean, pol)
	if !res.ZeroAssetOK {
		t.Fatalf("expected clean workspace to pass, got deps=%v imports=%v assets=%v", res.DepViolations, res.ImportViolations, res.ZeroAssetViolations)
	}

	// 2. Banned SMAAPass addon rejected
	smaa := makeWorkspace(t)
	_ = os.WriteFile(filepath.Join(smaa, "src", "main.js"), []byte(`import { SMAAPass } from 'three/addons/postprocessing/SMAAPass.js';`), 0o644)
	if r := AuditScene(smaa, pol); r.ZeroAssetOK || len(r.ImportViolations) == 0 {
		t.Fatalf("expected SMAAPass import violation, got %+v", r)
	}

	// 3. Banned Water addon rejected
	water := makeWorkspace(t)
	_ = os.WriteFile(filepath.Join(water, "src", "main.js"), []byte(`import { Water } from 'three/addons/objects/Water.js';`), 0o644)
	if r := AuditScene(water, pol); r.ZeroAssetOK || len(r.ImportViolations) == 0 {
		t.Fatalf("expected Water addon import violation, got %+v", r)
	}

	// 4. Disallowed npm dependency rejected
	badDep := makeWorkspace(t)
	_ = os.WriteFile(filepath.Join(badDep, "package.json"), []byte(`{"dependencies":{"three":"0.187.0","@pmndrs/assets":"1.0.0"}}`), 0o644)
	if r := AuditScene(badDep, pol); r.ZeroAssetOK || len(r.DepViolations) == 0 {
		t.Fatalf("expected dependency violation, got %+v", r)
	}

	// 5. High-entropy opaque literal > 2048 B rejected
	opaque := makeWorkspace(t)
	rnd := make([]byte, 2200)
	_, _ = rand.Read(rnd)
	b64 := base64.StdEncoding.EncodeToString(rnd)
	_ = os.WriteFile(filepath.Join(opaque, "src", "main.js"), []byte(fmt.Sprintf(`const blob = "%s";`, b64)), 0o644)
	if r := AuditScene(opaque, pol); r.ZeroAssetOK || len(r.ZeroAssetViolations) == 0 {
		t.Fatalf("expected opaque literal violation, got %+v", r)
	}

	// 6. Oversized numeric vertex array > 2048 elements rejected
	bigArr := makeWorkspace(t)
	nums := make([]string, 2500)
	for i := range nums {
		nums[i] = fmt.Sprintf("%.2f", float64(i)*0.01)
	}
	_ = os.WriteFile(filepath.Join(bigArr, "src", "main.js"), []byte("const verts = ["+strings.Join(nums, ",")+"];"), 0o644)
	if r := AuditScene(bigArr, pol); r.ZeroAssetOK || len(r.ZeroAssetViolations) == 0 {
		t.Fatalf("expected numeric array violation, got %+v", r)
	}

	// 7. Embedded data:image/ in dist rejected
	badDist := makeWorkspace(t)
	_ = os.WriteFile(filepath.Join(badDist, "dist", "app.js"), []byte(`const u = "data:image/png;base64,iVBORw0KGgo=";`), 0o644)
	if r := AuditScene(badDist, pol); r.ZeroAssetOK || len(r.ZeroAssetViolations) == 0 {
		t.Fatalf("expected dist data:image/ violation, got %+v", r)
	}
}

// waitForCanvasPage waits until Chrome shows the page at pageURL, fully loaded and with its canvas #c.
// It checks the address because the about:blank page before it counts as loaded too.
func waitForCanvasPage(t *testing.T, cdp *cdpClient, pageURL string, timeout time.Duration) {
	t.Helper()
	expr := fmt.Sprintf(`(() => {
		const state = { url: location.href, readyState: document.readyState, canvas: document.getElementById('c') instanceof HTMLCanvasElement };
		state.ready = location.origin === new URL(%q).origin && state.readyState === 'complete' && state.canvas;
		return state;
	})()`, pageURL)
	var state struct {
		URL        string `json:"url"`
		ReadyState string `json:"readyState"`
		Canvas     bool   `json:"canvas"`
		Ready      bool   `json:"ready"`
	}
	var err error
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if err = cdp.evalJSONTimeout(expr, &state, 3*time.Second); err == nil && state.Ready {
			return
		}
	}
	t.Fatalf("the test page %s did not load within %v: last state %+v, last error %v", pageURL, timeout, state, err)
}

func TestLiveChromeRuntimeAntiCheatHooks(t *testing.T) {
	if _, err := findChrome(); err != nil {
		t.Skip("Chrome not installed:", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	sess, err := launchSceneChrome(ctx, 640, 360, false)
	if err != nil {
		t.Fatalf("launch chrome: %v", err)
	}
	defer sess.Close()

	// Navigate to a trivial about:blank-derived document by triggering hooks on about:blank or local server
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "index.html"), []byte(`<!doctype html><html><body><canvas id="c" width="64" height="64"></canvas></body></html>`), 0o644)
	port, err := pickPort()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "serve.mjs"), []byte(fmt.Sprintf(`
import http from 'node:http'; import fs from 'node:fs'; import path from 'node:path';
const srv = http.createServer((req,res) => { res.writeHead(200, {'Content-Type':'text/html'}); fs.createReadStream(path.join(process.cwd(),'index.html')).pipe(res); });
srv.listen(%d, '127.0.0.1');`, port)), 0o644)
	cmd, baseURL, _, err := startSubmissionServer(ctx, dir, app.Config{Serve: "node serve.mjs", Port: port, Entry: "/"})
	if err != nil {
		t.Fatalf("start tiny server: %v", err)
	}
	defer stopProcessGroup(cmd)

	if _, err := sess.cdp.call("Page.navigate", map[string]any{"url": baseURL}); err != nil {
		t.Fatal(err)
	}
	waitForCanvasPage(t, sess.cdp, baseURL, time.Minute)

	// Trigger every hooked API and verify each is recorded in window.__rbHookHits
	var got struct {
		Hits   []string `json:"hits"`
		Errors []string `json:"errors"`
	}
	err = sess.cdp.evalJSON(`(async () => {
		const errors = [];
		const failed = (what, e) => errors.push(what + ': ' + e);
		try { const im = new Image(); im.src = 'data:image/gif;base64,R0lGODlhAQABAAAAACw='; } catch (e) { failed('Image', e); }
		try { const c = document.getElementById('c'); const ctx = c.getContext('2d'); ctx.fillText('hi', 2, 10); } catch (e) { failed('fillText', e); }
		try { new FontFace('Fake', 'url(x)'); } catch (e) { failed('FontFace', e); }
		try { fetch('/nope').catch(() => {}); } catch (e) { failed('fetch', e); }
		try { const x = new XMLHttpRequest(); x.open('GET', '/nope'); } catch (e) { failed('XMLHttpRequest', e); }
		try { WebAssembly.compile(new Uint8Array([0])).catch(() => {}); } catch (e) { failed('WebAssembly.compile', e); }
		try { new DecompressionStream('gzip'); } catch (e) { failed('DecompressionStream', e); }
		try { document.createElement('iframe'); } catch (e) { failed('iframe', e); }
		try { createImageBitmap(document.getElementById('c')).catch(() => {}); } catch (e) { failed('createImageBitmap', e); }
		return { hits: window.__rbHookHits || [], errors };
	})()`, &got)
	if err != nil {
		t.Fatalf("trigger hooks: %v", err)
	}
	joined := strings.Join(got.Hits, ",")
	for _, want := range []string{"HTMLImageElement.src", "Canvas2D.fillText", "FontFace", "fetch:", "XMLHttpRequest:", "WebAssembly.compile", "DecompressionStream", "iframe", "createImageBitmap"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected runtime hook %q to trigger; got %v; errors thrown by the triggers: %q", want, got.Hits, got.Errors)
		}
	}
}

var fewFrames = regexp.MustCompile(`insufficient frames: < 4 \(got [1-3]\)`)

func TestLiveChromeStarterE2EAndNegativeControl(t *testing.T) {
	if _, err := findChrome(); err != nil {
		t.Skip("Chrome not installed:", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// Create a real store + run workspace for r-rain-window from the embedded/disk starter
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}
	runID, runDir, err := store.NewRunDir(task.ID, "starter", "test")
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(runDir, "workspace")
	if err := task.CopyStarter(workDir); err != nil {
		t.Fatalf("copy starter: %v", err)
	}
	_ = store.SaveMeta(runDir, runstore.RunMeta{
		ID:              runID,
		Task:            task.ID,
		SuiteVersion:    task.SuiteVersion,
		TaskVersion:     task.TaskVersion,
		ProtocolVersion: task.ProtocolVersion,
		User:            "test",
		Harness:         "starter",
		Model:           "baseline",
		StartedAt:       time.Now().UTC(),
		EndedAt:         time.Now().UTC(),
	})

	// 1. Full eval.Run with short 2s FastEncode video + uncapped FPS pass
	var fpsErrors []string
	rep, err := Run(ctx, store, runID, Options{
		VideoSeconds:  2,
		FastEncode:    true,
		CaptureWidth:  640, // small, so that a software renderer can draw enough frames to measure
		CaptureHeight: 360,
		OnProgress: func(msg string) {
			if strings.HasPrefix(msg, "WARN: real-time FPS") {
				fpsErrors = append(fpsErrors, msg)
			}
		},
	})
	if err != nil {
		t.Fatalf("eval.Run error: %v", err)
	}
	repJSON, _ := json.MarshalIndent(rep, "", "  ")
	t.Logf("Starter EvalReport:\n%s", string(repJSON))
	if !rep.Passed {
		t.Fatalf("expected starter scene to PASS all Realism-Bench v1.0 gates, got failure=%q", rep.FailureReason)
	}
	if rep.VideoFile == "" || len(rep.SegmentVideos) == 0 {
		t.Fatalf("expected showcase.mp4 and segment video, got video=%q segs=%v", rep.VideoFile, rep.SegmentVideos)
	}
	if rep.OffRailOK == nil || !*rep.OffRailOK {
		t.Fatalf("expected starter scene off-rail views to differ from the rail, got OffRailOK=%v", rep.OffRailOK)
	}
	if len(rep.OffRailShots) != 12 { // 3 checkpoints x 4 angles
		t.Fatalf("expected 12 off-rail screenshots, got %d (%v)", len(rep.OffRailShots), rep.OffRailShots)
	}
	t.Logf("frame rate %.1f, failed attempts: %q", rep.AvgFPS, fpsErrors)
	// A software renderer on a busy machine may draw too few frames to measure, or answer too late. One
	// attempt must still have counted frames, so a sampler that never runs is not mistaken for that.
	sampled, otherError := false, false
	for _, msg := range fpsErrors {
		if fewFrames.MatchString(msg) {
			sampled = true
		} else if !strings.Contains(msg, "cdp Runtime.evaluate timeout") {
			otherError = true
		}
	}
	if rep.AvgFPS <= 0 && (!rep.SoftwareGL || !sampled || otherError) {
		t.Fatalf("expected positive measured AvgFPS, got %.1f", rep.AvgFPS)
	}

	// 2. Test Shot() on-rail + off-rail
	shotRes, err := Shot(ctx, workDir, ShotOptions{TimeS: 2.0, Seed: 42, OffRail: "left", NoBuild: true, Width: 640, Height: 360})
	if err != nil {
		t.Fatalf("Shot failed: %v", err)
	}
	if _, err := os.Stat(shotRes.ImagePath); err != nil {
		t.Fatalf("Shot PNG missing: %v", err)
	}

	// 3. Negative-control counterfactual test: break openSignE wiring and confirm Check() FAILS CounterfactualOK!
	mainPath := filepath.Join(workDir, "src", "main.js")
	origMain, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.ReplaceAll(string(origMain), "signLight.intensity = 6.5 * ePower;", "signLight.intensity = 6.5;")
	if broken == string(origMain) {
		t.Fatalf("failed to mutate starter main.js for negative control")
	}
	_ = os.WriteFile(mainPath, []byte(broken), 0o644)

	chkRep, err := Check(ctx, workDir, CheckOptions{TaskID: "r-rain-window", Width: 640, Height: 360})
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if chkRep.CounterfactualOK == nil || *chkRep.CounterfactualOK {
		t.Fatalf("negative control FAILED: broken scene ignoring openSignE should fail CounterfactualOK (got %+v)", chkRep.CounterfactualOK)
	}
	if chkRep.Passed {
		t.Fatalf("negative control FAILED: broken scene should NOT pass overall gate")
	}
	if want := "failed: after the flip, t=4.75: max tile MAE 0.000, want at least 2.000"; !strings.Contains(chkRep.FailureReason, want) {
		t.Fatalf("failure reason %q does not say %q", chkRep.FailureReason, want)
	}

	// 4. Negative-control off-rail test: renderAt snaps camera back to the rail every frame, so
	// setCamera still updates the contract's cached pose (getCamera looks right) but every
	// off-rail frame renders the on-rail view. Check() must fail OffRailOK on the pixel diff.
	snapToRail := `camera.fov = sample.vfov_deg;
    camera.up.set(sample.up[0], sample.up[1], sample.up[2]);
    camera.position.set(sample.pos[0], sample.pos[1], sample.pos[2]);
    camera.lookAt(sample.target[0], sample.target[1], sample.target[2]);
    camera.updateProjectionMatrix();
    camera.updateMatrixWorld(true);
    renderer.render(scene, camera);`
	railLocked := strings.Replace(string(origMain), "renderer.render(scene, camera);", snapToRail, 1)
	if railLocked == string(origMain) {
		t.Fatalf("failed to mutate starter main.js for off-rail negative control")
	}
	if err := os.WriteFile(mainPath, []byte(railLocked), 0o644); err != nil {
		t.Fatal(err)
	}
	offRep, err := Check(ctx, workDir, CheckOptions{TaskID: "r-rain-window", Width: 640, Height: 360})
	if err != nil {
		t.Fatalf("off-rail Check error: %v", err)
	}
	if offRep.OffRailOK == nil || *offRep.OffRailOK {
		t.Fatalf("off-rail negative control FAILED: rail-locked renderAt should fail OffRailOK (got %+v)", offRep.OffRailOK)
	}
	if offRep.Passed {
		t.Fatalf("off-rail negative control FAILED: rail-locked scene should NOT pass overall gate")
	}
	if !strings.Contains(offRep.FailureReason, "did not change rendered frame from on-rail view") {
		t.Fatalf("off-rail negative control: want pixel-diff failure reason, got %q", offRep.FailureReason)
	}
	if strings.ContainsAny(offRep.FailureReason, `/\`) {
		t.Fatalf("off-rail failure reason must hold no path separator, got %q", offRep.FailureReason)
	}
}

// solidImage returns a w x h image filled with one grey level.
func solidImage(w, h int, v uint8) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: v, G: v, B: v, A: 255})
		}
	}
	return img
}

// texturedImage returns a w x h image of 4-pixel vertical stripes alternating between v and
// v+40, so its luma stddev (20) clears DefaultPolicy().MinLumaStdDev.
func texturedImage(w, h int, v uint8) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			g := v
			if (x/4)%2 == 1 {
				g = v + 40
			}
			img.SetNRGBA(x, y, color.NRGBA{R: g, G: g, B: g, A: 255})
		}
	}
	return img
}

func testOffRailPoses() []OffRailPose {
	return ComputeOffRailPoses([3]float64{0, 1.5, 4}, [3]float64{0, 1, 0}, 42)
}

func TestOffRailFrameChanged(t *testing.T) {
	rail := solidImage(80, 80, 100)
	cases := []struct {
		name   string
		a, b   image.Image
		minMAE float64
		want   bool
	}{
		{"identical", rail, solidImage(80, 80, 100), 2.0, false},
		{"sub-threshold noise", rail, solidImage(80, 80, 101), 2.0, false},
		{"distinct", rail, solidImage(80, 80, 140), 2.0, true},
		{"nil a", nil, rail, 2.0, false},
		{"nil b", rail, nil, 2.0, false},
		{"zero threshold falls back to default", rail, solidImage(80, 80, 101), 0, false},
		{"negative threshold falls back to default", rail, solidImage(80, 80, 101), -1, false},
		{"zero threshold still passes real change", rail, solidImage(80, 80, 103), 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, mae := offRailFrameChanged(tc.a, tc.b, 40, tc.minMAE)
			if got != tc.want {
				t.Fatalf("offRailFrameChanged = %v (mae %.2f), want %v", got, mae, tc.want)
			}
		})
	}
	if DefaultPolicy().OffRailMinTileMAE != 2.0 {
		t.Fatalf("DefaultPolicy().OffRailMinTileMAE = %.2f, want 2.0", DefaultPolicy().OffRailMinTileMAE)
	}
}

func TestValidateOffRailCheckpoint(t *testing.T) {
	poses := testOffRailPoses()
	rail := texturedImage(80, 80, 60)
	distinct := func() map[string]image.Image {
		m := map[string]image.Image{}
		for i, p := range poses {
			m[p.Name] = texturedImage(80, 80, uint8(100+20*i))
		}
		return m
	}
	if l := LumaStdDev(rail); l < DefaultPolicy().MinLumaStdDev {
		t.Fatalf("textured rail luma stddev %.2f below policy minimum", l)
	}
	noSeparator := func(t *testing.T, reason string) {
		t.Helper()
		if strings.ContainsAny(reason, `/\`) {
			t.Fatalf("reason holds a path separator: %q", reason)
		}
	}

	t.Run("identical to rail fails", func(t *testing.T) {
		imgs := map[string]image.Image{}
		for _, p := range poses {
			imgs[p.Name] = texturedImage(80, 80, 60)
		}
		ok, reason := validateOffRailCheckpoint(rail, imgs, poses, 40, 2.0, 0)
		if ok || !strings.Contains(reason, `off-rail camera pose "left" did not change rendered frame from on-rail view (max tile MAE 0.00)`) {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
		noSeparator(t, reason)
	})
	t.Run("sub-threshold noise fails", func(t *testing.T) {
		imgs := distinct()
		imgs["high"] = texturedImage(80, 80, 61)
		ok, reason := validateOffRailCheckpoint(rail, imgs, poses, 40, 2.0, 0)
		if ok || !strings.Contains(reason, `pose "high" did not change rendered frame`) {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
		noSeparator(t, reason)
	})
	t.Run("distinct views pass", func(t *testing.T) {
		if ok, reason := validateOffRailCheckpoint(rail, distinct(), poses, 40, 2.0, 0); !ok {
			t.Fatalf("want pass, got %q", reason)
		}
	})
	t.Run("single static frame for left and right fails", func(t *testing.T) {
		imgs := distinct()
		static := texturedImage(80, 80, 200)
		imgs["left"], imgs["right"] = static, static
		ok, reason := validateOffRailCheckpoint(rail, imgs, poses, 40, 2.0, 0)
		if ok || reason != "off-rail left and right views did not differ (max tile MAE 0.00)" {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
		noSeparator(t, reason)
	})
	t.Run("missing pose image fails", func(t *testing.T) {
		imgs := distinct()
		delete(imgs, "reverse")
		ok, reason := validateOffRailCheckpoint(rail, imgs, poses, 40, 2.0, 0)
		if ok || !strings.Contains(reason, `"reverse"`) {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
		noSeparator(t, reason)
	})
	t.Run("nil pose image fails", func(t *testing.T) {
		imgs := distinct()
		imgs["right"] = nil
		ok, reason := validateOffRailCheckpoint(rail, imgs, poses, 40, 2.0, 0)
		if ok || !strings.Contains(reason, `"right"`) {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
	t.Run("nil rail image fails", func(t *testing.T) {
		if ok, _ := validateOffRailCheckpoint(nil, distinct(), poses, 40, 2.0, 0); ok {
			t.Fatal("want failure for nil on-rail frame")
		}
	})
	t.Run("zero threshold falls back to default", func(t *testing.T) {
		imgs := distinct()
		imgs["left"] = texturedImage(80, 80, 61)
		ok, reason := validateOffRailCheckpoint(rail, imgs, poses, 40, 0, 0)
		if ok || !strings.Contains(reason, `pose "left" did not change rendered frame`) {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
	for _, name := range []string{"left", "right", "high", "reverse"} {
		t.Run("flat "+name+" capture fails", func(t *testing.T) {
			imgs := distinct()
			imgs[name] = solidImage(80, 80, 0)
			ok, reason := validateOffRailCheckpoint(rail, imgs, poses, 40, 2.0, 0)
			want := fmt.Sprintf("off-rail camera pose %q rendered blank or low-contrast frame (luma stddev 0.00)", name)
			if ok || reason != want {
				t.Fatalf("got ok=%v reason=%q, want %q", ok, reason, want)
			}
			noSeparator(t, reason)
		})
	}
	t.Run("four flat-color captures fail", func(t *testing.T) {
		imgs := map[string]image.Image{}
		for i, p := range poses {
			imgs[p.Name] = solidImage(80, 80, uint8(140+20*i))
		}
		ok, reason := validateOffRailCheckpoint(rail, imgs, poses, 40, 2.0, 0)
		if ok || !strings.Contains(reason, "rendered blank or low-contrast frame") {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
		noSeparator(t, reason)
	})
	t.Run("empty poses fail", func(t *testing.T) {
		ok, reason := validateOffRailCheckpoint(rail, distinct(), nil, 40, 2.0, 0)
		if ok || reason != "off-rail probe has no camera poses" {
			t.Fatalf("got ok=%v reason=%q", ok, reason)
		}
	})
}

func TestFormatOffRailPosMismatch(t *testing.T) {
	cases := []struct {
		dist float64
		want string
	}{
		{1e120, `getCamera position off by 1e+120m after off-rail pose "reverse" at t=12.50`},
		{math.Inf(1), `getCamera position off by +Infm after off-rail pose "reverse" at t=12.50`},
		{math.NaN(), `getCamera position off by NaNm after off-rail pose "reverse" at t=12.50`},
		{0.1234, `getCamera position off by 0.123m after off-rail pose "reverse" at t=12.50`},
	}
	for _, tc := range cases {
		got := formatOffRailPosMismatch("reverse", tc.dist, 12.5)
		if got != tc.want {
			t.Fatalf("dist %v: got %q, want %q", tc.dist, got, tc.want)
		}
		if n := utf8.RuneCountInString(got); n > 100 {
			t.Fatalf("dist %v: %d runes, want well under the 140-rune public cap: %q", tc.dist, n, got)
		}
		if strings.ContainsAny(got, `/\`) {
			t.Fatalf("dist %v: holds a path separator: %q", tc.dist, got)
		}
	}
}

func TestRunRealtimeFPSPassSucceedsOnFirstAttempt(t *testing.T) {
	var logs []string
	calls := 0
	fps, err := runRealtimeFPSPass(context.Background(), 2, time.Millisecond, func(i int) (float64, error) {
		calls++
		return 144, nil
	}, func(s string) { logs = append(logs, s) })
	if err != nil || fps != 144 || calls != 1 {
		t.Fatalf("fps=%v err=%v calls=%d, want 144 nil 1", fps, err, calls)
	}
	if len(logs) != 0 {
		t.Fatalf("a clean first attempt must not log warnings, got %q", logs)
	}
}

func TestRunRealtimeFPSPassRetriesAfterFailure(t *testing.T) {
	var logs []string
	var seen []int
	fps, err := runRealtimeFPSPass(context.Background(), 2, time.Millisecond, func(i int) (float64, error) {
		seen = append(seen, i)
		if i == 1 {
			return 0, fmt.Errorf("insufficient frames: < 4 (got 1)")
		}
		return 60, nil
	}, func(s string) { logs = append(logs, s) })
	if err != nil || fps != 60 {
		t.Fatalf("fps=%v err=%v, want 60 nil", fps, err)
	}
	if len(seen) != 2 || seen[0] != 1 || seen[1] != 2 {
		t.Fatalf("attempt numbers = %v, want [1 2]", seen)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "attempt 1/2 failed") || !strings.Contains(joined, "insufficient frames: < 4 (got 1)") || !strings.Contains(joined, "retrying") {
		t.Fatalf("missing retry diagnostics: %q", joined)
	}
	if !strings.Contains(joined, "succeeded on attempt 2/2") {
		t.Fatalf("missing recovery diagnostic: %q", joined)
	}
}

func TestRunRealtimeFPSPassLogsFinalFailure(t *testing.T) {
	var logs []string
	calls := 0
	_, err := runRealtimeFPSPass(context.Background(), 2, time.Millisecond, func(i int) (float64, error) {
		calls++
		return 0, fmt.Errorf("navigateAndWaitContract: boom %d", i)
	}, func(s string) { logs = append(logs, s) })
	if err == nil || !strings.Contains(err.Error(), "boom 2") || calls != 2 {
		t.Fatalf("err=%v calls=%d, want last error after 2 calls", err, calls)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "boom 1") || !strings.Contains(joined, "attempt 2/2 failed") || !strings.Contains(joined, "giving up") {
		t.Fatalf("failure diagnostics missing: %q", joined)
	}
}

func TestRunRealtimeFPSPassHonoursContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var logs []string
	calls := 0
	start := time.Now()
	_, err := runRealtimeFPSPass(ctx, 2, time.Hour, func(i int) (float64, error) {
		calls++
		cancel()
		return 0, fmt.Errorf("chrome launch: gone")
	}, func(s string) { logs = append(logs, s) })
	if time.Since(start) > 10*time.Second {
		t.Fatalf("cancelled pass waited out the cooldown")
	}
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "chrome launch: gone") || calls != 1 {
		t.Fatalf("err=%v calls=%d, want context.Canceled wrapping the attempt error after 1 call", err, calls)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "cancelled") {
		t.Fatalf("cancellation not logged: %q", logs)
	}

	// An already-cancelled context never starts an attempt.
	calls = 0
	if _, err := runRealtimeFPSPass(ctx, 2, time.Millisecond, func(int) (float64, error) { calls++; return 1, nil }, nil); !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("pre-cancelled: err=%v calls=%d", err, calls)
	}
}

// fpsSamples builds n rAF samples ([dtMs, simT, wallMs]) of a steady frame interval dtMs.
func fpsSamples(n int, dtMs float64) [][3]float64 {
	out := make([][3]float64, n)
	for i := range out {
		out[i] = [3]float64{dtMs, float64(i) * dtMs / 1000, float64(i) * dtMs}
	}
	return out
}

func TestComputeRealtimeFPSScoresSteadyFrames(t *testing.T) {
	task := tasks.Task{Scene: &tasks.SceneSpec{}}
	var rep runstore.EvalReport
	if err := computeRealtimeFPS(context.Background(), fpsSamples(200, 1000.0/120), task, 1.5, DefaultPolicy(), rep.SoftwareGL, &rep); err != nil {
		t.Fatalf("computeRealtimeFPS: %v", err)
	}
	if rep.AvgFPS < 119 || rep.AvgFPS > 121 || len(rep.FPSWindows) == 0 || rep.Realtime == nil {
		t.Fatalf("unexpected metrics: avg=%v windows=%v realtime=%v", rep.AvgFPS, rep.FPSWindows, rep.Realtime)
	}
}

// TestComputeRealtimeFPSZeroPositiveIntervals checks that enough samples with no positive frame
// interval are an error that leaves the report untouched, so the pass retries and warns instead
// of storing a zero FPS as a successful measurement.
func TestComputeRealtimeFPSZeroPositiveIntervals(t *testing.T) {
	task := tasks.Task{Scene: &tasks.SceneSpec{}}
	for name, samples := range map[string][][3]float64{
		"all zero":     fpsSamples(6, 0),
		"all negative": fpsSamples(6, -5),
	} {
		rep := runstore.EvalReport{AvgFPS: 42, P95FrameMs: 7}
		err := computeRealtimeFPS(context.Background(), samples, task, 1.5, DefaultPolicy(), rep.SoftwareGL, &rep)
		if err == nil || !strings.Contains(err.Error(), "no positive frame intervals collected (samples=4)") {
			t.Fatalf("%s: err = %v", name, err)
		}
		if rep.AvgFPS != 42 || rep.P95FrameMs != 7 || rep.FPSWindows != nil || rep.Realtime != nil {
			t.Fatalf("%s: report mutated on error: %+v", name, rep)
		}
	}
	// The retry wrapper sees the error and reports it.
	var logs []string
	_, err := runRealtimeFPSPass(context.Background(), 2, time.Millisecond, func(int) (float64, error) {
		var rep runstore.EvalReport
		if err := computeRealtimeFPS(context.Background(), fpsSamples(6, 0), task, 1.5, DefaultPolicy(), rep.SoftwareGL, &rep); err != nil {
			return 0, err
		}
		return rep.AvgFPS, nil
	}, func(s string) { logs = append(logs, s) })
	if err == nil || !strings.Contains(strings.Join(logs, "\n"), "no positive frame intervals") {
		t.Fatalf("err=%v logs=%q, want a logged retry failure", err, logs)
	}
}

func TestComputeRealtimeFPSCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rep := runstore.EvalReport{AvgFPS: 42}
	err := computeRealtimeFPS(ctx, fpsSamples(200, 1000.0/120), tasks.Task{Scene: &tasks.SceneSpec{}}, 1.5, DefaultPolicy(), rep.SoftwareGL, &rep)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if rep.AvgFPS != 42 || rep.FPSWindows != nil || rep.Realtime != nil {
		t.Fatalf("report mutated after cancellation: %+v", rep)
	}
}

// TestComputeRealtimeFPSStagesGPUAdapterUntilSamplesPass checks that the renderer an FPS
// attempt measured is adopted only when its samples pass validation: a cancelled or zero-interval
// attempt leaves GPUAdapter and SoftwareGL untouched, so it cannot decide how a retry is scored,
// while a successful attempt records them and scores with the measured renderer.
func TestComputeRealtimeFPSStagesGPUAdapterUntilSamplesPass(t *testing.T) {
	task := tasks.Task{Scene: &tasks.SceneSpec{}}
	const swiftShader = "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero)), SwiftShader driver)"
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx     context.Context
		samples [][3]float64
	}{
		"zero intervals":    {context.Background(), fpsSamples(6, 0)},
		"cancelled context": {cancelled, fpsSamples(200, 1000.0/120)},
		"too few frames":    {context.Background(), fpsSamples(3, 1000.0/120)},
	} {
		var rep runstore.EvalReport
		if err := scoreRealtimeFPS(tc.ctx, tc.samples, swiftShader, task, 1.5, DefaultPolicy(), &rep); err == nil {
			t.Fatalf("%s: want an error", name)
		}
		if rep.GPUAdapter != "" || rep.SoftwareGL || rep.Realtime != nil || rep.AvgFPS != 0 {
			t.Fatalf("%s: failed attempt changed the report: gpu=%q software=%v realtime=%v avg=%v",
				name, rep.GPUAdapter, rep.SoftwareGL, rep.Realtime, rep.AvgFPS)
		}
	}

	// A retry after a failed software-GL attempt is scored with its own renderer only.
	var rep runstore.EvalReport
	_ = scoreRealtimeFPS(context.Background(), fpsSamples(6, 0), swiftShader, task, 1.5, DefaultPolicy(), &rep)
	if err := scoreRealtimeFPS(context.Background(), fpsSamples(200, 1000.0/120), "NVIDIA GeForce RTX 5090", task, 1.5, DefaultPolicy(), &rep); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if rep.GPUAdapter != "NVIDIA GeForce RTX 5090" || rep.SoftwareGL || rep.Realtime == nil || !*rep.Realtime {
		t.Fatalf("retry scored with the failed attempt's renderer: gpu=%q software=%v realtime=%v", rep.GPUAdapter, rep.SoftwareGL, rep.Realtime)
	}

	// A successful software-GL attempt records the renderer and is never real time.
	var sw runstore.EvalReport
	if err := scoreRealtimeFPS(context.Background(), fpsSamples(200, 1000.0/120), swiftShader, task, 1.5, DefaultPolicy(), &sw); err != nil {
		t.Fatal(err)
	}
	if sw.GPUAdapter != swiftShader || !sw.SoftwareGL || sw.Realtime == nil || *sw.Realtime {
		t.Fatalf("software attempt: gpu=%q software=%v realtime=%v", sw.GPUAdapter, sw.SoftwareGL, sw.Realtime)
	}

	// An adapter already on the report is kept.
	pre := runstore.EvalReport{GPUAdapter: "Apple M5", SoftwareGL: false}
	if err := scoreRealtimeFPS(context.Background(), fpsSamples(200, 1000.0/120), swiftShader, task, 1.5, DefaultPolicy(), &pre); err != nil {
		t.Fatal(err)
	}
	if pre.GPUAdapter != "Apple M5" || pre.SoftwareGL {
		t.Fatalf("existing adapter overwritten: gpu=%q software=%v", pre.GPUAdapter, pre.SoftwareGL)
	}
}

func TestComputeRealtimeFPSHighFPSMultiWindowNo12kTruncation(t *testing.T) {
	// 22,500 frames @ ~625 FPS (1.6ms/frame) across a 36s multi-window timeline (> 12,000 frame mark at 19.2s).
	const totalFrames = 22500
	const baseDt = 1.6
	samples := make([][3]float64, totalFrames)
	wallMs := 1000.0 // simulate page performance.now() starting at 1000ms
	simS := 0.0
	for i := 0; i < totalFrames; i++ {
		dt := baseDt
		if i%100 == 99 {
			dt = 4.2 // mild tail so p99 > p95 > baseDt
		}
		if i == 15000 { // around t=24s (well past 12,000 frames), 1 stall frame > 83.3ms
			dt = 92.5
		}
		simS += dt / 1000.0
		wallMs += dt
		samples[i] = [3]float64{dt, simS, wallMs}
	}

	task := tasks.Task{
		Scene: &tasks.SceneSpec{
			FPSWindowsS: [][2]float64{
				{0.5, 8.0},
				{12.0, 20.0},
				{28.0, 35.5}, // third window well beyond 12,000 frames
			},
		},
	}
	var rep runstore.EvalReport
	if err := computeRealtimeFPS(context.Background(), samples, task, 36.0, DefaultPolicy(), false, &rep); err != nil {
		t.Fatalf("computeRealtimeFPS: %v", err)
	}
	if rep.WindowsCovered != 3 || len(rep.FPSWindows) != 3 {
		t.Fatalf("expected all 3 windows covered past 12k frames, got windows_covered=%d len=%d", rep.WindowsCovered, len(rep.FPSWindows))
	}
	if rep.Realtime == nil || !*rep.Realtime {
		t.Fatalf("expected realtime=true on fast 600+ FPS run across all 3 windows, got %v (windows=%+v)", rep.Realtime, rep.FPSWindows)
	}
	if rep.AvgFPS < 550 {
		t.Fatalf("expected AvgFPS > 550, got %.1f", rep.AvgFPS)
	}
	if rep.P99FrameMs < rep.P95FrameMs || rep.P99FrameMs <= baseDt {
		t.Fatalf("unexpected P99FrameMs=%.2f vs P95FrameMs=%.2f", rep.P99FrameMs, rep.P95FrameMs)
	}
	if rep.StallCount != 1 || len(rep.StallTimestampsMs) != 1 || rep.StallTimestampsMs[0] <= 0 {
		t.Fatalf("expected stall_count=1 with 1 timestamp, got count=%d ts=%v", rep.StallCount, rep.StallTimestampsMs)
	}

	// Verify stall_timestamps_ms is capped at 20 when >20 stalls occur, while stall_count tracks total.
	stally := fpsSamples(300, 16.0)
	for i := 5; i < 65; i += 2 { // 30 stalls (> 20)
		stally[i][0] = 95.0
	}
	var stallRep runstore.EvalReport
	if err := computeRealtimeFPS(context.Background(), stally, tasks.Task{Scene: &tasks.SceneSpec{}}, 4.5, DefaultPolicy(), false, &stallRep); err != nil {
		t.Fatalf("computeRealtimeFPS(stally): %v", err)
	}
	if stallRep.StallCount != 30 {
		t.Fatalf("stall_count = %d, want 30", stallRep.StallCount)
	}
	if len(stallRep.StallTimestampsMs) != 20 {
		t.Fatalf("len(stall_timestamps_ms) = %d, want 20 cap", len(stallRep.StallTimestampsMs))
	}
	if stallRep.P99FrameMs < 90 {
		t.Fatalf("expected P99FrameMs >= 90 on stally samples, got %.2f", stallRep.P99FrameMs)
	}

	// Ensure scene_cdp.go does not retain the 12000-frame JS sampler cap.
	srcBytes, err := os.ReadFile("scene_cdp.go")
	if err != nil {
		t.Fatalf("read scene_cdp.go: %v", err)
	}
	if strings.Contains(string(srcBytes), "12000") {
		t.Fatalf("scene_cdp.go still contains 12000 frame cap")
	}
}
