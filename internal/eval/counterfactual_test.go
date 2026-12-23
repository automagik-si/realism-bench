package eval

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

func grayPNG(t *testing.T, level uint8) string {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 40, 40))
	for i := range img.Pix {
		img.Pix[i] = color.Gray{Y: level}.Y
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// The verdict must tell a scene that breaks the rule from a step that failed or took too long.
func TestCounterfactualFailureNamesTheStep(t *testing.T) {
	jsError := map[string]any{"exceptionDetails": map[string]any{"text": "Uncaught", "exception": map[string]any{"description": "Error: no such control\n    at seek (main.js:3:1)"}}}
	cases := []struct {
		name string
		// The gray level after each of the 4 seeks: default and "on" before the flip, "on" and "off" after it.
		levels  [4]uint8
		failAt  int // this seek throws
		hangAt  int // this seek never ends
		badShot int // the capture after this seek fails
		want    string
	}{
		{name: "good scene", levels: [4]uint8{10, 11, 50, 48}},
		{name: "changes before the flip", levels: [4]uint8{10, 12, 50, 20}, want: "before the flip, t=4.25: max tile MAE 2.000, want at most 1.000"},
		{name: "same after the flip", levels: [4]uint8{10, 10, 50, 49}, want: "after the flip, t=4.75: max tile MAE 1.000, want at least 2.000"},
		{name: "the first failure counts", levels: [4]uint8{10, 40, 50, 50}, want: "before the flip, t=4.25: max tile MAE 30.000, want at most 1.000"},
		{name: "seek throws", levels: [4]uint8{10, 10, 50, 20}, failAt: 2, want: "before the flip, seek(4.25) with value 1: js exception: Error: no such control"},
		{name: "seek hangs", levels: [4]uint8{10, 10, 50, 20}, hangAt: 4, want: "after the flip, seek(4.75) with value 0: cdp Runtime.evaluate timeout (300ms)"},
		{name: "capture fails", levels: [4]uint8{10, 10, 50, 20}, badShot: 1, want: "before the flip, capture at t=4.25: cdp Page.captureScreenshot: no frame"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var shots [4]string
			for i, level := range tc.levels {
				shots[i] = grayPNG(t, level)
			}
			srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
				for seeks := 0; ; {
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
					answer := map[string]any{"id": call.ID}
					switch call.Method {
					case "Runtime.evaluate":
						if call.Params.Expression == "true" { // capturePNG waits for the reports of Chrome
							answer["result"] = map[string]any{}
							break
						}
						seeks++
						if seeks == tc.hangAt {
							continue
						}
						answer["result"] = map[string]any{"result": map[string]any{"value": true}}
						if seeks == tc.failAt {
							answer["result"] = jsError
						}
					case "Page.captureScreenshot":
						answer["result"] = map[string]any{"data": shots[seeks-1]}
						if seeks == tc.badShot {
							delete(answer, "result")
							answer["error"] = map[string]any{"message": "no frame"}
						}
					}
					_ = websocket.JSON.Send(ws, answer)
				}
			}))
			defer srv.Close()
			cdp, err := dialCDP(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"))
			if err != nil {
				t.Fatal(err)
			}
			defer cdp.Close()

			pol := DefaultPolicy()
			if tc.hangAt != 0 {
				pol.SeekRandomTimeout = 300 * time.Millisecond
			}
			cf := tasks.CounterfactualSpec{Control: "openSignE", FlipTimeS: 4.5, OnValue: 1, OffValue: 0}
			got := ""
			if err := probeCounterfactual(cdp, cf, 10, pol); err != nil {
				got = firstLine(err)
			}
			if got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
			if got == "" {
				return
			}
			rep := runstore.EvalReport{HTTPStatus: 200, CounterfactualOK: boolPtr(false)}
			task := tasks.Task{Scene: &tasks.SceneSpec{Counterfactual: &cf}}
			want := `counterfactual intervention "openSignE" failed: ` + tc.want
			if reason := firstSceneFailureReason(&rep, task, probeSummary{CounterfactualErr: got}); reason != want {
				t.Fatalf("reason %q, want %q", reason, want)
			}
		})
	}
}
