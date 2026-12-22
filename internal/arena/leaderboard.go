package arena

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/rating"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Vote tiers a leaderboard or receipt can be cut at.
const (
	TierPublicPasskey = string(rating.Public) // verified passkey votes only
	TierAll           = "all"                 // verified and unverified votes
)

// ErrInvalidTier is returned for a tier other than TierPublicPasskey or TierAll.
var ErrInvalidTier = errors.New("tier must be public-passkey or all")

// Rating methods reported per leaderboard.
const (
	MethodBradleyTerry = "bradley-terry"
	MethodElo          = "elo"
	MethodNone         = "none"
	MethodUnrated      = "unrated"
)

const receiptSchema = "arena-receipt.v1"

// Standing is one system's leaderboard row.
type Standing struct {
	Rank           int      `json:"rank,omitempty"`
	SystemKey      string   `json:"system_key"`
	Model          string   `json:"model"`
	RecipeID       string   `json:"recipe_id,omitempty"`
	Rating         *float64 `json:"rating"`
	RatingSE       *float64 `json:"rating_se,omitempty"`
	RatingCILow    *float64 `json:"rating_ci_low,omitempty"`
	RatingCIHigh   *float64 `json:"rating_ci_high,omitempty"`
	RankBest       int      `json:"rank_best,omitempty"`
	RankWorst      int      `json:"rank_worst,omitempty"`
	RatingMethod   string   `json:"rating_method"`
	Votes          int      `json:"votes"`
	Wins           int      `json:"wins"`
	Losses         int      `json:"losses"`
	Ties           int      `json:"ties"`
	BothBad        int      `json:"both_bad"`
	WinRate        float64  `json:"win_rate"` // outright wins / all comparisons
	WinRateCILow   float64  `json:"win_rate_ci_low"`
	WinRateCIHigh  float64  `json:"win_rate_ci_high"`
	DistinctVoters int      `json:"distinct_voters"`
}

// Leaderboard is an arena's ratings for one vote tier and language filter.
type Leaderboard struct {
	SchemaVersion   string     `json:"schema_version"`
	ArenaID         string     `json:"arena_id"`
	Title           string     `json:"title"`
	Modality        string     `json:"modality"`
	VoteTier        string     `json:"vote_tier"`
	Lang            string     `json:"lang"`
	GeneratedAt     time.Time  `json:"generated_at"`
	Method          string     `json:"method"`
	Anchor          string     `json:"anchor,omitempty"`
	Pending         string     `json:"bradley_terry_pending,omitempty"`
	BallotCount     int        `json:"ballot_count"`
	DistinctVoters  int        `json:"distinct_voters"`
	VerifiedVotes   int        `json:"verified_votes"`
	UnverifiedVotes int        `json:"unverified_votes"`
	Systems         []Standing `json:"systems"`
}

// ReceiptDoc is the public, non-identifying receipt of a cut: aggregate pair tallies and
// distinct-voter counts only, never a voter hash, subject or voter string.
type ReceiptDoc struct {
	SchemaVersion       string         `json:"schema_version"`
	ArenaID             string         `json:"arena_id"`
	VoteTier            string         `json:"vote_tier"`
	Lang                string         `json:"lang"`
	GeneratedAt         time.Time      `json:"generated_at"`
	BallotCount         int            `json:"ballot_count"`
	DistinctVotersTotal int            `json:"distinct_voters_total"`
	Receipt             rating.Receipt `json:"receipt"`
	ReceiptSHA256       string         `json:"receipt_sha256"`
}

// ParseTier resolves a tier query value; "" selects def.
func ParseTier(v, def string) (string, error) {
	switch t := strings.ToLower(strings.TrimSpace(v)); t {
	case "":
		return def, nil
	case TierPublicPasskey, TierAll:
		return t, nil
	}
	return "", ErrInvalidTier
}

// cut is the counted ballots of one tier and language filter.
type cut struct {
	arena      *Arena
	tier, lang string
	systems    []string // systems of the filtered items, sorted
	roster     rating.Roster
	ballots    []rating.Ballot
	runSystem  map[string]string
	voters     map[string]bool            // distinct base voter keys
	sysVoters  map[string]map[string]bool // per system: distinct base voter keys
	verified   int
	unverified int
}

// runID names a candidate within an item; '|' never occurs in an item ID or system key.
func runID(itemID, system string) string { return itemID + "|" + system }

// buildCut reads the ledger and keeps the votes that fall in tier and lang. A verified human is
// identified by their exact salted voter hash; their repeated ballot on one (item, system,
// system) matchup (which the vote path refuses) is counted once. An unverified voter is
// identified by the client voter string, and every one of their admissible ballots is counted.
//
// The private key each ballot carries into rating.Aggregate is a ballot key, not a person: a
// verified ballot is keyed "verified:<hash>" and an unverified one "ballot:<ledger index>", two
// namespaces no voter string can reach. Distinct voters, overall and per system, are counted
// from the base identities in c.voters and c.sysVoters, and the receipt's per-system counts are
// overwritten with them, so an unverified voter's repeated ballots never count as more people.
func (e *Engine) buildCut(arenaID, tier, lang string) (*cut, error) {
	a, ok := e.Arena(arenaID)
	if !ok {
		return nil, ErrArenaNotFound
	}
	if tier != TierPublicPasskey && tier != TierAll {
		return nil, ErrInvalidTier
	}
	lang, ok = NormalizeLang(lang)
	if !ok {
		return nil, ErrInvalidLang
	}
	votes, err := a.ledger.read()
	if err != nil {
		return nil, err
	}
	c := &cut{arena: a, tier: tier, lang: lang, runSystem: map[string]string{}, voters: map[string]bool{}, sysVoters: map[string]map[string]bool{}}
	inScope := map[string]bool{}
	for i := range a.Items {
		if langMatches(a.Items[i].Lang, lang) {
			for _, cand := range a.Items[i].Candidates {
				inScope[cand.SystemKey] = true
			}
		}
	}
	for _, s := range a.systems {
		if inScope[s] {
			c.systems = append(c.systems, s)
		}
	}
	member := func(it *Item, sys string) bool {
		for _, cand := range it.Candidates {
			if cand.SystemKey == sys {
				return true
			}
		}
		return false
	}
	seen := map[[3]string]bool{}
	active := map[string]bool{}
	for idx, v := range votes {
		it := a.items[v.ItemID]
		if it == nil || !langMatches(it.Lang, lang) || v.SystemA == v.SystemB || !member(it, v.SystemA) || !member(it, v.SystemB) || !ValidOutcome(v.Outcome) {
			continue
		}
		verified := runstore.IsVerifiedVoterTier(v.VoterTier)
		if verified {
			c.verified++
		} else {
			c.unverified++
		}
		if tier == TierPublicPasskey && !verified {
			continue
		}
		ra, rb := runID(v.ItemID, v.SystemA), runID(v.ItemID, v.SystemB)
		lo, hi := min(ra, rb), max(ra, rb)
		var base, key string
		if verified {
			if v.Voter == "" {
				continue
			}
			base = "v:" + v.Voter
			if seen[[3]string{lo, hi, base}] {
				continue
			}
			seen[[3]string{lo, hi, base}] = true
			key = "verified:" + v.Voter
		} else {
			name := v.Voter
			if name == "" {
				name = "anonymous"
			}
			base = "u:" + name
			key = "ballot:" + strconv.Itoa(idx) // ledger position: unique per ballot, even without record IDs
		}
		c.voters[base] = true
		for _, sys := range []string{v.SystemA, v.SystemB} {
			if c.sysVoters[sys] == nil {
				c.sysVoters[sys] = map[string]bool{}
			}
			c.sysVoters[sys][base] = true
		}
		c.runSystem[ra], c.runSystem[rb] = v.SystemA, v.SystemB
		active[v.SystemA], active[v.SystemB] = true, true
		c.ballots = append(c.ballots, rating.Ballot{A: ra, B: rb, Voter: key, Outcome: rating.Outcome(v.Outcome)})
	}
	for s := range active {
		c.roster.Systems = append(c.roster.Systems, s)
	}
	slices.Sort(c.roster.Systems)
	runs := make([]string, 0, len(c.runSystem))
	for r := range c.runSystem {
		runs = append(runs, r)
	}
	slices.Sort(runs)
	for _, r := range runs {
		c.roster.Builds = append(c.roster.Builds, rating.Build{Run: r, System: c.runSystem[r]})
	}
	if len(c.roster.Systems) > 0 {
		c.roster.SystemAnchor = c.roster.Systems[0]
	}
	if len(runs) > 0 {
		c.roster.RunAnchor = runs[0]
	}
	return c, nil
}

func (c *cut) receipt() (rating.Receipt, error) {
	rec, err := rating.Aggregate(c.roster, c.ballots)
	if err != nil {
		return rating.Receipt{}, err
	}
	if rec.Pairs == nil {
		rec.Pairs = []rating.Pair{}
	}
	// Aggregate counted ballot keys; report distinct people per system instead.
	rec.DistinctVoters = make(map[string]int, len(c.sysVoters))
	for sys, voters := range c.sysVoters {
		rec.DistinctVoters[sys] = len(voters)
	}
	return rec, nil
}

func langLabel(lang string) string {
	if lang == "" {
		return "all"
	}
	return lang
}

// Receipt returns the non-identifying receipt of arenaID's tier/lang cut and the SHA-256 of
// the receipt's canonical JSON, computed over the receipt as emitted (true per-system counts).
func (e *Engine) Receipt(arenaID, tier, lang string) (ReceiptDoc, error) {
	c, err := e.buildCut(arenaID, tier, lang)
	if err != nil {
		return ReceiptDoc{}, err
	}
	rec, err := c.receipt()
	if err != nil {
		return ReceiptDoc{}, err
	}
	sum, err := ReceiptSHA256(rec)
	if err != nil {
		return ReceiptDoc{}, err
	}
	return ReceiptDoc{
		SchemaVersion:       receiptSchema,
		ArenaID:             c.arena.ArenaID,
		VoteTier:            c.tier,
		Lang:                langLabel(c.lang),
		GeneratedAt:         e.Now().UTC(),
		BallotCount:         len(c.ballots),
		DistinctVotersTotal: len(c.voters),
		Receipt:             rec,
		ReceiptSHA256:       sum,
	}, nil
}

// ReceiptSHA256 is the lowercase hex SHA-256 of rec's JSON encoding (map keys sorted).
func ReceiptSHA256(rec rating.Receipt) (string, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Leaderboard rates arenaID's tier/lang cut: Bradley-Terry (anchored on the lexicographically
// first active system) when the comparison graph is connected and not separated, else a
// sequential Elo fallback over the counted ballots in ledger order.
func (e *Engine) Leaderboard(arenaID, tier, lang string) (Leaderboard, error) {
	c, err := e.buildCut(arenaID, tier, lang)
	if err != nil {
		return Leaderboard{}, err
	}
	rec, err := c.receipt()
	if err != nil {
		return Leaderboard{}, err
	}
	a := c.arena
	lb := Leaderboard{
		SchemaVersion:   "arena-leaderboard.v1",
		ArenaID:         a.ArenaID,
		Title:           a.Title,
		Modality:        a.Modality,
		VoteTier:        c.tier,
		Lang:            langLabel(c.lang),
		GeneratedAt:     e.Now().UTC(),
		Method:          MethodNone,
		BallotCount:     len(c.ballots),
		DistinctVoters:  len(c.voters),
		VerifiedVotes:   c.verified,
		UnverifiedVotes: c.unverified,
		Systems:         []Standing{},
	}
	tallies := map[string]rating.Tally{}
	for _, b := range c.ballots {
		sa, sb := c.runSystem[b.A], c.runSystem[b.B]
		ta, tb := tallies[sa], tallies[sb]
		switch b.Outcome {
		case rating.AWin:
			ta.Wins++
			tb.Losses++
		case rating.BWin:
			ta.Losses++
			tb.Wins++
		case rating.Tie:
			ta.Ties++
			tb.Ties++
		case rating.BothBad:
			ta.BothBad++
			tb.BothBad++
		}
		tallies[sa], tallies[sb] = ta, tb
	}

	bt := map[string]rating.Row{}
	elo := map[string]float64{}
	if len(c.roster.Systems) >= 2 {
		lb.Anchor = c.roster.SystemAnchor
		policy := rating.CutPolicy{Tier: rating.Tier(c.tier)}
		res, err := rating.Evaluate(c.roster, rec, policy)
		switch {
		case err != nil:
			lb.Pending = "invalid counted cut"
		case res.Systems.Pending != "":
			lb.Pending = res.Systems.Pending
		default:
			lb.Method = MethodBradleyTerry
			for _, row := range res.Systems.Rows {
				bt[row.ID] = row
			}
		}
		if lb.Method != MethodBradleyTerry {
			lb.Method = MethodElo
			lb.Anchor = ""
			elo = eloRatings(c)
		}
	} else if lb.BallotCount > 0 {
		lb.Pending = "fewer than two systems with counted votes"
	}

	for _, sys := range c.systems {
		si := a.info[sys]
		t := tallies[sys]
		st := Standing{
			SystemKey: sys, Model: si.Model, RecipeID: si.RecipeID, RatingMethod: MethodUnrated,
			Votes: t.Total(), Wins: t.Wins, Losses: t.Losses, Ties: t.Ties, BothBad: t.BothBad,
			DistinctVoters: rec.DistinctVoters[sys],
		}
		st.WinRate, st.WinRateCILow, st.WinRateCIHigh = Wilson95(t.Wins, t.Total())
		if row, ok := bt[sys]; ok {
			v, se, lo, hi := row.Value, row.SE, row.Lower, row.Upper
			st.Rating, st.RatingSE, st.RatingCILow, st.RatingCIHigh = &v, &se, &lo, &hi
			st.RankBest, st.RankWorst = row.Rank.Best, row.Rank.Worst
			st.RatingMethod = MethodBradleyTerry
		} else if r, ok := elo[sys]; ok {
			st.Rating = &r
			st.RatingMethod = MethodElo
		}
		lb.Systems = append(lb.Systems, st)
	}
	slices.SortStableFunc(lb.Systems, func(x, y Standing) int {
		switch {
		case x.Rating != nil && y.Rating == nil:
			return -1
		case x.Rating == nil && y.Rating != nil:
			return 1
		case x.Rating != nil && *x.Rating != *y.Rating:
			if *x.Rating > *y.Rating {
				return -1
			}
			return 1
		}
		return strings.Compare(x.SystemKey, y.SystemKey)
	})
	for i := range lb.Systems {
		if lb.Systems[i].Rating != nil {
			lb.Systems[i].Rank = i + 1
		}
	}
	return lb, nil
}

// eloRatings replays the counted ballots in ledger order with K=32 from 1000. Ties score half;
// both-bad ballots carry no preference and are skipped.
func eloRatings(c *cut) map[string]float64 {
	r := make(map[string]float64, len(c.roster.Systems))
	for _, s := range c.roster.Systems {
		r[s] = 1000
	}
	const k = 32.0
	for _, b := range c.ballots {
		var score float64
		switch b.Outcome {
		case rating.AWin:
			score = 1
		case rating.BWin:
			score = 0
		case rating.Tie:
			score = 0.5
		default:
			continue
		}
		sa, sb := c.runSystem[b.A], c.runSystem[b.B]
		ea := 1 / (1 + math.Pow(10, (r[sb]-r[sa])/400))
		r[sa] += k * (score - ea)
		r[sb] += k * ((1 - score) - (1 - ea))
	}
	return r
}

// Wilson95 returns the proportion k/n and its 95% Wilson score interval, all in [0, 1].
func Wilson95(k, n int) (p, lo, hi float64) {
	if n <= 0 {
		return 0, 0, 0
	}
	nf := float64(n)
	p = float64(k) / nf
	const z = 1.959963984540054
	z2 := z * z
	denom := 1 + z2/nf
	center := (p + z2/(2*nf)) / denom
	half := z * math.Sqrt((p*(1-p)+z2/(4*nf))/nf) / denom
	return p, math.Max(0, center-half), math.Min(1, center+half)
}
