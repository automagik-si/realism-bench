package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countedFile is a stored frame that counts the bytes read from it, and can hold its readers back.
type countedFile struct {
	*bytes.Reader
	read *atomic.Int64
	hold chan struct{}
}

func (f countedFile) Read(p []byte) (int, error) {
	if f.hold != nil {
		<-f.hold
	}
	n, err := f.Reader.Read(p)
	f.read.Add(int64(n))
	return n, err
}

func (f countedFile) WriteTo(w io.Writer) (int64, error) {
	return io.Copy(w, struct{ io.Reader }{f})
}

func counted(raw []byte) countedFile {
	return countedFile{Reader: bytes.NewReader(raw), read: &atomic.Int64{}}
}

func framePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func keyOf(rel string, raw []byte) frameKey {
	return frameKey{run: "r-wet-lot/a", rel: rel, width: 320, size: int64(len(raw))}
}

func within(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s did not finish", what)
	}
}

// stuckClient never reads its answer until it is let go.
type stuckClient struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	let     chan struct{}
	once    sync.Once
}

func (w *stuckClient) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.writing) })
	<-w.let
	return w.ResponseRecorder.Write(p)
}

func TestSlowReadersDoNotStopOtherFrames(t *testing.T) {
	c := newFrameCache()
	raw := framePNG(t, image.NewRGBA(image.Rect(0, 0, 640, 360)))
	req := httptest.NewRequest(http.MethodGet, "/media/x?w=320", nil)
	let := make(chan struct{})
	var stuck sync.WaitGroup
	for i := range cap(c.slots) + 1 {
		w := &stuckClient{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), let: let}
		stuck.Go(func() {
			c.serveSmallFrame(w, req, keyOf("screenshots/slow_"+strconv.Itoa(i)+".png", raw), counted(raw))
		})
		within(t, "a client that does not read", w.writing)
	}
	close(let)
	stuck.Wait()
}

func TestOneFrameIsMadeOnceForManyClients(t *testing.T) {
	c := newFrameCache()
	raw := framePNG(t, image.NewRGBA(image.Rect(0, 0, 640, 360)))
	f := counted(raw)
	f.hold = make(chan struct{})
	k := keyOf("screenshots/cp_0.png", raw)
	var clients sync.WaitGroup
	var got atomic.Int64
	ask := func(file countedFile) {
		if small, _ := c.load(context.Background(), k, file); len(small) > 0 {
			got.Add(1)
		}
	}
	clients.Go(func() { ask(f) })
	for len(c.slots) == 0 {
		time.Sleep(time.Millisecond)
	}
	others := counted(raw)
	for range 200 {
		clients.Go(func() { ask(others) })
	}
	close(f.hold)
	clients.Wait()
	if got.Load() != 201 || others.read.Load() != 0 {
		t.Errorf("%d of 201 clients got the frame, and the others read %d bytes themselves", got.Load(), others.read.Load())
	}
}

func TestTooManyFramesAtOnceGetTheOriginal(t *testing.T) {
	c := newFrameCache()
	raw := framePNG(t, image.NewRGBA(image.Rect(0, 0, 640, 360)))
	hold := make(chan struct{})
	var clients sync.WaitGroup
	for i := range frameMaxJobs {
		f := counted(raw)
		f.hold = hold
		clients.Go(func() { c.load(context.Background(), keyOf(strconv.Itoa(i), raw), f) })
	}
	jobs := func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.jobs)
	}
	for jobs() < frameMaxJobs {
		time.Sleep(time.Millisecond)
	}
	late := counted(raw)
	k := keyOf("late", raw)
	refused := make(chan struct{})
	go func() {
		defer close(refused)
		if small, known := c.load(context.Background(), k, late); small != nil || known || late.read.Load() != 0 {
			t.Error("a full queue still took work, or said that this frame can never be made")
		}
	}()
	within(t, "a request beyond the queue", refused)
	ask := func(query string, raw []byte) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		if !c.serveSmallFrame(w, httptest.NewRequest(http.MethodGet, "/media/x?"+query, nil), keyOf("screenshots/late.png", raw), counted(raw)) {
			w.Code = 0 // the caller sends the original
		}
		return w
	}
	if w := ask("w=320", raw); w.Code != 0 || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("a visitor got %d, %v instead of the original that no cache keeps", w.Code, w.Header())
	}
	if w := ask("w=320&share=1", raw); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("a link preview got %d, %v", w.Code, w.Header())
	}
	close(hold)
	clients.Wait()
	if small, _ := c.load(context.Background(), k, late); len(small) == 0 {
		t.Error("the frame that was turned away was remembered as one that cannot be made")
	}
	if n := jobs(); n != 0 {
		t.Errorf("%d jobs were left behind", n)
	}
	if w := ask("w=320&share=1", raw); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("later, a link preview got %d, %v", w.Code, w.Header())
	}
	for _, query := range []string{"w=320", "w=320&share=1"} {
		if w := ask(query, []byte("not a png")); w.Code != 0 || w.Header().Get("Cache-Control") != "" {
			t.Errorf("a file that never works got %d, %v, as if it were worth another try", w.Code, w.Header())
		}
	}
}

// A file that cannot be shrunk is read once, and one that is too large only as far as its header.
func TestUnusableFramesCostLittle(t *testing.T) {
	small := framePNG(t, image.NewRGBA(image.Rect(0, 0, 640, 360)))
	bomb := bytes.Clone(small) // a header that promises 60,000 x 60,000 pixels
	binary.BigEndian.PutUint32(bomb[16:], 60000)
	binary.BigEndian.PutUint32(bomb[20:], 60000)
	binary.BigEndian.PutUint32(bomb[29:], crc32.ChecksumIEEE(bomb[12:29]))
	deep := image.NewRGBA64(image.Rect(0, 0, 640, 360))
	noise := uint32(1)
	for i := range deep.Pix {
		noise = noise*1664525 + 1013904223
		deep.Pix[i] = uint8(noise >> 24)
	}
	for i := 6; i < len(deep.Pix); i += 8 {
		deep.Pix[i], deep.Pix[i+1] = 255, 255
	}
	for name, tc := range map[string]struct {
		raw     []byte
		size    int64
		maxRead int64
	}{
		"cut off":       {small[:len(small)-20], 0, int64(len(small)) * 2},
		"too large":     {bomb, 0, 100},
		"16 bits":       {framePNG(t, deep), 0, 100},
		"huge file":     {small, frameMaxFileBytes + 1, 0},
		"already small": {framePNG(t, image.NewGray(image.Rect(0, 0, 320, 180))), 0, 100},
		"empty":         {nil, 0, 0},
	} {
		c, f := newFrameCache(), counted(tc.raw)
		k := keyOf("screenshots/cp_0.png", tc.raw)
		k.size = max(k.size, tc.size)
		for range 3 {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			if small, known := c.load(context.Background(), k, f); small != nil || !known {
				t.Errorf("%s: a small frame was made, or could still be made later", name)
			}
		}
		if f.read.Load() > tc.maxRead {
			t.Errorf("%s: %d bytes read in three requests, want at most %d", name, f.read.Load(), tc.maxRead)
		}
	}
}

func TestFrameCacheStaysWithinItsLimit(t *testing.T) {
	c := newFrameCache()
	add := func(n, size int) {
		for i := range n {
			c.put(frameKey{rel: strconv.Itoa(size) + "/" + strconv.Itoa(i)}, make([]byte, size))
		}
	}
	add(80, 1<<20)
	add(2*frameCacheBytes/frameEntryBytes, 0) // failures count too
	held := 0
	for _, b := range c.frames {
		held += len(b) + frameEntryBytes
	}
	if held != c.bytes || held > frameCacheBytes || len(c.frames) != len(c.order) {
		t.Errorf("%d bytes held, %d counted, %d frames, %d in order", held, c.bytes, len(c.frames), len(c.order))
	}
}

// Nothing a visitor can write in the address makes a second copy of the same small frame.
func TestAddressCannotMultiplyFrames(t *testing.T) {
	c := newFrameCache()
	raw := framePNG(t, image.NewPaletted(image.Rect(0, 0, 640, 360), color.Palette{color.Black, color.White}))
	k := keyOf("screenshots/cp_0.png", raw)
	for _, q := range []string{"w=320", "w=320&w=640", "w=320&x=1", "x=2&w=320", "w=0320", "w=320.0", "w=+320", "w=321", "W=320", "w=99999999"} {
		c.serveSmallFrame(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/media/x?"+q, nil), k, counted(raw))
	}
	if len(c.frames) != 1 {
		t.Errorf("%d small frames of one picture at one width", len(c.frames))
	}
}
