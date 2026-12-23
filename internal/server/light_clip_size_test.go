package server

import (
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func TestTheSizeOfALightClipIsReadOnce(t *testing.T) {
	side := arenaSide{Run: &runstore.RunBundle{Meta: runstore.RunMeta{Task: "r-wet-lot"}}, VideoRel: "segments/seg_0.mp4"}
	first, ok := lightClipSize(side)
	if !ok || first == 0 {
		t.Fatal(first, ok)
	}
	// Reading a scene takes thousands of allocations.
	if n := testing.AllocsPerRun(100, func() {
		if size, ok := lightClipSize(side); size != first || !ok {
			t.Error(size, ok)
		}
	}); n > 5 {
		t.Errorf("%.0f allocations for a known size", n)
	}
	side.VideoRel = "segments/seg_99.mp4"
	if _, ok := lightClipSize(side); ok {
		t.Error("a segment that the scene does not have has a size")
	}
}
