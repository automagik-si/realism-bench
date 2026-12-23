package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// The web copy is optional: whatever goes wrong with it, the run is still published.
func TestSubmitPublishesWithoutAWebCopy(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	// tiny has such a low quality that a copy at the web settings comes out larger.
	tiny := filepath.Join(t.TempDir(), "tiny.mp4")
	normal := filepath.Join(t.TempDir(), "normal.mp4")
	for name, crf := range map[string]string{tiny: "51", normal: "5"} {
		if out, err := exec.Command("ffmpeg", "-y", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=1,noise=alls=40:allf=t",
			"-c:v", "libx264", "-preset", "medium", "-crf", crf, "-pix_fmt", "yuv420p", "-movflags", "+faststart",
			name).CombinedOutput(); err != nil {
			t.Fatalf("make master: %v %s", err, out)
		}
	}
	garbage := filepath.Join(t.TempDir(), "garbage.mp4")
	if err := os.WriteFile(garbage, []byte("not a video"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, master string
		webStatus    int
		wantWeb      int // web copy requests the server should see
	}{
		{"control", normal, http.StatusOK, 1},
		{"server without web copies", normal, http.StatusBadRequest, 1},
		{"copy not smaller than the master", tiny, http.StatusOK, 0},
		{"ffmpeg fails", garbage, http.StatusOK, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var masters, webs, tiles int
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch {
				case r.URL.Path == "/api/v1/health":
					_, _ = io.WriteString(w, `{"ok":true,"chunked_upload":true}`)
				case r.URL.Path == "/api/v1/submissions":
					_, _ = io.WriteString(w, `{"ok":true,"run_id":"r-glass-counter/1","url":"/runs/1"}`)
				case r.URL.Query().Get("kind") == "web":
					webs++
					w.WriteHeader(tc.webStatus)
				case r.URL.Query().Get("kind") == "tile":
					tiles++
					w.WriteHeader(tc.webStatus)
				default:
					masters++
				}
			}))
			defer ts.Close()
			dir := t.TempDir()
			raw, err := os.ReadFile(tc.master)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "showcase.mp4"), raw, 0o644); err != nil {
				t.Fatal(err)
			}
			res, err := Submit(ts.URL, "tok", runstore.RunBundle{
				Dir:  dir,
				Meta: runstore.RunMeta{ID: "r-glass-counter/1", Task: "r-glass-counter", User: "demo", Harness: "codex", Model: "openai/gpt-5.1"},
				Eval: &runstore.EvalReport{Passed: true, VideoFile: "showcase.mp4"},
			})
			if err != nil || res.RunID == "" {
				t.Fatalf("submit: %v %+v", err, res)
			}
			if masters != 1 || webs != tc.wantWeb {
				t.Fatalf("server saw %d master and %d web copy uploads, want 1 and %d", masters, webs, tc.wantWeb)
			}
			if want := map[bool]int{true: 0, false: 1}[tc.master == garbage]; tiles != want {
				t.Fatalf("server saw %d tile films, want %d", tiles, want)
			}
		})
	}
}
