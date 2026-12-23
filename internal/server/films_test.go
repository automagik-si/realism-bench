package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

const filmsHost = "https://films.example.test"

func filmsServer(t *testing.T, st *runstore.Store, filmsURL string) *httptest.Server {
	t.Helper()
	opts := server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: true}
	if filmsURL != "" {
		u, err := server.ParseFilmsURL(filmsURL)
		if err != nil {
			t.Fatal(err)
		}
		opts.FilmsURL = u
	}
	srv := server.New(opts)
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func openStore(t *testing.T) *runstore.Store {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// filmRun is a run with a master, a web copy and a segment, all with different bytes.
func filmRun(t *testing.T, st *runstore.Store, model string) runstore.RunBundle {
	t.Helper()
	b := seedWebRun(t, st, model)
	for _, dir := range []string{"web", "segments"} {
		if err := os.MkdirAll(filepath.Join(b.Dir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(b.Dir, "showcase.mp4"), webTestMaster+model)
	writeFile(t, filepath.Join(b.Dir, "web", "showcase.mp4"), "copy of "+model)
	writeFile(t, filepath.Join(b.Dir, "segments", "seg_0.mp4"), "segment of "+model)
	return b
}

// tiledRun is a filmRun that has all of runstore.FilmFiles.
func tiledRun(t *testing.T, st *runstore.Store, model string) runstore.RunBundle {
	t.Helper()
	b := filmRun(t, st, model)
	writeFile(t, filepath.Join(b.Dir, filepath.FromSlash(runstore.TileFilmFile)), "tile of "+model)
	return b
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func listFilms(t *testing.T, st *runstore.Store, b runstore.RunBundle, assets ...string) {
	t.Helper()
	films, err := st.LoadFilmList()
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if films == nil {
		films = map[string]runstore.StoredFilm{}
	}
	for _, asset := range assets {
		name := filepath.Join(b.Dir, asset)
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		films[b.Meta.Task+"/"+filepath.Base(b.Dir)+"/"+asset] = runstore.StoredFilm{Size: info.Size(), ModTime: info.ModTime(), SHA256: sha(readFile(t, name))}
	}
	if err := st.SaveFilmList(films); err != nil {
		t.Fatal(err)
	}
}

// replaceFile swaps a file in one step, as the sync does.
func replaceFile(t *testing.T, name, body string) {
	t.Helper()
	writeFile(t, name+".new", body)
	if err := os.Rename(name+".new", name); err != nil {
		t.Fatal(err)
	}
}

type reply struct {
	code   int
	header http.Header
	body   string
}

// ask sends one request and does not follow a redirect.
func ask(t *testing.T, method, url string, headers ...string) reply {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	resp.Header.Del("Date")
	return reply{resp.StatusCode, resp.Header, string(body)}
}

func wantLocal(t *testing.T, what string, got reply, body string) {
	t.Helper()
	if got.code != http.StatusOK || got.body != body || got.header.Get("Location") != "" {
		t.Errorf("%s: got %d %q to %q, want the local file", what, got.code, got.body, got.header.Get("Location"))
	}
}

func TestFilmsRedirectOnlyListedFilms(t *testing.T) {
	st := openStore(t)
	listed, unlisted := tiledRun(t, st, "model-a"), tiledRun(t, st, "model-b")
	listFilms(t, st, listed, runstore.FilmFiles...)
	on, off := filmsServer(t, st, filmsHost), filmsServer(t, st, "")

	for _, asset := range runstore.FilmFiles {
		film := readFile(t, filepath.Join(listed.Dir, asset))
		want := filmsHost + "/" + sha(film) + "/showcase.mp4"
		media := "/media/" + listed.Meta.ID + "/" + asset
		for _, method := range []string{"GET", "HEAD"} {
			for _, h := range [][]string{nil, {"Range", "bytes=3-9"}, {"Range", "bytes=999999-"}} {
				got := ask(t, method, on.URL+media, h...)
				if got.code != http.StatusTemporaryRedirect || got.header.Get("Location") != want || got.header.Get("Cache-Control") != "no-store" {
					t.Errorf("%s %s %v: got %d to %q (%s), want a redirect to %q that no cache keeps", method, asset, h, got.code, got.header.Get("Location"), got.header.Get("Cache-Control"), want)
				}
			}
		}
		since := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
		if got := ask(t, "GET", on.URL+media, "If-Modified-Since", since); got.code != http.StatusTemporaryRedirect {
			t.Errorf("%s with If-Modified-Since: got %d, want a redirect", asset, got.code)
		}
		if got := ask(t, "POST", on.URL+media); got.header.Get("Location") != "" {
			t.Errorf("POST %s was redirected", asset)
		}
		if strings.Contains(want, listed.Meta.ID) {
			t.Errorf("the address of %s names the run", asset)
		}
		wantLocal(t, "without the setting, "+asset, ask(t, "GET", off.URL+media), film)
	}

	// Whatever is not a listed film gets the same answer, header by header, with and without the setting.
	for _, path := range []string{
		listed.Meta.ID + "/segments/seg_0.mp4",
		listed.Meta.ID + "/meta.json",
		unlisted.Meta.ID + "/showcase.mp4",
		unlisted.Meta.ID + "/web/showcase.mp4",
		"r-glass-counter/no-such-run/showcase.mp4",
	} {
		for _, method := range []string{"GET", "HEAD"} {
			for _, h := range [][]string{nil, {"Range", "bytes=3-9"}, {"Range", "bytes=999999-"}} {
				a, b := ask(t, method, off.URL+"/media/"+path, h...), ask(t, method, on.URL+"/media/"+path, h...)
				aj, _ := json.Marshal([]any{a.code, a.header, a.body})
				bj, _ := json.Marshal([]any{b.code, b.header, b.body})
				if string(aj) != string(bj) || b.code == http.StatusTemporaryRedirect {
					t.Errorf("%s %s %v changes with the setting:\noff %s\non  %s", method, path, h, aj, bj)
				}
			}
		}
	}

	// Pages and API answers keep the address on this server.
	if got := ask(t, "GET", on.URL+"/api/v1/runs/"+listed.Meta.ID); got.code != 200 || strings.Contains(got.body, filmsHost) || strings.Contains(got.body, sha(readFile(t, filepath.Join(listed.Dir, "showcase.mp4")))) {
		t.Errorf("the run API names the films store: %d %s", got.code, got.body)
	}
}

func TestFilmsReplacedFileIsServedLocally(t *testing.T) {
	st := openStore(t)
	b := filmRun(t, st, "model-a")
	ts := filmsServer(t, st, filmsHost)
	master := filepath.Join(b.Dir, "showcase.mp4")
	media := ts.URL + "/media/" + b.Meta.ID + "/showcase.mp4"

	for name, change := range map[string]func(string) string{
		"another size": func(old string) string { return old + "more" },
		"same size":    func(old string) string { return old[1:] + old[:1] },
	} {
		film := change(readFile(t, master))
		listFilms(t, st, b, "showcase.mp4")
		if got := ask(t, "GET", media); got.code != http.StatusTemporaryRedirect {
			t.Fatalf("%s: listed film: got %d", name, got.code)
		}
		if code := postRunFile(t, ts, b.Meta.ID, "kind=video", "tok", strings.NewReader(film)); code != http.StatusOK {
			t.Fatalf("%s: upload: got %d", name, code)
		}
		wantLocal(t, "replaced film, "+name, ask(t, "GET", media), film)
	}

	// An old time with another size is not the checked file either.
	listFilms(t, st, b, "showcase.mp4")
	info, err := os.Stat(master)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, master, "short")
	if err := os.Chtimes(master, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	wantLocal(t, "another size with the old time", ask(t, "GET", media), "short")

	if err := os.Remove(master); err != nil {
		t.Fatal(err)
	}
	if got := ask(t, "GET", media); got.code != http.StatusNotFound {
		t.Errorf("a listed film without a local file: got %d, want 404", got.code)
	}
}

func TestFilmsBadListServesLocalFiles(t *testing.T) {
	st := openStore(t)
	b := filmRun(t, st, "model-a")
	listFilms(t, st, b, "showcase.mp4")
	good := readFile(t, st.FilmListPath())
	key := b.Meta.Task + "/" + filepath.Base(b.Dir)
	film := readFile(t, filepath.Join(b.Dir, "showcase.mp4"))
	logs := captureLog(t)
	ts := filmsServer(t, st, filmsHost)
	media := ts.URL + "/media/" + b.Meta.ID

	for name, bad := range map[string]string{
		"cut off":       good[:len(good)/2],
		"empty":         "",
		"other version": strings.Replace(good, `"version": 1`, `"version": 2`, 1),
		"bad hash":      strings.Replace(good, sha(film), "../"+sha(film)[3:], 1),
		"upper case":    strings.Replace(good, sha(film), strings.ToUpper(sha(film)), 1),
		"a segment":     strings.Replace(good, key+"/showcase.mp4", key+"/segments/seg_0.mp4", 1),
		"no size":       strings.Replace(good, `"size": `, `"size": -`, 1),
		"no time":       strings.Replace(good, `"mod_time": "2`, `"mod_time": "0001-01-01T00:00:00Z", "old": "2`, 1),
		"another path":  strings.Replace(good, key+"/showcase.mp4", key+"/../showcase.mp4", 1),
	} {
		logs.take()
		if bad == good {
			t.Fatalf("%s: the list was not changed", name)
		}
		replaceFile(t, st.FilmListPath(), bad)
		for range 3 {
			wantLocal(t, name, ask(t, "GET", media+"/showcase.mp4"), film)
		}
		if lines := logs.take(); len(lines) != 1 || !strings.Contains(lines[0], "films: this server serves every film itself") {
			t.Errorf("%s: logged %q, want one line", name, lines)
		}
		if got := ask(t, "GET", media+"/segments/seg_0.mp4"); got.code != http.StatusOK {
			t.Errorf("%s: segment: got %d", name, got.code)
		}
		// A repaired list works without a restart.
		replaceFile(t, st.FilmListPath(), good)
		if got := ask(t, "GET", media+"/showcase.mp4"); got.code != http.StatusTemporaryRedirect {
			t.Errorf("%s: after the repair: got %d", name, got.code)
		}
	}

	if err := os.Remove(st.FilmListPath()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		wantLocal(t, "no list", ask(t, "GET", media+"/showcase.mp4"), film)
	}
	if lines := logs.take(); len(lines) != 1 {
		t.Errorf("no list: logged %q, want one line", lines)
	}
}

func TestFilmsOfHiddenRunsAreNeverRedirected(t *testing.T) {
	st := openStore(t)
	b := tiledRun(t, st, "model-a")
	listFilms(t, st, b, runstore.FilmFiles...)
	ts := filmsServer(t, st, filmsHost)
	media := ts.URL + "/media/" + b.Meta.ID + "/"
	if got := ask(t, "GET", media+"showcase.mp4"); got.code != http.StatusTemporaryRedirect {
		t.Fatalf("public run: got %d", got.code)
	}

	ev := *b.Eval
	ev.Passed = false
	if err := st.SaveEval(b.Dir, ev); err != nil {
		t.Fatal(err)
	}
	for _, asset := range runstore.FilmFiles {
		if got := ask(t, "GET", media+asset); got.code != http.StatusNotFound || got.header.Get("Location") != "" {
			t.Errorf("%s of a run that no longer passes: got %d to %q, want 404", asset, got.code, got.header.Get("Location"))
		}
	}

	// A run folder that was moved to a private name is not a run any more.
	if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
		t.Fatal(err)
	}
	private := ".quarantine-" + filepath.Base(b.Dir)
	if err := os.Rename(b.Dir, filepath.Join(filepath.Dir(b.Dir), private)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{b.Meta.ID, b.Meta.Task + "/" + private} {
		if got := ask(t, "GET", ts.URL+"/media/"+id+"/showcase.mp4"); got.code != http.StatusNotFound || got.header.Get("Location") != "" {
			t.Errorf("quarantined run as %s: got %d to %q, want 404", id, got.code, got.header.Get("Location"))
		}
	}
}

// A run without segments shows its master in the blind votes. That is the one clip which is also
// in the films store, so it must not lead there.
func TestBlindClipsNeverLeadToTheFilmsStore(t *testing.T) {
	st := openStore(t)
	var films []string
	for _, model := range []string{"model-a", "model-b"} {
		b := tiledRun(t, st, model)
		listFilms(t, st, b, runstore.FilmFiles...)
		films = append(films, readFile(t, filepath.Join(b.Dir, "showcase.mp4")))
	}
	ts := filmsServer(t, st, filmsHost)

	var pair struct {
		SideA, SideB struct {
			VideoURL string `json:"video_url"`
		}
	}
	var raw struct {
		A json.RawMessage `json:"side_a"`
		B json.RawMessage `json:"side_b"`
	}
	got := ask(t, "GET", ts.URL+"/api/v1/arena/pair?task=r-glass-counter&suite=all")
	if err := json.Unmarshal([]byte(got.body), &raw); err != nil || json.Unmarshal(raw.A, &pair.SideA) != nil || json.Unmarshal(raw.B, &pair.SideB) != nil {
		t.Fatalf("pair: %v %s", err, got.body)
	}
	var clip struct {
		VideoURL string `json:"video_url"`
	}
	next := ask(t, "GET", ts.URL+"/api/v1/reality/next?task=r-glass-counter&suite=all")
	if err := json.Unmarshal([]byte(next.body), &clip); err != nil {
		t.Fatalf("clip: %v %s", err, next.body)
	}

	replies := []reply{got, next}
	for _, u := range []string{pair.SideA.VideoURL, pair.SideB.VideoURL, clip.VideoURL} {
		if u == "" {
			t.Fatalf("no clip address in %s or %s", got.body, next.body)
		}
		full := ask(t, "GET", ts.URL+u)
		if full.code != http.StatusOK || (full.body != films[0] && full.body != films[1]) {
			t.Errorf("clip: got %d %q, want one of the masters from this server", full.code, full.body)
		}
		replies = append(replies, full, ask(t, "HEAD", ts.URL+u), ask(t, "GET", ts.URL+u, "Range", "bytes=3-9"))
	}
	for _, r := range replies {
		all := r.body
		for k, v := range r.header {
			all += k + strings.Join(v, "")
		}
		for _, secret := range []string{filmsHost, sha(films[0]), sha(films[1])} {
			if r.code >= 300 || strings.Contains(all, secret) {
				t.Errorf("a blind answer leads to the films store: %d %s", r.code, all)
			}
		}
	}
}

func TestFilmListIsNotServed(t *testing.T) {
	st := openStore(t)
	b := filmRun(t, st, "model-a")
	listFilms(t, st, b, "showcase.mp4")
	ts := filmsServer(t, st, filmsHost)
	hash := sha(readFile(t, filepath.Join(b.Dir, "showcase.mp4")))
	for _, p := range []string{"/films.json", "/media/films.json", "/media/" + b.Meta.ID + "/films.json", "/media/" + b.Meta.ID + "/../../../films.json"} {
		if got := ask(t, "GET", ts.URL+p); strings.Contains(got.body, hash) {
			t.Errorf("%s serves the list of films", p)
		}
	}
}

func TestParseFilmsURL(t *testing.T) {
	for _, ok := range []string{"https://films.example.org", "https://films.example.org/", "https://films.example.org:8443"} {
		if u, err := server.ParseFilmsURL(ok); err != nil || u.String() != strings.TrimSuffix(ok, "/") {
			t.Errorf("%s: %v %v", ok, u, err)
		}
	}
	for _, bad := range []string{
		"", "films.example.org", "http://films.example.org", "//films.example.org", "https://", "https://:443",
		"https://user:secret-word@films.example.org", "https://films.example.org/secret-word", "https://films.example.org?secret-word",
		"https://films.example.org:", "https://[::1]:", "https://films.example.org:0", "https://films.example.org:99999",
		"https://films.example.org#secret-word", "https://films.example.org?", "https://films .example.org/secret-word",
	} {
		if u, err := server.ParseFilmsURL(bad); err == nil {
			t.Errorf("%q was accepted as %s", bad, u)
		} else if strings.Contains(err.Error(), "secret-word") {
			t.Errorf("%q: the error repeats the value: %v", bad, err)
		}
	}
}

// fakeRclone puts a small rclone for folders in the PATH, so the sync is tested without a network.
// The variable BREAK damages what it stores: once, or always. The shell code in DO runs once, at
// the first call of the command in ON, before the command does its work.
func fakeRclone(t *testing.T) (remote, calls string) {
	t.Helper()
	bin := t.TempDir()
	remote, calls = filepath.Join(t.TempDir(), "bucket"), filepath.Join(bin, "calls")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/bash
set -eu
echo "$*" >> "` + calls + `"
[[ "$1" == --config && -z "$2" ]] || { echo "a config file is in use" >&2; exit 2; }
cmd="$3"
if [[ "${ON:-}" == "$cmd" && ! -e "$0.did" ]]; then touch "$0.did"; eval "$DO"; fi
case "$cmd" in
copyto)
  dst="${@: -1}"; src="${@: -2:1}"
  if [[ "$4" == --ignore-existing && -e "$dst" ]]; then exit 0; fi
  mkdir -p "$(dirname "$dst")"
  cp "$src" "$dst"
  if [[ "${BREAK:-}" == always || ( "${BREAK:-}" == once && "$4" == --ignore-existing ) ]]; then printf X | dd of="$dst" conv=notrunc 2>/dev/null; fi ;;
cat) cat "$4" ;;
lsf) cd "${@: -1}" && find . -type f | sed 's#^\./##' ;;
*) exit 9 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "rclone"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return remote, calls
}

func syncFilms(st *runstore.Store, remote string, apply bool) (string, error) {
	var out bytes.Buffer
	err := server.FilmSync{Store: st, Remote: remote, Apply: apply, Out: &out}.Run(context.Background())
	return out.String(), err
}

func TestFilmSync(t *testing.T) {
	st := openStore(t)
	a := tiledRun(t, st, "model-a")
	hidden := tiledRun(t, st, "model-hidden")
	ev := *hidden.Eval
	ev.Passed = false
	if err := st.SaveEval(hidden.Dir, ev); err != nil {
		t.Fatal(err)
	}
	remote, calls := fakeRclone(t)
	ts := filmsServer(t, st, filmsHost)

	out, err := syncFilms(st, "", false)
	if err != nil || !strings.Contains(out, "3 to copy") || !strings.Contains(out, "dry run") {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if _, err := os.Stat(st.FilmListPath()); !os.IsNotExist(err) {
		t.Fatal("the dry run wrote a list")
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("the dry run called rclone")
	}

	if out, err := syncFilms(st, remote, true); err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	objects, _ := filepath.Glob(filepath.Join(remote, "*", "*"))
	if len(objects) != 3 {
		t.Fatalf("stored %v, want the three films of the public run and no segment", objects)
	}
	for _, asset := range runstore.FilmFiles {
		film := readFile(t, filepath.Join(a.Dir, asset))
		if got := readFile(t, filepath.Join(remote, sha(film), "showcase.mp4")); got != film {
			t.Errorf("%s: stored %q", asset, got)
		}
		if got := ask(t, "GET", ts.URL+"/media/"+a.Meta.ID+"/"+asset); got.code != http.StatusTemporaryRedirect {
			t.Errorf("%s after the sync: got %d", asset, got.code)
		}
	}

	// A second sync copies nothing. A withdrawn run leaves the list, and its objects are named.
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	if out, err := syncFilms(st, remote, true); err != nil || !strings.Contains(out, "3 films are stored, 0 to copy") || strings.Contains(readFile(t, calls), "copyto") {
		t.Errorf("second sync: %v\n%s", err, out)
	}
	ev = *a.Eval
	ev.Passed = false
	if err := st.SaveEval(a.Dir, ev); err != nil {
		t.Fatal(err)
	}
	out, err = syncFilms(st, remote, true)
	if films, _ := st.LoadFilmList(); err != nil || len(films) != 0 || strings.Count(out, "not used by any public film") != 3 {
		t.Errorf("withdrawn run: %v, %d films listed\n%s", err, len(films), out)
	}
}

func TestFilmSyncListsOnlyCheckedCopies(t *testing.T) {
	st := openStore(t)
	b := filmRun(t, st, "model-a")
	remote, _ := fakeRclone(t)

	t.Setenv("BREAK", "always")
	out, err := syncFilms(st, remote, true)
	if films, _ := st.LoadFilmList(); err == nil || !strings.Contains(err.Error(), "differs") || len(films) != 0 {
		t.Fatalf("a damaged copy: %v, %d films listed\n%s", err, len(films), out)
	}

	// The damaged object is still there. The next sync finds and replaces it. A second copy also
	// repairs one that was damaged on its way.
	t.Setenv("BREAK", "once")
	if out, err := syncFilms(st, remote, true); err != nil {
		t.Fatalf("repair: %v\n%s", err, out)
	}
	master := readFile(t, filepath.Join(b.Dir, "showcase.mp4"))
	if got := readFile(t, filepath.Join(remote, sha(master), "showcase.mp4")); got != master {
		t.Errorf("after the repair the store holds %q", got)
	}

	// A bad list is never overwritten.
	writeFile(t, st.FilmListPath(), "{")
	if _, err := syncFilms(st, remote, true); err == nil || readFile(t, st.FilmListPath()) != "{" {
		t.Errorf("bad list: %v", err)
	}
}

// A sync that stops half way keeps what it has checked.
func TestFilmSyncGoesOnAfterAStop(t *testing.T) {
	st := openStore(t)
	filmRun(t, st, "model-a")
	remote, calls := fakeRclone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := writerFunc(func(p []byte) (int, error) {
		if strings.HasPrefix(string(p), "1/2 checked") {
			cancel()
		}
		return len(p), nil
	})
	if err := (server.FilmSync{Store: st, Remote: remote, Apply: true, Out: stop}).Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("the sync did not stop as cancelled: %v", err)
	}
	if n := strings.Count(readFile(t, calls), "copyto"); n != 1 {
		t.Fatalf("%d uploads began, want 1", n)
	}
	if films, err := st.LoadFilmList(); err != nil || len(films) != 1 {
		t.Fatalf("after the stop: %d films listed, %v", len(films), err)
	}
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	if out, err := syncFilms(st, remote, true); err != nil || !strings.Contains(out, "1 films are stored, 1 to copy") || strings.Count(readFile(t, calls), "copyto") != 1 {
		t.Fatalf("the next sync: %v\n%s", err, out)
	}
}

// A film may change, or its run may be withdrawn, at any moment of a long sync. The sync goes on
// with the other films, never lists such a film, never stores other bytes under a hash, and ends
// with an error.
func TestFilmSyncDuringChanges(t *testing.T) {
	const changed, unfit = "the film changed", "the film is now empty or too large"
	for name, tc := range map[string]struct {
		on     string // when: the first call of this rclone command, or "plan" before any
		do     string // shell code; $run is the folder of the run whose film is at work
		reason string
		listed int // of 4 films
		stored int
		unused int
	}{
		"withdrawn before the upload":     {"plan", `sed -i 's/"passed": true/"passed": false/' "$run/eval.json"`, "the run is no longer public", 2, 2, 0},
		"withdrawn during the upload":     {"copyto", `sed -i 's/"passed": true/"passed": false/' "$run/eval.json"`, "the run is no longer public", 2, 3, 1},
		"withdrawn during the read-back":  {"cat", `sed -i 's/"passed": true/"passed": false/' "$run/eval.json"`, "the run is no longer public", 2, 3, 1},
		"withdrawn after it was listed":   {"lsf", "", "left the list", 2, 4, 2},
		"replaced during the upload":      {"copyto", `echo new > "$run/n"; mv "$run/n" "$run/showcase.mp4"`, changed, 3, 4, 1},
		"written to during the upload":    {"copyto", `echo more >> "$run/showcase.mp4"`, changed, 3, 4, 1},
		"replaced, same size and time":    {"copyto", `tr a-z b-za < "$run/showcase.mp4" > "$run/n"; touch -r "$run/showcase.mp4" "$run/n"; mv "$run/n" "$run/showcase.mp4"`, changed, 3, 4, 1},
		"emptied before the upload":       {"plan", `: > "$run/showcase.mp4"`, unfit, 3, 3, 0},
		"grown over the limit":            {"plan", `truncate -s 500000001 "$run/showcase.mp4"`, unfit, 3, 3, 0},
		"removed before the upload":       {"plan", `rm "$run/showcase.mp4"`, "the film is gone", 3, 3, 0},
		"a link instead of the film":      {"copyto", `mv "$run/showcase.mp4" "$run/n"; ln -s n "$run/showcase.mp4"`, "the film is gone", 3, 4, 1},
		"replaced before the upload (ok)": {"plan", `echo new > "$run/n"; mv "$run/n" "$run/showcase.mp4"`, "", 4, 4, 0},
	} {
		t.Run(name, func(t *testing.T) {
			st := openStore(t)
			filmRun(t, st, "model-a")
			filmRun(t, st, "model-b")
			remote, _ := fakeRclone(t)
			runs, _ := filepath.Glob(filepath.Join(st.RunsDir(), "*", "*"))
			if len(runs) != 2 {
				t.Fatal(runs)
			}
			run := runs[0] // the sync works in the order of the names, so this one comes first
			t.Setenv("run", run)
			t.Setenv("ON", tc.on)
			t.Setenv("DO", tc.do)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)

			withdraw := func() {
				eval := filepath.Join(run, "eval.json")
				writeFile(t, eval, strings.Replace(readFile(t, eval), `"passed": true`, `"passed": false`, 1))
			}
			var out bytes.Buffer
			w := writerFunc(func(p []byte) (int, error) {
				switch {
				case tc.on == "plan" && strings.Contains(string(p), "4 to copy"):
					if msg, err := exec.Command("bash", "-c", tc.do).CombinedOutput(); err != nil {
						t.Fatalf("%v: %s", err, msg)
					}
				case tc.on == "lsf" && strings.HasPrefix(string(p), "4/4 checked"):
					withdraw()
				}
				return out.Write(p)
			})
			err := server.FilmSync{Store: st, Remote: remote, Apply: true, Out: w}.Run(context.Background())
			if (err == nil) != (tc.reason == "") || !strings.Contains(out.String(), tc.reason) {
				t.Errorf("got error %v, want one only with the reason %q\n%s", err, tc.reason, &out)
			}

			films, lerr := st.LoadFilmList()
			if lerr != nil || len(films) != tc.listed {
				t.Errorf("%d films are listed (%v), want %d\n%s", len(films), lerr, tc.listed, &out)
			}
			for name, film := range films {
				if got := readFile(t, filepath.Join(st.RunsDir(), name)); sha(got) != film.SHA256 {
					t.Errorf("%s is listed with the hash of other bytes", name)
				}
			}
			objects, _ := filepath.Glob(filepath.Join(remote, "*", "*"))
			for _, o := range objects {
				if got := readFile(t, o); got == "" || sha(got) != filepath.Base(filepath.Dir(o)) {
					t.Errorf("%s holds other bytes: %q", o, got)
				}
			}
			if n := strings.Count(out.String(), "not used by any public film"); len(objects) != tc.stored || n != tc.unused {
				t.Errorf("%d objects are stored and %d named as unused, want %d and %d\n%s", len(objects), n, tc.stored, tc.unused, &out)
			}
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Errorf("the sync left %v", left)
			}
		})
	}
}

func TestFilmSyncSkipsEmptyFilmsAndNamesOddObjects(t *testing.T) {
	st := openStore(t)
	b := filmRun(t, st, "model-a")
	writeFile(t, filepath.Join(b.Dir, "showcase.mp4"), "")
	remote, _ := fakeRclone(t)
	writeFile(t, filepath.Join(remote, "two words.txt"), "x")
	out, err := syncFilms(st, remote, true)
	if err != nil || !strings.Contains(out, "0 films are stored, 1 to copy") || !strings.Contains(out, "public film: two words.txt\n") {
		t.Errorf("%v\n%s", err, out)
	}
}

// A stop during an upload asks rclone to end, and leaves no temporary copy and no entry.
func TestFilmSyncStopsDuringAnUpload(t *testing.T) {
	st := openStore(t)
	filmRun(t, st, "model-a")
	remote, _ := fakeRclone(t)
	dir, tmp := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("dir", dir)
	t.Setenv("ON", "copyto")
	t.Setenv("DO", `trap 'touch "$dir/asked"; exit 1' INT; sleep 30 >/dev/null 2>&1 & touch "$dir/started"; wait`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- server.FilmSync{Store: st, Remote: remote, Apply: true, Out: io.Discard}.Run(ctx)
	}()
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	for end := time.Now().Add(20 * time.Second); !exists("started"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the upload did not begin")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want cancelled", err)
	}
	if !exists("asked") {
		t.Error("rclone was not asked to stop")
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("the sync left %v", left)
	}
	if films, _ := st.LoadFilmList(); len(films) != 0 {
		t.Errorf("%d films are listed", len(films))
	}
}

func TestCopyHashed(t *testing.T) {
	var out bytes.Buffer
	if sum, err := server.CopyHashed(context.Background(), &out, strings.NewReader("film"), 4); err != nil || sum != sha("film") || out.String() != "film" {
		t.Errorf("copy: %q %q %v", out.String(), sum, err)
	}
	for _, size := range []int64{3, 5} {
		if _, err := server.CopyHashed(context.Background(), io.Discard, strings.NewReader("film"), size); err == nil {
			t.Errorf("4 bytes were accepted as %d", size)
		}
	}
	out.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := server.CopyHashed(ctx, &out, strings.NewReader("film"), 4); !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Errorf("after a stop: %v, %d bytes copied", err, out.Len())
	}
}

// Films over the limit stay on this server, also when an older list still has them.
func TestLargeFilmsStayHere(t *testing.T) {
	st := openStore(t)
	b := filmRun(t, st, "model-a")
	master := filepath.Join(b.Dir, "showcase.mp4")
	remote, _ := fakeRclone(t)
	ts := filmsServer(t, st, filmsHost)
	media := ts.URL + "/media/" + b.Meta.ID + "/showcase.mp4"
	resize := func(size int64) { // a sparse file: no real bytes on the disk
		t.Helper()
		if err := os.Truncate(master, size); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(master)
		if err != nil {
			t.Fatal(err)
		}
		name := b.Meta.Task + "/" + filepath.Base(b.Dir) + "/showcase.mp4"
		if err := st.SaveFilmList(map[string]runstore.StoredFilm{name: {Size: size, ModTime: info.ModTime(), SHA256: sha("old")}}); err != nil {
			t.Fatal(err)
		}
	}

	resize(500_000_000)
	if got := ask(t, "HEAD", media); got.code != http.StatusTemporaryRedirect {
		t.Errorf("a film at the limit: got %d, want a redirect", got.code)
	}
	if out, err := syncFilms(st, "", false); err != nil || !strings.Contains(out, "1 films are stored, 1 to copy") || strings.Contains(out, "stay") {
		t.Errorf("a film at the limit: %v\n%s", err, out)
	}

	resize(500_000_001)
	if got := ask(t, "GET", media, "Range", "bytes=0-5"); got.code != http.StatusPartialContent || got.body != "master" || got.header.Get("Location") != "" {
		t.Errorf("a listed film over the limit: got %d %q, want the range from this server", got.code, got.body)
	}
	out, err := syncFilms(st, "", false)
	for _, want := range []string{"stays here: " + b.Meta.ID + "/showcase.mp4 (500.0 MB)", "1 films stay on this server: they are over 500 MB", "0 films are stored, 1 to copy", "1 old entries to drop"} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("dry run: %v, %q is missing in\n%s", err, want, out)
		}
	}
	if films, _ := st.LoadFilmList(); len(films) != 1 {
		t.Error("the dry run changed the list")
	}

	if out, err := syncFilms(st, remote, true); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	films, err := st.LoadFilmList()
	if err != nil || len(films) != 1 {
		t.Fatalf("%d films are listed (%v), want only the small copy", len(films), err)
	}
	for name := range films {
		if !strings.HasSuffix(name, runstore.WebCopyFile) {
			t.Errorf("%s is listed", name)
		}
	}
	if objects, _ := filepath.Glob(filepath.Join(remote, "*", "*")); len(objects) != 1 {
		t.Errorf("stored %v, want only the small copy", objects)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
