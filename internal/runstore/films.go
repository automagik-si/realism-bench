package runstore

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MasterFilmFile is a run's full-quality film, relative to the run directory.
const MasterFilmFile = "showcase.mp4"

const (
	filmListName    = "films.json"
	filmListVersion = 1
)

// FilmMaxBytes is the largest film that the films store may serve. Cloudflare does not cache files
// over 512 MB, and then sometimes answers a range request with the whole file, which can break seeking.
const FilmMaxBytes = 500_000_000

// FilmFiles are the only files of a run that may be stored outside this server. The segments of
// the blind votes must never be: their address could then lead to the run.
var FilmFiles = []string{MasterFilmFile, WebCopyFile, TileFilmFile}

// StoredFilm is a film with a checked copy in the films store. Size and ModTime are those of the
// file on this server when it was checked, so a replaced file no longer matches.
type StoredFilm struct {
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	SHA256  string    `json:"sha256"`
}

// Matches reports whether st still describes the file that was checked.
func (f StoredFilm) Matches(st os.FileInfo) bool {
	return f.Size == st.Size() && f.ModTime.Equal(st.ModTime())
}

// ObjectKey is the film's name in the films store. It holds the content hash, so it never stands
// for two versions, and no run. The last part is the file name that a browser saves.
func (f StoredFilm) ObjectKey() string {
	return f.SHA256 + "/" + MasterFilmFile
}

type filmList struct {
	Version int                   `json:"version"`
	Films   map[string]StoredFilm `json:"films"`
}

// FilmListPath is the list of the films with a checked copy. It names stored run folders, so it
// is never served.
func (s *Store) FilmListPath() string {
	return filepath.Join(s.Root, filmListName)
}

// LoadFilmList reads the list by "<task>/<run folder>/<film file>". One bad entry refuses the
// whole list. Without a list the error is os.ErrNotExist.
func (s *Store) LoadFilmList() (map[string]StoredFilm, error) {
	raw, err := os.ReadFile(s.FilmListPath())
	if err != nil {
		return nil, err
	}
	var l filmList
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", filmListName, err)
	}
	if l.Version != filmListVersion {
		return nil, fmt.Errorf("%s: version %d is not supported", filmListName, l.Version)
	}
	for name, f := range l.Films {
		if err := checkFilm(name, f); err != nil {
			return nil, fmt.Errorf("%s: %q: %w", filmListName, name, err)
		}
	}
	return l.Films, nil
}

// SaveFilmList replaces the list in one step.
func (s *Store) SaveFilmList(films map[string]StoredFilm) error {
	return writeJSONAtomic(s.Root, filmListName, filmList{Version: filmListVersion, Films: films}, nil)
}

func checkFilm(name string, f StoredFilm) error {
	parts := strings.SplitN(name, "/", 3)
	if len(parts) != 3 || !isStoreEntryName(parts[0]) || !isStoreEntryName(parts[1]) || !IsFilmFile(parts[2]) {
		return errors.New("not a film of a run")
	}
	if sum, err := hex.DecodeString(f.SHA256); err != nil || len(sum) != 32 || strings.ToLower(f.SHA256) != f.SHA256 {
		return errors.New("bad sha256")
	}
	if f.Size <= 0 || f.ModTime.IsZero() {
		return errors.New("no size or no time")
	}
	return nil
}

// IsFilmFile reports whether rel, relative to a run directory, is one of FilmFiles.
func IsFilmFile(rel string) bool {
	for _, f := range FilmFiles {
		if rel == f {
			return true
		}
	}
	return false
}
