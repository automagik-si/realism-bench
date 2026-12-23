package server_test

import (
	"bytes"
	"encoding/binary"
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
	"time"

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

// fakeMP4 is a structurally complete MP4 (ftyp, moov, mdat) that carries payload.
func fakeMP4(payload string) string {
	box := func(kind, body string) string {
		return string(binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))) + kind + body
	}
	return box("ftyp", "isom") + box("moov", "") + box("mdat", payload)
}

// seedWebRun is seedRun with a master large enough for a smaller fakeMP4 copy.
func seedWebRun(t *testing.T, st *runstore.Store, model string) runstore.RunBundle {
	t.Helper()
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", model, 60, 90)
	writeFile(t, filepath.Join(b.Dir, "showcase.mp4"), webTestMaster)
	return b
}

var webTestMaster = strings.Repeat("master-of-this-run ", 20)

func writeFile(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func postRunFile(t *testing.T, ts *httptest.Server, runID, query, token string, body io.Reader) int {
	t.Helper()
	code, _ := postRunFileReply(t, ts, runID, query, token, body)
	return code
}

func postRunFileReply(t *testing.T, ts *httptest.Server, runID, query, token string, body io.Reader) (int, string) {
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
	defer resp.Body.Close()
	reply, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(reply)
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
	b := seedWebRun(t, st, "model-a")
	web := fakeMP4("small")

	if code, _ := getMedia(t, ts, b.Meta.ID, runstore.WebCopyFile); code != http.StatusNotFound {
		t.Fatalf("run without a web copy: got %d, want 404 so the page falls back to the master", code)
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "wrong", strings.NewReader(web)); code != http.StatusUnauthorized {
		t.Fatalf("upload without the submit token: got %d, want 401", code)
	}
	// Any write to the master, whole or partial, makes the stored copy stale.
	for _, query := range []string{"kind=video&offset=0", "kind=video&offset=4"} {
		if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "tok", strings.NewReader(web)); code != http.StatusOK {
			t.Fatalf("web copy upload: got %d, want 200", code)
		}
		if code, body := getMedia(t, ts, b.Meta.ID, runstore.WebCopyFile); code != http.StatusOK || body != web {
			t.Fatalf("web copy: got %d %q", code, body)
		}
		if code, body := getMedia(t, ts, b.Meta.ID, "showcase.mp4"); code != http.StatusOK || body != readFile(t, filepath.Join(b.Dir, "showcase.mp4")) {
			t.Fatalf("master: got %d %q", code, body)
		}
		if code := postRunFile(t, ts, b.Meta.ID, query, "tok", strings.NewReader(webTestMaster)); code != http.StatusOK {
			t.Fatalf("%s: got %d", query, code)
		}
		if code, _ := getMedia(t, ts, b.Meta.ID, runstore.WebCopyFile); code != http.StatusNotFound {
			t.Fatalf("%s: stale web copy still served with %d, want 404", query, code)
		}
	}
}

func TestWebCopyUploadRefusesBadCopiesAndLeavesNothingBehind(t *testing.T) {
	st, ts := webCopyServer(t)
	const maxCopy = runstore.WebCopyMaxBytes
	overhead := len(fakeMP4(""))
	unsized := func(body string) io.Reader { return io.MultiReader(strings.NewReader(body)) } // sent without Content-Length
	whole := fakeMP4("0123456789")

	for _, tc := range []struct {
		name   string
		master int64 // master size in bytes, 0 for no master
		query  string
		body   io.Reader
		want   int
		reply  string // part of the response body
	}{
		{"accepted", 1000, "kind=web", strings.NewReader(whole), http.StatusOK, `"ok":true`},
		{"accepted without a length header", 1000, "kind=web", unsized(whole), http.StatusOK, `"ok":true`},
		{"accepted one byte below the master", int64(len(whole)) + 1, "kind=web", strings.NewReader(whole), http.StatusOK, `"ok":true`},
		{"accepted at the cap", maxCopy + 10, "kind=web", strings.NewReader(fakeMP4(strings.Repeat("x", maxCopy-overhead))), http.StatusOK, `"ok":true`},
		{"empty", 1000, "kind=web", strings.NewReader(""), http.StatusBadRequest, "empty web copy"},
		{"empty without a length header", 1000, "kind=web", unsized(""), http.StatusBadRequest, "not a complete MP4"},
		{"in chunks", 1000, "kind=web&offset=0", strings.NewReader(whole), http.StatusBadRequest, "must be sent in one request"},
		{"no master", 0, "kind=web", strings.NewReader(whole), http.StatusNotFound, "not uploaded yet"},
		{"as large as the master", int64(len(whole)), "kind=web", strings.NewReader(whole), http.StatusRequestEntityTooLarge, "smaller than its master"},
		{"as large as the master without a length header", int64(len(whole)), "kind=web", unsized(whole), http.StatusRequestEntityTooLarge, "smaller than its master"},
		{"over the cap", maxCopy + 10, "kind=web", strings.NewReader(fakeMP4(strings.Repeat("x", maxCopy-overhead+1))), http.StatusRequestEntityTooLarge, "at most 41943040 bytes"},
		{"not an MP4", 1000, "kind=web", strings.NewReader("<!doctype html><title>error</title>"), http.StatusBadRequest, "not a complete MP4"},
		{"cut-off MP4", 1000, "kind=web", strings.NewReader(whole[:len(whole)-5]), http.StatusBadRequest, "not a complete MP4"},
		{"MP4 without video data", 1000, "kind=web", strings.NewReader(whole[:overhead-8]), http.StatusBadRequest, "not a complete MP4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
			master := filepath.Join(b.Dir, "showcase.mp4")
			if tc.master == 0 {
				if err := os.Remove(master); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Truncate(master, tc.master); err != nil { // sparse
				t.Fatal(err)
			}
			if code, reply := postRunFileReply(t, ts, b.Meta.ID, tc.query, "tok", tc.body); code != tc.want || !strings.Contains(reply, tc.reply) {
				t.Fatalf("got %d %s, want %d with %q", code, reply, tc.want, tc.reply)
			}
			if tc.want == http.StatusOK {
				if left := webDirEntries(t, b.Dir); len(left) != 1 || left[0] != "showcase.mp4" {
					t.Fatalf("web/ holds %v, want only the copy", left)
				}
				return
			}
			if _, err := os.Lstat(filepath.Join(b.Dir, "web")); !os.IsNotExist(err) {
				t.Fatalf("refused upload left web/ behind (err=%v): %v", err, webDirEntries(t, b.Dir))
			}
		})
	}
}

// Neither an upload nor the removal of a stale copy may reach outside the run's own web/
// directory, whatever sits at those paths.
func TestWebCopyNeverFollowsSymlinks(t *testing.T) {
	web := fakeMP4("copy")
	symlink := func(t *testing.T, target, name string) {
		t.Helper()
		if err := os.Symlink(target, name); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	for _, tc := range []struct {
		name      string
		plant     func(t *testing.T, run, victim string)
		wantWeb   int // status of a web copy upload
		wantServe int // status of the copy after that upload
	}{
		{"control", func(*testing.T, string, string) {}, http.StatusOK, http.StatusOK},
		{"web is a link to another run", func(t *testing.T, run, victim string) {
			symlink(t, victim, filepath.Join(run, "web"))
		}, http.StatusConflict, http.StatusNotFound},
		{"web is a link to the run itself", func(t *testing.T, run, _ string) {
			symlink(t, ".", filepath.Join(run, "web"))
		}, http.StatusConflict, http.StatusNotFound},
		{"web is a regular file", func(t *testing.T, run, _ string) {
			writeFile(t, filepath.Join(run, "web"), "file")
		}, http.StatusConflict, http.StatusNotFound},
		{"the copy is a link to another master", func(t *testing.T, run, victim string) {
			if err := os.Mkdir(filepath.Join(run, "web"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(t, filepath.Join(victim, "showcase.mp4"), filepath.Join(run, "web", "showcase.mp4"))
		}, http.StatusOK, http.StatusOK}, // the link is replaced, its target is not
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, op := range []string{"kind=web", "kind=video&offset=0"} {
				st, ts := webCopyServer(t)
				run, victim := seedWebRun(t, st, "model-a"), seedWebRun(t, st, "model-b")
				tc.plant(t, run.Dir, victim.Dir)
				want, body := tc.wantWeb, web
				if op != "kind=web" {
					want, body = http.StatusOK, "a new master for this run"
				}
				if code := postRunFile(t, ts, run.Meta.ID, op, "tok", strings.NewReader(body)); code != want {
					t.Errorf("%s: got %d, want %d", op, code, want)
				}
				if got := readFile(t, filepath.Join(victim.Dir, "showcase.mp4")); got != webTestMaster {
					t.Errorf("%s: the other run's master is now %q", op, got)
				}
				wantServe, wantMaster := tc.wantServe, webTestMaster
				if op != "kind=web" {
					wantServe, wantMaster = http.StatusNotFound, body
				}
				if got := readFile(t, filepath.Join(run.Dir, "showcase.mp4")); got != wantMaster {
					t.Errorf("%s: this run's master is now %q", op, got)
				}
				if code, _ := getMedia(t, ts, run.Meta.ID, runstore.WebCopyFile); code != wantServe {
					t.Errorf("%s: web copy served with %d, want %d", op, code, wantServe)
				}
			}
		})
	}

	// Only a real file counts as a master.
	for _, kind := range []string{"link", "directory"} {
		t.Run("the master is a "+kind, func(t *testing.T) {
			st, ts := webCopyServer(t)
			run, victim := seedWebRun(t, st, "model-a"), seedWebRun(t, st, "model-b")
			master := filepath.Join(run.Dir, "showcase.mp4")
			if err := os.Remove(master); err != nil {
				t.Fatal(err)
			}
			if kind == "link" {
				symlink(t, filepath.Join(victim.Dir, "showcase.mp4"), master)
			} else if err := os.Mkdir(master, 0o755); err != nil {
				t.Fatal(err)
			}
			if code := postRunFile(t, ts, run.Meta.ID, "kind=web", "tok", strings.NewReader(web)); code != http.StatusNotFound {
				t.Errorf("got %d, want 404", code)
			}
			if code, _ := getMedia(t, ts, run.Meta.ID, runstore.WebCopyFile); code != http.StatusNotFound {
				t.Errorf("web copy without a real master served with %d", code)
			}
		})
	}
}

// Under web/ only the copy itself is public, only as a real file, and only for visible runs.
func TestWebCopyMediaVisibility(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedWebRun(t, st, "model-a")
	web := fakeMP4("copy")
	if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "tok", strings.NewReader(web)); code != http.StatusOK {
		t.Fatalf("upload: got %d", code)
	}
	for _, name := range []string{"other.mp4", ".upload-1", "showcase.webm"} {
		writeFile(t, filepath.Join(b.Dir, "web", name), "private")
		if code, _ := getMedia(t, ts, b.Meta.ID, "web/"+name); code != http.StatusNotFound {
			t.Errorf("web/%s: got %d, want 404", name, code)
		}
	}

	srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
	t.Cleanup(srv.Close)
	validOnly := httptest.NewServer(srv.Handler())
	t.Cleanup(validOnly.Close)
	if code, _ := getMedia(t, validOnly, b.Meta.ID, runstore.WebCopyFile); code != http.StatusOK {
		t.Fatalf("copy of a valid run: got %d, want 200", code)
	}
	b.Eval.Passed = false
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
	if code, _ := getMedia(t, validOnly, b.Meta.ID, runstore.WebCopyFile); code != http.StatusNotFound {
		t.Fatalf("copy of a failed run: got %d, want 404", code)
	}

	copyPath := filepath.Join(b.Dir, filepath.FromSlash(runstore.WebCopyFile))
	if err := os.Remove(copyPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b.Dir, "meta.json"), copyPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if code, _ := getMedia(t, ts, b.Meta.ID, runstore.WebCopyFile); code != http.StatusNotFound {
		t.Fatalf("copy that links to meta.json: got %d, want 404", code)
	}
}

// A backfill only knows the public IDs that the API lists.
func TestWebCopyUploadAcceptsThePublicRunID(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedWebRun(t, st, "model-a")
	b.Meta.PublicID = "r-glass-counter/20261205-223208_manual_run-3447816be4"
	if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
		t.Fatal(err)
	}
	pub := runstore.PublicRunID(b.Meta)
	if pub == b.Meta.ID {
		t.Fatal("test needs a public ID that differs from the stored one")
	}
	if code := postRunFile(t, ts, pub, "kind=web", "tok", strings.NewReader(fakeMP4("copy"))); code != http.StatusOK {
		t.Fatalf("upload by public ID: got %d, want 200", code)
	}
	if code, body := getMedia(t, ts, pub, runstore.WebCopyFile); code != http.StatusOK || body != fakeMP4("copy") {
		t.Fatalf("web copy: got %d %q", code, body)
	}
}

// An upload that breaks off must not replace a good copy with half a video.
func TestWebCopyBrokenUploadKeepsThePreviousCopy(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedWebRun(t, st, "model-a")
	good := fakeMP4("good-copy")
	if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "tok", strings.NewReader(good)); code != http.StatusOK {
		t.Fatalf("first upload: got %d", code)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions/"+b.Meta.ID+"/file?kind=web",
		io.MultiReader(strings.NewReader(fakeMP4("other")), iotest.ErrReader(io.ErrUnexpectedEOF)))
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
	if got := readFile(t, filepath.Join(b.Dir, filepath.FromSlash(runstore.WebCopyFile))); got != good {
		t.Fatalf("previous copy lost: got %q", got)
	}
	if left := webDirEntries(t, b.Dir); len(left) != 1 {
		t.Fatalf("broken upload left files behind: %v", left)
	}
}

// A copy of the old master must not be stored once a new master has arrived.
func TestWebCopyRefusedWhenTheMasterChangesDuringTheUpload(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedWebRun(t, st, "model-a")
	body, feed := io.Pipe()
	defer feed.Close() // lets the server finish if the test stops early
	done := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions/"+b.Meta.ID+"/file?kind=web", body)
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- 0
			return
		}
		_ = resp.Body.Close()
		done <- resp.StatusCode
	}()
	web := fakeMP4("copy")
	if _, err := io.WriteString(feed, web[:10]); err != nil {
		t.Fatal(err)
	}
	// The temporary file shows that the handler has already looked at the old master.
	for deadline := time.Now().Add(10 * time.Second); len(webDirEntries(t, b.Dir)) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("upload never started")
		}
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=video&offset=0", "tok", strings.NewReader(webTestMaster+"new")); code != http.StatusOK {
		t.Fatalf("master upload: got %d", code)
	}
	if _, err := io.WriteString(feed, web[10:]); err != nil {
		t.Fatal(err)
	}
	_ = feed.Close()
	if code := <-done; code != http.StatusConflict {
		t.Fatalf("copy of the old master: got %d, want 409", code)
	}
	if code, _ := getMedia(t, ts, b.Meta.ID, runstore.WebCopyFile); code != http.StatusNotFound {
		t.Fatalf("copy of the old master served with %d", code)
	}
}

// Rating pages must only ever show masters, even for an eval.json that names the web copy.
func TestBlindPagesNeverServeWebCopies(t *testing.T) {
	st, ts := webCopyServer(t)
	for _, model := range []string{"model-a", "model-b", "model-c"} {
		b := seedWebRun(t, st, model)
		if code := postRunFile(t, ts, b.Meta.ID, "kind=web", "tok", strings.NewReader(fakeMP4("WEBCOPY"))); code != http.StatusOK {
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
		if resp.StatusCode != http.StatusOK || string(body) != webTestMaster {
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
	tile, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v",
		"-show_entries", "stream=codec_name,width,height,nb_frames,color_space", "-of", "csv=p=0",
		filepath.Join(dir, filepath.FromSlash(runstore.TileFilmFile))).Output()
	if err != nil || strings.TrimSpace(string(tile)) != "h264,640,360,bt709,30" {
		t.Fatalf("tile film stream: err=%v got %q", err, tile)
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

// The home page asks only for the tile films that exist, and a new master takes the old one away.
func TestOnlyTheNewestScoringVersionListsTileFilms(t *testing.T) {
	st, ts := webCopyServer(t)
	for _, suite := range []string{"1.0", "2.0"} {
		id := seedV22Run(t, st, v22FixtureOpts{Task: "r-glass-counter", SuiteVersion: suite, Model: "model-" + suite, Eval: &runstore.EvalReport{Passed: true, VideoFile: "showcase.mp4"}})
		dir, err := st.RunDir(id)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "showcase.mp4"), webTestMaster)
		if code := postRunFile(t, ts, id, "kind=tile", "tok", strings.NewReader(fakeMP4("tile"))); code != http.StatusOK {
			t.Fatalf("suite %s: got %d", suite, code)
		}
	}
	for query, want := range map[string]bool{"suite=2.0": true, "suite=2.0&scoring=v2.3": true, "suite=2.0&scoring=v2.2": false, "suite=1.0": false} {
		code, _, body := call(t, "GET", ts.URL+"/api/v1/leaderboard?"+query, nil)
		if code != http.StatusOK || !strings.Contains(string(body), "model-"+strings.TrimPrefix(query, "suite=")[:3]) {
			t.Fatalf("%s: got %d, and the run is not in it: %s", query, code, body)
		}
		if got := strings.Contains(string(body), "tile"); got != want {
			t.Errorf("%s: a tile film is named: %v, want %v", query, got, want)
		}
	}
}

func TestTileFilmIsListedServedAndLeavesWithItsMaster(t *testing.T) {
	st, ts := webCopyServer(t)
	id := seedV22Run(t, st, v22FixtureOpts{Task: "r-glass-counter", Model: "model-a", Eval: &runstore.EvalReport{Passed: true, VideoFile: "showcase.mp4"}})
	dir, err := st.RunDir(id)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "showcase.mp4"), webTestMaster)
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	listed := func() string {
		t.Helper()
		var board struct {
			Rows []struct {
				Scenes []struct {
					Film string `json:"tile_film_url"`
				} `json:"scene_scores"`
			} `json:"rows"`
		}
		getJSON(t, ts.URL+"/api/v1/leaderboard?suite=2.0", &board)
		var all string
		for _, r := range board.Rows {
			for _, s := range r.Scenes {
				all += s.Film
			}
		}
		return all
	}
	if got := listed(); got != "" {
		t.Fatalf("listed %q before there is one", got)
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=tile", "wrong", strings.NewReader(fakeMP4("tile"))); code != http.StatusUnauthorized {
		t.Fatalf("without the token: got %d, want 401", code)
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=tile", "tok", strings.NewReader("no film")); code != http.StatusBadRequest {
		t.Fatalf("not an MP4: got %d, want 400", code)
	}
	for _, kind := range []string{"web", "tile"} {
		if code := postRunFile(t, ts, b.Meta.ID, "kind="+kind, "tok", strings.NewReader(fakeMP4(kind))); code != http.StatusOK {
			t.Fatalf("%s: got %d", kind, code)
		}
	}
	want := "/media/" + runstore.PublicRunID(b.Meta) + "/" + runstore.TileFilmFile
	if got := listed(); got != want {
		t.Fatalf("listed %q, want %q", got, want)
	}
	if code, body := getMedia(t, ts, b.Meta.ID, runstore.TileFilmFile); code != http.StatusOK || body != fakeMP4("tile") {
		t.Fatalf("tile film: got %d %q", code, body)
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=video&offset=0", "tok", strings.NewReader(webTestMaster)); code != http.StatusOK {
		t.Fatalf("new master: got %d", code)
	}
	if names := webDirEntries(t, b.Dir); len(names) != 0 {
		t.Fatalf("a new master left %v", names)
	}
	if got := listed(); got != "" {
		t.Fatalf("still listed: %q", got)
	}
}
