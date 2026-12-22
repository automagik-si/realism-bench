package server_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

func webCopyServer(t *testing.T) (*runstore.Store, *httptest.Server) {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"})
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return st, ts
}

func postRunFile(t *testing.T, ts *httptest.Server, runID, query, token string, body io.Reader) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions/"+runID+"/file?"+query, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func getMedia(t *testing.T, ts *httptest.Server, runID, asset string) (int, string) {
	t.Helper()
	resp, err := http.Get(ts.URL + "/media/" + runID + "/" + asset)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
}

// webDirEntries lists what is left in the run's web/ directory, so a refused upload cannot
// leave partial data behind on a nearly full disk.
func webDirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "web"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestWebCopyUploadServeAndMasterStaysAvailable(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)

	if code, _ := getMedia(t, ts, b.Meta.ID, runstore.WebCopyFile); code != http.StatusNotFound {
		t.Fatalf("run without a web copy: got %d, want 404 so the page falls back to the master", code)
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "wrong", strings.NewReader("small")); code != http.StatusUnauthorized {
		t.Fatalf("upload without the submit token: got %d, want 401", code)
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "tok", strings.NewReader("small")); code != http.StatusOK {
		t.Fatalf("web copy upload: got %d, want 200", code)
	}
	if code, body := getMedia(t, ts, b.Meta.ID, runstore.WebCopyFile); code != http.StatusOK || body != "small" {
		t.Fatalf("web copy: got %d %q", code, body)
	}
	if code, body := getMedia(t, ts, b.Meta.ID, "showcase.mp4"); code != http.StatusOK || body != "fake-mp4-bytes-for-test" {
		t.Fatalf("master changed: got %d %q", code, body)
	}
	// A new master makes the stored copy stale.
	if code := postRunFile(t, ts, b.Meta.ID, "kind=video&offset=0", "tok", strings.NewReader("another-master-video-file")); code != http.StatusOK {
		t.Fatalf("master upload: got %d", code)
	}
	if code, _ := getMedia(t, ts, b.Meta.ID, runstore.WebCopyFile); code != http.StatusNotFound {
		t.Fatalf("stale web copy still served after a new master: got %d, want 404", code)
	}
}

func TestWebCopyUploadRefusesBadCopiesAndLeavesNothingBehind(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	noMaster := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-b", 60, 90)
	if err := os.Remove(filepath.Join(noMaster.Dir, "showcase.mp4")); err != nil {
		t.Fatal(err)
	}
	big := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-c", 60, 90)
	// A sparse master larger than the cap, so only the cap can refuse the copy.
	if err := os.Truncate(filepath.Join(big.Dir, "showcase.mp4"), runstore.WebCopyMaxBytes+10); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, runID, dir, query string
		body                    io.Reader
	}{
		{"empty", b.Meta.ID, b.Dir, "kind=web", strings.NewReader("")},
		{"not smaller than the master", b.Meta.ID, b.Dir, "kind=web", strings.NewReader("fake-mp4-bytes-for-test")},
		{"chunked", b.Meta.ID, b.Dir, "kind=web&offset=4", strings.NewReader("tail")},
		{"no master", noMaster.Meta.ID, noMaster.Dir, "kind=web", strings.NewReader("small")},
		{"over the cap", big.Meta.ID, big.Dir, "kind=web", bytes.NewReader(make([]byte, runstore.WebCopyMaxBytes+1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := postRunFile(t, ts, tc.runID, tc.query, "tok", tc.body); code < 400 || code >= 500 {
				t.Fatalf("got %d, want a 4xx refusal", code)
			}
			if left := webDirEntries(t, tc.dir); len(left) != 0 {
				t.Fatalf("refused upload left files behind: %v", left)
			}
		})
	}
}

// An upload that breaks off must not replace a good copy with half a video.
func TestWebCopyBrokenUploadKeepsThePreviousCopy(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "tok", strings.NewReader("good-copy")); code != http.StatusOK {
		t.Fatalf("first upload: got %d", code)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions/"+b.Meta.ID+"/file?kind=web",
		io.MultiReader(strings.NewReader("half"), iotest.ErrReader(io.ErrUnexpectedEOF)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Fatalf("broken upload accepted with %d", resp.StatusCode)
		}
	}
	ts.Close() // waits for the handler to finish
	got, err := os.ReadFile(filepath.Join(b.Dir, filepath.FromSlash(runstore.WebCopyFile)))
	if err != nil || string(got) != "good-copy" {
		t.Fatalf("previous copy lost: err=%v got=%q", err, got)
	}
	if left := webDirEntries(t, b.Dir); len(left) != 1 {
		t.Fatalf("broken upload left files behind: %v", left)
	}
}

// Rating pages must only ever show masters, even for an eval.json that names the web copy.
func TestBlindPagesNeverServeWebCopies(t *testing.T) {
	st, ts := webCopyServer(t)
	const masterBody, webBody = "fake-mp4-bytes-for-test", "WEBCOPY"
	for _, model := range []string{"model-a", "model-b", "model-c"} {
		b := seedRun(t, st, "r-glass-counter", "demo", "codex", model, 60, 90)
		if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "tok", strings.NewReader(webBody)); code != http.StatusOK {
			t.Fatalf("web copy upload: got %d", code)
		}
		if model == "model-c" { // a forged report naming the web copy as its video and segment
			b.Eval.VideoFile = runstore.WebCopyFile
			b.Eval.SegmentVideos = []string{runstore.WebCopyFile}
			if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
				t.Fatal(err)
			}
		}
	}

	var clip struct {
		Available  bool   `json:"available"`
		VideoURL   string `json:"video_url"`
		TotalClips int    `json:"total_clips"`
	}
	getJSON(t, ts.URL+"/api/v1/reality/next?voter=v1", &clip)
	if !clip.Available || clip.TotalClips != 2 {
		t.Fatalf("reality: want only the 2 runs whose report names a master, got %+v", clip)
	}
	var pair struct {
		Available  bool `json:"available"`
		TotalPairs int  `json:"total_pairs"`
		SideA      struct {
			VideoURL string `json:"video_url"`
		} `json:"side_a"`
		SideB struct {
			VideoURL string `json:"video_url"`
		} `json:"side_b"`
	}
	getJSON(t, ts.URL+"/api/v1/arena/pair?voter=v1", &pair)
	if !pair.Available || pair.TotalPairs != 1 {
		t.Fatalf("arena: want only the 1 pair of masters, got %+v", pair)
	}
	for _, u := range []string{clip.VideoURL, pair.SideA.VideoURL, pair.SideB.VideoURL} {
		resp, err := http.Get(ts.URL + u)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != masterBody {
			t.Errorf("%s served %d %q, want the master", u, resp.StatusCode, body)
		}
	}
}

// Submitting a run encodes and uploads a web copy without adding anything to the local run
// directory, where a later judge would find it.
func TestSubmitUploadsWebCopyWithoutTouchingTheLocalRun(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := seedRun(t, src, "r-glass-counter", "demo", "claude", "model-c", 60, 95)
	master := filepath.Join(b.Dir, "showcase.mp4")
	if out, err := exec.Command("ffmpeg", "-y", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=1,noise=alls=40:allf=t",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "5", "-pix_fmt", "yuv420p", "-movflags", "+faststart",
		master).CombinedOutput(); err != nil {
		t.Fatalf("make master: %v %s", err, out)
	}
	masterBytes, err := os.ReadFile(master)
	if err != nil {
		t.Fatal(err)
	}

	st, ts := webCopyServer(t)
	res, err := client.Submit(ts.URL, "tok", b)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := st.RunDir(res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	web, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(runstore.WebCopyFile)))
	if err != nil || len(web) == 0 || len(web) >= len(masterBytes) {
		t.Fatalf("web copy: err=%v size=%d master=%d", err, len(web), len(masterBytes))
	}
	if got, err := os.ReadFile(filepath.Join(dir, "showcase.mp4")); err != nil || !bytes.Equal(got, masterBytes) {
		t.Fatalf("uploaded master differs from the local one (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(b.Dir, "web")); !os.IsNotExist(err) {
		t.Fatalf("submit wrote web/ into the local run directory (err=%v)", err)
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v",
		"-show_entries", "stream=codec_name,width,height,nb_frames,color_space", "-of", "csv=p=0",
		filepath.Join(dir, filepath.FromSlash(runstore.WebCopyFile))).Output()
	if err != nil || strings.TrimSpace(string(probe)) != "h264,320,180,bt709,30" {
		t.Fatalf("web copy stream: err=%v got %q", err, probe)
	}
}
