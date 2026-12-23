package server

import (
	"fmt"
	"os"
	"path"
	"sync"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// The rating pages show light clips (runstore.LightDir) where they can. Which version a pair gets is
// decided once, when it is handed out, and holds for both sides until the vote.

// lightClipSize is the only size that the light clip of this side may have. ok is false if its video
// is not a segment of its scene.
func lightClipSize(side arenaSide) (size int64, ok bool) {
	var task, segment string
	switch {
	case side.IsReal && side.RealTake != nil:
		task, segment = side.RealTake.Task, side.RealTake.Segment
		if segment == "" {
			segment = "seg_0"
		}
		segment += ".mp4"
	case !side.IsReal && side.Run != nil:
		task, segment = side.Run.Meta.Task, path.Base(side.VideoRel)
	}
	if known, ok := lightClipSizes.Load([2]string{task, segment}); ok {
		return known.(int64), true
	}
	t, err := tasks.Load(task)
	if err != nil {
		return 0, false
	}
	seconds, ok := t.ArenaSegmentSeconds(segment)
	if ok {
		size = runstore.LightClipBytes(seconds)
		lightClipSizes.Store([2]string{task, segment}, size)
	}
	return size, ok
}

// lightClipSizes keeps the sizes by scene and segment. The scenes of a suite do not change while the
// server runs, and reading one takes several files. Only segments that exist are kept, so the
// number is small.
var lightClipSizes sync.Map

// openLightClip opens the light clip of one side with the same confinement as its full video. A clip
// of any other size than lightClipSize counts as missing, because its size would name it. Real takes
// need this most: nobody uploads their clips, so no upload rule has checked them.
func (s *Server) openLightClip(side arenaSide) (*os.File, os.FileInfo, error) {
	rel, ok := runstore.LightClipFile(side.VideoRel)
	size, segment := lightClipSize(side)
	if !ok || !segment {
		return nil, nil, fmt.Errorf("%q has no light clip", side.VideoRel)
	}
	var (
		root, dir string
		err       error
	)
	switch {
	case side.IsReal && side.RealTake != nil:
		root = s.opts.Store.RealTakesDir()
		dir, err = s.relRealTakeDir(side.RealTake.Dir)
	case !side.IsReal && side.Run != nil:
		root = s.opts.Store.RunsDir()
		dir, err = s.relRunDir(side.Run.Dir)
	default:
		err = os.ErrNotExist
	}
	if err != nil {
		return nil, nil, err
	}
	f, err := openMediaNoFollow(root, dir, rel)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != size {
		_ = f.Close()
		return nil, nil, fmt.Errorf("light clip %q is not a film of %d bytes", rel, size)
	}
	return f, st, nil
}

// lightTogether reports whether every one of these sides has a light clip, all of the same size.
// Otherwise all of them show the full video: a mixed pair would be unfair, and it would tell the
// voter which run is the new one, or which film is the real one.
func (s *Server) lightTogether(sides ...arenaSide) bool {
	var size int64
	for _, side := range sides {
		f, st, err := s.openLightClip(side)
		if err != nil {
			return false
		}
		_ = f.Close()
		if size != 0 && st.Size() != size {
			return false
		}
		size = st.Size()
	}
	return size > 0
}

// takesHaveLight reports whether every real camera take has a light clip. While one has none, no
// AI film is shown light either: "full" would mean "probably real".
func (s *Server) takesHaveLight(takes []runstore.RealTake) bool {
	for _, rt := range takes {
		if s.hasValidRealTakeVideo(rt) && !s.lightTogether(arenaSide{IsReal: true, VideoRel: rt.VideoFile, RealTake: &rt}) {
			return false
		}
	}
	return true
}
