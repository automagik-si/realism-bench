package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Rounds of blind pairs for the voting feed (/api/v1/arena/round). docs/rfc-vote-feed.md explains
// the choices. The pairs are ordinary blind pairs: the arena's film and vote handlers serve them.

const (
	roundSize = 10
	// dailyModelMax is how often one base model may appear in the daily round.
	dailyModelMax = 4
	// closeJudgePoints is how far apart the AI judges may score two "nearly equal" films.
	closeJudgePoints = 5
)

// roundKinds are the kinds of rounds. Tickets hold the index.
var roundKinds = []string{"free", "daily", "close", "versions"}

type feedPair struct {
	task, seg    string
	a, b         *feedFilm
	films        [2]string // see twoFilms
	matchup      string    // see feedData.matchup
	seen, voted  int       // films of the pair this voter has seen; rated votes of all people on the pair
	worth, order float64   // what the pair would teach about this voter; a random tie-break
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
	if !slices.Contains(roundKinds, kind) {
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
	// Who is signed in is known by the sign-in, also when the films are fetched.
	filmQuery := ""
	if vid.verified {
		voter = vid.voter
	} else if voter != "" {
		filmQuery = "?voter=" + url.QueryEscape(voter)
	}

	d, err := s.feedData()
	if err != nil {
		code, msg := publicLoadError(r, err)
		writeErr(w, code, msg)
		return
	}
	if err := s.votes.update(); err != nil {
		writeStoreErr(w, r, "could not read the votes", err)
		return
	}
	var own []runstore.VoteRecord
	if voter != "" {
		own = s.votes.of(ballotOwner(vid.verified, voter))
	}
	judged := make(map[string]bool, len(own))
	for _, v := range own {
		judged[d.matchup(v, nil)] = true
	}

	made := ticket{Voter: ticketVoter(voterMark(vid, voter)), Made: roundNow().UnixMilli(), Kind: uint8(slices.Index(roundKinds, kind))}
	_, _ = rand.Read(made.Round[:])
	out := map[string]any{"kind": kind}
	var picked []feedPair
	done := 0
	if kind == "daily" {
		now := roundNow().UTC()
		out["day"] = now.Format(time.DateOnly)
		made.Day = int32(now.Unix() / 86400)
		for _, p := range d.dailyPairs(now.Format(time.DateOnly)) {
			if judged[p.matchup] {
				done++
			} else {
				picked = append(picked, p)
			}
		}
	} else {
		picked = s.freePairs(d, kind, task, own, judged)
	}
	// The order must not say why a pair was chosen, and the last ones are judged by tired eyes.
	mrand.Shuffle(len(picked), func(i, j int) { picked[i], picked[j] = picked[j], picked[i] })

	pairs := make([]map[string]any, len(picked))
	for i, p := range picked {
		a, b := p.a, p.b
		if mrand.IntN(2) == 1 {
			a, b = b, a
		}
		t := made
		t.RunA, t.RunB, t.Segment = tagOf(a.run.Meta.ID), tagOf(b.run.Meta.ID), tagOf(p.seg)
		// Both or none: see lightTogether.
		t.Light = a.parts[p.seg].light > 0 && a.parts[p.seg].light == b.parts[p.seg].light
		id := s.tickets.write(t)
		pairs[i] = map[string]any{
			"pair_id": id,
			"task":    p.task,
			"light":   t.Light,
			"side_a":  map[string]string{"video_url": "/api/v1/arena/video/" + id + "/a" + filmQuery},
			"side_b":  map[string]string{"video_url": "/api/v1/arena/video/" + id + "/b" + filmQuery},
		}
	}
	out["done"] = done
	out["pairs"] = pairs
	writeJSON(w, http.StatusOK, out)
}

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
		if seg != "full" && b.parts[seg].rel != "" {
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
				out = append(out, feedPair{
					task: task, seg: seg, a: a, b: b, films: twoFilms(a.run.Meta.ID, b.run.Meta.ID, seg),
					matchup: canonicalPairKey(task, seg, a.run.Meta.SystemKey(), b.run.Meta.SystemKey()),
				})
			}
		}
	}
	return out
}

// drawDaily returns the ten pairs of a day. Only the day and the published films decide, so
// everybody gets the same. The two models are drawn before their films: drawing films would let
// the model with the most setups play all day.
func drawDaily(all map[string][]feedPair, day string) []feedPair {
	draw := func(parts ...string) string {
		sum := sha256.Sum256([]byte(day + "\x00" + strings.Join(parts, "\x00")))
		return hex.EncodeToString(sum[:])
	}
	type lot struct {
		pair          feedPair
		models, films string
	}
	scenes := make([][]lot, 0, len(all))
	for task, ps := range all {
		if len(ps) == 0 {
			continue
		}
		lots := make([]lot, len(ps))
		for i, p := range ps {
			lots[i] = lot{p, draw(task, min(p.a.base, p.b.base), max(p.a.base, p.b.base)), draw(task, p.a.run.Meta.ID, p.b.run.Meta.ID, p.seg)}
		}
		sort.Slice(lots, func(i, j int) bool {
			if lots[i].models != lots[j].models {
				return lots[i].models < lots[j].models
			}
			return lots[i].films < lots[j].films
		})
		scenes = append(scenes, lots)
	}
	sort.Slice(scenes, func(i, j int) bool { return draw(scenes[i][0].pair.task) < draw(scenes[j][0].pair.task) })

	var out []feedPair
	used, models, matchups := map[*feedFilm]bool{}, map[string]int{}, map[string]bool{}
	for len(out) < roundSize {
		before := len(out)
		for i, lots := range scenes {
			if len(out) == roundSize {
				break
			}
			at := slices.IndexFunc(lots, func(l lot) bool {
				p := l.pair
				return !used[p.a] && !used[p.b] && !matchups[p.matchup] && models[p.a.base] < dailyModelMax && models[p.b.base] < dailyModelMax
			})
			if at < 0 {
				continue
			}
			p := lots[at].pair
			used[p.a], used[p.b], matchups[p.matchup] = true, true, true
			models[p.a.base]++
			models[p.b.base]++
			out = append(out, p)
			scenes[i] = lots[at+1:]
		}
		if len(out) == before {
			break
		}
	}
	return out
}

// freePairs picks the pairs of a round for one voter: what teaches most about their taste, then
// films they have not seen, then the pair with the fewest rated votes.
func (s *Server) freePairs(d *feedData, kind, task string, own []runstore.VoteRecord, judged map[string]bool) []feedPair {
	seenFilm := map[string]bool{}
	for _, v := range own {
		seenFilm[v.RunA], seenFilm[v.RunB] = true, true
	}
	models := map[string]bool{}
	pool := map[string][]feedPair{}
	var scenes []string
	for t, all := range d.pairs(kind) {
		if task != "" && t != task {
			continue
		}
		left := make([]feedPair, 0, len(all))
		for _, p := range all {
			if judged[p.matchup] {
				continue
			}
			p.order = mrand.Float64()
			for _, f := range []*feedFilm{p.a, p.b} {
				if seenFilm[f.run.Meta.ID] {
					p.seen++
				}
				models[f.base] = true
			}
			left = append(left, p)
		}
		if len(left) > 0 {
			s.votes.countRated(left)
			pool[t] = left
			scenes = append(scenes, t)
		}
	}
	taste := newTaste(models)
	for _, v := range own {
		taste.add(d.bases[v.RunA], d.bases[v.RunB], v.Outcome)
	}
	taste.fit()
	mrand.Shuffle(len(scenes), func(i, j int) { scenes[i], scenes[j] = scenes[j], scenes[i] })

	var out []feedPair
	used, matchups := map[*feedFilm]bool{}, map[string]bool{}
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
				if used[p.a] || used[p.b] || matchups[p.matchup] {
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
			used[p.a], used[p.b], matchups[p.matchup] = true, true, true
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
func runBases(runs []*runstore.RunBundle) map[string]string {
	names := make(map[string]string, len(runs))
	all := map[string]bool{}
	for _, b := range runs {
		n := plainModelName(b.Meta.PublicModel())
		names[b.Meta.ID], all[n] = n, true
	}
	bases := baseModels(slices.Collect(maps.Keys(all)))
	for id, n := range names {
		names[id] = bases[n]
	}
	return names
}

// formatWord matches the parts of a model name that say how it is stored or served, not what it
// is. web/src/taste.ts has the same list, and both are tested on the same names.
var formatWord = regexp.MustCompile(`^(fp\d+|bf16|int[48]|nvfp4|nf4|awq|gptq|gguf|mlx|ud|q\d+|iq\d+|k|m|s|xl|xxs|xs|dflash\d*|dspark|mtp\d*)$`)

// plainModelName is a model name without its owner, effort and format.
func plainModelName(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	name = name[strings.LastIndex(name, "/")+1:]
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
