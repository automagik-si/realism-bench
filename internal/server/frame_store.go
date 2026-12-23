package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

const (
	// Beside "runs" in the store, never inside a run: nothing that lists, exports or serves runs
	// looks here. A small frame leaves this folder only after the check of its original.
	frameStoreDir = "small-frames"
	// About eight times what the three sizes of all published frames need today.
	frameStoreBytes = 1 << 30
	// Part of every name. Change it when the way small frames are made changes.
	frameStoreVersion = 1

	frameTempPrefix = ".new-"
	frameSweepEvery = 10 * time.Minute
)

// frameStore keeps finished small frames on disk, so that each is made once and survives a restart.
// The name holds the size and the time of the original: after a change the old small frame is no longer
// found, and goes when the folder is full. It is only a copy, so every error means "not there".
type frameStore struct {
	dir   string
	limit int64

	mu      sync.Mutex
	counted bool // bytes holds what lies in dir
	bytes   int64
}

func (d *frameStore) path(k frameKey) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d|%q|%q|%d|%d|%d", frameStoreVersion, k.run, k.rel, k.width, k.size, k.modTime.UnixNano()))
	return filepath.Join(d.dir, hex.EncodeToString(sum[:])+".jpg")
}

func (d *frameStore) read(k frameKey) []byte {
	if d == nil {
		return nil
	}
	small, err := os.ReadFile(d.path(k))
	if err != nil {
		return nil
	}
	// A power cut can leave a file with a name and without its end.
	if !bytes.HasPrefix(small, []byte{0xff, 0xd8}) || !bytes.HasSuffix(small, []byte{0xff, 0xd9}) {
		return nil
	}
	return small
}

func (d *frameStore) write(k frameKey, small []byte) {
	if d == nil || len(small) == 0 || os.MkdirAll(d.dir, 0o755) != nil {
		return
	}
	tmp, err := os.CreateTemp(d.dir, frameTempPrefix+"*")
	if err != nil {
		return
	}
	_, err = tmp.Write(small)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), d.path(k))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.bytes += int64(len(small))
	if !d.counted || d.bytes > d.limit {
		d.tidy()
	}
}

// tidy counts the folder, and when it is over the limit removes the oldest files until a tenth of the
// limit is free. It needs d.mu.
func (d *frameStore) tidy() {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return
	}
	var files []os.FileInfo
	d.counted, d.bytes = true, 0
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if strings.HasPrefix(e.Name(), frameTempPrefix) {
			if time.Since(info.ModTime()) > time.Hour { // left behind by a crash
				_ = os.Remove(filepath.Join(d.dir, e.Name()))
			}
			continue
		}
		files = append(files, info)
		d.bytes += info.Size()
	}
	if d.bytes <= d.limit {
		return
	}
	slices.SortFunc(files, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	for _, info := range files {
		if d.bytes <= d.limit-d.limit/10 {
			return
		}
		if os.Remove(filepath.Join(d.dir, info.Name())) == nil {
			d.bytes -= info.Size()
		}
	}
}

// MakeFramesAhead makes the small frames of the runs that this server shows before anybody asks for
// them, one at a time and never while a visitor waits for one. It looks for new runs until ctx ends.
func (s *Server) MakeFramesAhead(ctx context.Context) {
	if s.opts.Store == nil {
		return
	}
	tried := map[frameKey]bool{} // so that a broken file or a full disk costs its work once
	for ctx.Err() == nil {
		s.sweepFrames(ctx, tried)
		select {
		case <-ctx.Done():
		case <-time.After(frameSweepEvery):
		}
	}
}

func (s *Server) sweepFrames(ctx context.Context, tried map[frameKey]bool) {
	runs, err := s.opts.Store.List("")
	if err != nil {
		return
	}
	// What the lists show comes first. The large size is for one picture at a time.
	for _, widths := range [][]int{{320, 640}, {1280}} {
		for _, b := range s.filterVisibleRuns(runs) {
			if b.Eval == nil {
				continue
			}
			for _, rel := range b.Eval.CheckpointShots {
				for _, width := range widths {
					if ctx.Err() != nil {
						return
					}
					s.makeFrameAhead(ctx, b, rel, width, tried)
				}
			}
		}
	}
}

func (s *Server) makeFrameAhead(ctx context.Context, b runstore.RunBundle, rel string, width int, tried map[frameKey]bool) {
	if !isAllowedImageAsset(rel) {
		return
	}
	f, _, st, err := s.openRunMedia(b, rel)
	if err != nil {
		return
	}
	defer f.Close()
	k := newFrameKey(b, rel, st)
	k.width = width
	if tried[k] || s.frames.disk.read(k) != nil {
		return
	}
	if !s.frames.quietSlot(ctx) {
		return
	}
	defer func() {
		<-s.frames.slots
		// The files come from submissions. In a request net/http stops a panic, here nothing else does.
		if p := recover(); p != nil {
			log.Printf("small frame of %s failed: %s", logText(k.run+"/"+k.rel), logText(fmt.Sprint(p)))
		}
	}()
	tried[k] = true
	if small, err := shrinkFrame(f, k.size, k.width); err == nil {
		s.frames.disk.write(k, small)
	}
}

// quietSlot takes a slot once nobody waits for a frame. It reports false when ctx ends first.
func (c *frameCache) quietSlot(ctx context.Context) bool {
	for {
		c.mu.Lock()
		quiet := len(c.jobs) == 0
		c.mu.Unlock()
		if quiet {
			select {
			case c.slots <- struct{}{}:
				return true
			default:
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}
