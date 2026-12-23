package server

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// ParseFilmsURL reads the public address of the films store: an https origin such as
// https://films.example.org. The error does not repeat the value.
func ParseFilmsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		strings.HasSuffix(u.Host, ":") || !validPort(u.Port()) ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("the films address must be an https origin, such as https://films.example.org")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

func validPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return port == "" || err == nil && n > 0
}

// filmStore knows which films have a checked copy at base. It reads the list again when the file
// changes, so a sync needs no restart.
type filmStore struct {
	base  *url.URL
	store *runstore.Store

	mu    sync.Mutex
	seen  os.FileInfo
	films map[string]runstore.StoredFilm
	fault string // the last logged problem
}

func newFilmStore(base *url.URL, store *runstore.Store) *filmStore {
	if base == nil || store == nil {
		return nil
	}
	f := &filmStore{base: base, store: store}
	f.list() // logs a missing or bad list at the start, not only when somebody opens a film
	return f
}

// redirect sends the request to the copy of the film, if there is one of exactly this local file.
// The caller has already checked that the run is public and opened the file. A nil filmStore, any
// other file and any problem with the list answer false, and the caller serves the local file.
func (f *filmStore) redirect(w http.ResponseWriter, r *http.Request, relRunDir, asset string, st os.FileInfo) bool {
	if f == nil || !runstore.IsFilmFile(asset) || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	film, ok := f.list()[path.Join(filepath.ToSlash(relRunDir), asset)]
	if !ok || !film.Matches(st) || st.Size() > runstore.FilmMaxBytes {
		return false
	}
	// A cached redirect would outlive a withdrawn run, a replaced film or a removed setting.
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, f.base.JoinPath(film.ObjectKey()).String(), http.StatusTemporaryRedirect)
	return true
}

func (f *filmStore) list() map[string]runstore.StoredFilm {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, err := os.Stat(f.store.FilmListPath())
	if err == nil && f.seen != nil && os.SameFile(st, f.seen) && st.Size() == f.seen.Size() && st.ModTime().Equal(f.seen.ModTime()) {
		return f.films
	}
	f.films, f.seen = nil, nil
	if err == nil {
		f.seen = st
		f.films, err = f.store.LoadFilmList()
	}
	fault := ""
	if errors.Is(err, os.ErrNotExist) {
		fault = "there is no list of stored films yet"
	} else if err != nil {
		fault = err.Error()
	}
	if fault != "" && fault != f.fault {
		log.Printf("films: this server serves every film itself: %s", fault)
	}
	f.fault = fault
	return f.films
}
