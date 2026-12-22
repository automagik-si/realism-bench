package server

import (
	"bytes"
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
	// A frame larger than this is served as it is instead of being decoded.
	frameMaxPixels = 4096 * 2304
)

type frameKey struct {
	run, rel string
	width    int
	size     int64
	modTime  time.Time
}

// frameCache keeps small frames in memory, up to frameCacheBytes, dropping the oldest first.
// Two are made at a time, because decoding one takes about 8 MB and 50 ms.
type frameCache struct {
	mu     sync.Mutex
	frames map[frameKey][]byte
	order  []frameKey
	bytes  int
	slots  chan struct{}
}

func newFrameCache() *frameCache {
	return &frameCache{frames: map[frameKey][]byte{}, slots: make(chan struct{}, 2)}
}

func (c *frameCache) get(k frameKey) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frames[k]
}

func (c *frameCache) put(k frameKey, b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.frames[k]; ok {
		return
	}
	c.frames[k] = b
	c.order = append(c.order, k)
	c.bytes += len(b)
	for c.bytes > frameCacheBytes && len(c.order) > 1 {
		c.bytes -= len(c.frames[c.order[0]])
		delete(c.frames, c.order[0])
		c.order = c.order[1:]
	}
}

// serveSmallFrame answers a frame request that asks for a known width, and reports false when the
// original should be served instead. The caller has already checked that f may be public.
func (c *frameCache) serveSmallFrame(w http.ResponseWriter, r *http.Request, k frameKey, f io.ReadSeeker) bool {
	width, ok := frameWidths[r.URL.Query().Get("w")]
	if !ok || !isAllowedImageAsset(k.rel) {
		return false
	}
	k.width = width
	small := c.get(k)
	if small == nil {
		select {
		case c.slots <- struct{}{}:
		case <-r.Context().Done():
			return true
		}
		defer func() { <-c.slots }()
		if small = c.get(k); small == nil {
			var err error
			if small, err = shrinkFrame(f, width); err != nil {
				_, err = f.Seek(0, io.SeekStart)
				return err != nil
			}
			c.put(k, small)
		}
	}
	w.Header().Set("Content-Type", "image/jpeg")
	http.ServeContent(w, r, "frame-"+strconv.Itoa(width)+".jpg", k.modTime, bytes.NewReader(small))
	return true
}

func shrinkFrame(f io.ReadSeeker, width int) ([]byte, error) {
	cfg, err := png.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if cfg.Width <= width || cfg.Width*cfg.Height > frameMaxPixels {
		return nil, png.UnsupportedError("frame size")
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
	height := max(1, (b.Dy()*width+b.Dx()/2)/b.Dx())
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
