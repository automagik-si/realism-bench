package server

import (
	"fmt"
	"os"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// The rating pages show light clips (runstore.LightDir) where they can. Which version a pair gets is
// decided once, when it is handed out, and holds for both sides until the vote.

// openLightClip opens the light clip of one side with the same confinement as its full video.
func (s *Server) openLightClip(side arenaSide) (*os.File, os.FileInfo, error) {
	rel, ok := runstore.LightClipFile(side.VideoRel)
	if !ok {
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
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		_ = f.Close()
		return nil, nil, fmt.Errorf("light clip %q is not a film", rel)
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
