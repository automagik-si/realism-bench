package runstore

import (
	"math"
	"path"
	"strings"
)

// LightDir holds the light clips of a run or of a real take: small copies of the films that the
// rating pages show, one for each segment and under the segment's own name. Only the blind
// endpoints serve them. They must never get a public address, because comparing the bytes of a
// blind clip with public files would name the run.
const LightDir = "light"

// lightClipBitsPerSecond sets the size of every light clip; docs/rfc-web-video-copies.md has the
// measurements behind it.
const lightClipBitsPerSecond = 1_600_000

// LightClipBytes is the exact size of a light clip of this length. Every clip of a scene has the
// same size to the byte, so that the size says nothing about who made it.
func LightClipBytes(seconds float64) int64 {
	return int64(math.Round(seconds * lightClipBitsPerSecond / 8))
}

// LightClipFile returns where the light clip of a blind video is, relative to the directory of its
// run or real take. ok is false for a name that can have none.
func LightClipFile(videoRel string) (rel string, ok bool) {
	name := path.Base(videoRel)
	if !strings.HasSuffix(name, ".mp4") || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) {
		return "", false
	}
	return LightDir + "/" + name, true
}
