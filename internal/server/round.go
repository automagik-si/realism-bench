package server

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// Rounds of blind pairs for the voting feed (/api/v1/arena/round). docs/rfc-vote-feed.md explains
// the choices. The pairs are ordinary blind pairs: the arena's film and vote handlers serve them.

const (
	roundSize = 10
	// dailyModelMax is how often one base model may appear in the daily round.
	dailyModelMax = 4
	// closeJudgePoints is how far apart the AI judges may score two "nearly equal" films.
	closeJudgePoints = 5
	// dailyVotesPerPair is how many daily votes on one pair the side-by-side rating counts. The
	// daily round sends everybody to the same films, and they must not decide a rating alone.
	dailyVotesPerPair = 20
	// othersShown is how many other people must have judged a pair before their choice is shown.
	othersShown = 10
	// maxOpenPairs bounds the memory that open pairs can take.
	maxOpenPairs = 20_000

	dailyPrefix = "daily:"
)

var roundKinds = map[string]bool{"free": true, "daily": true, "close": true, "versions": true}

// roundNow is replaced by tests.
var roundNow = time.Now

// feedFilm is one film of one setup: the setup's pinned attempt at a scene.
type feedFilm struct {
	run    runstore.RunBundle
	setup  string
	base   string
	judged bool
	judge  float64
	// parts holds the stored segments of the film by name. The whole film is under "full".
	parts map[string]string
}

type feedPair struct {
	task, seg    string
	a, b         *feedFilm
	vidA, vidB   string
	seen, voted  int     // films of the pair this voter has seen; votes of all people on the pair
	worth, order float64 // what the pair would teach about this voter; a random tie-break
}

// handleArenaRound hands out up to ten blind pairs at once. Like a single pair, it never names a
// model, setup or file.
func (s *Server) handleArenaRound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	vid, ok := s.resolveVoter(w, r, false)
	if !ok {
		return
	}
	q := r.URL.Query()
	kind, task, voter := q.Get("kind"), q.Get("task"), strings.TrimSpace(q.Get("voter"))
	if kind == "" {
		kind = "free"
	}
	if !roundKinds[kind] {
		writeErr(w, http.StatusBadRequest, "kind must be free, daily, close or versions")
		return
	}
	if !voteFieldsWithinLimit(w, map[string]string{"voter": voter, "task": task}) {
		return
	}
	if task != "" && !runstore.ValidTaskName(task) {
		writeErr(w, http.StatusBadRequest, "invalid task")
		return
	}
	if vid.verified {
		voter = vid.voter
	}

	runs, err := s.opts.Store.List("")
	if err != nil {
		code, msg := publicLoadError(r, err)
		writeErr(w, code, msg)
		return
	}
	votes, err := s.opts.Store.ListVotes("")
	if err != nil {
		writeStoreErr(w, r, "could not read the votes", err)
		return
	}
	mine := func(v runstore.VoteRecord) bool {
		return voter != "" && v.Voter == voter && runstore.IsVerifiedVoterTier(v.VoterTier) == vid.verified
	}

	films := s.feedFilms(runs)
	out := map[string]any{"kind": kind}
	round := kind + ":" + randomHex(6)
	var picked []feedPair
	done := 0
	if kind == "daily" {
		day := roundNow().UTC().Format(time.DateOnly)
		round = dailyPrefix + day
		out["day"] = day
		judged := map[[2]string]bool{}
		for _, v := range votes {
			if v.Round == round && mine(v) {
				judged[filmsOf(v)] = true
			}
		}
		for _, p := range dailyPairs(films, day) {
			if judged[p.films()] {
				done++
			} else {
				picked = append(picked, p)
			}
		}
		// Everybody gets the same pairs, but not in the same order: the last ones are judged by
		// tired eyes.
		mrand.Shuffle(len(picked), func(i, j int) { picked[i], picked[j] = picked[j], picked[i] })
	} else {
		var own []runstore.VoteRecord
		for _, v := range votes {
			if mine(v) {
				own = append(own, v)
			}
		}
		picked = freePairs(films, kind, task, votes, own, runBases(runs))
	}

	open := make([]*blindPair, len(picked))
	pairs := make([]map[string]any, len(picked))
	for i, p := range picked {
		sideA := arenaSide{ClipID: p.a.run.Meta.ID, VideoRel: p.vidA, Run: &p.a.run}
		sideB := arenaSide{ClipID: p.b.run.Meta.ID, VideoRel: p.vidB, Run: &p.b.run}
		if mrand.IntN(2) == 1 {
			sideA, sideB = sideB, sideA
		}
		id, light := randomHex(12), s.lightTogether(sideA, sideB)
		open[i] = &blindPair{
			ID: id, Light: light, SuiteVersion: tasks.SuiteVersionV2, Task: p.task, Segment: p.seg,
			SideA: sideA, SideB: sideB, CreatedAt: time.Now(), Round: round,
		}
		pairs[i] = map[string]any{
			"pair_id": id,
			"task":    p.task,
			"light":   light,
			"side_a":  map[string]string{"video_url": "/api/v1/arena/video/" + id + "/a"},
			"side_b":  map[string]string{"video_url": "/api/v1/arena/video/" + id + "/b"},
		}
	}
	s.openPairs(open)
	out["done"] = done
	out["pairs"] = pairs
	writeJSON(w, http.StatusOK, out)
}

// openPairs remembers pairs until they are two hours old. If there are too many, the oldest go.
func (s *Server) openPairs(pairs []*blindPair) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Add(-2 * time.Hour)
	for id, p := range s.pairs {
		if p.CreatedAt.Before(cutoff) {
			delete(s.pairs, id)
		}
	}
	for _, p := range pairs {
		s.pairs[p.ID] = p
	}
	if over := len(s.pairs) - maxOpenPairs; over > 0 {
		all := make([]*blindPair, 0, len(s.pairs))
		for _, p := range s.pairs {
			all = append(all, p)
		}
		sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.Before(all[j].CreatedAt) })
		for _, p := range all[:over] {
			delete(s.pairs, p.ID)
		}
	}
}

// feedFilms lists the films of Suite 2.0 that can be shown, by scene. As in the arena, the first
// attempt of a setup is pinned before anything is left out, so a hidden failure never lets a
// later attempt take its place.
func (s *Server) feedFilms(runs []runstore.RunBundle) map[string][]*feedFilm {
	type slot struct{ task, setup string }
	key := setupKeyOf(defaultScoringVersion)
	pinned := map[slot]*runstore.RunBundle{}
	for i := range runs {
		b := &runs[i]
		if effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
			continue
		}
		at := slot{b.Meta.Task, key(b.Meta)}
		if isEarlierPinnedAttemptV22(pinned[at], *b) {
			pinned[at] = b
		}
	}
	bases := runBases(runs)
	out := map[string][]*feedFilm{}
	for at, b := range pinned {
		if !s.isRunVisible(*b) || b.Eval == nil || b.Eval.VideoFile == "" || !s.hasValidRunVideo(*b, b.Eval.VideoFile) {
			continue
		}
		f := &feedFilm{run: *b, setup: at.setup, base: bases[b.Meta.ID], parts: map[string]string{"full": b.Eval.VideoFile}}
		for _, rel := range b.Eval.SegmentVideos {
			if s.hasValidRunVideo(*b, rel) {
				f.parts[strings.TrimSuffix(path.Base(rel), path.Ext(rel))] = rel
			}
		}
		if v := judgeVerdictFor(defaultScoringVersion, b); v.valid {
			f.judged, f.judge = true, v.score
		}
		out[at.task] = append(out[at.task], f)
	}
	for _, films := range out {
		sort.Slice(films, func(i, j int) bool { return films[i].run.Meta.ID < films[j].run.Meta.ID })
	}
	return out
}

func (p feedPair) films() [2]string { return twoFilms(p.a.run.Meta.ID, p.b.run.Meta.ID, p.seg) }

func filmsOf(v runstore.VoteRecord) [2]string { return twoFilms(v.RunA, v.RunB, v.Segment) }

// twoFilms names two films and the part of them that was shown, whichever stood first.
func twoFilms(a, b, seg string) [2]string {
	if a > b {
		a, b = b, a
	}
	return [2]string{a, b + "\x00" + segmentOrFull(seg)}
}

// sharedParts names the segments that both films have, or the whole film when there are none.
func sharedParts(a, b *feedFilm) []string {
	var out []string
	for seg := range a.parts {
		if seg != "full" && b.parts[seg] != "" {
			out = append(out, seg)
		}
	}
	if out == nil {
		return []string{"full"}
	}
	slices.Sort(out)
	return out
}

// pairsOf lists the pairs of a scene that a kind of round may show.
func pairsOf(task, kind string, films []*feedFilm) []feedPair {
	var out []feedPair
	for i, a := range films {
		for _, b := range films[i+1:] {
			if (a.base == b.base) != (kind == "versions") {
				continue
			}
			if kind == "close" && (!a.judged || !b.judged || math.Abs(a.judge-b.judge) > closeJudgePoints) {
				continue
			}
			for _, seg := range sharedParts(a, b) {
				out = append(out, feedPair{task: task, seg: seg, a: a, b: b, vidA: a.parts[seg], vidB: b.parts[seg]})
			}
		}
	}
	return out
}

// dailyPairs returns the ten pairs of a day. Only the day and the published films decide, so
// everybody gets the same. The two models are drawn before their films: drawing films would let
// the model with the most setups play all day.
func dailyPairs(films map[string][]*feedFilm, day string) []feedPair {
	draw := func(parts ...string) string {
		sum := sha256.Sum256([]byte(day + "\x00" + strings.Join(parts, "\x00")))
		return hex.EncodeToString(sum[:])
	}
	scenes := make([][]feedPair, 0, len(films))
	for task := range films {
		ps := pairsOf(task, "daily", films[task])
		rank := make(map[*feedFilm]string, len(films[task]))
		for _, f := range films[task] {
			rank[f] = draw(task, f.run.Meta.ID)
		}
		models := func(p feedPair) string {
			a, b := p.a.base, p.b.base
			if a > b {
				a, b = b, a
			}
			return draw(task, a, b)
		}
		sort.Slice(ps, func(i, j int) bool {
			if mi, mj := models(ps[i]), models(ps[j]); mi != mj {
				return mi < mj
			}
			ri, rj := draw(rank[ps[i].a], rank[ps[i].b], ps[i].seg), draw(rank[ps[j].a], rank[ps[j].b], ps[j].seg)
			return ri < rj
		})
		if len(ps) > 0 {
			scenes = append(scenes, ps)
		}
	}
	sort.Slice(scenes, func(i, j int) bool { return draw(scenes[i][0].task) < draw(scenes[j][0].task) })

	var out []feedPair
	used, models := map[*feedFilm]bool{}, map[string]int{}
	for len(out) < roundSize {
		before := len(out)
		for i, ps := range scenes {
			if len(out) == roundSize {
				break
			}
			at := slices.IndexFunc(ps, func(p feedPair) bool {
				return !used[p.a] && !used[p.b] && models[p.a.base] < dailyModelMax && models[p.b.base] < dailyModelMax
			})
			if at < 0 {
				continue
			}
			p := ps[at]
			used[p.a], used[p.b] = true, true
			models[p.a.base]++
			models[p.b.base]++
			out = append(out, p)
			scenes[i] = ps[at+1:]
		}
		if len(out) == before {
			break
		}
	}
	return out
}

// freePairs picks the pairs of a round for one voter: what teaches most about their taste, then
// films they have not seen, then the pair with the fewest votes.
func freePairs(films map[string][]*feedFilm, kind, task string, votes, own []runstore.VoteRecord, bases map[string]string) []feedPair {
	voted := map[[2]string]int{}
	for _, v := range votes {
		voted[filmsOf(v)]++
	}
	seenPair, seenFilm := map[[2]string]bool{}, map[string]bool{}
	for _, v := range own {
		seenPair[filmsOf(v)] = true
		seenFilm[v.RunA], seenFilm[v.RunB] = true, true
	}
	models := map[string]bool{}
	pool := map[string][]feedPair{}
	var scenes []string
	for t, fs := range films {
		if task != "" && t != task {
			continue
		}
		for _, p := range pairsOf(t, kind, fs) {
			if seenPair[p.films()] {
				continue
			}
			p.voted, p.order = voted[p.films()], mrand.Float64()
			for _, f := range []*feedFilm{p.a, p.b} {
				if seenFilm[f.run.Meta.ID] {
					p.seen++
				}
				models[f.base] = true
			}
			pool[t] = append(pool[t], p)
		}
		if len(pool[t]) > 0 {
			scenes = append(scenes, t)
		}
	}
	taste := newTaste(models)
	for _, v := range own {
		taste.add(bases[v.RunA], bases[v.RunB], v.Outcome)
	}
	taste.fit()
	mrand.Shuffle(len(scenes), func(i, j int) { scenes[i], scenes[j] = scenes[j], scenes[i] })

	var out []feedPair
	used := map[*feedFilm]bool{}
	for len(out) < roundSize {
		before := len(out)
		for _, t := range scenes {
			if len(out) == roundSize {
				break
			}
			worth := map[[2]string]float64{}
			best := -1
			for i := range pool[t] {
				p := &pool[t][i]
				if used[p.a] || used[p.b] {
					continue
				}
				m := [2]string{p.a.base, p.b.base}
				if m[0] > m[1] {
					m[0], m[1] = m[1], m[0]
				}
				if _, ok := worth[m]; !ok {
					// The factor keeps two visitors with the same votes from getting the same round.
					worth[m] = taste.worth(m[0], m[1]) * (0.8 + 0.4*mrand.Float64())
				}
				p.worth = worth[m]
				if best < 0 || p.before(pool[t][best]) {
					best = i
				}
			}
			if best < 0 {
				continue
			}
			p := pool[t][best]
			used[p.a], used[p.b] = true, true
			taste.expect(p.a.base, p.b.base)
			out = append(out, p)
		}
		if len(out) == before {
			break
		}
	}
	return out
}

// before reports whether p is the better next pair. A pair with a film that the voter knows loses
// to any pair without: they may recognise it.
func (p feedPair) before(q feedPair) bool {
	if p.seen != q.seen {
		return p.seen < q.seen
	}
	if p.worth != q.worth {
		return p.worth > q.worth
	}
	if p.voted != q.voted {
		return p.voted < q.voted
	}
	return p.order < q.order
}

// runBases maps each run to its base model.
func runBases(runs []runstore.RunBundle) map[string]string {
	names := make(map[string]string, len(runs))
	var all []string
	for _, b := range runs {
		n := plainModelName(b.Meta.PublicModel(), b.Meta.Effort)
		names[b.Meta.ID] = n
		all = append(all, n)
	}
	bases := baseModels(all)
	for id, n := range names {
		names[id] = bases[n]
	}
	return names
}

// formatWord matches the parts of a model name that say how it is stored or served, not what it
// is. web/src/taste.ts has the same list, and both are tested on the same names.
var formatWord = regexp.MustCompile(`^(fp\d+|bf16|int[48]|nvfp4|nf4|awq|gptq|gguf|mlx|ud|q\d+|iq\d+|k|m|s|xl|xxs|xs|dflash\d*|dspark|mtp\d*)$`)

// plainModelName is a model name without its owner, effort and format.
func plainModelName(model, effort string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	name = name[strings.LastIndex(name, "/")+1:]
	if effort != "" {
		name = strings.TrimSuffix(name, "-"+strings.ToLower(strings.TrimSpace(effort)))
	}
	var kept []string
	for i, word := range strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' }) {
		if i > 0 && formatWord.MatchString(word) {
			continue
		}
		kept = append(kept, word)
	}
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		if n := len(kept); n > 2 && kept[n-1] == level {
			kept = kept[:n-1]
		}
	}
	return strings.Join(kept, "-")
}

// baseModels maps each plain name to the shortest other one that it contains, so that a version
// of a model counts as that model. A name of a single word is too vague to be a base.
func baseModels(names []string) map[string]string {
	out := make(map[string]string, len(names))
	for _, n := range names {
		base := n
		for _, other := range names {
			if strings.Contains(other, "-") && strings.Contains("-"+n+"-", "-"+other+"-") &&
				(len(other) < len(base) || len(other) == len(base) && other < base) {
				base = other
			}
		}
		out[n] = base
	}
	return out
}

// withoutDailyFlood drops the daily votes on a pair after the first dailyVotesPerPair.
func withoutDailyFlood(votes []runstore.VoteRecord) []runstore.VoteRecord {
	count := map[[2]string]int{}
	return slices.DeleteFunc(slices.Clone(votes), func(v runstore.VoteRecord) bool {
		if !strings.HasPrefix(v.Round, dailyPrefix) {
			return false
		}
		k := filmsOf(v)
		count[k]++
		return count[k] > dailyVotesPerPair
	})
}

// otherVoters counts what other people answered on the same two films, seen from side A of p. The
// answers are left out while there are too few people to say anything.
func otherVoters(votes []runstore.VoteRecord, p *blindPair, voter string) map[string]int {
	films := twoFilms(p.SideA.ClipID, p.SideB.ClipID, p.Segment)
	last := map[string]string{}
	for _, v := range votes {
		if filmsOf(v) != films || v.Voter == voter {
			continue
		}
		answer := v.Outcome
		if v.RunA != p.SideA.ClipID {
			answer = map[string]string{"A": "B", "B": "A"}[answer]
			if answer == "" {
				answer = v.Outcome
			}
		}
		last[v.Voter] = answer
	}
	out := map[string]int{"people": len(last)}
	if len(last) >= othersShown {
		for _, answer := range last {
			switch answer {
			case "A":
				out["a"]++
			case "B":
				out["b"]++
			default:
				out["same"]++
			}
		}
	}
	return out
}
