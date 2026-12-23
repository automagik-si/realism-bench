package server

import (
	"errors"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/arena"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Manifest arenas (/api/v1/arenas/*): blind A/B human judging of voice, text and sandboxed web
// candidates declared in <store>/arenas/<arena_id>/manifest.json, next to the built-in
// visual-realism arena.

const arenasPrefix = "/api/v1/arenas/"

// newArenaEngine loads the store's manifest arenas. An arena that fails validation is logged
// and left out; it never stops the server.
func newArenaEngine(st *runstore.Store) *arena.Engine {
	if st == nil {
		return nil
	}
	eng, loadErrs, err := arena.NewEngine(st.Root)
	if err != nil {
		log.Printf("arenas: not loaded: %v", err)
	}
	names := make([]string, 0, len(loadErrs))
	for name := range loadErrs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		log.Printf("arenas: skipping %q: %v", name, loadErrs[name])
	}
	return eng
}

// arenaSummary is one row of GET /api/v1/arenas.
type arenaSummary struct {
	ArenaID         string   `json:"arena_id"`
	Title           string   `json:"title"`
	Modality        string   `json:"modality"`
	Status          string   `json:"status"`
	Langs           []string `json:"langs"`
	ItemCount       int      `json:"item_count"`
	SystemCount     int      `json:"system_count"`
	VerifiedVotes   int      `json:"verified_votes"`
	UnverifiedVotes int      `json:"unverified_votes"`
}

// handleArenasList lists the built-in visual-realism arena and every loaded manifest arena.
func (s *Server) handleArenasList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	out := []arenaSummary{}
	if s.opts.Store != nil {
		vr, err := s.visualRealismSummary()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "could not read the vote ledger")
			return
		}
		out = append(out, vr)
	}
	for _, a := range s.arenas.Arenas() {
		votes, err := s.arenas.Votes(a.ArenaID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "could not read the vote ledger")
			return
		}
		sum := arenaSummary{
			ArenaID:     a.ArenaID,
			Title:       a.Title,
			Modality:    a.Modality,
			Status:      "live",
			Langs:       a.Langs(),
			ItemCount:   len(a.Items),
			SystemCount: len(a.Systems()),
		}
		for _, v := range votes {
			if runstore.IsVerifiedVoterTier(v.VoterTier) {
				sum.VerifiedVotes++
			} else {
				sum.UnverifiedVotes++
			}
		}
		out = append(out, sum)
	}
	writeJSON(w, http.StatusOK, map[string]any{"arenas": out})
}

func (s *Server) visualRealismSummary() (arenaSummary, error) {
	runs, err := s.opts.Store.List("")
	if err != nil {
		return arenaSummary{}, err
	}
	runs = s.filterVisibleRuns(runs)
	votes, err := s.opts.Store.ListVotes("")
	if err != nil {
		return arenaSummary{}, err
	}
	votes = ratedVotes(votes)
	tasks, systems := map[string]bool{}, map[string]bool{}
	for _, b := range runs {
		tasks[b.Meta.Task] = true
		systems[b.Meta.SystemKey()] = true
	}
	sum := arenaSummary{
		ArenaID:     votingArenaID,
		Title:       "Visual Realism",
		Modality:    "video_ab",
		Status:      "live",
		Langs:       []string{},
		ItemCount:   len(tasks),
		SystemCount: len(systems),
	}
	for _, v := range votes {
		if runstore.IsVerifiedVoterTier(v.VoterTier) {
			sum.VerifiedVotes++
		} else {
			sum.UnverifiedVotes++
		}
	}
	return sum, nil
}

// handleArenaRoute dispatches /api/v1/arenas/{arena_id}/{pair|vote|leaderboard|receipt} and
// /api/v1/arenas/{arena_id}/asset/{token}. It is reached without the ServeMux, so a malformed
// path ("..", "//", encoded separators, a trailing slash) is a 404 on the first response rather
// than a redirect.
func (s *Server) handleArenaRoute(w http.ResponseWriter, r *http.Request) {
	notFound := func(msg string) {
		w.Header().Set("Cache-Control", "no-store")
		writeErr(w, http.StatusNotFound, msg)
	}
	if hasEncodedMediaSeparator(r.URL.RawPath) || hasEncodedMediaSeparator(r.URL.EscapedPath()) {
		notFound("not found")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, arenasPrefix)
	if !ok || strings.ContainsAny(rest, "\\\x00") {
		notFound("not found")
		return
	}
	parts := strings.Split(rest, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			notFound("not found")
			return
		}
	}
	id := parts[0]
	if !arena.ValidArenaID(id) {
		notFound("arena not found")
		return
	}
	if _, ok := s.arenas.Arena(id); !ok {
		notFound("arena not found")
		return
	}
	switch {
	case len(parts) == 2 && parts[1] == "pair":
		s.handleManifestPair(w, r, id)
	case len(parts) == 2 && parts[1] == "vote":
		s.handleManifestVote(w, r, id)
	case len(parts) == 2 && parts[1] == "leaderboard":
		s.handleManifestLeaderboard(w, r, id)
	case len(parts) == 2 && parts[1] == "receipt":
		s.handleManifestReceipt(w, r, id)
	case len(parts) == 3 && parts[1] == "asset":
		s.handleManifestAsset(w, r, id, parts[2])
	default:
		notFound("not found")
	}
}

// handleManifestPair returns the next blind pair. It never names a system, model, recipe or
// asset file: asset sides carry an opaque token URL that dies with the pair.
func (s *Server) handleManifestPair(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	vid, ok := s.resolveVoterArena(w, r, id, false)
	if !ok {
		return
	}
	q := r.URL.Query()
	voter := strings.TrimSpace(q.Get("voter"))
	lang := q.Get("lang")
	if !voteFieldsWithinLimit(w, map[string]string{"voter": voter, "lang": lang}) {
		return
	}
	if vid.verified {
		voter = vid.voter // a verified voter's history is keyed by their hash, never a client value
	}
	view, err := s.arenas.NextPair(id, arena.PairRequest{Lang: lang, Voter: voter, Verified: vid.verified})
	switch {
	case errors.Is(err, arena.ErrInvalidLang):
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "could not read the vote ledger")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// handleManifestAsset streams the file behind an open pair's asset token. It sends no
// modification time, ETag or file name, and refuses content sniffing; HTML runs only inside a
// CSP sandbox without same-origin access.
func (s *Server) handleManifestAsset(w http.ResponseWriter, r *http.Request, id, token string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	if !isAssetToken(token) {
		writeErr(w, http.StatusNotFound, "asset not found")
		return
	}
	asset, err := s.arenas.OpenAsset(id, token)
	if err != nil {
		writeErr(w, http.StatusNotFound, "asset not found")
		return
	}
	defer asset.File.Close()
	st, err := asset.File.Stat()
	if err != nil || !st.Mode().IsRegular() {
		writeErr(w, http.StatusNotFound, "asset not found")
		return
	}
	h := w.Header()
	h.Set("Content-Type", asset.ContentType)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", "inline")
	h.Set("Referrer-Policy", "no-referrer")
	if asset.Modality == arena.ModalityWeb {
		h.Set("Content-Security-Policy", s.sandboxCSP())
	}
	http.ServeContent(noStoreResponseWriter{w}, r, "", time.Time{}, asset.File)
}

// noStoreResponseWriter re-asserts Cache-Control: no-store and nosniff immediately before the
// status line is written, because http.ServeContent deletes Cache-Control on its error paths
// (such as 416 Range Not Satisfiable).
type noStoreResponseWriter struct{ http.ResponseWriter }

func (w noStoreResponseWriter) WriteHeader(code int) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w noStoreResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// isAssetToken reports whether t has the shape of an asset token: 32 lowercase hex digits.
func isAssetToken(t string) bool {
	if len(t) != 32 {
		return false
	}
	for i := 0; i < len(t); i++ {
		if c := t[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// sandboxCSP confines a sandboxed_web_ab candidate: scripts run in an opaque origin (no cookies,
// storage or same-origin reads), nothing loads from the network, and only trusted origins may
// frame it.
func (s *Server) sandboxCSP() string {
	ancestors := "'self' https://automagik.si https://*.automagik.si http://localhost:* http://127.0.0.1:*"
	if len(s.allowedOrigins) > 0 {
		list := make([]string, 0, len(s.allowedOrigins))
		for o := range s.allowedOrigins {
			if !strings.ContainsAny(o, " ;,'\"\r\n\t") {
				list = append(list, o)
			}
		}
		sort.Strings(list)
		ancestors = strings.Join(append([]string{"'self'"}, list...), " ")
	}
	return "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
		"img-src data: blob:; media-src data: blob:; font-src data:; connect-src 'none'; form-action 'none'; " +
		"base-uri 'none'; frame-ancestors " + ancestors
}

// handleManifestVote records a vote on an open pair and only then reveals both sides.
func (s *Server) handleManifestVote(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	vid, ok := s.resolveVoterArena(w, r, id, true)
	if !ok {
		return
	}
	var req struct {
		PairID  string `json:"pair_id"`
		Outcome string `json:"outcome"`
		Voter   string `json:"voter"`
	}
	if !decodeVoteBody(w, r, &req) {
		return
	}
	if !voteFieldsWithinLimit(w, map[string]string{"pair_id": req.PairID, "outcome": req.Outcome, "voter": req.Voter}) {
		return
	}
	if !arena.ValidOutcome(req.Outcome) {
		writeErr(w, http.StatusBadRequest, arena.ErrInvalidVote.Error())
		return
	}
	voter := strings.TrimSpace(req.Voter)
	if vid.verified {
		voter = vid.voter
	}
	res, err := s.arenas.Vote(id, arena.VoteRequest{PairID: req.PairID, Outcome: req.Outcome, Voter: voter, Verified: vid.verified})
	switch {
	case errors.Is(err, arena.ErrPairNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
		return
	case errors.Is(err, arena.ErrPairVoted), errors.Is(err, arena.ErrDuplicateVote):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, arena.ErrInvalidVote):
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "could not record the vote")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"recorded":   true,
		"vote_id":    res.Record.ID,
		"arena_id":   res.Record.ArenaID,
		"pair_id":    req.PairID,
		"item_id":    res.Record.ItemID,
		"outcome":    res.Record.Outcome,
		"voter_tier": res.Record.VoterTier,
		"side_a":     res.SideA,
		"side_b":     res.SideB,
	})
}

// parseArenaCut reads ?tier=, ?vote_tier= and ?lang= for a leaderboard or receipt, or writes 400.
// The vote tier defaults to public-passkey when verified voting is configured, else all.
func (s *Server) parseArenaCut(w http.ResponseWriter, r *http.Request) (tier, lang string, ok bool) {
	def := arena.TierAll
	if s.idVerifier() != nil {
		def = arena.TierPublicPasskey
	}
	q := r.URL.Query()
	tier, err := arena.ParseTier(q.Get("tier"), def)
	if err == nil {
		tier, err = arena.ParseTier(q.Get("vote_tier"), tier)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return "", "", false
	}
	lang, valid := arena.NormalizeLang(q.Get("lang"))
	if !valid {
		writeErr(w, http.StatusBadRequest, arena.ErrInvalidLang.Error())
		return "", "", false
	}
	return tier, lang, true
}

func writeCutError(w http.ResponseWriter, err error) {
	if errors.Is(err, arena.ErrInvalidTier) || errors.Is(err, arena.ErrInvalidLang) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeErr(w, http.StatusInternalServerError, "could not read the vote ledger")
}

// handleManifestLeaderboard returns Bradley-Terry (or Elo fallback) ratings with Wilson 95%
// win-rate intervals for one vote tier and language.
func (s *Server) handleManifestLeaderboard(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	tier, lang, ok := s.parseArenaCut(w, r)
	if !ok {
		return
	}
	lb, err := s.arenas.Leaderboard(id, tier, lang)
	if err != nil {
		writeCutError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, lb)
}

// handleManifestReceipt returns the non-identifying receipt of one vote tier and language.
func (s *Server) handleManifestReceipt(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	tier, lang, ok := s.parseArenaCut(w, r)
	if !ok {
		return
	}
	doc, err := s.arenas.Receipt(id, tier, lang)
	if err != nil {
		writeCutError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}
