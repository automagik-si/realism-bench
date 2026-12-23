package server

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// The stored frames are 1920x1080 PNG files of 2 to 4 MB, and the ranking page shows dozens of
// them at once. "?w=<width>" on a frame URL answers with a small JPEG made from the same file.
// Any other width, and any server without this code, answers with the original.
var frameWidths = map[string]int{"320": 320, "640": 640, "1280": 1280}

const (
	frameJPEGQuality = 88
	frameCacheBytes  = 48 << 20
	// What an entry costs besides its picture, so that remembered failures are limited too.
	frameEntryBytes = 512
	// Frames being made or waiting for their turn. Past that, requests get the original. The home page
	// alone asks for about 120 when somebody scrolls through it.
	frameMaxJobs = 256
	// Stored frames are 1920x1080 with 8 bits per channel, 2 to 4 MB. Anything beyond these limits
	// is served as it is, before its pixels are read.
	frameMaxPixels    = 2560 * 1440
	frameMaxFileBytes = 16 << 20
)

type frameKey struct {
	run, rel string
	width    int
	size     int64
	modTime  time.Time
}

// frameJob is one small frame being made. Everyone who asks for it meanwhile waits for done.
type frameJob struct {
	done  chan struct{}
	small []byte
}

// frameCache keeps small frames in memory, up to frameCacheBytes, dropping the oldest first. An
// empty entry means that no small frame can be made of that file, so that nobody tries again.
//
// Anyone can ask for any published frame, so the work is limited: each frame is made once however
// many ask for it, two at a time (at most about 40 MB and 100 ms each), and never while an answer
// is being sent, because a client may read as slowly as it likes.
type frameCache struct {
	mu     sync.Mutex
	frames map[frameKey][]byte
	order  []frameKey
	bytes  int
	jobs   map[frameKey]*frameJob
	slots  chan struct{}
}

func newFrameCache() *frameCache {
	return &frameCache{frames: map[frameKey][]byte{}, jobs: map[frameKey]*frameJob{}, slots: make(chan struct{}, 2)}
}

// load returns the small frame, making it if needed. Without one, known tells whether none can be made
// of this file, or whether a later request could still get it.
func (c *frameCache) load(ctx context.Context, k frameKey, f io.ReadSeeker) (small []byte, known bool) {
	c.mu.Lock()
	if small, ok := c.frames[k]; ok {
		c.mu.Unlock()
		return small, true
	}
	if job := c.jobs[k]; job != nil {
		c.mu.Unlock()
		select {
		case <-job.done:
			return job.small, true
		case <-ctx.Done():
			return nil, false
		}
	}
	if len(c.jobs) >= frameMaxJobs {
		c.mu.Unlock()
		return nil, false
	}
	job := &frameJob{done: make(chan struct{})}
	c.jobs[k] = job
	c.mu.Unlock()

	// This runs to the end even if the client leaves, because others may be waiting for it.
	c.slots <- struct{}{}
	defer func() {
		<-c.slots
		c.mu.Lock()
		delete(c.jobs, k)
		c.put(k, job.small)
		c.mu.Unlock()
		close(job.done)
	}()
	if small, err := shrinkFrame(f, k.size, k.width); err == nil {
		job.small = small
	}
	return job.small, true
}

// put needs c.mu.
func (c *frameCache) put(k frameKey, small []byte) {
	c.frames[k] = small
	c.order = append(c.order, k)
	c.bytes += len(small) + frameEntryBytes
	for c.bytes > frameCacheBytes {
		c.bytes -= len(c.frames[c.order[0]]) + frameEntryBytes
		delete(c.frames, c.order[0])
		c.order = c.order[1:]
	}
}

// isSharePicture reports whether r has the form of the picture addresses in the tags for link
// previews. Nothing else uses it.
func isSharePicture(r *http.Request, rel string) bool {
	q := r.URL.Query()
	_, ok := frameWidths[q.Get("w")]
	return ok && q.Get("share") == "1" && isAllowedImageAsset(rel)
}

// serveSmallFrame answers a frame request that asks for a known width, and reports false when the
// original should be served instead. The caller has already checked that f may be public.
func (c *frameCache) serveSmallFrame(w http.ResponseWriter, r *http.Request, k frameKey, f io.ReadSeeker) bool {
	width, ok := frameWidths[r.URL.Query().Get("w")]
	if !ok || !isAllowedImageAsset(k.rel) {
		return false
	}
	k.width = width
	small, known := c.load(r.Context(), k, f)
	if small == nil {
		if !known && isSharePicture(r, k.rel) {
			// The original is too heavy for a preview, and the service may keep whatever it gets
			// for days.
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", "30")
			http.Error(w, "too many pictures at once", http.StatusServiceUnavailable)
			return true
		}
		if !known {
			// The original goes out once. A cache in front of the server would otherwise keep these
			// megabytes under the address of the small picture, for everybody.
			w.Header().Set("Cache-Control", "no-store")
		}
		// ServeContent finds the size by seeking and starts from the beginning.
		return false
	}
	w.Header().Set("Content-Type", "image/jpeg")
	http.ServeContent(w, r, "frame-"+strconv.Itoa(width)+".jpg", k.modTime, bytes.NewReader(small))
	return true
}

// smallFrameHeight reads only the header. It returns the height that the frame will have at width,
// or an error if no small frame can be made of it.
func smallFrameHeight(f io.Reader, size int64, width int) (int, error) {
	if size > frameMaxFileBytes {
		return 0, png.UnsupportedError("file size")
	}
	cfg, err := png.DecodeConfig(f)
	if err != nil {
		return 0, err
	}
	if cfg.Width <= width || cfg.Height > frameMaxPixels/cfg.Width {
		return 0, png.UnsupportedError("frame size")
	}
	switch cfg.ColorModel {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		return 0, png.UnsupportedError("16 bits per channel")
	}
	return scaledHeight(cfg.Width, cfg.Height, width), nil
}

func scaledHeight(w, h, width int) int {
	return max(1, (h*width+w/2)/w)
}

func shrinkFrame(f io.ReadSeeker, size int64, width int) ([]byte, error) {
	if _, err := smallFrameHeight(f, size, width); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	src, err := png.Decode(f)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = jpeg.Encode(&out, shrinkImage(src, width), &jpeg.Options{Quality: frameJPEGQuality})
	return out.Bytes(), err
}

var linearLight = func() (t [256]float32) {
	for i := range t {
		v := float64(i) / 255
		if v <= 0.04045 {
			v /= 12.92
		} else {
			v = math.Pow((v+0.055)/1.055, 2.4)
		}
		t[i] = float32(v)
	}
	return t
}()

func fromLinear(v float32) uint8 {
	x := float64(v)
	if x <= 0.0031308 {
		x *= 12.92
	} else {
		x = 1.055*math.Pow(x, 1/2.4) - 0.055
	}
	return uint8(math.Min(255, math.Max(0, x*255+0.5)))
}

// shrinkImage averages source pixels in linear light. Averaging the stored values instead would
// dim small bright lights on black, which is most of what these night scenes are.
func shrinkImage(src image.Image, width int) *image.RGBA {
	b := src.Bounds()
	in, ok := src.(*image.RGBA)
	if !ok || b.Min != (image.Point{}) {
		in = image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		draw.Draw(in, in.Bounds(), src, b.Min, draw.Src)
	}
	height := scaledHeight(b.Dx(), b.Dy(), width)
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		y0, y1 := y*b.Dy()/height, (y+1)*b.Dy()/height
		for x := range width {
			x0, x1 := x*b.Dx()/width, (x+1)*b.Dx()/width
			var red, green, blue float32
			for sy := y0; sy < y1; sy++ {
				row := in.Pix[sy*in.Stride+x0*4 : sy*in.Stride+x1*4]
				for i := 0; i < len(row); i += 4 {
					red += linearLight[row[i]]
					green += linearLight[row[i+1]]
					blue += linearLight[row[i+2]]
				}
			}
			n := float32((y1 - y0) * (x1 - x0))
			out.SetRGBA(x, y, color.RGBA{fromLinear(red / n), fromLinear(green / n), fromLinear(blue / n), 255})
		}
	}
	return out
}
