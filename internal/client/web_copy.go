package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

const webCopyEncodeTimeout = 10 * time.Minute

// submitWebCopy encodes a small copy of the run's master and uploads it for the run page. A copy
// that would not save anything is not uploaded.
func submitWebCopy(httpClient *http.Client, cloudURL, token, runID string, root *os.Root, privateInfos []os.FileInfo, videoRel string) error {
	return withCopyOfMaster(root, privateInfos, videoRel, encodeWebCopy, func(name string, master int64) error {
		st, err := os.Stat(name)
		if err != nil {
			return err
		}
		if st.Size() >= master {
			return nil // the master is already small
		}
		return uploadCopy(httpClient, cloudURL, token, runID, "web", name, runstore.WebCopyMaxBytes)
	})
}

// submitTileFilm does the same for the tiny film on the wall of the home page.
func submitTileFilm(httpClient *http.Client, cloudURL, token, runID string, root *os.Root, privateInfos []os.FileInfo, videoRel string) error {
	return withCopyOfMaster(root, privateInfos, videoRel, MakeTileFilm, func(name string, _ int64) error {
		return UploadTileFilm(httpClient, cloudURL, token, runID, name)
	})
}

// UploadTileFilm sends a finished tile film of a run.
func UploadTileFilm(httpClient *http.Client, cloudURL, token, runID, name string) error {
	return uploadCopy(httpClient, cloudURL, token, runID, "tile", name, runstore.TileFilmMaxBytes)
}

// withCopyOfMaster encodes the master to a temporary file, never into the run directory: the judge
// works there, and must not find a second video.
func withCopyOfMaster(root *os.Root, privateInfos []os.FileInfo, videoRel string, encode func(*os.File, string) error, use func(name string, master int64) error) error {
	master, st, err := openBundleMediaFile(root, privateInfos, "video", videoRel)
	if err != nil {
		return err
	}
	defer master.Close()
	tmp, err := os.CreateTemp("", "realism-bench-web-*.mp4")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Close(); err != nil { // ffmpeg opens it by name
		return err
	}
	if err := encode(master, tmp.Name()); err != nil {
		return err
	}
	return use(tmp.Name(), st.Size())
}

func uploadCopy(httpClient *http.Client, cloudURL, token, runID, kind, name string, limit int64) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() > limit {
		return fmt.Errorf("the copy is %d bytes, over the %d limit", st.Size(), limit)
	}
	return postSmallCopy(httpClient, cloudURL, token, runID, "kind="+kind, f, st.Size())
}

// postSmallCopy sends one whole copy in one request.
func postSmallCopy(httpClient *http.Client, cloudURL, token, runID, query string, f io.Reader, size int64) error {
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/submissions/%s/file?%s", cloudURL, runID, query), f)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// encodeWebCopy re-encodes the master at its own size and frame rate. docs/rfc-web-video-copies.md
// has the measurements behind the settings.
func encodeWebCopy(master *os.File, dst string) error {
	return encodeCopy(master, dst, "-preset", "medium", "-crf", "26", "-maxrate", "6M", "-bufsize", "12M")
}

// MakeTileFilm writes the tiny film of a master or of its web copy: 640x360, every frame, a keyframe
// at least every two seconds so that a jump is quick, and nothing in the file about where it comes from.
func MakeTileFilm(film *os.File, dst string) error {
	return encodeCopy(film, dst, "-map", "0:v:0", "-map_metadata", "-1", "-map_chapters", "-1",
		"-vf", "scale=640:360:flags=area,setsar=1", "-fps_mode", "passthrough",
		"-preset", "veryfast", "-profile:v", "main", "-crf", "30", "-maxrate", "700k", "-bufsize", "1400k", "-g", "60")
}

func encodeCopy(film *os.File, dst string, how ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), webCopyEncodeTimeout)
	defer cancel()
	// The film is read through its checked descriptor, not reopened by name. It is written
	// with +faststart, so ffmpeg can read it as a stream.
	args := append([]string{"-y", "-loglevel", "error", "-threads", "4", "-i", "pipe:0", "-c:v", "libx264", "-threads", "4"}, how...)
	args = append(args, "-pix_fmt", "yuv420p",
		"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
		"-movflags", "+faststart", "-an", dst)
	ff := exec.CommandContext(ctx, "ffmpeg", args...)
	ff.Stdin = film
	if out, err := ff.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
