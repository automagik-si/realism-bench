package client

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const lightClipTimeout = 10 * time.Minute

// submitLightClip makes and uploads the light clip of one segment. Like the web copy it is written
// to a temporary folder, never into the run directory.
func submitLightClip(httpClient *http.Client, cloudURL, token, runID, taskID string, root *os.Root, privateInfos []os.FileInfo, segmentRel string) error {
	task, err := tasks.Load(taskID)
	if err != nil {
		return err
	}
	name := path.Base(segmentRel)
	seconds, ok := task.ArenaSegmentSeconds(name)
	if !ok {
		return nil // not a scene that the rating pages know
	}
	segment, _, err := openBundleMediaFile(root, privateInfos, "segments", segmentRel)
	if errors.Is(err, os.ErrNotExist) {
		return nil // it was not uploaded either
	}
	if err != nil {
		return err
	}
	defer segment.Close()
	tmp, err := os.MkdirTemp("", "realism-bench-light-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	clip := filepath.Join(tmp, "clip.mp4")
	if err := MakeLightClip(segment, clip, seconds); err != nil {
		return err
	}
	return UploadLightClip(httpClient, cloudURL, token, runID, name, clip)
}

// UploadLightClip sends a finished light clip of segments/<name>.
func UploadLightClip(httpClient *http.Client, cloudURL, token, runID, name, clip string) error {
	f, err := os.Open(clip)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	return postSmallCopy(httpClient, cloudURL, token, runID, url.Values{"kind": {"light"}, "name": {name}}.Encode(), f, st.Size())
}

// MakeLightClip writes the light clip of a segment to dst: 1280x720, a keyframe at least every 30 frames, no
// sound, nothing in the file that says where it comes from, and exactly
// runstore.LightClipBytes(seconds) bytes. It has every frame of the segment, at the same times. The
// work files go next to dst.
func MakeLightClip(segment *os.File, dst string, seconds float64) error {
	ctx, cancel := context.WithTimeout(context.Background(), lightClipTimeout)
	defer cancel()
	size := runstore.LightClipBytes(seconds)
	log := dst + ".pass"
	defer func() {
		for _, name := range []string{log + "-0.log", log + "-0.log.mbtree"} {
			_ = os.Remove(name)
		}
	}()

	// ffmpeg reads the segment through its checked descriptor. Segments have their index first, so
	// they can be read as a stream.
	encode := func(pass int, bits float64, out ...string) error {
		if _, err := segment.Seek(0, io.SeekStart); err != nil {
			return err
		}
		rate := strconv.Itoa(int(bits))
		args := []string{
			"-y", "-loglevel", "error", "-threads", "4", "-i", "pipe:0",
			"-map", "0:v:0", "-map_metadata", "-1", "-map_chapters", "-1", "-an",
			"-vf", "scale=1280:720:flags=lanczos,setsar=1", "-fps_mode", "passthrough",
			"-c:v", "libx264", "-threads", "4", "-preset", "medium", "-profile:v", "high", "-level", "4.0", "-pix_fmt", "yuv420p",
			"-b:v", rate, "-maxrate", strconv.Itoa(int(bits * 2)), "-bufsize", strconv.Itoa(int(bits * 2)), "-g", "30",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-pass", strconv.Itoa(pass), "-passlogfile", log,
			// Without the encoder's name and settings, which x264 writes into the first frame (type 6).
			"-fflags", "+bitexact", "-flags:v", "+bitexact", "-bsf:v", "filter_units=remove_types=6",
		}
		ff := exec.CommandContext(ctx, "ffmpeg", append(args, out...)...)
		ff.Stdin = segment
		if msg, err := ff.CombinedOutput(); err != nil {
			return fmt.Errorf("ffmpeg: %v %s", err, strings.TrimSpace(string(msg)))
		}
		return nil
	}

	bits := float64(size) * 8 / seconds * 0.98 // the rest is for the index
	if err := encode(1, bits, "-f", "null", "-"); err != nil {
		return err
	}
	for try := 0; ; try++ {
		if err := encode(2, bits, "-movflags", "+faststart", "-f", "mp4", dst); err != nil {
			return err
		}
		st, err := os.Stat(dst)
		if err != nil {
			return err
		}
		if st.Size() == size || st.Size() <= size-8 {
			if err := padMP4(dst, size-st.Size()); err != nil {
				return err
			}
			break
		}
		if try == 5 {
			return fmt.Errorf("the clip does not fit into %d bytes", size)
		}
		bits *= math.Min(0.99, float64(size)/float64(st.Size())*0.99)
	}

	want, err := filmShape(ctx, segment)
	if err != nil {
		return err
	}
	clip, err := os.Open(dst)
	if err != nil {
		return err
	}
	defer clip.Close()
	got, err := filmShape(ctx, clip)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("the clip has %+v, the segment %+v", got, want)
	}
	return nil
}

// padMP4 makes an MP4 longer by n bytes with a "free" box, which players skip. n is 0 or at least 8.
func padMP4(name string, n int64) error {
	if n == 0 {
		return nil
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	box := make([]byte, n)
	binary.BigEndian.PutUint32(box, uint32(n))
	copy(box[4:], "free")
	_, err = f.Write(box)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// shape is what a light clip shares with its segment, so that two films stay on the same frame.
type shape struct {
	Frames    int
	FrameRate string
	Millis    int64
}

func filmShape(ctx context.Context, film *os.File) (shape, error) {
	if _, err := film.Seek(0, io.SeekStart); err != nil {
		return shape{}, err
	}
	probe := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0", "-count_packets",
		"-show_entries", "stream=nb_read_packets,r_frame_rate,duration", "-of", "default=noprint_wrappers=1", "pipe:0")
	probe.Stdin = film
	out, err := probe.Output()
	if err != nil {
		return shape{}, fmt.Errorf("ffprobe: %w", err)
	}
	var s shape
	for line := range strings.Lines(string(out)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "nb_read_packets":
			s.Frames, _ = strconv.Atoi(value)
		case "r_frame_rate":
			s.FrameRate = value
		case "duration":
			d, _ := strconv.ParseFloat(value, 64)
			s.Millis = int64(math.Round(d * 1000))
		}
	}
	if s.Frames == 0 || s.Millis == 0 {
		return shape{}, fmt.Errorf("no film: %+v", s)
	}
	return s, nil
}
