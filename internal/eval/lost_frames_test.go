package eval

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// When Chrome reports a lost frame, the change before the picture is made again. The number of repeats has
// a limit, and nothing is repeated without such a report.
func TestCapturePNGDrawsALostFrameAgain(t *testing.T) {
	cases := []struct {
		name  string
		lost  int  // so many seeks lose their frame
		live  bool // the evaluator has not changed the page
		seeks int
	}{
		{name: "no lost frame", seeks: 1},
		{name: "one lost frame", lost: 1, seeks: 2},
		{name: "every frame lost", lost: 100, seeks: 1 + maxRedraws},
		{name: "page the evaluator does not drive", lost: 100, live: true, seeks: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seeks := 0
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
						seeks++
					case call.Method == "Page.captureScreenshot":
						result["data"] = base64.StdEncoding.EncodeToString([]byte{byte(seeks)})
					}
					_ = websocket.JSON.Send(ws, map[string]any{"id": call.ID, "result": result})
					// The report comes after the picture.
					if call.Method == "Page.captureScreenshot" && seeks <= tc.lost {
						_ = websocket.JSON.Send(ws, map[string]any{"method": "Log.entryAdded", "params": map[string]any{
							"entry": map[string]any{"source": "rendering", "text": "[.WebGL-0x1] " + lostFrameError},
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

			if _, err := sceneSeek(cdp, 1, nil, 10*time.Second); err != nil {
				t.Fatal(err)
			}
			if tc.live {
				cdp.redraw = nil
			}
			got, err := capturePNG(cdp)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || int(got[0]) != tc.seeks {
				t.Fatalf("got the picture after seek %v, want the one after seek %d", got, tc.seeks)
			}
		})
	}
}

// A check with a step that did not finish runs once more. A finished check stands.
func TestMeasureTwice(t *testing.T) {
	slow, broken := errors.New("seek(2.00): timeout"), errors.New("pause(): js exception: Error: no\n    at main.js:3")
	for _, tc := range []struct {
		name  string
		steps []error
		runs  int
		want  string
	}{
		{"finished", []error{nil, slow}, 1, ""},
		{"finished the second time", []error{slow, nil}, 2, ""},
		{"never finished", []error{slow, broken}, 2, "pause(): js exception: Error: no"},
	} {
		runs := 0
		got := measureTwice(func() error { runs++; return tc.steps[runs-1] })
		if got != tc.want || runs != tc.runs {
			t.Errorf("%s: got %q after %d runs, want %q after %d", tc.name, got, runs, tc.want, tc.runs)
		}
	}

	rep := runstore.EvalReport{HTTPStatus: 200, ParityOK: boolPtr(false)}
	for err, want := range map[string]string{
		"":                 "live playback diverged from seek(t)",
		"pause(): timeout": "live playback against seek(t) could not be measured: pause(): timeout",
	} {
		if got := firstSceneFailureReason(&rep, tasks.Task{Scene: &tasks.SceneSpec{}}, probeSummary{ParityErr: err}); got != want {
			t.Errorf("reason %q, want %q", got, want)
		}
	}
}

// Two faults that are not the scene's. Every other seek and camera change loses its frame, with the state
// and the error message of the real fault: the page has moved on, its canvas has not. And each of the
// checks that load the page again fails at its first seek. The good starter scene must still pass.
func TestLiveChromeLostFramesDoNotFailAGoodScene(t *testing.T) {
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
	const render = "renderer.render(scene, camera);"
	if strings.Count(string(main), render) != 1 {
		t.Fatalf("main.js no longer has exactly one %q", render)
	}
	lossy := strings.Replace(string(main), render, "if (!window.loseFrame) "+render, 1) + `
const gl = renderer.getContext();
const target = gl.createFramebuffer();
const buffer = gl.createRenderbuffer();
gl.bindRenderbuffer(gl.RENDERBUFFER, buffer);
gl.renderbufferStorage(gl.RENDERBUFFER, gl.RGBA8, 1, 1);
gl.bindFramebuffer(gl.FRAMEBUFFER, target);
gl.framebufferRenderbuffer(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.RENDERBUFFER, buffer);
gl.bindFramebuffer(gl.FRAMEBUFFER, null);
for (const name of ['seek', 'setCamera']) {
  const original = window.realismBench[name];
  let lose = false;
  window.realismBench[name] = (...args) => {
    lose = !lose;
    window.loseFrame = lose;
    const done = original(...args);
    window.loseFrame = false;
    if (lose) {
      gl.bindFramebuffer(gl.FRAMEBUFFER, target);
      gl.blitFramebuffer(0, 0, 1, 1, 0, 0, 1, 1, gl.COLOR_BUFFER_BIT, gl.NEAREST);
      gl.bindFramebuffer(gl.FRAMEBUFFER, null);
      gl.finish(); // the real error is part of a frame that Chrome shows, so it is reported by then
    }
    return done;
  };
}
const loads = Number(sessionStorage.getItem('loads')) + 1;
sessionStorage.setItem('loads', loads);
if (loads % 2 === 0) window.realismBench.seek = async () => { throw new Error('seek failed'); };
`
	if err := os.WriteFile(path, []byte(lossy), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rep, err := Check(ctx, workDir, CheckOptions{TaskID: task.ID, Width: 640, Height: 360})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Passed {
		t.Fatalf("a good scene failed for faults that are not its own: %s", rep.FailureReason)
	}
}
