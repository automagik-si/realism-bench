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
	relDir string
	asset  string
	info   os.FileInfo
}

// Run lists a film only after its copy was read back and had the same size and hash. The list is
// saved after each film, so a stopped sync goes on where it was.
func (f FilmSync) Run(ctx context.Context) error {
	films, err := f.publicFilms()
	if err != nil {
		return err
	}
	list, err := f.Store.LoadFilmList()
	if errors.Is(err, os.ErrNotExist) {
		list, err = nil, nil
	}
	if err != nil {
		return fmt.Errorf("%w (remove the file to build it again)", err)
	}

	kept := map[string]runstore.StoredFilm{}
	var todo []localFilm
	var bytes int64
	for _, film := range films {
		if old, ok := list[film.name]; ok && old.Matches(film.info) {
			kept[film.name] = old
			continue
		}
		todo = append(todo, film)
		bytes += film.info.Size()
	}
	for _, film := range todo {
		fmt.Fprintf(f.Out, "to copy: %s (%.1f MB)\n", film.label, float64(film.info.Size())/1e6)
	}
	fmt.Fprintf(f.Out, "%d films are stored, %d to copy (%.1f GB), %d old entries to drop\n", len(kept), len(todo), float64(bytes)/1e9, len(list)-len(kept))
	if !f.Apply {
		fmt.Fprintln(f.Out, "This was a dry run. Nothing was sent or changed. Add --apply to do it.")
		return nil
	}
	if len(kept) != len(list) {
		if err := f.Store.SaveFilmList(kept); err != nil {
			return err
		}
	}
	for i, film := range todo {
		stored, err := f.copyFilm(ctx, film)
		if err != nil {
			return fmt.Errorf("%s: %w", film.label, err)
		}
		kept[film.name] = stored
		if err := f.Store.SaveFilmList(kept); err != nil {
			return err
		}
		fmt.Fprintf(f.Out, "%d/%d checked: %s\n", i+1, len(todo), film.label)
	}
	return f.printUnused(ctx, kept)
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
			out = append(out, localFilm{
				name:   path.Join(filepath.ToSlash(relDir), asset),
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

func (f FilmSync) copyFilm(ctx context.Context, film localFilm) (runstore.StoredFilm, error) {
	file, err := openMediaNoFollow(f.Store.RunsDir(), film.relDir, film.asset)
	if err != nil {
		return runstore.StoredFilm{}, err
	}
	defer file.Close()
	sum, size, err := hashOf(file)
	if err != nil {
		return runstore.StoredFilm{}, err
	}
	stored := runstore.StoredFilm{Size: size, ModTime: film.info.ModTime(), SHA256: sum}
	local, err := filepath.Abs(filepath.Join(f.Store.RunsDir(), film.relDir, filepath.FromSlash(film.asset)))
	if err != nil {
		return runstore.StoredFilm{}, err
	}
	remote := f.object(stored.ObjectKey())

	// A copy that an earlier sync left is read back like a new one, and replaced if it is damaged.
	same := false
	for _, mode := range []string{"--ignore-existing", "--ignore-times"} {
		if err := f.rclone(ctx, nil, "copyto", mode, "--s3-no-check-bucket",
			"--header-upload", "Cache-Control: public, max-age=31536000, immutable", local, remote); err != nil {
			return runstore.StoredFilm{}, err
		}
		h := sha256.New()
		n := &countWriter{}
		if err := f.rclone(ctx, io.MultiWriter(h, n), "cat", remote); err != nil {
			return runstore.StoredFilm{}, err
		}
		if same = n.n == size && hex.EncodeToString(h.Sum(nil)) == sum; same {
			break
		}
	}
	if !same {
		return runstore.StoredFilm{}, errors.New("the stored copy differs from the film, so it is not listed")
	}
	if now, err := os.Lstat(local); err != nil || !stored.Matches(now) {
		return runstore.StoredFilm{}, errors.New("the film changed during the copy, so it is not listed; run the sync again")
	}
	return stored, nil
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
	for _, key := range strings.Fields(out.String()) {
		if !used[key] {
			fmt.Fprintf(f.Out, "not used by any public film: %s\n", key)
		}
	}
	return nil
}

func (f FilmSync) object(key string) string {
	return strings.TrimRight(f.Remote, "/") + "/" + key
}

// rclone runs one command without a config file, so keys can only come from the environment.
func (f FilmSync) rclone(ctx context.Context, stdout io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "rclone", append([]string{"--config", ""}, args...)...)
	cmd.Stdout = stdout
	cmd.Stderr = f.Out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rclone %s: %w", args[0], err)
	}
	return nil
}

func hashOf(r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}
