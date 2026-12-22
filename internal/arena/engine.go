package arena

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math/big"
	"os"
	"sync"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Defaults for the open-pairs registry.
const (
	DefaultPairTTL      = 30 * time.Minute
	DefaultMaxOpenPairs = 4096
)

// AssetPathPrefix is the URL path every asset token is served under: AssetPathPrefix +
// <arena_id> + "/asset/" + <token>.
const AssetPathPrefix = "/api/v1/arenas/"

var (
	ErrArenaNotFound = errors.New("arena not found")
	ErrInvalidLang   = errors.New("lang must be a language tag such as en, pt or pt-br, or all")
	ErrPairNotFound  = errors.New("pair expired or not found")
	ErrPairVoted     = errors.New("pair already voted")
	ErrDuplicateVote = errors.New("you already voted on this matchup")
	ErrInvalidVote   = errors.New("outcome must be A, B, tie, or both_bad")
	ErrAssetNotFound = errors.New("asset not found")
)

// Engine holds the loaded manifest arenas and the open blind pairs with their asset tokens.
type Engine struct {
	root   string
	arenas map[string]*Arena
	order  []*Arena

	// Now, PairTTL and MaxOpenPairs may be changed before the engine is first used.
	Now          func() time.Time
	PairTTL      time.Duration
	MaxOpenPairs int

	mu     sync.Mutex
	pairs  map[string]*openPair
	tokens map[string]tokenRef
}

type openPair struct {
	id, arenaID, itemID, lang string
	a, b                      *Candidate // point into the immutable manifest; never copied
	tokenA, tokenB            string
	created                   time.Time
	voted                     bool
}

type tokenRef struct {
	arenaID, pairID string
	side            byte // 'a' | 'b'
}

// NewEngine loads every arena under <root>/arenas. Arenas that fail validation are left out and
// returned in loadErrs; err is set only when the arenas directory itself cannot be read.
func NewEngine(root string) (e *Engine, loadErrs map[string]error, err error) {
	e = &Engine{
		root:         root,
		arenas:       map[string]*Arena{},
		Now:          time.Now,
		PairTTL:      DefaultPairTTL,
		MaxOpenPairs: DefaultMaxOpenPairs,
		pairs:        map[string]*openPair{},
		tokens:       map[string]tokenRef{},
	}
	arenas, loadErrs, err := LoadAll(root)
	for _, a := range arenas {
		e.arenas[a.ArenaID] = a
		e.order = append(e.order, a)
	}
	return e, loadErrs, err
}

// Arenas returns the loaded arenas sorted by ID.
func (e *Engine) Arenas() []*Arena {
	if e == nil {
		return nil
	}
	return append([]*Arena(nil), e.order...)
}

// Arena returns a loaded arena by ID.
func (e *Engine) Arena(id string) (*Arena, bool) {
	if e == nil {
		return nil, false
	}
	a, ok := e.arenas[id]
	return a, ok
}

// Votes returns an arena's ledger.
func (e *Engine) Votes(arenaID string) ([]VoteRecord, error) {
	a, ok := e.Arena(arenaID)
	if !ok {
		return nil, ErrArenaNotFound
	}
	return a.ledger.read()
}

// randomHex returns n cryptographically random bytes, hex encoded.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (it aborts the program instead)
	return hex.EncodeToString(b)
}

// randomIntN returns a uniform cryptographically random int in [0, n).
func randomIntN(n int) int {
	if n <= 1 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic("arena: crypto/rand failed: " + err.Error())
	}
	return int(v.Int64())
}

// canonicalKey identifies a matchup independent of presentation order.
func canonicalKey(itemID, sysA, sysB string) string {
	if sysA > sysB {
		sysA, sysB = sysB, sysA
	}
	return itemID + "|" + sysA + "|" + sysB
}

// --- Pair scheduling ---

// PairRequest asks for the next blind pair. Voter is the verified voter hash when Verified, else
// the client's own voter string ("" means no per-voter history).
type PairRequest struct {
	Lang     string
	Voter    string
	Verified bool
}

// SideView is one blind side: an opaque asset URL (audio, sandboxed web) or the response text.
// It never names the system, model, recipe or file.
type SideView struct {
	AssetURL     string `json:"asset_url,omitempty"`
	ResponseText string `json:"response_text,omitempty"`
	DurationMS   int    `json:"duration_ms,omitempty"`
}

// PairView is the blind GET /pair response.
type PairView struct {
	Available     bool       `json:"available"`
	AllDone       bool       `json:"all_done"`
	ArenaID       string     `json:"arena_id"`
	Modality      string     `json:"modality"`
	PairID        string     `json:"pair_id,omitempty"`
	ItemID        string     `json:"item_id,omitempty"`
	Lang          string     `json:"lang,omitempty"`
	PromptText    string     `json:"prompt_text,omitempty"`
	ContextLabel  string     `json:"context_label,omitempty"`
	SideA         *SideView  `json:"side_a,omitempty"`
	SideB         *SideView  `json:"side_b,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	TotalPairs    int        `json:"total_pairs"`
	JudgedByVoter int        `json:"judged_by_voter"`
	Remaining     int        `json:"remaining"`
	Reason        string     `json:"reason,omitempty"`
}

type pairCand struct {
	item *Item
	i, j int
	key  string
}

// NextPair schedules the least-voted matchup the voter has not judged yet, in random A/B order,
// and opens it under a fresh 128-bit pair ID (plus one 128-bit asset token per side for
// asset-backed modalities).
func (e *Engine) NextPair(arenaID string, req PairRequest) (PairView, error) {
	a, ok := e.Arena(arenaID)
	if !ok {
		return PairView{}, ErrArenaNotFound
	}
	lang, ok := NormalizeLang(req.Lang)
	if !ok {
		return PairView{}, ErrInvalidLang
	}
	votes, err := a.ledger.read()
	if err != nil {
		return PairView{}, err
	}
	global := map[string]int{}
	seen := map[string]bool{}
	for _, v := range votes {
		if v.SystemA == v.SystemB {
			continue
		}
		k := canonicalKey(v.ItemID, v.SystemA, v.SystemB)
		global[k]++
		if req.Voter != "" && v.Voter == req.Voter && runstore.IsVerifiedVoterTier(v.VoterTier) == req.Verified {
			seen[k] = true
		}
	}
	var all []pairCand
	for i := range a.Items {
		it := &a.Items[i]
		if !langMatches(it.Lang, lang) {
			continue
		}
		for x := 0; x < len(it.Candidates); x++ {
			for y := x + 1; y < len(it.Candidates); y++ {
				all = append(all, pairCand{it, x, y, canonicalKey(it.ItemID, it.Candidates[x].SystemKey, it.Candidates[y].SystemKey)})
			}
		}
	}
	view := PairView{ArenaID: a.ArenaID, Modality: a.Modality, TotalPairs: len(all)}
	if len(all) == 0 {
		view.Reason = "no matchups for this language filter"
		return view, nil
	}
	var eligible []pairCand
	for _, c := range all {
		if seen[c.key] {
			view.JudgedByVoter++
			continue
		}
		eligible = append(eligible, c)
	}
	view.Remaining = len(eligible)
	if len(eligible) == 0 {
		view.AllDone = true
		view.Reason = "you have judged every matchup for this filter"
		return view, nil
	}
	least := -1
	var best []pairCand
	for _, c := range eligible {
		switch n := global[c.key]; {
		case least < 0 || n < least:
			least, best = n, []pairCand{c}
		case n == least:
			best = append(best, c)
		}
	}
	chosen := best[randomIntN(len(best))]
	ca, cb := &chosen.item.Candidates[chosen.i], &chosen.item.Candidates[chosen.j]
	if randomIntN(2) == 1 {
		ca, cb = cb, ca
	}

	now := e.Now()
	p := &openPair{
		id: randomHex(16), arenaID: a.ArenaID, itemID: chosen.item.ItemID, lang: chosen.item.Lang,
		a: ca, b: cb, created: now,
	}
	sideA, sideB := &SideView{DurationMS: ca.DurationMS}, &SideView{DurationMS: cb.DurationMS}
	if a.AssetBacked() {
		p.tokenA, p.tokenB = randomHex(16), randomHex(16)
		sideA.AssetURL = AssetPathPrefix + a.ArenaID + "/asset/" + p.tokenA
		sideB.AssetURL = AssetPathPrefix + a.ArenaID + "/asset/" + p.tokenB
	} else {
		sideA.ResponseText, sideB.ResponseText = ca.ResponseText, cb.ResponseText
	}
	e.insert(p, now)

	exp := now.Add(e.PairTTL).UTC()
	view.Available = true
	view.PairID = p.id
	view.ItemID = chosen.item.ItemID
	view.Lang = chosen.item.Lang
	view.PromptText = chosen.item.PromptText
	view.ContextLabel = chosen.item.ContextLabel
	view.SideA, view.SideB = sideA, sideB
	view.ExpiresAt = &exp
	return view, nil
}

// insert registers p, first dropping expired pairs and then, at capacity, the oldest pairs.
// Every dropped pair's asset tokens are revoked with it.
func (e *Engine) insert(p *openPair, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneLocked(now)
	max := e.MaxOpenPairs
	if max <= 0 {
		max = DefaultMaxOpenPairs
	}
	for len(e.pairs) >= max {
		var oldest *openPair
		for _, q := range e.pairs {
			if oldest == nil || q.created.Before(oldest.created) || (q.created.Equal(oldest.created) && q.id < oldest.id) {
				oldest = q
			}
		}
		e.dropLocked(oldest)
	}
	e.pairs[p.id] = p
	if p.tokenA != "" {
		e.tokens[p.tokenA] = tokenRef{p.arenaID, p.id, 'a'}
		e.tokens[p.tokenB] = tokenRef{p.arenaID, p.id, 'b'}
	}
}

func (e *Engine) expiredLocked(p *openPair, now time.Time) bool {
	return !now.Before(p.created.Add(e.PairTTL))
}

func (e *Engine) pruneLocked(now time.Time) {
	for _, p := range e.pairs {
		if e.expiredLocked(p, now) {
			e.dropLocked(p)
		}
	}
}

func (e *Engine) dropLocked(p *openPair) {
	delete(e.pairs, p.id)
	e.revokeLocked(p)
}

func (e *Engine) revokeLocked(p *openPair) {
	if p.tokenA != "" {
		delete(e.tokens, p.tokenA)
		delete(e.tokens, p.tokenB)
	}
}

// OpenPairs reports how many pairs and asset tokens are currently held.
func (e *Engine) OpenPairs() (pairs, tokens int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.pairs), len(e.tokens)
}

// --- Assets ---

// Asset is an opened candidate file, ready to stream. The caller closes File.
type Asset struct {
	File        *os.File
	ContentType string
	Modality    string
}

// OpenAsset resolves an asset token of arenaID and opens its file. Unknown tokens, tokens of
// another arena, and tokens of a pair that was voted, expired or evicted are ErrAssetNotFound.
func (e *Engine) OpenAsset(arenaID, token string) (*Asset, error) {
	a, ok := e.Arena(arenaID)
	if !ok || !a.AssetBacked() {
		return nil, ErrAssetNotFound
	}
	e.mu.Lock()
	ref, ok := e.tokens[token]
	var rel string
	if ok && ref.arenaID == arenaID {
		p := e.pairs[ref.pairID]
		switch {
		case p == nil || p.voted:
			ok = false
		case e.expiredLocked(p, e.Now()):
			e.dropLocked(p)
			ok = false
		case ref.side == 'a':
			rel = p.a.assetPath(a.Modality)
		default:
			rel = p.b.assetPath(a.Modality)
		}
	} else {
		ok = false
	}
	e.mu.Unlock()
	if !ok || rel == "" {
		return nil, ErrAssetNotFound
	}
	ct, err := assetContentType(a.Modality, rel)
	if err != nil {
		return nil, ErrAssetNotFound
	}
	f, err := openArenaFile(e.root, arenaID, rel)
	if err != nil {
		return nil, ErrAssetNotFound
	}
	return &Asset{File: f, ContentType: ct, Modality: a.Modality}, nil
}

// --- Voting ---

// VoteRequest submits a vote on an open pair. Voter is the verified voter hash when Verified,
// else the client's voter string.
type VoteRequest struct {
	PairID   string
	Outcome  string
	Voter    string
	Verified bool
}

// VoteResult is what a recorded vote reveals.
type VoteResult struct {
	Record VoteRecord
	SideA  SystemInfo
	SideB  SystemInfo
}

// ValidOutcome reports whether o is a vote outcome.
func ValidOutcome(o string) bool {
	switch o {
	case "A", "B", "tie", "both_bad":
		return true
	}
	return false
}

// Vote records a vote on an open pair, serialized per arena: a pair is consumed once
// (ErrPairVoted on replay), and a verified voter votes once per canonical (item, system,
// system) matchup (ErrDuplicateVote). The vote is appended and synced to the ledger before the
// pair is marked voted and its asset tokens are revoked.
func (e *Engine) Vote(arenaID string, req VoteRequest) (VoteResult, error) {
	a, ok := e.Arena(arenaID)
	if !ok {
		return VoteResult{}, ErrArenaNotFound
	}
	if !ValidOutcome(req.Outcome) {
		return VoteResult{}, ErrInvalidVote
	}
	a.voteMu.Lock()
	defer a.voteMu.Unlock()

	e.mu.Lock()
	p := e.pairs[req.PairID]
	var err error
	switch {
	case p == nil || p.arenaID != arenaID:
		err = ErrPairNotFound
	case p.voted:
		err = ErrPairVoted
	case e.expiredLocked(p, e.Now()):
		e.dropLocked(p)
		err = ErrPairNotFound
	}
	e.mu.Unlock()
	if err != nil {
		return VoteResult{}, err
	}

	tier := runstore.VoterTierUnverified
	voter := req.Voter
	if req.Verified {
		tier = runstore.VoterTierPublicPasskey
		if voter == "" {
			return VoteResult{}, errors.New("verified vote without a voter hash")
		}
		votes, err := a.ledger.read()
		if err != nil {
			return VoteResult{}, err
		}
		want := canonicalKey(p.itemID, p.a.SystemKey, p.b.SystemKey)
		for _, v := range votes {
			if runstore.IsVerifiedVoterTier(v.VoterTier) && v.Voter == voter && canonicalKey(v.ItemID, v.SystemA, v.SystemB) == want {
				return VoteResult{}, ErrDuplicateVote
			}
		}
	} else if voter == "" {
		voter = "anonymous"
	}
	rec := VoteRecord{
		ID:        randomHex(16),
		ArenaID:   arenaID,
		ItemID:    p.itemID,
		Lang:      p.lang,
		SystemA:   p.a.SystemKey,
		SystemB:   p.b.SystemKey,
		Outcome:   req.Outcome,
		Voter:     voter,
		VoterTier: tier,
		CreatedAt: e.Now().UTC(),
	}
	if err := a.ledger.append(rec); err != nil {
		return VoteResult{}, err
	}
	e.mu.Lock()
	p.voted = true
	e.revokeLocked(p)
	e.mu.Unlock()
	return VoteResult{Record: rec, SideA: p.a.info(), SideB: p.b.info()}, nil
}
