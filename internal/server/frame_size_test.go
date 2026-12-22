package server_test

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

func TestSmallFrames(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := seedRun(t, st, "r-wet-lot", "demo", "codex", "example-model", 60, 50)

	// One white column in four on black: the mean light is a quarter, stored as about 137 in sRGB.
	// Averaging the stored values would give 64.
	src := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	for y := range 720 {
		for x := range 1280 {
			c := color.RGBA{A: 255}
			if x%4 == 0 {
				c = color.RGBA{255, 255, 255, 255}
			}
			src.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		t.Fatal(err)
	}
	original := buf.Bytes()
	shots := filepath.Join(b.Dir, "screenshots")
	if err := os.MkdirAll(shots, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{"cp_0.png": original, "broken.png": []byte("not a png")} {
		if err := os.WriteFile(filepath.Join(shots, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	base := ts.URL + "/media/" + b.Meta.ID + "/screenshots/"

	for range 2 { // the second answer comes from the cache
		code, body := httpDo(t, http.MethodGet, base+"cp_0.png?w=320", "")
		img, err := jpeg.Decode(bytes.NewReader(body))
		if code != http.StatusOK || err != nil {
			t.Fatalf("small frame: status %d, decode %v", code, err)
		}
		if got := img.Bounds().Size(); got != (image.Point{X: 320, Y: 180}) {
			t.Fatalf("small frame is %v, want 320x180", got)
		}
		if r, _, _, _ := img.At(160, 90).RGBA(); r>>8 < 132 || r>>8 > 142 {
			t.Errorf("mean light is stored as %d, want about 137", r>>8)
		}
	}
	// An unknown width, a width that is not smaller, and a file that is no picture get the original.
	for query, want := range map[string][]byte{
		"cp_0.png": original, "cp_0.png?w=": original, "cp_0.png?w=321": original,
		"cp_0.png?w=1280": original, "broken.png?w=320": []byte("not a png"),
	} {
		if code, body := httpDo(t, http.MethodGet, base+query, ""); code != http.StatusOK || !bytes.Equal(body, want) {
			t.Errorf("%s: status %d, %d bytes, want the original %d", query, code, len(body), len(want))
		}
	}
	// The width does not open anything that is otherwise closed.
	for _, rel := range []string{"../meta.json?w=320", "missing.png?w=320", "%2e%2e/meta.json?w=320"} {
		if code, _ := httpDo(t, http.MethodGet, base+rel, ""); code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", rel, code)
		}
	}
}

// A failure record and a run that the public server hides have no small pictures either, also when
// a picture lies in their folder or a small copy was already made.
func TestSmallFramesOfHiddenRuns(t *testing.T) {
	st := seedV23Store(t)
	meta := failedMeta(t, st, v23OpenAI, "last-call", "model_failure")
	failed := mustPostFailure(t, st, meta)
	shown, hidden := v23RunID(v23OpenAI, "r-wet-lot"), v23RunID(v23Google, "r-rain-window")
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 1280, 720))); err != nil {
		t.Fatal(err)
	}
	dirs := map[string]string{failed: st.Failures().RunsDir(), shown: st.RunsDir(), hidden: st.RunsDir()}
	for id, root := range dirs {
		shots := filepath.Join(root, filepath.FromSlash(id), "screenshots")
		if err := os.MkdirAll(shots, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shots, "cp_0.png"), picture.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	status := func(id, query string) int {
		code, _ := httpDo(t, http.MethodGet, ts.URL+"/media/"+id+"/screenshots/cp_0.png"+query, "")
		return code
	}
	queries := []string{"", "?w=320", "?w=640", "?w=1280"}
	for _, query := range queries {
		if code := status(shown, query); code != http.StatusOK {
			t.Errorf("a published run%s = %d, want 200", query, code)
		}
		for _, id := range []string{failed, hidden} {
			if code := status(id, query); code != http.StatusNotFound {
				t.Errorf("%s%s = %d, want 404", id, query, code)
			}
		}
	}
	b, err := st.Load(shown)
	if err != nil {
		t.Fatal(err)
	}
	b.Eval.Passed = false
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
	for _, query := range queries {
		if code := status(shown, query); code != http.StatusNotFound {
			t.Errorf("a run that is hidden now%s = %d, want 404", query, code)
		}
	}
}
