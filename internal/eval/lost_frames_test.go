package eval

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// A lost frame is drawn again, within the time limit and the budget. Nothing is repeated without the
// report of Chrome, after a change that failed, or for a change that must not be repeated.
func TestCapturePNGDrawsALostFrameAgain(t *testing.T) {
	const budget = 3
	cases := []struct {
		name   string
		lost   int           // so many seeks lose their frame
		source string        // of the report, "rendering" if empty
		slow   time.Duration // each seek takes so long
		limit  time.Duration
		fails  bool // the seeks fail
		live   bool // the change must not be repeated
		seeks  int
		err    string
	}{
		{name: "no lost frame", seeks: 1},
		{name: "one lost frame", lost: 1, seeks: 2},
		{name: "whole budget", lost: budget, seeks: 1 + budget},
		{name: "every frame lost", lost: 100, seeks: 1 + budget, err: errLostFrames.Error()},
		{name: "same text from another source", lost: 100, source: "javascript", seeks: 1},
		{name: "no time left", lost: 2, slow: 300 * time.Millisecond, limit: 750 * time.Millisecond, seeks: 3, err: "timeout"},
		{name: "failed change", lost: 100, fails: true, seeks: 1},
		{name: "live playback", lost: 100, live: true, seeks: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seeks, waits atomic.Int32
			srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
				for {
					var call struct {
						ID     int    `json:"id"`
						Method string `json:"method"`
						Params struct {
							Expression string `json:"expression"`
						} `json:"params"`
					}
					if websocket.JSON.Receive(ws, &call) != nil {
						return
					}
					result := map[string]any{}
					switch {
					case strings.Contains(call.Params.Expression, "api.seek"):
						seeks.Add(1)
						time.Sleep(tc.slow)
						if tc.fails {
							result["exceptionDetails"] = map[string]any{"text": "no"}
						}
					case call.Params.Expression == "true":
						waits.Add(1)
					case call.Method == "Page.captureScreenshot":
						result["data"] = base64.StdEncoding.EncodeToString([]byte{byte(seeks.Load())})
					}
					_ = websocket.JSON.Send(ws, map[string]any{"id": call.ID, "result": result})
					// The report comes after the picture.
					if call.Method == "Page.captureScreenshot" && int(seeks.Load()) <= tc.lost {
						_ = websocket.JSON.Send(ws, map[string]any{"method": "Log.entryAdded", "params": map[string]any{
							"entry": map[string]any{"source": cmp.Or(tc.source, "rendering"), "text": "[.WebGL-0x1] " + lostFrameError},
						}})
					}
				}
			}))
			defer srv.Close()
			cdp, err := dialCDP(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"))
			if err != nil {
				t.Fatal(err)
			}
			defer cdp.Close()

			cdp.allowRedraws(budget)
			if _, err := sceneSeek(cdp, 1, nil, cmp.Or(tc.limit, 10*time.Second)); (err != nil) != tc.fails {
				t.Fatal(err)
			}
			if tc.live {
				cdp.redraw = nil
			}
			got, err := capturePNG(cdp)
			if n := int(seeks.Load()); n != tc.seeks {
				t.Errorf("%d seeks, want %d", n, tc.seeks)
			}
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got error %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || int(got[0]) != tc.seeks {
				t.Errorf("got the picture after seek %v, want the one after seek %d", got, tc.seeks)
			}
			if (tc.fails || tc.live) && waits.Load() != 0 {
				t.Error("waited for reports that cannot matter")
			}
			if want := time.Duration(tc.seeks) * tc.slow; cdp.stepTook < want || cdp.redraws != tc.seeks-1 {
				t.Errorf("step took %v with %d redraws, want at least %v with %d", cdp.stepTook, cdp.redraws, want, tc.seeks-1)
			}
		})
	}
}

func TestFailureReasonNamesTheStepThatFailed(t *testing.T) {
	no := boolPtr(false)
	for _, tc := range []struct {
		rep  runstore.EvalReport
		p    probeSummary
		want string
	}{
		{runstore.EvalReport{ReloadOK: no}, probeSummary{}, "reload stability check failed"},
		{runstore.EvalReport{ReloadOK: no}, probeSummary{ReloadErr: "x"}, "reload stability could not be measured: x"},
		{runstore.EvalReport{SeedSensitiveOK: no}, probeSummary{}, "scene did not visibly change under alternate seed"},
		{runstore.EvalReport{SeedSensitiveOK: no}, probeSummary{SeedErr: "x"}, "effect of the seed could not be measured: x"},
		{runstore.EvalReport{ParityOK: no}, probeSummary{}, "live playback diverged from seek(t)"},
		{runstore.EvalReport{ParityOK: no}, probeSummary{ParityErr: "x"}, "live playback against seek(t) could not be measured: x"},
	} {
		tc.rep.HTTPStatus = 200
		if got := firstSceneFailureReason(&tc.rep, tasks.Task{Scene: &tasks.SceneSpec{}}, tc.p); got != tc.want {
			t.Errorf("reason %q, want %q", got, tc.want)
		}
	}
}

// Probes that ended with an error never pass, also when every check that ran was fine. The same holds for
// a lost connection, which can hide a forbidden call.
func TestProbeErrorNeverPasses(t *testing.T) {
	ok := boolPtr(true)
	lost := errors.New("connection lost")
	for _, tc := range []struct {
		probeErr, telemetryErr error
		want                   string
	}{
		{nil, nil, ""}, {errLostFrames, nil, errLostFrames.Error()}, {nil, lost, lost.Error()}, {errLostFrames, lost, errLostFrames.Error()},
		// A step that failed only because Chrome was lost is not the reason. It does not say what to do.
		{fmt.Errorf("seek: %w", errChromeLost), lost, lost.Error()},
	} {
		rep := runstore.EvalReport{
			HTTPStatus: 200, NonBlankRatio: 1, RailOK: ok, DeterminismOK: ok, ReloadOK: ok, SeedSensitiveOK: ok,
			ParityOK: ok, MotionOK: ok, OffRailOK: ok,
		}
		setGateVerdict(&rep, tasks.Task{Scene: &tasks.SceneSpec{}}, probeSummary{NonBlankOK: true}, tc.probeErr, tc.telemetryErr)
		if rep.Passed != (tc.want == "") || rep.FailureReason != tc.want {
			t.Errorf("%+v: passed=%v reason=%q", tc, rep.Passed, rep.FailureReason)
		}
	}
}

// lossyScene is the starter scene with more code. That code can stop its picture with window.loseFrame, as
// a lost frame does, and call lostFrame() for the message that Chrome writes then. load counts the loads of
// the page in this Chrome.
func lossyScene(t *testing.T, code string) (tasks.Task, string) {
	t.Helper()
	if _, err := findChrome(); err != nil {
		t.Skip("Chrome not installed:", err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(t.TempDir(), "workspace")
	if err := task.CopyStarter(workDir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(workDir, "src", "main.js")
	main, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(lossyMain(t, string(main), code)), 0o644); err != nil {
		t.Fatal(err)
	}
	return task, workDir
}

// lossyMain is the main.js of lossyScene.
func lossyMain(t *testing.T, main, code string) string {
	t.Helper()
	const render = "renderer.render(scene, camera);"
	if strings.Count(main, render) != 1 {
		t.Fatalf("main.js no longer has exactly one %q", render)
	}
	return strings.Replace(main, render, "if (!window.loseFrame) "+render, 1) + `
const gl = renderer.getContext();
const target = gl.createFramebuffer();
const buffer = gl.createRenderbuffer();
gl.bindRenderbuffer(gl.RENDERBUFFER, buffer);
gl.renderbufferStorage(gl.RENDERBUFFER, gl.RGBA8, 1, 1);
gl.bindFramebuffer(gl.FRAMEBUFFER, target);
gl.framebufferRenderbuffer(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.RENDERBUFFER, buffer);
gl.bindFramebuffer(gl.FRAMEBUFFER, null);
function lostFrame() {
  gl.bindFramebuffer(gl.FRAMEBUFFER, target);
  gl.blitFramebuffer(0, 0, 1, 1, 0, 0, 1, 1, gl.COLOR_BUFFER_BIT, gl.NEAREST);
  gl.bindFramebuffer(gl.FRAMEBUFFER, null);
  gl.finish(); // the real error is part of a frame that Chrome shows, so it is reported by then
}
const load = Number(sessionStorage.getItem('loads')) + 1;
sessionStorage.setItem('loads', load);
const api = window.realismBench;
const { seek, setCamera, play, pause } = api;
` + code
}

// losesFrames loses the frames of the calls in the set, such as 1:seek:0 for the first seek after the first
// load. The canvas stays old until the next call.
func losesFrames(calls string) string {
	return `
const calls = { seek: 0, setCamera: 0 };
for (const name of ['seek', 'setCamera']) {
  const original = api[name];
  api[name] = (...args) => {
    window.loseFrame = ` + calls + `.includes(load + ':' + name + ':' + calls[name]++);
    const done = original(...args);
    if (window.loseFrame) lostFrame();
    return done;
  };
}
`
}

// What a scene does to its frames, its playback and its steps must not get it a verdict that it would not
// get without that.
func TestLiveChromeLostFramesAndFailedSteps(t *testing.T) {
	cases := []struct {
		name    string
		code    string
		limit   time.Duration // SeekRandomTimeout
		pass    bool
		reason  string
		redraws int
		warning string
	}{
		{name: "good scene loses two frames", code: losesFrames(`['1:seek:0', '1:setCamera:1']`), pass: true, redraws: 2},
		{name: "every frame lost", code: `
api.seek = (...args) => { const done = seek(...args); lostFrame(); return done; };
`, reason: "the scene could not be measured: Chrome lost too many frames", redraws: checkRedraws},
		// The playback is wrong eleven times. A replay or a second measurement would reach the twelfth.
		{name: "bad playback with lost frames and an exception", code: `
const cover = document.createElement('div');
cover.style.cssText = 'position:fixed;inset:0;background:#fff;z-index:9999;display:none';
document.body.append(cover);
const tries = () => Number(sessionStorage.getItem('tries'));
let played = false;
api.play = (t) => {
  sessionStorage.setItem('tries', tries() + 1);
  played = true;
  cover.style.display = tries() < 12 ? 'block' : 'none';
  return play(t);
};
api.pause = () => { pause(); if (tries() % 6 !== 0) lostFrame(); };
api.seek = async (...args) => {
  cover.style.display = 'none';
  if (played && tries() === 6) throw new Error('retry please');
  return seek(...args);
};
`, reason: "live playback against seek(t) could not be measured: Chrome lost a frame"},
		{name: "budget runs out in the motion check", code: losesFrames(`['1:seek:0', '1:seek:1', '1:seek:3', '1:seek:4', '1:seek:6', '1:seek:8']`),
			reason: "the scene could not be measured: Chrome lost too many frames", redraws: checkRedraws},
		{name: "one step in three slices", limit: 1500 * time.Millisecond, code: `
let slices = load === 1 ? 3 : 0;
api.seek = async (...args) => {
  if (slices > 0) {
    slices--;
    for (const end = performance.now() + 600; performance.now() < end;);
    if (slices > 0) { lostFrame(); return; }
  }
  return seek(...args);
};
`, reason: "timeout"},
		{name: "exception after the second load", code: `
if (load === 2) api.seek = async () => { throw new Error('seek failed'); };
`, reason: "reload stability could not be measured: seek(5.00): js exception: Error: seek failed"},
		{name: "play fails", code: `
api.play = () => { throw new Error('no playback'); };
`, pass: true, warning: "live playback: play() failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task, workDir := lossyScene(t, tc.code)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			pol := DefaultPolicy()
			pol.SeekRandomTimeout = cmp.Or(tc.limit, pol.SeekRandomTimeout)
			rep, err := Check(ctx, workDir, CheckOptions{TaskID: task.ID, Width: 640, Height: 360, Policy: &pol})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Passed != tc.pass || !strings.Contains(rep.FailureReason, tc.reason) || (tc.pass && rep.FailureReason != "") {
				t.Errorf("passed=%v reason=%q, want %v %q", rep.Passed, rep.FailureReason, tc.pass, tc.reason)
			}
			if rep.LostFrames < tc.redraws { // Chrome can lose more on its own
				t.Errorf("%d redraws, want at least %d", rep.LostFrames, tc.redraws)
			}
			if got := strings.Join(rep.Warnings, "\n"); !strings.Contains(got, tc.warning) || (tc.warning == "") != (got == "") {
				t.Errorf("warnings %q, want %q", got, tc.warning)
			}
		})
	}
}

// Whichever check uses up the redraws, the run does not pass, that check has no result, and no later one runs.
func TestLiveChromeNoCheckPassesWithoutRedraws(t *testing.T) {
	task, workDir := lossyScene(t, `
const [loseLoad, loseFrom, early] = (new URLSearchParams(location.search).get('lose') ?? '9_0').split('_').map(Number);
let changes = 0, last = '';
for (const name of ['seek', 'setCamera']) {
  const original = api[name];
  api[name] = (...args) => {
    const done = original(...args), change = name + JSON.stringify(args);
    const again = change === last; // the evaluator draws a lost frame again
    if (!again) changes++;
    last = change;
    if (load === loseLoad && (changes > loseFrom || changes === early && !again)) lostFrame();
    return done;
  };
}
`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pol := DefaultPolicy()
	if _, err := Shot(ctx, workDir, ShotOptions{TimeS: 1, Seed: 42, Width: 640, Height: 360}); err != nil { // builds the scene
		t.Fatal(err)
	}
	cfg, _, _, err := loadSceneConfigBounded(workDir)
	if err != nil {
		t.Fatal(err)
	}
	srv, url, status, err := startSubmissionServer(ctx, workDir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stopProcessGroup(srv)
	raw, err := os.ReadFile(filepath.Join(workDir, "rail.json"))
	if err != nil {
		t.Fatal(err)
	}
	rail, err := ParseRail(raw)
	if err != nil {
		t.Fatal(err)
	}

	// The load of the page and the first change after it that loses frames. The first load has 3
	// checkpoints, 1 step for motion, 3 checkpoints again, 3 times a checkpoint with 4 cameras (the first
	// one repeats the last change and does not count), and 4 for the counterfactual. The last load has the start of the playback first, which takes no picture.
	//
	// A third number is one more change that loses its first frame, as Chrome can do on its own. It must not
	// move the place where the redraws run out.
	for _, tc := range []struct {
		lose string
		ends int // the check without a result
	}{
		{"1_0", 0}, {"1_3", 1}, {"1_4", 2}, {"1_7", 3}, {"1_21", 4}, {"2_0", 5}, {"3_0", 6}, {"4_1", 7}, {"9_0", 8},
		{"1_3_1", 1}, {"1_4_2", 2}, {"1_7_1", 3}, {"1_21_2", 4}, {"1_21_11", 4},
	} {
		t.Run(tc.lose, func(t *testing.T) {
			sess, err := launchSceneChrome(ctx, 640, 360, false)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			rep := runstore.EvalReport{HTTPStatus: status, ZeroAssetOK: boolPtr(true)}
			p, err := runSceneProbes(ctx, sess.cdp, joinQuery(url, "lose="+tc.lose), 42, task, rail, pol, "", "", &rep)
			setGateVerdict(&rep, task, p, err, nil)
			results := []*bool{rep.RailOK, rep.MotionOK, rep.DeterminismOK, rep.OffRailOK, rep.CounterfactualOK, rep.ReloadOK, rep.SeedSensitiveOK, rep.ParityOK}
			for j, ok := range results {
				if (ok != nil) != (j < tc.ends) || ok != nil && !*ok {
					got := "none"
					if ok != nil {
						got = strconv.FormatBool(*ok)
					}
					t.Errorf("wrong result of check %d: %s (redraws: %d, reason: %q)", j, got, sess.cdp.redraws, rep.FailureReason)
				}
			}
			if tc.ends == len(results) { // no frame lost
				if !rep.Passed {
					t.Errorf("the good scene failed: %s", rep.FailureReason)
				}
			} else if rep.Passed || !strings.Contains(rep.FailureReason, errLostFrames.Error()) {
				t.Errorf("passed=%v reason=%q", rep.Passed, rep.FailureReason)
			}
		})
	}
}

// The film and a shot show no lost frame either.
func TestLiveChromeLostFramesInFilmAndShot(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed:", err)
	}
	_, workDir := lossyScene(t, losesFrames(`['1:seek:0', '1:setCamera:0', '1:seek:5', '1:seek:9']`))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const width, height, at = 640, 360, 2.0
	shot, err := Shot(ctx, workDir, ShotOptions{TimeS: at, Seed: 42, OffRail: "left", Width: width, Height: height})
	if err != nil {
		t.Fatal(err)
	}

	cfg, _, _, err := loadSceneConfigBounded(workDir)
	if err != nil {
		t.Fatal(err)
	}
	srv, url, _, err := startSubmissionServer(ctx, workDir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stopProcessGroup(srv)
	sess, err := launchSceneChrome(ctx, width, height, false)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	pol := DefaultPolicy()
	pol.SeekStepTimeout = 10 * time.Second
	var films [2][]byte // only the first load loses frames
	for i := range films {
		path := filepath.Join(t.TempDir(), "film.mp4")
		before := sess.cdp.redraws
		_, p95, ok, err := captureSeekSteppedVideo(ctx, sess.cdp, url, 42, 12, 1, pol, path, func(string) {})
		if err != nil || !ok || p95 <= 0 {
			t.Fatalf("film %d: ok=%v p95=%v err=%v", i, ok, p95, err)
		}
		if n := sess.cdp.redraws - before; i == 0 && n < 3 {
			t.Fatalf("%d redraws in the film, want at least 3", n)
		}
		if films[i], err = os.ReadFile(path); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(films[0], films[1]) {
		t.Error("the film with lost frames is not the film without them")
	}

	rail, err := os.ReadFile(filepath.Join(workDir, "rail.json"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseRail(rail)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sceneSeek(sess.cdp, at, nil, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	cam := SampleRail(parsed, at)
	if err := sceneSetCamera(sess.cdp, ComputeOffRailPoses(cam.Pos, cam.Target, cam.VFovDeg)[0], 10*time.Second); err != nil {
		t.Fatal(err)
	}
	want, err := captureImage(sess.cdp)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(shot.ImagePath)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodePNGImage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if diff := CompareTiles(want, got, pol.TileSizePx); diff.MaxTileMAE > pol.DeterminismMaxTileMAE {
		t.Errorf("the shot shows a lost frame: max tile MAE %.2f", diff.MaxTileMAE)
	}
}
