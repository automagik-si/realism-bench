package server_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

const runLimit = 1 << 20

// filesOf gives every file of a run with its content, and what the files count together.
func filesOf(t *testing.T, dir string) (map[string]string, int) {
	t.Helper()
	files, sum := map[string]string{}, 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // an unfinished upload that ended just now
		}
		files[strings.TrimPrefix(p, dir+"/")] = string(raw)
		sum += max(len(raw), 4<<10)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files, sum
}

func filler(n int) string { return strings.Repeat("0123456789abcdef", n/16+1)[:n] }

// withoutLength hides the size of a body, so the request does not name it.
type withoutLength struct{ io.Reader }

func TestUploadsOfARunHaveOneLimit(t *testing.T) {
	const limit = 4 << 20 // a light clip alone has more than 1 MB
	server.SetMaxRunBytes(t, limit)
	st, ts := webCopyServer(t)
	b := seedBlindRun(t, st, "model-a")
	writeFile(t, filepath.Join(b.Dir, "showcase.mp4"), fakeMP4(filler(1600<<10)))
	putLight(t, ts, b, lightFile("LIGHT", lightSize))
	putFile(t, filepath.Join(b.Dir, "web", "tile.mp4"), []byte(fakeMP4("TILE")))
	before, sum := filesOf(t, b.Dir)
	room := limit - sum
	if room < 100<<10 || room > 1500<<10 {
		t.Fatalf("the run has room for %d bytes", room)
	}
	film := len(before["showcase.mp4"])
	for _, tc := range []struct {
		name, query string
		body        io.Reader
	}{
		{"a new file", "kind=segments&name=x.mp4", strings.NewReader(filler(room + 1))},
		{"without a length", "kind=segments&name=x.mp4", withoutLength{strings.NewReader(filler(room + 1))}},
		{"a longer film", "kind=video", strings.NewReader(filler(film + room + 1))},
		{"one more part", fmt.Sprintf("kind=video&offset=%d", film), strings.NewReader(filler(room + 1))},
		{"one more part without a length", fmt.Sprintf("kind=video&offset=%d", film), withoutLength{strings.NewReader(filler(room + 1))}},
		{"a part far behind the end", fmt.Sprintf("kind=video&offset=%d", film+room), strings.NewReader("x")},
		{"a new file with a gap", fmt.Sprintf("kind=screenshots&name=x.png&offset=%d", room), strings.NewReader("x")},
		{"an offset above the limit", "kind=screenshots&name=x.png&offset=67108864", strings.NewReader("x")},
		{"the largest offset", "kind=screenshots&name=x.png&offset=9223372036854775807", strings.NewReader("x")},
		{"a copy of the film", "kind=segments&name=x.mp4&copy_from=showcase.mp4", nil},
		{"a web copy", "kind=web", strings.NewReader(fakeMP4(filler(room)))},
		{"a web copy without a length", "kind=web", withoutLength{strings.NewReader(fakeMP4(filler(room)))}},
	} {
		code, reply := postRunFileReply(t, ts, b.Meta.ID, tc.query, "tok", tc.body)
		if code != http.StatusRequestEntityTooLarge || !strings.Contains(reply, "the files of a run can have at most 4 MB together") {
			t.Errorf("%s: %d %s", tc.name, code, reply)
		}
		if after, _ := filesOf(t, b.Dir); !maps.Equal(before, after) {
			t.Fatalf("%s: the refused upload changed the run", tc.name)
		}
	}

	// Up to the limit everything works, also a part that is sent again when the run is full.
	last := filler(room)
	for range 2 {
		if code, reply := postRunFileReply(t, ts, b.Meta.ID, fmt.Sprintf("kind=video&offset=%d", film), "tok", strings.NewReader(last)); code != http.StatusOK {
			t.Fatalf("the last part: %d %s", code, reply)
		}
	}
	if _, sum := filesOf(t, b.Dir); sum > limit {
		t.Errorf("the run has %d bytes", sum)
	}
	if got := readFile(t, filepath.Join(b.Dir, "showcase.mp4")); got != before["showcase.mp4"]+last {
		t.Error("the film is not what was sent")
	}
}

func TestEmptyFilesCount(t *testing.T) {
	server.SetMaxRunBytes(t, 64<<10)
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	for i := range 20 {
		if postRunFile(t, ts, b.Meta.ID, fmt.Sprintf("kind=screenshots&name=%d.png", i), "tok", nil) == http.StatusRequestEntityTooLarge {
			return
		}
	}
	t.Error("a run can have any number of empty files")
}

func TestParallelUploadsShareTheLimit(t *testing.T) {
	server.SetMaxRunBytes(t, runLimit)
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	putFile(t, filepath.Join(b.Dir, "segments", "old.mp4"), []byte(filler(400<<10)))
	before, _ := filesOf(t, b.Dir)

	// Every request sends its first byte, and the rest only when all of them are open.
	// There is room for one of them.
	const requests = 2
	size := 400 << 10
	codes := make(chan int, requests)
	var bodies []*io.PipeWriter
	for i := range requests {
		r, w := io.Pipe()
		bodies = append(bodies, w)
		go func() {
			req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/submissions/%s/file?kind=segments&name=p%d.mp4", ts.URL, b.Meta.ID, i), r)
			if err != nil {
				t.Error(err)
			}
			req.Header.Set("Authorization", "Bearer tok")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				codes <- 0
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	for _, w := range bodies {
		if _, err := w.Write([]byte("0")); err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range bodies {
		go func() {
			_, _ = w.Write([]byte(filler(size)[1:])) // fails once the server has refused the request
			_ = w.Close()
		}()
	}
	got := map[int]int{}
	for range requests {
		select {
		case code := <-codes:
			got[code]++
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "an upload hangs: %v", got)
		}
	}
	after, sum := filesOf(t, b.Dir)
	if got[http.StatusOK] != 1 || got[http.StatusRequestEntityTooLarge] != 1 || sum > runLimit || len(after) != len(before)+1 {
		t.Errorf("answers %v, and the run has %d bytes and %d new files", got, sum, len(after)-len(before))
	}
}

// Unfinished uploads count for each other, and a refusal does not wait for the body.
func TestOpenUploadsHaveOneLimit(t *testing.T) {
	server.SetMaxRunBytes(t, runLimit)
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	start := func(name string, length int64) (*io.PipeWriter, chan int) {
		r, w := io.Pipe()
		t.Cleanup(func() { _ = w.CloseWithError(io.ErrUnexpectedEOF) })
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions/"+b.Meta.ID+"/file?kind=segments&name="+name, r)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = length
		req.Header.Set("Authorization", "Bearer tok")
		code := make(chan int, 1)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				code <- 0
				return
			}
			_ = resp.Body.Close()
			code <- resp.StatusCode
		}()
		return w, code
	}
	answer := func(code chan int, want int) {
		t.Helper()
		select {
		case got := <-code:
			if got != want {
				t.Errorf("got %d, want %d", got, want)
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "no answer")
		}
	}
	_, code := start("announced.mp4", runLimit)
	answer(code, http.StatusRequestEntityTooLarge) // nothing of the body was sent

	first, code := start("first.mp4", -1)
	if _, err := first.Write([]byte(filler(700 << 10))); err != nil {
		t.Fatal(err)
	}
	for arrived, end := false, time.Now().Add(20*time.Second); !arrived; time.Sleep(10 * time.Millisecond) {
		tmp, _ := filepath.Glob(filepath.Join(b.Dir, "segments", ".upload-*"))
		if len(tmp) == 1 {
			info, err := os.Stat(tmp[0])
			arrived = err == nil && info.Size() >= 600<<10
		}
		if time.Now().After(end) {
			t.Fatal("the first upload does not arrive")
		}
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=segments&name=second.mp4", "tok", withoutLength{strings.NewReader(filler(500 << 10))}); code != http.StatusRequestEntityTooLarge {
		t.Errorf("the second upload: %d", code)
	}
	_ = first.Close()
	answer(code, http.StatusOK)
}

// An upload that breaks off changes nothing, and the same part can be sent again.
func TestBrokenUploadCanGoOn(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedWebRun(t, st, "model-a")
	film := fakeMP4(filler(300 << 10))
	const part = 100 << 10
	send := func(from int) {
		t.Helper()
		if code := postRunFile(t, ts, b.Meta.ID, fmt.Sprintf("kind=video&offset=%d", from), "tok", strings.NewReader(film[from:min(from+part, len(film))])); code != http.StatusOK {
			t.Fatalf("part at %d: %d", from, code)
		}
	}
	for from := 0; from < len(film); from += part {
		before, _ := filesOf(t, b.Dir)
		r, w := io.Pipe()
		go func() {
			_, _ = w.Write([]byte(film[from:min(from+part/2, len(film))]))
			_ = w.CloseWithError(io.ErrUnexpectedEOF)
		}()
		req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/submissions/%s/file?kind=video&offset=%d", ts.URL, b.Meta.ID, from), r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("the broken upload got the answer %d", resp.StatusCode)
		}
		// The server notices it a little later.
		var after map[string]string
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if after, _ = filesOf(t, b.Dir); maps.Equal(before, after) {
				break
			}
		}
		if !maps.Equal(before, after) {
			t.Fatalf("the broken part at %d changed the run", from)
		}
		send(from)
	}
	if readFile(t, filepath.Join(b.Dir, "showcase.mp4")) != film {
		t.Error("the film is not what was sent")
	}
	send(0) // a client that starts again
	if got := readFile(t, filepath.Join(b.Dir, "showcase.mp4")); got != film[:part] {
		t.Errorf("a new film has %d bytes", len(got))
	}
}

// Both ways of the real client: parts for a server of today, everything in one request for an old one.
func TestRealClientAndTheLimit(t *testing.T) {
	oldChunk := client.ChunkSize
	client.ChunkSize = 50 << 10
	t.Cleanup(func() { client.ChunkSize = oldChunk })
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := seedRun(t, src, "r-glass-counter", "demo", "claude", "model-c", 60, 95)
	media := map[string]string{
		"showcase.mp4":       fakeMP4(filler(200 << 10)),
		"segments/seg_0.mp4": fakeMP4(filler(200 << 10)), // the same, so the client asks for a copy
		"segments/seg_1.mp4": fakeMP4(filler(120 << 10)),
		"screenshots/a.png":  filler(70 << 10),
		"offrail/b.png":      filler(10),
	}
	for name, body := range media {
		putFile(t, filepath.Join(b.Dir, filepath.FromSlash(name)), []byte(body))
	}
	b.Eval.VideoFile, b.Eval.SegmentVideos = "showcase.mp4", []string{"segments/seg_0.mp4", "segments/seg_1.mp4"}
	b.Eval.Screenshots, b.Eval.OffRailShots = []string{"screenshots/a.png"}, []string{"offrail/b.png"}

	for _, way := range []string{"parts", "one request"} {
		for _, limit := range []int64{runLimit, 400 << 10} {
			t.Run(fmt.Sprintf("%s up to %d", way, limit), func(t *testing.T) {
				server.SetMaxRunBytes(t, limit)
				st, ts := webCopyServer(t)
				target, uploads := ts.URL, 0
				if way == "one request" {
					to, _ := url.Parse(ts.URL)
					proxy := httputil.NewSingleHostReverseProxy(to)
					old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/api/v1/health" {
							fmt.Fprint(w, `{"ok":true}`)
							return
						}
						uploads++
						proxy.ServeHTTP(w, r)
					}))
					t.Cleanup(old.Close)
					target = old.URL
				}
				res, err := client.Submit(target, "tok", b)
				if limit != runLimit {
					if err == nil || !strings.Contains(err.Error(), "HTTP 413") || !strings.Contains(err.Error(), "the files of a run can have at most") {
						t.Fatalf("got %v", err)
					}
					runs, _ := filepath.Glob(filepath.Join(st.RunsDir(), "*", "*"))
					if way == "one request" && len(runs) != 0 {
						t.Errorf("%d runs are left", len(runs))
					}
					for _, dir := range runs {
						if _, sum := filesOf(t, dir); int64(sum) > limit {
							t.Errorf("the run has %d bytes", sum)
						}
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if way == "one request" && uploads != 1 {
					t.Errorf("%d requests", uploads)
				}
				dir, err := st.RunDir(res.RunID)
				if err != nil {
					t.Fatal(err)
				}
				for name, body := range media {
					if readFile(t, filepath.Join(dir, filepath.FromSlash(name))) != body {
						t.Errorf("%s differs", name)
					}
				}
			})
		}
	}
}

func TestJudgeReportsHaveOneLimit(t *testing.T) {
	st, ts := judgeTestServer(t)
	b := seedRun(t, st, "r-rain-window", "demo", "codex", "model-a", 60, 0)
	send := func(method, path string, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		reply, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(reply)
	}
	meta := runstore.RunMeta{Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B", StartedAt: time.Now().UTC()}
	routes := map[string]func(string) (int, string){
		"in a submission": func(report string) (int, string) { return postSubmission(t, ts, meta, true, report) },
		"/judge": func(report string) (int, string) {
			return send(http.MethodPatch, "/api/v1/submissions/"+b.Meta.ID+"/judge", report)
		},
		"/judges": func(report string) (int, string) {
			return send(http.MethodPatch, "/api/v1/submissions/"+b.Meta.ID+"/judges", report)
		},
	}
	const start = `{"judge_model":"claude-opus-5-6","overall":72,"summary":"`
	for name, post := range routes {
		runs, before := countRunDirs(t, st), map[string]string{}
		before, _ = filesOf(t, b.Dir)
		for what, report := range map[string]string{
			"a long text": start + strings.Repeat("x", 512<<10) + `"}`,
			"many spaces": start + `x"}` + strings.Repeat(" ", 512<<10),
		} {
			code, reply := post(report)
			var got struct{ Error string }
			_ = json.Unmarshal([]byte(reply), &got)
			if code != http.StatusRequestEntityTooLarge || got.Error != "the judge report is larger than 512 KB" {
				t.Errorf("%s, %s: %d %s", name, what, code, reply)
			}
		}
		if after, _ := filesOf(t, b.Dir); countRunDirs(t, st) != runs || !maps.Equal(before, after) {
			t.Errorf("%s: a refused report left something", name)
		}
		// The largest report that is allowed gets another answer, whatever that is on this route.
		largest := start + `x"}`
		largest += string(bytes.Repeat([]byte(" "), 512<<10-len(largest)))
		if code, reply := post(largest); code == http.StatusRequestEntityTooLarge || strings.Contains(reply, "larger than") {
			t.Errorf("%s, exactly 512 KB: %d %s", name, code, reply)
		}
	}
}
