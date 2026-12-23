// Command lightclips makes the light clips of runs that are already published, and uploads them. With
// -tiles it does the same for the tile films of the home page, which it makes from the web copies.
// New runs get theirs from `realism-bench submit`. It uses the same encoders.
//
//	nice -n 19 go run ./scripts/lightclips make   -server https://… -out DIR [-tiles] [-runs DIR] [-jobs 2]
//	           go run ./scripts/lightclips upload -server https://… -out DIR [-only N] [-send] [-public]
//
// make only reads the public site. A segment that is also below -runs (a local runs folder) is not
// downloaded: it counts as the same file when its size and its first and last 256 KiB are the same.
// upload is a dry run until -send is given, and -public too for a server that is not this machine.
// It reads the token from REALISM_BENCH_SUBMIT_TOKEN. Both can be stopped and started again.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const edge = 256 << 10

var web = &http.Client{Timeout: 15 * time.Minute}

// tileName stands for the segment of a tile film.
const tileName = "tile.mp4"

// clip is what make knows about one segment, or about one tile film: its Segment is then tileName, and
// its SegmentBytes are those of the web copy. It is stored next to the clip once the clip is good.
type clip struct {
	Run          string `json:"run"`
	Segment      string `json:"segment"` // seg_0.mp4
	SegmentBytes int64  `json:"segment_bytes"`
	ClipBytes    int64  `json:"clip_bytes"`
	Source       string `json:"source"` // local | download
	Seconds      int    `json:"encode_seconds"`
}

func (c clip) file(out string) string {
	return filepath.Join(out, strings.ReplaceAll(c.Run, "/", "__")+"__"+c.Segment)
}

func main() {
	if len(os.Args) < 2 {
		fail(errors.New("usage: lightclips make|upload -server URL -out DIR"))
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	server := fs.String("server", "", "address of the site")
	out := fs.String("out", "", "folder of the light clips")
	tiles := fs.Bool("tiles", false, "make: tile films, not light clips")
	runs := fs.String("runs", "", "make: a local runs folder, to download less")
	jobs := fs.Int("jobs", 1, "make: clips at a time, at most 2")
	only := fs.Int("only", 0, "stop after this many clips")
	send := fs.Bool("send", false, "upload: really send")
	public := fs.Bool("public", false, "upload: allow a server that is not this machine")
	_ = fs.Parse(os.Args[2:])
	if *server == "" || *out == "" {
		fail(errors.New("-server and -out are needed"))
	}
	base := strings.TrimRight(*server, "/")
	var err error
	switch os.Args[1] {
	case "make":
		err = makeAll(base, *out, *runs, *tiles, min(max(*jobs, 1), 2), *only)
	case "upload":
		err = uploadAll(base, *out, *only, *send, *public)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "lightclips:", err)
	os.Exit(1)
}

func get(u, bytesRange string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "realism-bench-clips")
	if bytesRange != "" {
		req.Header.Set("Range", "bytes="+bytesRange)
	}
	resp, err := web.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: HTTP %d", u, resp.StatusCode)
	}
	return resp, nil
}

func segmentURL(base string, c clip) string {
	if c.Segment == tileName {
		return base + "/media/" + c.Run + "/" + runstore.WebCopyFile
	}
	return base + "/media/" + c.Run + "/segments/" + url.PathEscape(c.Segment)
}

func segmentSize(base string, c clip) (int64, error) {
	resp, err := web.Head(segmentURL(base, c))
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 {
		return 0, fmt.Errorf("HEAD: HTTP %d, %d bytes", resp.StatusCode, resp.ContentLength)
	}
	return resp.ContentLength, nil
}

func published(base string, tiles bool) ([]clip, error) {
	resp, err := get(base+"/api/v1/runs", "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var list struct {
		Runs []runstore.RunBundle `json:"runs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}
	var all []clip
	for _, b := range list.Runs {
		if b.Eval == nil {
			continue
		}
		if tiles {
			if b.Eval.VideoFile != "" {
				all = append(all, clip{Run: b.Meta.ID, Segment: tileName})
			}
			continue
		}
		for _, rel := range b.Eval.SegmentVideos {
			all = append(all, clip{Run: b.Meta.ID, Segment: path.Base(rel)})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].file("") < all[j].file("") })
	return all, nil
}

func makeAll(base, out, runs string, tiles bool, jobs, only int) error {
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	all, err := published(base, tiles)
	if err != nil {
		return err
	}
	if only > 0 {
		all = all[:min(only, len(all))]
	}
	local := map[string][]string{}
	if runs != "" {
		names, _ := filepath.Glob(filepath.Join(runs, "*", "*", "segments", "seg_*.mp4"))
		for _, name := range names {
			if st, err := os.Stat(name); err == nil {
				local[fmt.Sprint(filepath.Base(name), st.Size())] = append(local[fmt.Sprint(filepath.Base(name), st.Size())], name)
			}
		}
	}
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		failed int
		done   int
	)
	work := make(chan clip)
	for range jobs {
		wg.Go(func() {
			for c := range work {
				line, err := makeOne(base, out, local, c)
				mu.Lock()
				done++
				if err != nil {
					failed++
					line = "FAILED: " + err.Error()
				}
				fmt.Printf("%d/%d %s %s: %s\n", done, len(all), c.Run, c.Segment, line)
				mu.Unlock()
			}
		})
	}
	for _, c := range all {
		work <- c
	}
	close(work)
	wg.Wait()
	clips, err := finished(out)
	if err != nil {
		return err
	}
	var from, to int64
	for _, c := range clips {
		from, to = from+c.SegmentBytes, to+c.ClipBytes
	}
	fmt.Printf("%d clips: %.2f GB of films, %.3f GB of clips; %d failed\n", len(clips), float64(from)/1e9, float64(to)/1e9, failed)
	if failed > 0 {
		return errors.New("some clips are missing; run this again")
	}
	return nil
}

func makeOne(base, out string, local map[string][]string, c clip) (string, error) {
	task, err := tasks.Load(strings.SplitN(c.Run, "/", 2)[0])
	if err != nil {
		return "", err
	}
	encode := client.MakeTileFilm
	want := int64(0) // tile films have no fixed size
	if c.Segment != tileName {
		seconds, ok := task.ArenaSegmentSeconds(c.Segment)
		if !ok {
			return "", errors.New("this scene has no such segment")
		}
		want = runstore.LightClipBytes(seconds)
		encode = func(segment *os.File, dst string) error { return client.MakeLightClip(segment, dst, seconds) }
	}
	if c.SegmentBytes, err = segmentSize(base, c); err != nil {
		return "", err
	}
	dst := c.file(out)
	if old, err := readInfo(dst + ".json"); err == nil && old.SegmentBytes == c.SegmentBytes && (want == 0 || old.ClipBytes == want) {
		if st, err := os.Stat(dst); err == nil && st.Size() == old.ClipBytes {
			return "was done", nil
		}
	}

	name, err := localCopy(base, c, local[fmt.Sprint(c.Segment, c.SegmentBytes)])
	if err != nil {
		return "", err
	}
	c.Source = "local"
	if name == "" {
		c.Source, name = "download", dst+".segment"
		defer os.Remove(name)
		if err := download(segmentURL(base, c), name, c.SegmentBytes); err != nil {
			return "", err
		}
	}
	segment, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer segment.Close()
	start := time.Now()
	tmp := dst + ".new.mp4"
	defer os.Remove(tmp)
	if err := encode(segment, tmp); err != nil {
		return "", err
	}
	st, err := os.Stat(tmp)
	if err != nil {
		return "", err
	}
	c.ClipBytes, c.Seconds = st.Size(), int(time.Since(start).Seconds())
	if err := os.Rename(tmp, dst); err != nil {
		return "", err
	}
	info, _ := json.Marshal(c)
	if err := os.WriteFile(dst+".json", info, 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("%.1f to %.1f MB, %s, %d s", float64(c.SegmentBytes)/1e6, float64(c.ClipBytes)/1e6, c.Source, c.Seconds), nil
}

// localCopy returns the local file that is this segment, or "".
func localCopy(base string, c clip, names []string) (string, error) {
	if len(names) == 0 {
		return "", nil
	}
	n := min(edge, c.SegmentBytes)
	part := func(from int64) ([]byte, error) {
		resp, err := get(segmentURL(base, c), fmt.Sprintf("%d-%d", from, from+n-1))
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		return io.ReadAll(io.LimitReader(resp.Body, n))
	}
	head, err := part(0)
	if err != nil {
		return "", err
	}
	tail, err := part(c.SegmentBytes - n)
	if err != nil {
		return "", err
	}
	for _, name := range names {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		a, b := make([]byte, n), make([]byte, n)
		_, errA := f.ReadAt(a, 0)
		_, errB := f.ReadAt(b, c.SegmentBytes-n)
		_ = f.Close()
		if errA == nil && (errB == nil || errB == io.EOF) && bytes.Equal(a, head) && bytes.Equal(b, tail) {
			return name, nil
		}
	}
	return "", nil
}

func download(u, name string, size int64) error {
	resp, err := get(u, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("got %d of %d bytes", n, size)
	}
	return err
}

func readInfo(name string) (clip, error) {
	var c clip
	raw, err := os.ReadFile(name)
	if err == nil {
		err = json.Unmarshal(raw, &c)
	}
	return c, err
}

func finished(out string) ([]clip, error) {
	names, err := filepath.Glob(filepath.Join(out, "*.mp4.json"))
	if err != nil {
		return nil, err
	}
	var clips []clip
	for _, name := range names {
		c, err := readInfo(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if st, err := os.Stat(c.file(out)); err != nil || st.Size() != c.ClipBytes {
			return nil, fmt.Errorf("%s does not match its .json", c.file(out))
		}
		clips = append(clips, c)
	}
	return clips, nil
}

func uploadAll(base, out string, only int, send, public bool) error {
	u, err := url.Parse(base)
	if err != nil {
		return err
	}
	if host := u.Hostname(); host != "127.0.0.1" && host != "localhost" && send && !public {
		return errors.New("refused: this is not a local server; -public is needed too")
	}
	clips, err := finished(out)
	if err != nil {
		return err
	}
	// The server has no address to read a light clip back from, on purpose. So a list says what was sent.
	logName := filepath.Join(out, "uploaded-"+strings.ReplaceAll(u.Host, ":", "_")+".txt")
	old, _ := os.ReadFile(logName)
	sent := map[string]bool{}
	for line := range strings.Lines(string(old)) {
		sent[strings.TrimSpace(line)] = true
	}
	key := func(c clip) string { return fmt.Sprintf("%s %s %d", c.Run, c.Segment, c.SegmentBytes) }
	var todo []clip
	var size int64
	for _, c := range clips {
		if !sent[key(c)] {
			todo = append(todo, c)
		}
	}
	before := len(clips) - len(todo)
	if only > 0 {
		todo = todo[:min(only, len(todo))]
	}
	for _, c := range todo {
		size += c.ClipBytes
	}
	fmt.Printf("%d clips, %d sent before, %d to send (%.0f MB) to %s\n", len(clips), before, len(todo), float64(size)/1e6, base)
	if !send {
		fmt.Println("dry run: nothing was sent")
		return nil
	}
	token := os.Getenv("REALISM_BENCH_SUBMIT_TOKEN")
	log, err := os.OpenFile(logName, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()
	bad := 0
	for i, c := range todo {
		err := uploadOne(base, token, out, c)
		for try := 0; err != nil && try < 2; try++ {
			time.Sleep(2 * time.Second)
			err = uploadOne(base, token, out, c)
		}
		if err != nil {
			fmt.Printf("%d/%d %s %s: FAILED: %v\n", i+1, len(todo), c.Run, c.Segment, err)
			if bad++; bad == 3 {
				return errors.New("stopped after three failures")
			}
			continue
		}
		if _, err := fmt.Fprintln(log, key(c)); err != nil {
			return err
		}
		fmt.Printf("%d/%d %s %s: ok\n", i+1, len(todo), c.Run, c.Segment)
	}
	if bad > 0 {
		return fmt.Errorf("%d failed; run this again", bad)
	}
	return nil
}

func uploadOne(base, token, out string, c clip) error {
	n, err := segmentSize(base, c)
	if err != nil {
		return err
	}
	if n != c.SegmentBytes {
		return fmt.Errorf("the film has changed (%d bytes, was %d); run make again", n, c.SegmentBytes)
	}
	if c.Segment == tileName {
		return client.UploadTileFilm(web, base, token, c.Run, c.file(out))
	}
	return client.UploadLightClip(web, base, token, c.Run, c.Segment, c.file(out))
}
