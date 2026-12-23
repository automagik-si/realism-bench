package server

import (
	"bytes"
	"context"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func storedCache(dir string) *frameCache {
	c := newFrameCache()
	c.disk = &frameStore{dir: dir, limit: frameStoreBytes}
	return c
}

func storedFiles(t *testing.T, dir string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestSmallFramesSurviveARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), frameStoreDir)
	raw := framePNG(t, image.NewRGBA(image.Rect(0, 0, 640, 360)))
	k := keyOf("screenshots/cp_0.png", raw)
	k.modTime = time.Unix(1000, 0)
	first, _ := storedCache(dir).load(context.Background(), k, counted(raw))
	if len(first) == 0 || len(storedFiles(t, dir)) != 1 {
		t.Fatalf("%d bytes made, files %v", len(first), storedFiles(t, dir))
	}
	again := func(k frameKey) (small []byte, read int64) {
		f := counted(raw)
		small, _ = storedCache(dir).load(context.Background(), k, f)
		return small, f.read.Load()
	}
	if small, read := again(k); read != 0 || !bytes.Equal(small, first) {
		t.Errorf("after a restart %d bytes of the original were read again", read)
	}
	// Every part of the key matters: a changed original, another width, picture or run.
	for what, change := range map[string]func(*frameKey){
		"time":  func(k *frameKey) { k.modTime = k.modTime.Add(time.Nanosecond) },
		"size":  func(k *frameKey) { k.size++ },
		"width": func(k *frameKey) { k.width = 480 },
		"file":  func(k *frameKey) { k.rel = "screenshots/cp_1.png" },
		"run":   func(k *frameKey) { k.run = "r-wet-lot/b" },
	} {
		other := k
		change(&other)
		if _, read := again(other); read == 0 {
			t.Errorf("another %s got the small frame of the first", what)
		}
	}
	// A file without its end is made again.
	name := storedCache(dir).disk.path(k)
	if err := os.WriteFile(name, first[:len(first)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if small, read := again(k); read == 0 || !bytes.Equal(small, first) {
		t.Error("half a file was served")
	}
	// Without a usable folder the frames are still made.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if small, _ := storedCache(filepath.Join(file, "x")).load(context.Background(), k, counted(raw)); !bytes.Equal(small, first) {
		t.Error("no small frame without a folder for it")
	}
}

func TestFrameStoreStaysWithinItsLimit(t *testing.T) {
	dir := t.TempDir()
	d := &frameStore{dir: dir, limit: 10_000}
	old, fresh := filepath.Join(dir, frameTempPrefix+"old"), filepath.Join(dir, frameTempPrefix+"fresh")
	for _, name := range []string{old, fresh} {
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	small := append([]byte{0xff, 0xd8}, make([]byte, 996)...)
	small = append(small, 0xff, 0xd9)
	key := func(i int) frameKey { return frameKey{run: "r/a", rel: strconv.Itoa(i), width: 320} }
	for i := range 25 {
		if i == 12 {
			d = &frameStore{dir: dir, limit: 10_000} // a restart does not forget what lies there
		}
		d.write(key(i), small)
		at := time.Now().Add(time.Duration(i-100) * time.Second)
		if err := os.Chtimes(d.path(key(i)), at, at); err != nil {
			t.Fatal(err)
		}
		var held int64
		for _, name := range storedFiles(t, dir) {
			if info, err := os.Stat(name); err == nil {
				held += info.Size()
			}
		}
		if held > 10_001 { // and the fresh temporary file
			t.Fatalf("%d bytes after %d frames", held, i+1)
		}
	}
	if d.read(key(0)) != nil || d.read(key(23)) == nil {
		t.Error("the oldest frames must go first")
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("what a crash left behind is still there")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a file that is being written was removed")
	}
}

// A client that has left costs nothing, and takes nothing away from those who still wait.
func TestClientsThatLeaveCostNothing(t *testing.T) {
	c := newFrameCache()
	raw := framePNG(t, image.NewRGBA(image.Rect(0, 0, 640, 360)))
	for range cap(c.slots) {
		c.slots <- struct{}{} // all are busy
	}
	queued := func(n int) {
		t.Helper()
		for start := time.Now(); ; time.Sleep(time.Millisecond) {
			c.mu.Lock()
			waiting := 0
			for _, job := range c.jobs {
				waiting += job.waiting
			}
			c.mu.Unlock()
			if waiting == n {
				return
			}
			if time.Since(start) > 10*time.Second {
				t.Fatalf("%d clients wait, want %d", waiting, n)
			}
		}
	}
	ctx, leave := context.WithCancel(context.Background())
	gone := counted(raw)
	var clients sync.WaitGroup
	for i := range frameMaxJobs {
		clients.Go(func() { c.load(ctx, keyOf(strconv.Itoa(i), raw), gone) })
	}
	queued(frameMaxJobs)
	stays := counted(raw)
	var small []byte
	clients.Go(func() { small, _ = c.load(context.Background(), keyOf("0", raw), stays) })
	queued(frameMaxJobs + 1)
	leave()
	queued(1)
	for range cap(c.slots) {
		<-c.slots
	}
	clients.Wait()
	if gone.read.Load() != 0 {
		t.Errorf("%d bytes read for clients that had left", gone.read.Load())
	}
	if len(small) == 0 || len(c.jobs) != 0 {
		t.Errorf("the client that stayed got %d bytes, %d jobs left", len(small), len(c.jobs))
	}
	// Also when a slot is free at once.
	for i := range 50 {
		c.load(ctx, keyOf("late"+strconv.Itoa(i), raw), gone)
	}
	if gone.read.Load() != 0 || len(c.jobs) != 0 {
		t.Errorf("%d bytes read for requests that were over before they began", gone.read.Load())
	}
}

func TestOneProcessorStaysFree(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	for procs, want := range map[int]int{1: 1, 2: 1, 3: 2, 16: 2} {
		runtime.GOMAXPROCS(procs)
		if got := cap(newFrameCache().slots); got != want {
			t.Errorf("%d processors: %d frames at a time, want %d", procs, got, want)
		}
	}
}

func frameRun(t *testing.T, st *runstore.Store, name string, passed bool, raw []byte) string {
	t.Helper()
	id := "r-wet-lot/" + name
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(id))
	if err := os.MkdirAll(filepath.Join(dir, "screenshots"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "screenshots", "cp_0.png"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: "r-wet-lot", Harness: "codex", Model: "example-" + name}); err != nil {
		t.Fatal(err)
	}
	shots := []string{"screenshots/cp_0.png", "../meta.json", "meta.json", "showcase.mp4"}
	if err := st.SaveEval(dir, runstore.EvalReport{RunID: id, Passed: passed, CheckpointShots: shots}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestFramesAreMadeAheadOnlyForShownRuns(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	raw := framePNG(t, image.NewRGBA(image.Rect(0, 0, 1920, 1080)))
	shown, hidden := frameRun(t, st, "shown", true, raw), frameRun(t, st, "hidden", false, raw)
	broken := frameRun(t, st, "broken", true, []byte("not a png"))
	s := New(Options{Store: st, ValidRunsOnly: true})
	defer s.Close()
	dir := filepath.Join(st.Root, frameStoreDir)

	// Nothing is made while a visitor waits.
	s.frames.jobs[frameKey{}] = &frameJob{}
	ctx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
	s.sweepFrames(ctx, map[frameKey]bool{})
	stop()
	if files := storedFiles(t, dir); len(files) != 0 {
		t.Errorf("made while a visitor was waiting: %v", files)
	}
	delete(s.frames.jobs, frameKey{})

	tried := map[frameKey]bool{}
	s.sweepFrames(context.Background(), tried)
	if files := storedFiles(t, dir); len(files) != 3 {
		t.Fatalf("%d files, want the three sizes of the one good frame: %v", len(files), files)
	}
	for k := range tried {
		if k.run == hidden {
			t.Error("a frame of a hidden run was opened")
		}
		if k.run != shown && k.run != broken {
			t.Errorf("unknown run %q", k.run)
		}
	}
	// The next round and a restart find the work done.
	s.frames.slots = nil // nobody can take one: any work would wait for ever
	done := make(chan struct{})
	go func() { defer close(done); s.sweepFrames(context.Background(), tried) }()
	within(t, "a second round without work", done)

	get := func(s *Server, id, query string) *httptest.ResponseRecorder {
		ctx, stop := context.WithTimeout(context.Background(), 2*time.Second) // work would wait for ever
		defer stop()
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/media/"+id+"/screenshots/cp_0.png"+query, nil))
		return w
	}
	fresh := New(Options{Store: st, ValidRunsOnly: true})
	defer fresh.Close()
	fresh.frames.slots = nil
	for _, width := range []string{"320", "640", "1280"} {
		if w := get(fresh, shown, "?w="+width); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" {
			t.Errorf("w=%s after a restart: %d, %v", width, w.Code, w.Header())
		}
	}
	// A run that is withdrawn takes its small frames with it, though they still lie on the disk.
	if err := st.SaveEval(filepath.Join(st.RunsDir(), filepath.FromSlash(shown)), runstore.EvalReport{RunID: shown}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{shown, hidden} {
		if w := get(fresh, id, "?w=320"); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", id, w.Code)
		}
	}
}

// The whole way through the media address: with a full queue nobody gets the original by surprise.
func TestAFullQueueNeverSendsTheOriginal(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	raw := framePNG(t, image.NewRGBA(image.Rect(0, 0, 1920, 1080)))
	id := frameRun(t, st, "shown", true, raw)
	s := New(Options{Store: st})
	defer s.Close()
	for i := range frameMaxJobs {
		s.frames.jobs[frameKey{width: i}] = &frameJob{done: make(chan struct{})}
	}
	get := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/media/"+id+"/screenshots/cp_0.png"+query, nil))
		return w
	}
	if w := get("?w=320"); w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Retry-After") == "" || w.Body.Len() > 100 {
		t.Errorf("got %d, %v, %d bytes", w.Code, w.Header(), w.Body.Len())
	}
	if w := get(""); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), raw) {
		t.Errorf("whoever asks for the original got %d, %d bytes", w.Code, w.Body.Len())
	}
}
