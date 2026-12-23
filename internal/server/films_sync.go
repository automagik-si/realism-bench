package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// FilmSync copies the films of the public runs to a films store with rclone. rclone reads the
// keys from its own environment; this program never looks at them.
type FilmSync struct {
	Store  *runstore.Store
	Remote string // an rclone path: "<remote>:<bucket>", or a folder in tests
	Apply  bool   // false only prints the plan
	Out    io.Writer
}

type localFilm struct {
	name   string // the key in the film list
	label  string // for messages: the public run ID and the file
	runID  string // "<task>/<run folder>"
	relDir string
	asset  string
	info   os.FileInfo
}

// errSkipped marks a film that must not be listed now, while the sync goes on with the others.
var errSkipped = errors.New("skipped")

// Run lists a film only after its copy was read back and had the same size and hash. The list is
// saved after each film, so a stopped sync goes on where it was. Films that changed or were
// withdrawn during the sync are left out, and Run then returns an error at the end.
func (f FilmSync) Run(ctx context.Context) error {
	list, err := f.Store.LoadFilmList()
	if errors.Is(err, os.ErrNotExist) {
		list, err = nil, nil
	}
	if err != nil {
		return fmt.Errorf("%w (remove the file to build it again)", err)
	}
	kept, todo, large, err := f.plan(list)
	if err != nil {
		return err
	}
	for _, film := range large {
		fmt.Fprintf(f.Out, "stays here: %s (%.1f MB)\n", film.label, float64(film.info.Size())/1e6)
	}
	if len(large) > 0 {
		fmt.Fprintf(f.Out, "%d films stay on this server: they are over %d MB, and the CDN does not cache files over 512 MB\n", len(large), runstore.FilmMaxBytes/1_000_000)
	}
	var total int64
	for _, film := range todo {
		total += film.info.Size()
		fmt.Fprintf(f.Out, "to copy: %s (%.1f MB)\n", film.label, float64(film.info.Size())/1e6)
	}
	fmt.Fprintf(f.Out, "%d films are stored, %d to copy (%.1f GB), %d old entries to drop\n", len(kept), len(todo), float64(total)/1e9, len(list)-len(kept))
	if !f.Apply {
		fmt.Fprintln(f.Out, "This was a dry run. Nothing was sent or changed. Add --apply to do it.")
		return nil
	}
	if len(kept) != len(list) {
		if err := f.Store.SaveFilmList(kept); err != nil {
			return err
		}
	}
	skipped := 0
	for i, film := range todo {
		stored, err := f.copyFilm(ctx, film)
		if errors.Is(err, errSkipped) {
			skipped++
			fmt.Fprintf(f.Out, "%d/%d %v: %s\n", i+1, len(todo), err, film.label)
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", film.label, err)
		}
		kept[film.name] = stored
		if err := f.Store.SaveFilmList(kept); err != nil {
			return err
		}
		fmt.Fprintf(f.Out, "%d/%d checked: %s\n", i+1, len(todo), film.label)
	}

	// A long sync may outlive a film that it has listed.
	still, _, _, err := f.plan(kept)
	if err != nil {
		return err
	}
	if gone := len(kept) - len(still); gone > 0 {
		skipped += gone
		fmt.Fprintf(f.Out, "%d listed films changed or were withdrawn during the sync, and left the list\n", gone)
		if err := f.Store.SaveFilmList(still); err != nil {
			return err
		}
	}
	if err := f.printUnused(ctx, still); err != nil {
		return err
	}
	if skipped > 0 {
		return fmt.Errorf("%d films changed or were withdrawn during the sync and are not listed; run it again", skipped)
	}
	return nil
}

// plan splits the films of the public runs into those that list still describes, those to copy, and
// those that are too large for the films store.
func (f FilmSync) plan(list map[string]runstore.StoredFilm) (kept map[string]runstore.StoredFilm, todo, large []localFilm, err error) {
	films, err := f.publicFilms()
	if err != nil {
		return nil, nil, nil, err
	}
	kept = map[string]runstore.StoredFilm{}
	for _, film := range films {
		if film.info.Size() > runstore.FilmMaxBytes {
			large = append(large, film)
		} else if old, ok := list[film.name]; ok && old.Matches(film.info) {
			kept[film.name] = old
		} else {
			todo = append(todo, film)
		}
	}
	return kept, todo, large, nil
}

// publicFilms lists the films that the public server would serve, opened by the same rules.
func (f FilmSync) publicFilms() ([]localFilm, error) {
	runs, err := f.Store.List("")
	if err != nil {
		return nil, err
	}
	var out []localFilm
	for _, b := range runs {
		if !isPassedRun(b) {
			continue
		}
		relDir, err := relDirUnder(f.Store.RunsDir(), b.Dir)
		if err != nil {
			return nil, err
		}
		for _, asset := range runstore.FilmFiles {
			file, err := openMediaNoFollow(f.Store.RunsDir(), relDir, asset)
			if err != nil {
				continue // most often: this run has no such film
			}
			info, err := file.Stat()
			_ = file.Close()
			if err != nil || info.Size() == 0 {
				continue
			}
			runID := filepath.ToSlash(relDir)
			out = append(out, localFilm{
				name:   path.Join(runID, asset),
				runID:  runID,
				label:  runstore.PublicRunID(b.Meta) + "/" + asset,
				relDir: relDir,
				asset:  asset,
				info:   info,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// copyFilm uploads a private copy, so a film that changes meanwhile cannot store other bytes under
// this hash. The copy needs free space for one film in the temporary folder (TMPDIR).
func (f FilmSync) copyFilm(ctx context.Context, film localFilm) (runstore.StoredFilm, error) {
	none := runstore.StoredFilm{}
	file, err := openMediaNoFollow(f.Store.RunsDir(), film.relDir, film.asset)
	if err != nil {
		return none, fmt.Errorf("%w, the film is gone", errSkipped)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return none, err
	}
	if info.Size() == 0 || info.Size() > runstore.FilmMaxBytes {
		return none, fmt.Errorf("%w, the film is now empty or too large", errSkipped)
	}
	tmp, err := os.CreateTemp("", "film-*.mp4") // rclone takes the content type from the name
	if err != nil {
		return none, err
	}
	defer os.Remove(tmp.Name())
	sum, err := copyHashed(ctx, tmp, file, info.Size())
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return none, err
	}
	stored := runstore.StoredFilm{Size: info.Size(), ModTime: info.ModTime(), SHA256: sum}
	if err := f.recheck(film, info, stored); err != nil {
		return none, err
	}

	// A copy that an earlier sync left is read back like a new one, and replaced if it is damaged.
	remote, same := f.object(stored.ObjectKey()), false
	for _, mode := range []string{"--ignore-existing", "--ignore-times"} {
		if err := f.rclone(ctx, nil, "copyto", mode, "--s3-no-check-bucket",
			"--header-upload", "Cache-Control: public, max-age=31536000, immutable", tmp.Name(), remote); err != nil {
			return none, err
		}
		h, n := sha256.New(), &countWriter{}
		if err := f.rclone(ctx, io.MultiWriter(h, n), "cat", remote); err != nil {
			return none, err
		}
		if same = n.n == stored.Size && hex.EncodeToString(h.Sum(nil)) == sum; same {
			break
		}
	}
	if !same {
		return none, errors.New("the stored copy differs from the film, so it is not listed")
	}
	return stored, f.recheck(film, info, stored)
}

// recheck reports whether film is, at this moment, still the opened file with the copied content,
// and its run still public.
func (f FilmSync) recheck(film localFilm, opened os.FileInfo, stored runstore.StoredFilm) error {
	b, err := f.Store.Load(film.runID)
	if err != nil || !isPassedRun(b) {
		return fmt.Errorf("%w, the run is no longer public", errSkipped)
	}
	file, err := openMediaNoFollow(f.Store.RunsDir(), film.relDir, film.asset)
	if err != nil {
		return fmt.Errorf("%w, the film is gone", errSkipped)
	}
	defer file.Close()
	now, err := file.Stat()
	if err != nil || !os.SameFile(opened, now) || !stored.Matches(now) {
		return fmt.Errorf("%w, the film changed", errSkipped)
	}
	return nil
}

// printUnused names the stored objects that no listed film uses. Deleting is left to a person.
func (f FilmSync) printUnused(ctx context.Context, films map[string]runstore.StoredFilm) error {
	var out strings.Builder
	if err := f.rclone(ctx, &out, "lsf", "-R", "--files-only", f.Remote); err != nil {
		return err
	}
	used := map[string]bool{}
	for _, film := range films {
		used[film.ObjectKey()] = true
	}
	for _, key := range strings.Split(out.String(), "\n") {
		if key != "" && !used[key] {
			fmt.Fprintf(f.Out, "not used by any public film: %s\n", key)
		}
	}
	return nil
}

func (f FilmSync) object(key string) string {
	return strings.TrimRight(f.Remote, "/") + "/" + key
}

// rclone runs one command without a config file, so keys can only come from the environment. It has
// its own process group: a Ctrl-C reaches this program, which then asks rclone once to stop, and
// waits a little so that it can drop a half-finished upload.
func (f FilmSync) rclone(ctx context.Context, stdout io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "rclone", append([]string{"--config", ""}, args...)...)
	cmd.Stdout = stdout
	cmd.Stderr = f.Out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("rclone %s: %w", args[0], err)
	}
	return nil
}

// copyHashed copies r to w until ctx ends, and refuses another number of bytes than size: the film
// was then written to during the copy, which its time does not always show.
func copyHashed(ctx context.Context, w io.Writer, r io.Reader, size int64) (string, error) {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), ctxReader{ctx, r})
	if err == nil && n != size {
		err = fmt.Errorf("%w, the film changed", errSkipped)
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}
