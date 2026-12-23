package server

import (
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// feedData is everything that the feed knows about the runs. It is built once and shared by all
// requests, which only read it.
type feedData struct {
	change uint64 // Server.runChanges when it was built
	made   time.Time

	films   map[string][]*feedFilm // by scene
	byTag   map[nameTag]*feedFilm
	bases   map[string]string // the base model of each run
	systems map[string]string // the SystemKey of each run, for matchup

	mu    sync.Mutex
	kinds map[string]map[string][]feedPair // by kind and scene
	day   string
	daily []feedPair
}

// feedDataAge is how long the data serve before one request builds them again. The server notices
// its own changes at once. This is for runs that another program writes into the store.
const feedDataAge = 30 * time.Second

// feedFilm is one film of one setup: the setup's pinned attempt at a scene.
type feedFilm struct {
	run    *runstore.RunBundle
	base   string
	judged bool
	judge  float64
	// parts holds the stored segments of the film by name. The whole film is under "full".
	parts map[string]filmPart
}

type filmPart struct {
	rel   string
	light int64 // size of the light clip, 0 without one
}

// runsChanged makes the next request build the data again.
func (s *Server) runsChanged() { s.runChanges.Add(1) }

func (s *Server) feedData() (*feedData, error) {
	current := func(d *feedData) bool { return d != nil && d.change == s.runChanges.Load() }
	d := s.feed.Load()
	if current(d) {
		// When the data are only old, one request builds new ones and the others go on.
		if time.Since(d.made) < feedDataAge || !s.feedMu.TryLock() {
			return d, nil
		}
	} else {
		s.feedMu.Lock()
	}
	defer s.feedMu.Unlock()
	if d = s.feed.Load(); current(d) && time.Since(d.made) < feedDataAge {
		return d, nil
	}
	change := s.runChanges.Load()
	runs, err := s.opts.Store.List("")
	if err != nil {
		return nil, err
	}
	d = s.newFeedData(runs)
	d.change, d.made = change, time.Now()
	s.feed.Store(d)
	return d, nil
}

// newFeedData lists the films of Suite 2.0 that can be shown. As in the arena, the first attempt of
// a setup is pinned before anything is left out, so a hidden failure never lets a later attempt
// take its place.
func (s *Server) newFeedData(runs []runstore.RunBundle) *feedData {
	d := &feedData{
		films: map[string][]*feedFilm{}, byTag: map[nameTag]*feedFilm{}, kinds: map[string]map[string][]feedPair{},
		systems: make(map[string]string, len(runs)),
	}
	type slot struct{ task, setup string }
	key := setupKeyOf(defaultScoringVersion)
	pinned := map[slot]*runstore.RunBundle{}
	var listed []*runstore.RunBundle
	for i := range runs {
		b := &runs[i]
		d.systems[b.Meta.ID] = b.Meta.SystemKey()
		if effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
			continue
		}
		// The same runs as on the leaderboard, so that the page groups the models in the same way.
		if s.isListed(b) {
			listed = append(listed, b)
		}
		at := slot{b.Meta.Task, key(b.Meta)}
		if isEarlierPinnedAttemptV22(pinned[at], *b) {
			pinned[at] = b
		}
	}
	d.bases = runBases(listed)
	for at, b := range pinned {
		if !s.hasFilm(b) {
			continue
		}
		run := *b // without the rest of the list
		f := &feedFilm{run: &run, base: d.bases[b.Meta.ID], parts: map[string]filmPart{"full": s.filmPart(&run, b.Eval.VideoFile)}}
		for _, rel := range b.Eval.SegmentVideos {
			if s.hasValidRunVideo(*b, rel) {
				f.parts[strings.TrimSuffix(path.Base(rel), path.Ext(rel))] = s.filmPart(&run, rel)
			}
		}
		if v := judgeVerdictFor(defaultScoringVersion, b); v.valid {
			f.judged, f.judge = true, v.score
		}
		d.films[at.task] = append(d.films[at.task], f)
		d.byTag[tagOf(b.Meta.ID)] = f
	}
	for _, films := range d.films {
		sort.Slice(films, func(i, j int) bool { return films[i].run.Meta.ID < films[j].run.Meta.ID })
	}
	return d
}

func (s *Server) isListed(b *runstore.RunBundle) bool {
	return s.isRunVisible(*b) && !isPublishedFailure(b.Meta)
}

// hasFilm reports whether the feed can show the film of a setup's pinned attempt. The leaderboard
// says it for each scene, so that the page waits for no model that nobody can meet.
func (s *Server) hasFilm(b *runstore.RunBundle) bool {
	return s.isListed(b) && b.Eval != nil && b.Eval.VideoFile != "" && s.hasValidRunVideo(*b, b.Eval.VideoFile)
}

func (s *Server) filmPart(run *runstore.RunBundle, rel string) filmPart {
	part := filmPart{rel: rel}
	if f, st, err := s.openLightClip(arenaSide{ClipID: run.Meta.ID, VideoRel: rel, Run: run}); err == nil {
		part.light = st.Size()
		_ = f.Close()
	}
	return part
}

// pairs lists what a kind of round may show, by scene. The lists are shared: copy before changing.
func (d *feedData) pairs(kind string) map[string][]feedPair {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.kinds[kind] == nil {
		all := map[string][]feedPair{}
		for task, films := range d.films {
			all[task] = pairsOf(task, kind, films)
		}
		d.kinds[kind] = all
	}
	return d.kinds[kind]
}

// dailyPairs returns the pairs of a day. They are drawn once.
func (d *feedData) dailyPairs(day string) []feedPair {
	all := d.pairs("free") // different models, as every day
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.day != day {
		d.day, d.daily = day, drawDaily(all, day)
	}
	return slices.Clone(d.daily)
}
