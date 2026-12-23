package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
)

// Nothing is sent without -send, never to another machine without -public, never twice, and never
// for a segment that has changed.
func TestUploadIsCareful(t *testing.T) {
	var posts []string
	segment := int64(5000)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.FormatInt(segment, 10))
			return
		}
		body, _ := io.ReadAll(r.Body)
		posts = append(posts, r.URL.String()+" "+string(body)+" "+r.Header.Get("Authorization"))
	}))
	defer ts.Close()
	out := t.TempDir()
	t.Setenv("REALISM_BENCH_SUBMIT_TOKEN", "tok")
	c := clip{Run: "r-wet-lot/1", Segment: "seg_0.mp4", SegmentBytes: segment, ClipBytes: 4}
	info, _ := json.Marshal(c)
	for name, body := range map[string]string{c.file(out): "film", c.file(out) + ".json": string(info)} {
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := uploadAll(ts.URL, out, 0, false, false); err != nil || len(posts) != 0 {
		t.Fatalf("dry run: err=%v, sent %v", err, posts)
	}
	if err := uploadAll("https://example.com", out, 0, true, false); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a public server without -public: %v", err)
	}
	segment++
	if err := uploadOne(ts.URL, "tok", out, c); err == nil || len(posts) != 0 {
		t.Fatalf("a changed segment: err=%v, sent %v", err, posts)
	}
	segment--
	for range 2 {
		if err := uploadAll(ts.URL, out, 0, true, false); err != nil {
			t.Fatal(err)
		}
	}
	want := "/api/v1/submissions/r-wet-lot/1/file?kind=light&name=seg_0.mp4 film Bearer tok"
	if len(posts) != 1 || posts[0] != want {
		t.Fatalf("sent %q, want once %q", posts, want)
	}
}

// A tile film goes to its own place, and its source is the web copy.
func TestUploadOfATileFilm(t *testing.T) {
	var asked []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.String())
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "9")
		}
	}))
	defer ts.Close()
	out := t.TempDir()
	c := clip{Run: "r-wet-lot/1", Segment: tileName, SegmentBytes: 9, ClipBytes: 4}
	if err := os.WriteFile(c.file(out), []byte("film"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := uploadOne(ts.URL, "tok", out, c); err != nil {
		t.Fatal(err)
	}
	want := "HEAD /media/r-wet-lot/1/web/showcase.mp4, POST /api/v1/submissions/r-wet-lot/1/file?kind=tile"
	if got := strings.Join(asked, ", "); got != want {
		t.Fatalf("asked %q, want %q", got, want)
	}
}
