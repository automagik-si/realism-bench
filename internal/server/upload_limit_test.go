package server_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime/multipart"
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
	filmRoom := room + 4<<10 // the tile film goes with the old film
	for _, tc := range []struct {
		name, query string
		body        io.Reader
	}{
		{"a new file", "kind=segments&name=x.mp4", strings.NewReader(filler(room + 1))},
		{"without a length", "kind=segments&name=x.mp4", withoutLength{strings.NewReader(filler(room + 1))}},
		{"a longer film", "kind=video", strings.NewReader(filler(film + filmRoom + 1))},
		{"one more part", fmt.Sprintf("kind=video&offset=%d", film), strings.NewReader(filler(filmRoom + 1))},
		{"one more part without a length", fmt.Sprintf("kind=video&offset=%d", film), withoutLength{strings.NewReader(filler(filmRoom + 1))}},
		{"a part far behind the end", fmt.Sprintf("kind=video&offset=%d", film+filmRoom), strings.NewReader("x")},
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
	last := filler(filmRoom)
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

// openUpload sends a request whose body is what the test writes. The answer is 0 if there is none.
func openUpload(t *testing.T, ts *httptest.Server, runID, query string, length int64) (*io.PipeWriter, chan int) {
	t.Helper()
	r, w := io.Pipe()
	t.Cleanup(func() { _ = w.CloseWithError(io.ErrUnexpectedEOF) })
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions/"+runID+"/file?"+query, r)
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

func wantAnswer(t *testing.T, code chan int, want int) {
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

// arrivedUpload waits until the server has stored so much of an unfinished upload, and gives its file.
func arrivedUpload(t *testing.T, dir string, bytes int64) string {
	t.Helper()
	for timedOut := hangtest.TimedOut(); ; time.Sleep(10 * time.Millisecond) {
		here, _ := filepath.Glob(filepath.Join(dir, ".upload-*"))
		below, _ := filepath.Glob(filepath.Join(dir, "*", ".upload-*"))
		for _, name := range append(here, below...) {
			if info, err := os.Stat(name); err == nil && info.Size() >= bytes {
				return name
			}
		}
		select {
		case <-timedOut:
			hangtest.Fatalf(t, "the upload does not arrive")
		default:
		}
	}
}

// Unfinished uploads count for each other, and a refusal does not wait for the body.
func TestOpenUploadsHaveOneLimit(t *testing.T) {
	server.SetMaxRunBytes(t, runLimit)
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	_, code := openUpload(t, ts, b.Meta.ID, "kind=segments&name=announced.mp4", runLimit)
	wantAnswer(t, code, http.StatusRequestEntityTooLarge) // nothing of the body was sent

	first, code := openUpload(t, ts, b.Meta.ID, "kind=segments&name=first.mp4", -1)
	if _, err := first.Write([]byte(filler(700 << 10))); err != nil {
		t.Fatal(err)
	}
	arrivedUpload(t, b.Dir, 600<<10)
	if code := postRunFile(t, ts, b.Meta.ID, "kind=segments&name=second.mp4", "tok", withoutLength{strings.NewReader(filler(500 << 10))}); code != http.StatusRequestEntityTooLarge {
		t.Errorf("the second upload: %d", code)
	}
	_ = first.Close()
	wantAnswer(t, code, http.StatusOK)
}

// The body has no end here, so an answer means that the server did not want all of it.
func TestUploadWithoutLengthIsRefusedEarly(t *testing.T) {
	const limit = 4 << 20
	server.SetMaxRunBytes(t, limit)
	st, ts := webCopyServer(t)
	b := seedBlindRun(t, st, "model-a")
	putFile(t, filepath.Join(b.Dir, "segments", "big.mp4"), []byte(filler(limit-1<<20)))
	before, sum := filesOf(t, b.Dir)
	for _, query := range []string{
		fmt.Sprintf("kind=screenshots&name=x.png&offset=%d", limit-sum),
		"kind=light&name=seg_0.mp4", // always has more than 1 MB
	} {
		w, code := openUpload(t, ts, b.Meta.ID, query, -1)
		go func() { _, _ = w.Write([]byte(filler(300 << 10))) }() // so much is read before an answer in any case
		wantAnswer(t, code, http.StatusRequestEntityTooLarge)
	}
	if after, _ := filesOf(t, b.Dir); !maps.Equal(before, after) {
		t.Error("the refused uploads changed the run")
	}
}

// The total is what lies on the disk, so a new server knows it.
func TestLimitSurvivesARestart(t *testing.T) {
	server.SetMaxRunBytes(t, runLimit)
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	if code := postRunFile(t, ts, b.Meta.ID, "kind=segments&name=a.mp4", "tok", strings.NewReader(filler(700<<10))); code != http.StatusOK {
		t.Fatal(code)
	}
	ts.Close()
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"})
	t.Cleanup(srv.Close)
	again := httptest.NewServer(srv.Handler())
	t.Cleanup(again.Close)
	for size, want := range map[int]int{400 << 10: http.StatusRequestEntityTooLarge, 200 << 10: http.StatusOK} {
		if code := postRunFile(t, again, b.Meta.ID, "kind=segments&name=b.mp4", "tok", strings.NewReader(filler(size))); code != want {
			t.Errorf("%d bytes: %d, want %d", size, code, want)
		}
	}
}

// While one run is busy, the others go on.
func TestBusyRunHoldsUpNoOther(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"})
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	busy, other := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90), seedRun(t, st, "r-glass-counter", "demo", "codex", "model-b", 60, 90)
	unlock := server.LockRunFolder(srv, busy.Dir)
	blocked, waits := openUpload(t, ts, busy.Meta.ID, "kind=segments&name=a.mp4", 1)
	time.Sleep(200 * time.Millisecond) // it waits for the run now; if not, the test only proves less
	w, code := openUpload(t, ts, other.Meta.ID, "kind=segments&name=a.mp4", 1)
	go func() { _, _ = w.Write([]byte("x")) }()
	select {
	case got := <-code:
		if got != http.StatusOK {
			t.Errorf("the other run: %d", got)
		}
	case <-hangtest.TimedOut():
		unlock()
		hangtest.Fatalf(t, "the other run has to wait")
	}
	unlock()
	go func() { _, _ = blocked.Write([]byte("x")) }()
	wantAnswer(t, waits, http.StatusOK)
}

type formFile struct{ field, name, body string }

// postForm sends a submission in one request.
func postForm(t *testing.T, ts *httptest.Server, fields map[string]string, files ...formFile) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for name, text := range fields {
		_ = mw.WriteField(name, text)
	}
	for _, f := range files {
		w, err := mw.CreateFormFile(f.field, f.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, f.body)
	}
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reply, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(reply)
}

func TestSubmissionInOneRequestHasTheLimit(t *testing.T) {
	const meta, eval = `{"task":"r-rain-window","suite_version":"2.0","user":"demo","harness":"omp","model":"Qwen/Qwen4-35B-A3B"}`, `{"passed":true}`
	const full = "the files of a run can have at most"
	growing := `{"passed":true,"fps_windows":[{}` + strings.Repeat(",{}", 20000) + `]}` // 60 KB, and 3 MB on the disk
	var empty []formFile
	for i := range 300 {
		empty = append(empty, formFile{"screenshots", fmt.Sprintf("%d.png", i), ""})
	}
	for _, tc := range []struct {
		name   string
		fields map[string]string
		files  []formFile
		want   string // "" for a run that is stored
	}{
		{name: "small", fields: map[string]string{"meta": meta, "eval": eval}, files: []formFile{{"video", "v.mp4", "film"}, {"screenshots", "a.png", "a"}, {"segments", "s.mp4", "s"}}},
		{name: "a report that grows", fields: map[string]string{"meta": meta, "eval": growing}, want: full},
		{name: "many empty files", fields: map[string]string{"meta": meta, "eval": eval}, files: empty, want: full},
		{name: "no room for the reports", fields: map[string]string{"meta": meta, "eval": eval}, files: []formFile{{"video", "v.mp4", filler(runLimit - 5<<10)}}, want: full},
		{name: "two films", fields: map[string]string{"meta": meta, "eval": eval}, files: []formFile{{"video", "v.mp4", filler(600 << 10)}, {"segments", "s.mp4", filler(420 << 10)}}, want: full},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server.SetMaxRunBytes(t, runLimit)
			st, ts := webCopyServer(t)
			code, reply := postForm(t, ts, tc.fields, tc.files...)
			checkSubmission(t, st, code, reply, tc.want)
		})
	}

	// These have room, but the texts are too large.
	for _, tc := range []struct{ name, field, want string }{
		{"meta", strings.TrimSuffix(meta, "}") + `,"x":"` + filler(2<<20) + `"}`, "the meta field is larger than 2 MB"},
		{"eval", `{"passed":true,"x":"` + filler(2<<20) + `"}`, "the eval field is larger than 2 MB"},
		{"judge", `{"x":"` + filler(12<<20) + `"}`, "the text fields of the submission are too large"},
	} {
		t.Run("the text "+tc.name, func(t *testing.T) {
			server.SetSubmitMemory(t, 1<<20) // the form may have 10 MB more
			st, ts := webCopyServer(t)
			fields := map[string]string{"meta": meta, "eval": eval}
			fields[tc.name] = tc.field
			code, reply := postForm(t, ts, fields)
			checkSubmission(t, st, code, reply, tc.want)
		})
	}

	t.Run("the announced size", func(t *testing.T) {
		server.SetMaxRunBytes(t, runLimit)
		_, ts := webCopyServer(t)
		r, w := io.Pipe()
		t.Cleanup(func() { _ = w.Close() })
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/submissions", r)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = runLimit + 1
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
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
		wantAnswer(t, code, http.StatusRequestEntityTooLarge)
	})
}

// No run may silently lose a file.
func TestSubmissionRefusesFilesWithoutAName(t *testing.T) {
	st, ts := webCopyServer(t)
	fields := map[string]string{"meta": `{"task":"r-rain-window","suite_version":"2.0","user":"demo","harness":"omp","model":"Qwen/Qwen4-35B-A3B"}`, "eval": `{"passed":true}`}
	names := []string{"", ".", "..", "/", "a/..", " ", "a\tb.png", "a\u0085b.png", strings.Repeat("a", 252) + ".png"}
	refused := []formFile{{"video", "", "x"}}
	for _, kind := range []string{"screenshots", "offrail", "segments"} {
		for _, name := range names {
			refused = append(refused, formFile{kind, name, "x"})
		}
	}
	for _, f := range refused {
		code, reply := postForm(t, ts, fields, formFile{f.field, "good.png", "x"}, f)
		if code != http.StatusBadRequest || !strings.Contains(reply, "missing or invalid file name in "+f.field) {
			t.Errorf("%s %q: got %d %s", f.field, f.name, code, reply)
		}
	}
	if n := countRunDirs(t, st); n != 0 {
		t.Errorf("%d runs, want 0", n)
	}
	// The name of the video was never used, and a folder in front of a name does not matter.
	longest := strings.Repeat("a", 251) + ".png"
	if code, reply := postForm(t, ts, fields, formFile{"video", ".", "x"}, formFile{"screenshots", "a/b.png", "x"}, formFile{"screenshots", longest, "x"}); code != http.StatusCreated {
		t.Errorf("got %d %s", code, reply)
	}

	// A file that is sent alone has the same rules.
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	for _, name := range append(names, longest) {
		want := http.StatusBadRequest
		if name == longest {
			want = http.StatusOK
		}
		if code := postRunFile(t, ts, b.Meta.ID, "kind=screenshots&name="+url.QueryEscape(name), "tok", strings.NewReader("x")); code != want {
			t.Errorf("%q alone: got %d, want %d", name, code, want)
		}
	}
}

func checkSubmission(t *testing.T, st *runstore.Store, code int, reply, refusal string) {
	t.Helper()
	want, runs := http.StatusCreated, 1
	if refusal != "" {
		want, runs = http.StatusRequestEntityTooLarge, 0
	}
	if code != want || !strings.Contains(reply, refusal) {
		t.Errorf("got %d %s, want %d with %q", code, reply, want, refusal)
	}
	if n := countRunDirs(t, st); n != runs {
		t.Errorf("%d runs, want %d", n, runs)
	}
}

func patchRun(t *testing.T, ts *httptest.Server, runID, route, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/submissions/"+runID+"/"+route, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reply, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(reply)
}

// Reports, recipes and the orchestration are files of the run too.
func TestLaterReportsHaveTheLimit(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	report := func(judge string) string {
		return `{"judge_model":"` + judge + `","overall":72,"summary":"` + filler(100<<10) + `"}`
	}
	changes := []struct{ route, body string }{
		{"judges", report("claude-opus-5-6")},
		{"judge", report("claude-opus-5-6")},
		{"recipe", `{"id":"rack/x","badge":"` + filler(100<<10) + `"}`},
		{"orchestration", `{"tool_calls_total":3}`},
	}
	_, sum := filesOf(t, b.Dir)
	server.SetMaxRunBytes(t, int64(sum))
	putFile(t, filepath.Join(b.Dir, "segments", "one-more.mp4"), nil) // now it is full
	before, _ := filesOf(t, b.Dir)
	for _, c := range changes {
		if code, reply := patchRun(t, ts, b.Meta.ID, c.route, c.body); code != http.StatusRequestEntityTooLarge || !strings.Contains(reply, "the files of a run can have at most") {
			t.Errorf("%s on a full run: %d %s", c.route, code, reply)
		}
	}
	if after, _ := filesOf(t, b.Dir); !maps.Equal(before, after) {
		t.Error("a refused change was stored")
	}

	server.SetMaxRunBytes(t, runLimit)
	for _, c := range changes {
		if code, reply := patchRun(t, ts, b.Meta.ID, c.route, c.body); code != http.StatusOK {
			t.Errorf("%s with room: %d %s", c.route, code, reply)
		}
	}

	// All reports of a panel are one file, which is read for every list.
	server.SetMaxRunBytes(t, 4<<30)
	grows := `","overall":72,"criteria":[{}` + strings.Repeat(",{}", 150000) + `]}` // 450 KB, and 7 MB on the disk
	for i := range 10 {
		before := readFile(t, filepath.Join(b.Dir, "judges.json"))
		code, reply := patchRun(t, ts, b.Meta.ID, "judges", fmt.Sprintf(`{"judge_model":"judge-%d%s`, i, grows))
		if code == http.StatusOK {
			continue
		}
		if code != http.StatusRequestEntityTooLarge || !strings.Contains(reply, "a JSON file of a run can have at most 16 MB") {
			t.Fatalf("%d %.200s", code, reply)
		}
		if i == 0 || readFile(t, filepath.Join(b.Dir, "judges.json")) != before {
			t.Error("the refused report changed the file")
		}
		return
	}
	t.Error("a run can have any number of panel reports")
}

// A refusal leaves no new folder either.
func TestRefusedUploadLeavesNoFolder(t *testing.T) {
	server.SetMaxRunBytes(t, runLimit)
	st, ts := webCopyServer(t)
	b := seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 60, 90)
	folder := filepath.Join(b.Dir, "offrail")
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if code := postRunFile(t, ts, b.Meta.ID, "kind=offrail&name=x.png", "tok", withoutLength{strings.NewReader(filler(runLimit + 1))}); code != http.StatusRequestEntityTooLarge {
		t.Error(code)
	}
	if _, err := os.Stat(folder); err == nil {
		t.Error("the folder is there")
	}
}

// An upload that breaks off changes nothing, and the same part can be sent again.
func TestBrokenUploadCanGoOn(t *testing.T) {
	st, ts := webCopyServer(t)
	b := seedWebRun(t, st, "model-a")
	film := fakeMP4(filler(250 << 10))
	const part = 100 << 10
	send := func(from int) {
		t.Helper()
		if code := postRunFile(t, ts, b.Meta.ID, fmt.Sprintf("kind=video&offset=%d", from), "tok", strings.NewReader(film[from:min(from+part, len(film))])); code != http.StatusOK {
			t.Fatalf("part at %d: %d", from, code)
		}
	}
	for from := 0; from < len(film); from += part {
		before, _ := filesOf(t, b.Dir)
		w, code := openUpload(t, ts, b.Meta.ID, fmt.Sprintf("kind=video&offset=%d", from), -1)
		if _, err := w.Write([]byte(film[from : from+(min(part, len(film)-from))/2])); err != nil {
			t.Fatal(err)
		}
		tmp := arrivedUpload(t, b.Dir, 16<<10) // so the server has begun to write
		_ = w.CloseWithError(io.ErrUnexpectedEOF)
		wantAnswer(t, code, 0)
		for timedOut := hangtest.TimedOut(); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(tmp); errors.Is(err, fs.ErrNotExist) {
				break
			}
			select {
			case <-timedOut:
				hangtest.Fatalf(t, "the server keeps the broken part")
			default:
			}
		}
		if after, _ := filesOf(t, b.Dir); !maps.Equal(before, after) {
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
