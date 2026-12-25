// Package server serves both the local viewer (`realism-bench view`) and the cloud server (`realism-bench serve`)
// over one unified HTTP API + embedded TypeScript frontend, supporting the single-clip Reality Test (/),
// blind A/B Arena with Reality as a contestant (/arena), and versioned 3-axis Leaderboard (/leaderboard).
package server

import (
	"bytes"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	mrand "math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/automagik-si/realism-bench/v2/internal/arena"
	"github.com/automagik-si/realism-bench/v2/internal/idauth"
	"github.com/automagik-si/realism-bench/v2/internal/preview"
	"github.com/automagik-si/realism-bench/v2/internal/rating"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

type Options struct {
	Store         *runstore.Store
	WebFS         fs.FS
	AllowSubmit   bool
	SubmitToken   string // optional bearer token for POST /api/v1/submissions
	EnableLive    bool   // allow launching local live previews from workspace/
	ValidRunsOnly bool   // public mode: expose only evaluated passing runs (eval.passed=true)

	// IDVerifier verifies Automagik ID passkey tokens for verified human voting. Nil disables
	// verified voting: Bearer tokens on judging routes are refused and votes stay unverified.
	IDVerifier *idauth.Verifier
	// RequireVerifiedVotes refuses vote submissions that carry no Authorization header.
	RequireVerifiedVotes bool
	// OAuth runs the Automagik ID backend-for-frontend login and verifies voter session cookies.
	// Nil disables /api/v1/auth/login and /callback (503) and ignores session cookies.
	// Voter hashes of both Bearer and cookie logins are keyed by IDVerifier (else OAuth's own
	// verifier), so one human dedups across both methods.
	OAuth *idauth.OAuthClient
	// AllowedOrigins replaces the default credentialed-CORS allowlist (automagik.si, its
	// subdomains and loopback http) with an explicit list of exact origins.
	AllowedOrigins []string
	// FilmsURL, from ParseFilmsURL, is where the checked copies of the films are public. Nil serves
	// every film from this server.
	FilmsURL *url.URL
}

type arenaSide struct {
	IsReal   bool
	ClipID   string
	VideoRel string
	Run      *runstore.RunBundle
	RealTake *runstore.RealTake
}

type blindPair struct {
	ID           string
	Key          string // the matchup, as canonicalPairKey names it
	Light        bool   // both sides are shown as light clips
	SuiteVersion string
	Task         string
	Segment      string
	SideA        arenaSide
	SideB        arenaSide
	CreatedAt    time.Time
	Voted        bool
	HandOut      handOut

	// Pairs of the feed only: the round, and the number of the ticket (ticket.go).
	Round string
	Nonce *pairNonce
}

type realityChallenge struct {
	ID           string
	Key          string // the clip and its segment
	Light        bool   // shown as a light clip
	SuiteVersion string
	Task         string
	TaskTitle    string
	Segment      string
	DurationS    float64
	Clip         arenaSide
	CreatedAt    time.Time
	Voted        bool
	HandOut      handOut
}

const defaultAlexandriaCalculatorURL = "https://github.com/automagik-si/alexandria"

// canonicalPrivacyURL is the single Automagik privacy policy every product links to.
const canonicalPrivacyURL = "https://automagik.si/privacy/"

type Server struct {
	opts       Options
	preview    *preview.Manager
	mu         sync.Mutex
	pairs      map[string]*blindPair
	challenges map[string]*realityChallenge

	// patchMu serializes the load-validate-save sequence of PATCH /recipe, PATCH /judge, and
	// PATCH /orchestration, so two updates to one run (addressed by raw or public ID) can never
	// both validate against the state before the other and together store a self-judging pair.
	patchMu sync.Mutex

	uploadsMu sync.Mutex
	uploads   map[string]*runUploads // by the folder of the run

	// voteMu serializes the duplicate check, append and Voted mark of every vote on a film, so one
	// challenge is recorded once and one verified human votes once per film. arenaVoteMu does the
	// same for pairs and matchups.
	voteMu      sync.Mutex
	arenaVoteMu sync.Mutex

	// What the feed knows about runs and votes, and the key of its pair IDs.
	feed       atomic.Pointer[feedData]
	feedMu     sync.Mutex // held by the request that builds feed
	runChanges atomic.Uint64
	votes      *voteBook
	tickets    *ticketOffice

	// failureMu keeps two uploads of one failed attempt from storing two records.
	failureMu sync.Mutex

	allowedOrigins map[string]bool

	// arenas holds the manifest arenas under <store>/arenas, their open blind pairs and asset
	// tokens. Each arena serializes its own votes; nil when there is no store.
	arenas *arena.Engine

	// frames makes and keeps the small versions of the stored frames.
	frames *frameCache

	// films knows the copies of films outside this server; nil without Options.FilmsURL.
	films *filmStore
}

func New(opts Options) *Server {
	frames := newFrameCache()
	if opts.Store != nil {
		frames.disk = &frameStore{dir: filepath.Join(opts.Store.Root, frameStoreDir), limit: frameStoreBytes}
	}
	return &Server{
		opts:           opts,
		preview:        preview.NewManager(),
		pairs:          make(map[string]*blindPair),
		votes:          newVoteBook(opts.Store),
		tickets:        newTicketOffice(),
		challenges:     make(map[string]*realityChallenge),
		allowedOrigins: compileAllowedOrigins(opts.AllowedOrigins),
		arenas:         newArenaEngine(opts.Store),
		films:          newFilmStore(opts.FilmsURL, opts.Store),
		frames:         frames,
	}
}

func (s *Server) Close() {
	s.preview.StopAll()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", s.handleHealth)
	mux.HandleFunc("/api/v1/tasks", s.handleTasks)
	mux.HandleFunc("/api/v1/leaderboard", s.handleLeaderboard)
	mux.HandleFunc("/api/v1/runs", s.handleRuns)
	mux.HandleFunc("/api/v1/runs/", s.handleRunDetail)
	mux.HandleFunc("/api/v1/auth/me", s.handleAuthMe)
	mux.HandleFunc("/api/v1/auth/login", s.handleAuthLogin)
	mux.HandleFunc("/api/v1/auth/callback", s.handleAuthCallback)
	mux.HandleFunc("/api/v1/auth/logout", s.handleAuthLogout)

	// Legacy GPU economics routes absorbed by Alexandria (redirect cleanly).
	mux.HandleFunc("/gpu", s.handleLegacyAlexandriaRedirect)
	mux.HandleFunc("/gpu/", s.handleLegacyAlexandriaRedirect)
	mux.HandleFunc("/calculator", s.handleLegacyAlexandriaRedirect)
	mux.HandleFunc("/calculator/", s.handleLegacyAlexandriaRedirect)
	mux.HandleFunc("/economics", s.handleLegacyAlexandriaRedirect)
	mux.HandleFunc("/economics/", s.handleLegacyAlexandriaRedirect)

	// The privacy policy lives on automagik.si; never serve the SPA for it.
	mux.HandleFunc("/privacy", handlePrivacyRedirect)
	mux.HandleFunc("/privacy/", handlePrivacyRedirect)

	// Crawler, sitemap, and LLM discovery endpoints (must precede SPA fallback).
	mux.HandleFunc("/robots.txt", s.handleRobotsTxt)
	mux.HandleFunc("/sitemap.xml", s.handleSitemapXML)
	mux.HandleFunc("/llms.txt", s.handleLLMsTxt)

	// Homepage Single-Clip Reality Test (strictly blind until voted)
	mux.HandleFunc("/api/v1/reality/next", s.handleRealityNext)
	mux.HandleFunc("/api/v1/reality/video/", s.handleRealityVideo)
	mux.HandleFunc("/api/v1/reality/vote", s.handleRealityVote)

	// Blind Pairwise A/B Arena (AI vs AI and AI vs Reality)
	mux.HandleFunc("/api/v1/arena/pair", s.handleArenaPair)
	mux.HandleFunc("/api/v1/arena/round", s.handleArenaRound)
	mux.HandleFunc("/api/v1/arena/video/", s.handleArenaMedia)
	mux.HandleFunc("/api/v1/arena/vote", s.handleArenaVote)

	// Manifest arenas (voice, text, sandboxed web); /api/v1/arenas/{id}/... bypasses the mux below.
	mux.HandleFunc("/api/v1/arenas", s.handleArenasList)

	mux.HandleFunc("/api/v1/submissions", s.handleSubmit)
	mux.HandleFunc("/api/v1/submissions/", s.handleSubmitFile)
	mux.HandleFunc("/api/v1/preview/", s.handlePreview)
	mux.HandleFunc("/media/", s.handleMedia)
	mux.Handle("/", s.spaHandler())
	routed := s.withCORS(mux)
	media := s.withCORS(http.HandlerFunc(s.handleMedia))
	arenas := s.withCORS(http.HandlerFunc(s.handleArenaRoute))
	// /media/ and /api/v1/arenas/ requests bypass the ServeMux: its path cleaning would answer
	// a malformed path ("..", "//", a trailing slash) with a 307 redirect instead of the 404
	// their handlers give every invalid path on the first response.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/media/") || strings.HasPrefix(r.URL.EscapedPath(), "/media/") {
			media.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, arenasPrefix) || strings.HasPrefix(r.URL.EscapedPath(), arenasPrefix) {
			arenas.ServeHTTP(w, r)
			return
		}
		routed.ServeHTTP(w, r)
	})
}

// stripV22FieldsForLegacyRecipe returns a copy of rec with RFC v2.2-only nested fields cleared
// so Suite 1.0 wire responses match base adbcd6b2 byte-for-byte (HIGH #1).
func stripV22FieldsForLegacyRecipe(rec *runstore.RecipeInfo) *runstore.RecipeInfo {
	if rec == nil {
		return nil
	}
	cp := *rec
	cp.WeightsLicense = ""
	return &cp
}

// stripV22FieldsForLegacyMeta returns a copy of meta with RFC v2.2-only nested fields cleared
// (recipe.weights_license, usage.cost_coverage, energy.shared_batch, energy.suite_energy_wh), and
// the v2.3 ones (usage.models_served, sandbox),
// without mutating the original pointers so Suite 1.0 responses match base adbcd6b2 byte-for-byte.
func stripV22FieldsForLegacyMeta(meta runstore.RunMeta) runstore.RunMeta {
	meta.Sandbox = ""
	if meta.Recipe != nil {
		meta.Recipe = stripV22FieldsForLegacyRecipe(meta.Recipe)
	}
	if meta.Usage != nil {
		u := *meta.Usage
		u.CostCoverage, u.ModelsServed = "", nil
		meta.Usage = &u
	}
	if meta.Energy != nil {
		e := *meta.Energy
		e.SharedBatch = false
		e.SuiteEnergyWh = 0
		meta.Energy = &e
	}
	return meta
}

// publicBundle returns a sanitized copy of b for HTTP responses: host-neutral meta, the run's
// public ID projected into meta.id, eval.run_id and judge.run_id, and the same path-free
// failure summary the leaderboard shows in eval.failure_reason. b itself, and the eval and
// judge reports it points to, are never mutated.
func publicBundle(b *runstore.RunBundle) *runstore.RunBundle {
	if b == nil {
		return nil
	}
	cp := *b
	pubID := runstore.PublicRunID(cp.Meta)
	cp.Meta = runstore.SanitizeMetaForPublic(cp.Meta)
	cp.Meta.ID = pubID
	cp.Meta.PublicID = ""
	cp.Meta.ModelAliases = nil  // internal comparison identities only
	cp.Meta.ProducingRoute = "" // internal routing metadata only
	if cp.Meta.Failure != nil {
		f := *cp.Meta.Failure
		f.Reason = sanitizeFailureText(f.Reason)
		cp.Meta.Failure = &f
	}
	isV2 := effectiveSuiteVersion(cp.Meta.SuiteVersion) == tasks.SuiteVersionV2
	if !isV2 {
		cp.Meta = stripV22FieldsForLegacyMeta(cp.Meta)
	}
	if cp.Eval != nil {
		ev := *cp.Eval
		ev.RunID = pubID
		if !b.Eval.Passed || b.Eval.FailureReason != "" {
			ev.FailureReason = summarizePublicFailure(b.Eval)
		}
		ev.Warnings = nil
		for _, w := range b.Eval.Warnings {
			ev.Warnings = append(ev.Warnings, sanitizeFailureText(w))
		}
		cp.Eval = &ev
	}
	if cp.Judge != nil {
		if isV2 {
			if jValid, _, _ := validateStoredJudgeForV22(b); !jValid {
				cp.Judge = nil
			}
		}
		if cp.Judge != nil {
			jr := *cp.Judge
			jr.RunID = pubID
			cp.Judge = &jr
		}
	}
	return &cp
}

// isRunVisible reports whether b may be exposed by read endpoints. When ValidRunsOnly is enabled
// (the public `serve` mode), only evaluated passing runs are visible.
func (s *Server) isRunVisible(b runstore.RunBundle) bool {
	if !s.opts.ValidRunsOnly || isPublishedFailure(b.Meta) {
		return true
	}
	return isPassedRun(b)
}

func isPassedRun(b runstore.RunBundle) bool {
	return b.Eval != nil && b.Eval.Passed && !b.Eval.StarterUnmodified
}

// filterVisibleRuns returns the subset of runs visible under the server's ValidRunsOnly policy.
func (s *Server) filterVisibleRuns(runs []runstore.RunBundle) []runstore.RunBundle {
	if !s.opts.ValidRunsOnly {
		return runs
	}
	out := make([]runstore.RunBundle, 0, len(runs))
	for _, b := range runs {
		if s.isRunVisible(b) {
			out = append(out, b)
		}
	}
	return out
}

// loadPublicRun loads a run by raw or public ID and enforces the server's ValidRunsOnly visibility policy.
func (s *Server) loadPublicRun(id string) (runstore.RunBundle, error) {
	b, err := s.loadRun(id)
	if err != nil {
		return runstore.RunBundle{}, err
	}
	if !s.isRunVisible(b) {
		return runstore.RunBundle{}, errors.New("run not found")
	}
	return b, nil
}

// loadExactPublicRun resolves a run by exact stored ID or exact masked public ID without any
// substring/prefix fallback, and enforces the server's ValidRunsOnly visibility policy.
func (s *Server) loadExactPublicRun(id string) (runstore.RunBundle, error) {
	if id == "" || strings.Contains(id, "\\") {
		return runstore.RunBundle{}, errors.New("run not found")
	}
	taskFilter := ""
	if task, rest, ok := strings.Cut(id, "/"); ok {
		if task == "" || rest == "" || strings.Contains(rest, "/") ||
			task == "." || task == ".." || rest == "." || rest == ".." {
			return runstore.RunBundle{}, errors.New("run not found")
		}
		taskFilter = task
	} else if id == "." || id == ".." {
		return runstore.RunBundle{}, errors.New("run not found")
	}
	runs, err := s.opts.Store.List(taskFilter)
	if err != nil {
		return runstore.RunBundle{}, errors.New("run not found")
	}
	for _, b := range runs {
		if s.isRunVisible(b) && (b.Meta.ID == id || runstore.PublicRunID(b.Meta) == id) {
			return b, nil
		}
	}
	return runstore.RunBundle{}, errors.New("run not found")
}

// resolveBlindRun re-validates an AI blind side against current on-disk state when ValidRunsOnly
// is enabled, ensuring a run that was later re-evaluated to failing or removed can no longer be
// streamed, voted on, or revealed. Real takes return (nil, true); local view mode preserves the
// issued RunBundle.
func (s *Server) resolveBlindRun(side arenaSide) (*runstore.RunBundle, bool) {
	if side.IsReal {
		return nil, true
	}
	if side.Run == nil {
		return nil, false
	}
	if !s.opts.ValidRunsOnly {
		return side.Run, true
	}
	runID := side.Run.Meta.ID
	if runID == "" {
		runID = side.ClipID
	}
	// The ID of a stored run names its folder, so nothing has to be searched.
	b, err := s.opts.Store.Load(runID)
	if err != nil || b.Meta.ID != runID || !s.isRunVisible(b) {
		if b, err = s.loadExactPublicRun(runID); err != nil {
			return nil, false
		}
	}
	if b.Meta.ID != runID || (side.Run.Dir != "" && b.Dir != side.Run.Dir) {
		return nil, false
	}
	return &b, true
}

// loadRun resolves a run by its stored ID first (keeping direct and raw IDs working), then by
// the host-neutral public ID that runstore.PublicRunID projects for runs minted before host
// aliases were stripped from IDs.
func (s *Server) loadRun(id string) (runstore.RunBundle, error) {
	b, err := s.opts.Store.Load(id)
	if err == nil {
		return b, nil
	}
	id = strings.Trim(strings.TrimSpace(id), "/")
	task, _, ok := strings.Cut(id, "/")
	if !ok || task == "" || strings.Contains(id, "..") {
		return runstore.RunBundle{}, err
	}
	runs, lerr := s.opts.Store.List(task)
	if lerr != nil {
		return runstore.RunBundle{}, err
	}
	for _, c := range runs {
		if runstore.PublicRunID(c.Meta) == id {
			return c, nil
		}
	}
	return runstore.RunBundle{}, err
}

// runAt returns the run whose stored or public ID is exactly id, if this server may show it.
func (s *Server) runAt(id string) (runstore.RunBundle, bool) {
	b, err := s.loadRun(id)
	if err != nil || !s.isRunVisible(b) || (b.Meta.ID != id && runstore.PublicRunID(b.Meta) != id) {
		return runstore.RunBundle{}, false
	}
	return b, true
}

func (s *Server) handleLegacyAlexandriaRedirect(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(os.Getenv("REALISM_BENCH_ALEXANDRIA_CALCULATOR_URL"))
	if target == "" {
		target = defaultAlexandriaCalculatorURL
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func handlePrivacyRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, canonicalPrivacyURL, http.StatusFound)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"brand":          "Realism Mark",
		"service":        "realism-bench",
		"suite_version":  "2.0",
		"suite_versions": []string{"2.0"},
		"chunked_upload": true,
	})
}

// handleTasks lists the canonical tasks with per-task run and real-take counts.
// ?suite=2.0|1.0|all scopes the counts to one suite version; it defaults to the
// active suite ("2.0") when omitted so retired v1.0 runs do not inflate v2.0 counts.
func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("suite"))
	var suiteFilter string
	switch {
	case raw == "":
		suiteFilter = tasks.SuiteVersionV2
	case strings.EqualFold(raw, "all"):
		suiteFilter = "all"
	default:
		norm, err := tasks.NormalizeSuiteVersion(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		suiteFilter = norm
	}
	inSuite := func(v string) bool {
		return suiteFilter == "all" || v == suiteFilter
	}
	catalogSuite := suiteFilter
	if suiteFilter == "all" {
		catalogSuite = tasks.SuiteVersionV2
	}
	list, err := tasks.ListForSuite(catalogSuite)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	runs, _ := s.opts.Store.List("")
	runs = s.filterVisibleRuns(runs)
	realTakes, _ := s.opts.Store.ListRealTakes("")
	counts := map[string]int{}
	customSuite := map[string]string{}
	for _, run := range runs {
		if !inSuite(run.Meta.SuiteVersion) {
			continue
		}
		counts[run.Meta.Task]++
		if _, ok := customSuite[run.Meta.Task]; !ok {
			customSuite[run.Meta.Task] = run.Meta.SuiteVersion
		}
	}
	realCounts := map[string]int{}
	for _, rt := range realTakes {
		if !inSuite(rt.SuiteVersion) {
			continue
		}
		realCounts[rt.Task]++
		if _, ok := customSuite[rt.Task]; !ok {
			customSuite[rt.Task] = rt.SuiteVersion
		}
	}
	type item struct {
		ID           string  `json:"id"`
		Title        string  `json:"title"`
		Kind         string  `json:"kind"`
		Tier         string  `json:"tier,omitempty"`
		SuiteVersion string  `json:"suite_version,omitempty"`
		DurationS    float64 `json:"duration_s,omitempty"`
		FPS          int     `json:"fps,omitempty"`
		Summary      string  `json:"summary"`
		Runs         int     `json:"runs"`
		RealTakes    int     `json:"real_takes"`
	}
	seen := map[string]bool{}
	var out []item
	for _, t := range list {
		seen[t.ID] = true
		itemSuite := t.SuiteVersion
		if suiteFilter == "all" {
			itemSuite = "all"
		}
		it := item{
			ID:           t.ID,
			Title:        t.Title,
			Kind:         t.Kind,
			SuiteVersion: itemSuite,
			Summary:      t.Summary,
			Runs:         counts[t.ID],
			RealTakes:    realCounts[t.ID],
		}
		if t.Scene != nil {
			it.Tier = t.Scene.Tier
			it.DurationS = t.Scene.DurationS
			it.FPS = t.Scene.Capture.FPS
		}
		out = append(out, it)
	}
	// Custom (non-catalog) tasks come from the union of in-suite runs and real takes.
	var customIDs []string
	for id := range counts {
		if !seen[id] {
			seen[id] = true
			customIDs = append(customIDs, id)
		}
	}
	for id := range realCounts {
		if !seen[id] {
			seen[id] = true
			customIDs = append(customIDs, id)
		}
	}
	sort.Strings(customIDs)
	for _, id := range customIDs {
		// Under ?suite=all every item, canonical or custom, carries the aggregate label.
		sv := suiteFilter
		if suiteFilter != "all" && customSuite[id] != "" {
			sv = customSuite[id]
		}
		out = append(out, item{ID: id, Title: id, Kind: "custom", SuiteVersion: sv, Runs: counts[id], RealTakes: realCounts[id]})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"suite_version": suiteFilter,
		"tasks":         out,
	})
}

// --- Homepage Single-Clip Reality Test (/api/v1/reality/*) ---

func (s *Server) handleRealityNext(w http.ResponseWriter, r *http.Request) {
	// The challenge ID is single-use and tied to this voter: never let a cache replay it.
	w.Header().Set("Cache-Control", "no-store")
	suiteFilter := strings.TrimSpace(r.URL.Query().Get("suite"))
	taskFilter := strings.TrimSpace(r.URL.Query().Get("task"))
	vid, ok := s.resolveVoter(w, r, false)
	if !ok {
		return
	}
	voter := strings.TrimSpace(r.URL.Query().Get("voter"))
	if vid.verified {
		voter = vid.voter // a verified voter's history is keyed by their hash, never a client value
	}
	allowRepeats := r.URL.Query().Get("allow_repeats") == "1" || r.URL.Query().Get("allow_repeats") == "true"

	rawRuns, err := s.opts.Store.List(taskFilter)
	if err != nil {
		code, msg := publicLoadError(r, err)
		writeErr(w, code, msg)
		return
	}
	realTakes, _ := s.opts.Store.ListRealTakes(taskFilter)
	existingVotes, _ := s.opts.Store.ListRealityVotes(taskFilter)

	globalClipVotes := map[string]int{}
	voterSeenClips := map[string]bool{}
	for _, rv := range existingVotes {
		if suiteFilter != "" && suiteFilter != "all" && strings.TrimSpace(rv.SuiteVersion) != "" && strings.TrimSpace(rv.SuiteVersion) != suiteFilter {
			continue
		}
		seg := rv.Segment
		if seg == "" {
			seg = "full"
		}
		key := rv.ClipID + "|" + seg
		globalClipVotes[key]++
		if voter != "" && rv.Voter == voter && runstore.IsVerifiedVoterTier(rv.VoterTier) == vid.verified {
			voterSeenClips[key] = true
		}
	}

	taskMeta := map[string]tasks.Task{}
	if tList, err := tasks.List(); err == nil {
		for _, t := range tList {
			taskMeta[t.ID] = t
		}
	}

	// Pin attempts per (configuration, task, suite):
	// - Suite 2.0: pin earliest-start-then-ID BEFORE visibility and video checks so a hidden
	//   failed earliest attempt is suppressed WITHOUT promoting a later passing retry (HIGH #3).
	// - Suite 1.0: keep legacy visibility-filtered best valid-video selection unchanged.
	type bestRunEntry struct {
		run    runstore.RunBundle
		passed bool
		tech   int
		fps    float64
	}
	v2PinnedByCfgTask := map[string]*runstore.RunBundle{}
	bestBySysTask := map[string]bestRunEntry{}
	for _, b := range rawRuns {
		sv := effectiveSuiteVersion(b.Meta.SuiteVersion)
		if suiteFilter != "" && suiteFilter != "all" && sv != suiteFilter {
			continue
		}
		if sv == tasks.SuiteVersionV2 {
			k := setupKeyOf(defaultScoringVersion)(b.Meta) + "|" + b.Meta.Task
			if isEarlierPinnedAttemptV22(v2PinnedByCfgTask[k], b) {
				bCopy := b
				v2PinnedByCfgTask[k] = &bCopy
			}
			continue
		}
		if !s.isRunVisible(b) {
			continue
		}
		if b.Eval == nil || b.Eval.VideoFile == "" {
			continue
		}
		if !s.hasValidRunVideo(b, b.Eval.VideoFile) {
			continue
		}
		passed, tech, fps := sceneRunSelectionScore(b)
		k := b.Meta.SystemKey() + "|" + b.Meta.Task + "|" + sv
		cur, exists := bestBySysTask[k]
		var curPtr *runstore.RunBundle
		if exists {
			rCopy := cur.run
			curPtr = &rCopy
		}
		if isBetterSceneRun(curPtr, cur.passed, cur.tech, cur.fps, b, passed, tech, fps) {
			bestBySysTask[k] = bestRunEntry{run: b, passed: passed, tech: tech, fps: fps}
		}
	}
	for k, pinned := range v2PinnedByCfgTask {
		if pinned == nil || !s.isRunVisible(*pinned) || pinned.Eval == nil || pinned.Eval.VideoFile == "" {
			continue
		}
		if !s.hasValidRunVideo(*pinned, pinned.Eval.VideoFile) {
			continue
		}
		bestBySysTask["v2|"+k] = bestRunEntry{run: *pinned, passed: pinned.Eval.Passed}
	}

	type cand struct {
		key     string
		suite   string
		task    string
		segment string
		durS    float64
		side    arenaSide
	}
	var allAI, allReal []cand

	for _, entry := range bestBySysTask {
		b := entry.run
		dur := 12.0
		if tm, ok := taskMeta[b.Meta.Task]; ok && tm.Scene != nil {
			dur = tm.Scene.DurationS
		}
		addedSeg := false
		if len(b.Eval.SegmentVideos) > 0 {
			for idx, segRel := range b.Eval.SegmentVideos {
				if s.hasValidRunVideo(b, segRel) {
					segDur := dur
					if tm, ok := taskMeta[b.Meta.Task]; ok && tm.Scene != nil && idx < len(tm.Scene.ArenaSegmentsS) {
						segDur = tm.Scene.ArenaSegmentsS[idx][1] - tm.Scene.ArenaSegmentsS[idx][0]
					}
					segName := strings.TrimSuffix(path.Base(segRel), path.Ext(segRel))
					bCopy := b
					allAI = append(allAI, cand{
						key:     b.Meta.ID + "|" + segName,
						suite:   b.Meta.SuiteVersion,
						task:    b.Meta.Task,
						segment: segName,
						durS:    segDur,
						side: arenaSide{
							IsReal:   false,
							ClipID:   b.Meta.ID,
							VideoRel: segRel,
							Run:      &bCopy,
						},
					})
					addedSeg = true
				}
			}
		}
		if !addedSeg {
			if s.hasValidRunVideo(b, b.Eval.VideoFile) {
				bCopy := b
				allAI = append(allAI, cand{
					key:     b.Meta.ID + "|full",
					suite:   b.Meta.SuiteVersion,
					task:    b.Meta.Task,
					segment: "full",
					durS:    dur,
					side: arenaSide{
						IsReal:   false,
						ClipID:   b.Meta.ID,
						VideoRel: b.Eval.VideoFile,
						Run:      &bCopy,
					},
				})
			}
		}
	}

	for _, rt := range realTakes {
		if suiteFilter != "" && suiteFilter != "all" && rt.SuiteVersion != suiteFilter {
			continue
		}
		if s.hasValidRealTakeVideo(rt) {
			rtCopy := rt
			seg := rt.Segment
			if seg == "" {
				seg = "seg_0"
			}
			dur := 10.0
			if tm, ok := taskMeta[rt.Task]; ok && tm.Scene != nil {
				dur = tm.Scene.DurationS
				// As long as the AI films of the same segment, or the number would tell them apart.
				if seconds, ok := tm.ArenaSegmentSeconds(seg + ".mp4"); ok {
					dur = seconds
				}
			}
			clipID := "real:" + rt.ID
			allReal = append(allReal, cand{
				key:     clipID + "|" + seg,
				suite:   rt.SuiteVersion,
				task:    rt.Task,
				segment: seg,
				durS:    dur,
				side: arenaSide{
					IsReal:   true,
					ClipID:   clipID,
					VideoRel: rt.VideoFile,
					RealTake: &rtCopy,
				},
			})
		}
	}

	totalClips := len(allAI) + len(allReal)
	if totalClips == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"available":       false,
			"all_done":        false,
			"total_clips":     0,
			"judged_by_voter": 0,
			"remaining":       0,
			"has_real_takes":  false,
			"reason":          "No evaluated video clips available yet. Run `realism-bench` to generate your first scene!",
		})
		return
	}

	mark, openKey := voterMark(vid, voter), "" // see handOut
	s.mu.Lock()
	if ch := s.challenges[r.URL.Query().Get("after")]; ch != nil && ch.HandOut.leaveOut(mark, ch.Voted) {
		openKey = ch.Key
	}
	s.mu.Unlock()

	var aiPool, realPool []cand
	judgedCount := 0
	for _, c := range allAI {
		if voterSeenClips[c.key] {
			judgedCount++
			if !allowRepeats {
				continue
			}
		}
		if c.key != openKey {
			aiPool = append(aiPool, c)
		}
	}
	for _, c := range allReal {
		if voterSeenClips[c.key] {
			judgedCount++
			if !allowRepeats {
				continue
			}
		}
		if c.key != openKey {
			realPool = append(realPool, c)
		}
	}

	remaining := totalClips - judgedCount
	if len(aiPool) == 0 && len(realPool) == 0 && remaining > 0 {
		// The counts already say this much: only the open one is left.
		writeJSON(w, http.StatusOK, map[string]any{
			"available":       false,
			"all_done":        false,
			"total_clips":     totalClips,
			"judged_by_voter": judgedCount,
			"remaining":       remaining,
			"has_real_takes":  len(allReal) > 0,
			"reason":          "The film you have open is the last one.",
		})
		return
	}
	if len(aiPool) == 0 && len(realPool) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"available":       false,
			"all_done":        true,
			"total_clips":     totalClips,
			"judged_by_voter": judgedCount,
			"remaining":       0,
			"has_real_takes":  len(allReal) > 0,
			"reason":          fmt.Sprintf("You've judged all %d available clips! Head to the A/B Arena or Leaderboard — or come back when new runs are submitted.", totalClips),
		})
		return
	}

	pickLeastVoted := func(pool []cand) cand {
		minVotes := math.MaxInt
		for _, c := range pool {
			if vc := globalClipVotes[c.key]; vc < minVotes {
				minVotes = vc
			}
		}
		var best []cand
		for _, c := range pool {
			if globalClipVotes[c.key] == minVotes {
				best = append(best, c)
			}
		}
		return best[mrand.IntN(len(best))]
	}

	var chosen cand
	if len(realPool) > 0 && len(aiPool) > 0 {
		// Calibrated 50/50 split between Real Camera and AI Code
		if mrand.IntN(2) == 0 {
			chosen = pickLeastVoted(realPool)
		} else {
			chosen = pickLeastVoted(aiPool)
		}
	} else if len(aiPool) > 0 {
		chosen = pickLeastVoted(aiPool)
	} else {
		chosen = pickLeastVoted(realPool)
	}

	title := chosen.task
	if tm, ok := taskMeta[chosen.task]; ok && tm.Title != "" {
		title = tm.Title
	}
	cid := randomHex(12)
	light := s.lightTogether(chosen.side) && s.takesHaveLight(realTakes)

	s.mu.Lock()
	cutoff := time.Now().Add(-2 * time.Hour)
	for k, c := range s.challenges {
		if c.CreatedAt.Before(cutoff) {
			delete(s.challenges, k)
		}
	}
	s.challenges[cid] = &realityChallenge{
		ID:           cid,
		Key:          chosen.key,
		Light:        light,
		SuiteVersion: chosen.suite,
		Task:         chosen.task,
		TaskTitle:    title,
		Segment:      chosen.segment,
		DurationS:    chosen.durS,
		Clip:         chosen.side,
		CreatedAt:    time.Now(),
		HandOut:      handOut{voter: mark},
	}
	s.mu.Unlock()

	// Strictly blind payload: zero reveal of is_real, model, harness, or run ID!
	writeJSON(w, http.StatusOK, map[string]any{
		"available":       true,
		"all_done":        false,
		"challenge_id":    cid,
		"suite_version":   chosen.suite,
		"task":            chosen.task,
		"task_title":      title,
		"segment":         chosen.segment,
		"duration_s":      chosen.durS,
		"video_url":       "/api/v1/reality/video/" + cid,
		"light":           light,
		"has_real_takes":  len(allReal) > 0,
		"total_clips":     totalClips,
		"judged_by_voter": judgedCount,
		"remaining":       remaining,
	})
}

func (s *Server) handleRealityVideo(w http.ResponseWriter, r *http.Request) {
	cid := strings.TrimPrefix(r.URL.Path, "/api/v1/reality/video/")
	s.mu.Lock()
	ch, ok := s.challenges[cid]
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "clip not found or expired")
		return
	}
	s.serveBlindVideo(w, r, ch.Clip, ch.Light)
}

func (s *Server) handleRealityVote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	vid, ok := s.resolveVoter(w, r, true)
	if !ok {
		return
	}
	var req struct {
		ChallengeID string  `json:"challenge_id"`
		Guess       string  `json:"guess"`        // "real" | "ai" (optional if realism_tier provided)
		RealismTier int     `json:"realism_tier"` // 1..5 (5 = Fooled Me / Real Camera; 1..4 = AI/CGI levels)
		WatchMs     int64   `json:"watch_ms"`
		GiveawayCue string  `json:"giveaway_cue"`
		GiveawayAtS float64 `json:"giveaway_at_s"`
		Voter       string  `json:"voter"`
	}
	if !decodeVoteBody(w, r, &req) {
		return
	}
	if !voteFieldsWithinLimit(w, map[string]string{
		"challenge_id": req.ChallengeID, "guess": req.Guess, "giveaway_cue": req.GiveawayCue, "voter": req.Voter,
	}) {
		return
	}
	guess := strings.ToLower(strings.TrimSpace(req.Guess))
	tier := req.RealismTier
	if tier != 0 {
		if tier < 1 || tier > 5 {
			writeErr(w, http.StatusBadRequest, "realism_tier must be 1..5")
			return
		}
		if tier == 5 {
			guess = "real"
		} else {
			guess = "ai"
		}
	} else {
		if guess != "real" && guess != "ai" {
			writeErr(w, http.StatusBadRequest, "guess must be 'real' or 'ai' (or provide realism_tier 1..5)")
			return
		}
		if guess == "real" {
			tier = 5
		}
	}

	s.voteMu.Lock()
	defer s.voteMu.Unlock()
	s.mu.Lock()
	ch, ok := s.challenges[req.ChallengeID]
	voted := ok && ch.Voted
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "challenge expired or not found")
		return
	}
	if voted {
		writeErr(w, http.StatusConflict, "challenge already judged")
		return
	}
	liveRun, ok := s.resolveBlindRun(ch.Clip)
	if !ok {
		writeErr(w, http.StatusNotFound, "challenge expired or not found")
		return
	}

	voter := strings.TrimSpace(req.Voter)
	if voter == "" {
		voter = "anon-judge"
	}
	if vid.verified {
		voter = vid.voter
		dup, err := s.verifiedRealityDuplicate(voter, ch)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "could not check earlier votes")
			return
		}
		if dup {
			writeErr(w, http.StatusConflict, "you already judged this clip")
			return
		}
	}
	rv := runstore.RealityVote{
		ID:           randomHex(8),
		SuiteVersion: ch.SuiteVersion,
		Task:         ch.Task,
		Segment:      ch.Segment,
		ClipID:       ch.Clip.ClipID,
		IsReal:       ch.Clip.IsReal,
		Guess:        guess,
		RealismTier:  tier,
		WatchMs:      req.WatchMs,
		GiveawayCue:  strings.TrimSpace(req.GiveawayCue),
		GiveawayAtS:  req.GiveawayAtS,
		Voter:        voter,
		ArenaID:      votingArenaID,
		VoterTier:    vid.tier,
		Light:        ch.Light,
		CreatedAt:    time.Now().UTC(),
	}
	if err := s.opts.Store.AppendRealityVote(rv); err != nil {
		writeStoreErr(w, r, "could not store the vote", err)
		return
	}
	s.mu.Lock()
	ch.Voted = true
	s.mu.Unlock()

	correct := (ch.Clip.IsReal && guess == "real") || (!ch.Clip.IsReal && guess == "ai")
	writeJSON(w, http.StatusOK, map[string]any{
		"recorded":     true,
		"vote_id":      rv.ID,
		"guess":        guess,
		"realism_tier": tier,
		"voter_tier":   vid.tier,
		"is_real":      ch.Clip.IsReal,
		"correct":      correct,
		"clip_id":      publicClipID(ch.Clip.ClipID, liveRun),
		"run":          publicBundle(liveRun),
		"real_take":    ch.Clip.RealTake,
	})
}

const (
	// maxVoteBodyBytes caps a vote POST body; a vote is a handful of short fields.
	maxVoteBodyBytes = 16 << 10
	// maxVoteFieldBytes caps every variable-length string a vote persists or looks up.
	maxVoteFieldBytes = 256
)

// decodeVoteBody decodes a vote POST body of at most maxVoteBodyBytes into v, or writes 413 (too
// large) / 400 (invalid JSON) and returns false. The whole body is read before decoding, so a
// valid object padded past the limit (trailing whitespace included) is still 413, and anything
// but whitespace after the one JSON value is 400.
func decodeVoteBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxVoteBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("vote body exceeds %d bytes", maxVoteBodyBytes))
			return false
		}
		writeErr(w, http.StatusBadRequest, "unreadable request body")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return false
	}
	return true
}

// voteFieldsWithinLimit writes 400 and returns false when any field exceeds maxVoteFieldBytes.
func voteFieldsWithinLimit(w http.ResponseWriter, fields map[string]string) bool {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if len(fields[name]) > maxVoteFieldBytes {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s exceeds %d bytes", name, maxVoteFieldBytes))
			return false
		}
	}
	return true
}

// publicClipID projects an AI clip's run ID to its host-neutral public ID; real takes keep theirs.
func publicClipID(clipID string, run *runstore.RunBundle) string {
	if run != nil && run.Meta.ID == clipID {
		return runstore.PublicRunID(run.Meta)
	}
	return clipID
}

// --- 3-Axis Versioned Leaderboard (/api/v1/leaderboard) ---

type sceneMeta struct {
	ID    string
	Label string
	Tier  string
}

var canonicalV1Scenes = []sceneMeta{
	{ID: "r-rain-window", Label: "R1", Tier: "anchored"},
	{ID: "r-glass-counter", Label: "R2", Tier: "anchored"},
	{ID: "r-wet-lot", Label: "R3", Tier: "anchored"},
	{ID: "dusk-regatta", Label: "C1", Tier: "cinema"},
	{ID: "last-call", Label: "C2", Tier: "cinema"},
}

func activeScenesForFilter(taskFilter, tierFilter string, taskTiers map[string]string) ([]sceneMeta, string) {
	if taskFilter != "" {
		for _, sm := range canonicalV1Scenes {
			if sm.ID == taskFilter {
				return []sceneMeta{sm}, "single_scene"
			}
		}
		lbl := strings.ToUpper(taskFilter)
		if len(lbl) > 4 {
			lbl = lbl[:4]
		}
		return []sceneMeta{{ID: taskFilter, Label: lbl, Tier: taskTiers[taskFilter]}}, "single_scene"
	}
	if tierFilter == "anchored" || tierFilter == "cinema" {
		var out []sceneMeta
		for _, sm := range canonicalV1Scenes {
			if sm.Tier == tierFilter {
				out = append(out, sm)
			}
		}
		return out, "tier_index"
	}
	out := make([]sceneMeta, len(canonicalV1Scenes))
	copy(out, canonicalV1Scenes)
	return out, "suite_index"
}

type SceneScore struct {
	ID                   string   `json:"id"`
	Label                string   `json:"label"`
	Tier                 string   `json:"tier,omitempty"`
	ScoringVersion       string   `json:"scoring_version,omitempty"`
	Completed            bool     `json:"completed"`
	Evaluated            bool     `json:"evaluated,omitempty"`
	Score                int      `json:"score"`
	ScoreHuman           int      `json:"score_human"`
	ScoreCraft           int      `json:"score_craft"`
	ScoreCraftCold       int      `json:"score_craft_cold"`
	ScoreTuring          int      `json:"score_turing"`
	ScoreGate            int      `json:"score_gate"`
	ScorePerf            int      `json:"score_perf"`
	ScoreSpeed           int      `json:"score_speed"`
	ScoreEfficiency      int      `json:"score_efficiency"`
	ScoreOrch            int      `json:"score_orch"`
	ScoreAutomation      int      `json:"score_automation"`
	ScoreLow             *int     `json:"score_low,omitempty"`
	ScoreHigh            *int     `json:"score_high,omitempty"`
	CraftSource          string   `json:"craft_source,omitempty"`
	RTSource             string   `json:"rt_source,omitempty"`
	CostBasis            string   `json:"cost_basis,omitempty"`
	CostSourceRaw        string   `json:"cost_source_raw,omitempty"`
	CostEffectiveUSD     *float64 `json:"cost_effective_usd,omitempty"`
	WallValid            *bool    `json:"wall_valid,omitempty"`
	CostValid            *bool    `json:"cost_valid,omitempty"`
	CostDocumented       *bool    `json:"cost_documented,omitempty"`
	JudgeValid           *bool    `json:"judge_valid,omitempty"`
	MissingStartedAt     bool     `json:"missing_started_at,omitempty"`
	MissingReasons       []string `json:"missing_reasons,omitempty"`
	Passed               bool     `json:"passed"`
	AvgFPS               float64  `json:"avg_fps,omitempty"`
	Realtime             bool     `json:"realtime"`
	WallS                float64  `json:"wall_s,omitempty"`
	CostUSD              float64  `json:"cost_usd,omitempty"`
	EnergyWh             float64  `json:"energy_wh,omitempty"`
	SubagentsSpawned     int      `json:"subagents_spawned,omitempty"`
	MaxParallelSubagents int      `json:"max_parallel_subagents,omitempty"`
	ModularFiles         int      `json:"modular_files,omitempty"`
	EffectiveTokPerSec   float64  `json:"effective_tok_per_s,omitempty"`
	AvgRealismTier       float64  `json:"avg_realism_tier,omitempty"`
	TierVotes            int      `json:"tier_votes,omitempty"`
	RealityVotes         int      `json:"reality_votes,omitempty"`
	FooledCount          int      `json:"fooled_count,omitempty"`
	DistinctVoters       int      `json:"distinct_voters,omitempty"`
	JudgeScore           float64  `json:"judge_score,omitempty"`
	judgeScoreSet        bool
	JudgeModel           string `json:"judge_model,omitempty"`
	JudgePanel           string `json:"judge_panel,omitempty"`
	JudgeStatus          string `json:"judge_status,omitempty"`
	MixedModels          bool   `json:"mixed_models,omitempty"`
	GateVersion          int    `json:"gate_version,omitempty"` // only if it is not the first
	Runs                 int    `json:"runs"`
	RunID                string `json:"run_id,omitempty"`
	ScreenshotURL        string `json:"screenshot_url,omitempty"`
	FailureReason        string `json:"failure_reason,omitempty"`
	Film                 bool   `json:"film,omitempty"` // v2.3 only: see hasFilm
	TileFilmURL          string `json:"tile_film_url,omitempty"`

	Corrections []CorrectionNote `json:"corrections,omitempty"` // v2.3 only
}

// sceneScoreV10 mirrors the frozen Suite 1.0 JSON wire schema byte-for-byte.
type sceneScoreV10 struct {
	ID                   string  `json:"id"`
	Label                string  `json:"label"`
	Tier                 string  `json:"tier,omitempty"`
	Completed            bool    `json:"completed"`
	Evaluated            bool    `json:"evaluated,omitempty"`
	Score                int     `json:"score"`
	ScoreHuman           int     `json:"score_human"`
	ScoreCraft           int     `json:"score_craft"`
	ScoreTuring          int     `json:"score_turing"`
	ScoreGate            int     `json:"score_gate"`
	ScorePerf            int     `json:"score_perf"`
	ScoreSpeed           int     `json:"score_speed,omitempty"`
	ScoreOrch            int     `json:"score_orch,omitempty"`
	Passed               bool    `json:"passed"`
	AvgFPS               float64 `json:"avg_fps,omitempty"`
	Realtime             bool    `json:"realtime"`
	WallS                float64 `json:"wall_s,omitempty"`
	CostUSD              float64 `json:"cost_usd,omitempty"`
	EnergyWh             float64 `json:"energy_wh,omitempty"`
	SubagentsSpawned     int     `json:"subagents_spawned,omitempty"`
	MaxParallelSubagents int     `json:"max_parallel_subagents,omitempty"`
	ModularFiles         int     `json:"modular_files,omitempty"`
	EffectiveTokPerSec   float64 `json:"effective_tok_per_s,omitempty"`
	AvgRealismTier       float64 `json:"avg_realism_tier,omitempty"`
	TierVotes            int     `json:"tier_votes,omitempty"`
	JudgeScore           float64 `json:"judge_score,omitempty"`
	JudgeModel           string  `json:"judge_model,omitempty"`
	Runs                 int     `json:"runs"`
	RunID                string  `json:"run_id,omitempty"`
	ScreenshotURL        string  `json:"screenshot_url,omitempty"`
	FailureReason        string  `json:"failure_reason,omitempty"`
}

// sceneScoreV22 defines the Suite 2.0 RFC v2.2 JSON wire schema with explicit missingness
// (non-omitted bounds, nullable measurements, preserved J=0, and non-null empty arrays).
type sceneScoreV22 struct {
	ID                   string   `json:"id"`
	Label                string   `json:"label"`
	Tier                 string   `json:"tier,omitempty"`
	ScoringVersion       string   `json:"scoring_version"`
	Completed            bool     `json:"completed"`
	Evaluated            bool     `json:"evaluated"`
	Score                int      `json:"score"`
	ScoreHuman           int      `json:"score_human"`
	ScoreCraft           int      `json:"score_craft"`
	ScoreCraftCold       int      `json:"score_craft_cold"`
	ScoreTuring          int      `json:"score_turing"`
	ScoreGate            int      `json:"score_gate"`
	ScorePerf            int      `json:"score_perf"`
	ScoreSpeed           int      `json:"score_speed"`
	ScoreEfficiency      int      `json:"score_efficiency"`
	ScoreOrch            int      `json:"score_orch"`
	ScoreAutomation      int      `json:"score_automation"`
	ScoreLow             int      `json:"score_low"`
	ScoreHigh            int      `json:"score_high"`
	CraftSource          string   `json:"craft_source"`
	RTSource             string   `json:"rt_source,omitempty"`
	CostBasis            string   `json:"cost_basis"`
	CostSourceRaw        string   `json:"cost_source_raw,omitempty"`
	CostEffectiveUSD     *float64 `json:"cost_effective_usd"`
	WallValid            bool     `json:"wall_valid"`
	CostValid            bool     `json:"cost_valid"`
	CostDocumented       bool     `json:"cost_documented"`
	JudgeValid           bool     `json:"judge_valid"`
	MissingStartedAt     bool     `json:"missing_started_at,omitempty"`
	MissingReasons       []string `json:"missing_reasons"`
	Passed               bool     `json:"passed"`
	AvgFPS               *float64 `json:"avg_fps"`
	Realtime             bool     `json:"realtime"`
	WallS                *float64 `json:"wall_s"`
	CostUSD              *float64 `json:"cost_usd"`
	EnergyWh             *float64 `json:"energy_wh"`
	SubagentsSpawned     int      `json:"subagents_spawned,omitempty"`
	MaxParallelSubagents int      `json:"max_parallel_subagents,omitempty"`
	ModularFiles         int      `json:"modular_files,omitempty"`
	EffectiveTokPerSec   float64  `json:"effective_tok_per_s,omitempty"`
	AvgRealismTier       float64  `json:"avg_realism_tier,omitempty"`
	TierVotes            int      `json:"tier_votes,omitempty"`
	RealityVotes         int      `json:"reality_votes"`
	FooledCount          int      `json:"fooled_count"`
	DistinctVoters       int      `json:"distinct_voters"`
	JudgeScore           *float64 `json:"judge_score"`
	JudgeModel           string   `json:"judge_model,omitempty"`
	JudgePanel           string   `json:"judge_panel,omitempty"`
	JudgeStatus          string   `json:"judge_status,omitempty"`
	MixedModels          bool     `json:"mixed_models,omitempty"`
	GateVersion          int      `json:"gate_version,omitempty"`
	Runs                 int      `json:"runs"`
	RunID                string   `json:"run_id,omitempty"`
	ScreenshotURL        string   `json:"screenshot_url,omitempty"`
	FailureReason        string   `json:"failure_reason,omitempty"`
	Film                 bool     `json:"film,omitempty"` // v2.3 only
	TileFilmURL          string   `json:"tile_film_url,omitempty"`

	Corrections []CorrectionNote `json:"corrections,omitempty"` // v2.3 only
}

func (s SceneScore) MarshalJSON() ([]byte, error) {
	if !isSuite2Scoring(s.ScoringVersion) {
		return json.Marshal(sceneScoreV10{
			ID:                   s.ID,
			Label:                s.Label,
			Tier:                 s.Tier,
			Completed:            s.Completed,
			Evaluated:            s.Evaluated,
			Score:                s.Score,
			ScoreHuman:           s.ScoreHuman,
			ScoreCraft:           s.ScoreCraft,
			ScoreTuring:          s.ScoreTuring,
			ScoreGate:            s.ScoreGate,
			ScorePerf:            s.ScorePerf,
			ScoreSpeed:           s.ScoreSpeed,
			ScoreOrch:            s.ScoreOrch,
			Passed:               s.Passed,
			AvgFPS:               s.AvgFPS,
			Realtime:             s.Realtime,
			WallS:                s.WallS,
			CostUSD:              s.CostUSD,
			EnergyWh:             s.EnergyWh,
			SubagentsSpawned:     s.SubagentsSpawned,
			MaxParallelSubagents: s.MaxParallelSubagents,
			ModularFiles:         s.ModularFiles,
			EffectiveTokPerSec:   s.EffectiveTokPerSec,
			AvgRealismTier:       s.AvgRealismTier,
			TierVotes:            s.TierVotes,
			JudgeScore:           s.JudgeScore,
			JudgeModel:           s.JudgeModel,
			Runs:                 s.Runs,
			RunID:                s.RunID,
			ScreenshotURL:        s.ScreenshotURL,
			FailureReason:        s.FailureReason,
		})
	}
	lo, hi := s.Score, s.Score
	if s.ScoreLow != nil {
		lo = *s.ScoreLow
	}
	if s.ScoreHigh != nil {
		hi = *s.ScoreHigh
	}
	wallOK := s.WallValid != nil && *s.WallValid
	costOK := s.CostValid != nil && *s.CostValid
	costDoc := s.CostDocumented != nil && *s.CostDocumented
	judgeOK := s.JudgeValid != nil && *s.JudgeValid
	var avgFPSPtr, wallSPtr, costUSDPtr, energyWhPtr, judgeScorePtr *float64
	if s.AvgFPS > 0 {
		v := s.AvgFPS
		avgFPSPtr = &v
	}
	if s.WallS > 0 {
		v := s.WallS
		wallSPtr = &v
	}
	if s.CostUSD > 0 {
		v := s.CostUSD
		costUSDPtr = &v
	}
	if s.EnergyWh > 0 {
		v := s.EnergyWh
		energyWhPtr = &v
	}
	if s.judgeScoreSet || judgeOK {
		v := s.JudgeScore
		judgeScorePtr = &v
	}
	reasons := s.MissingReasons
	if reasons == nil {
		reasons = []string{}
	}
	return json.Marshal(sceneScoreV22{
		ID:                   s.ID,
		Label:                s.Label,
		Tier:                 s.Tier,
		ScoringVersion:       s.ScoringVersion,
		Completed:            s.Completed,
		Evaluated:            s.Evaluated,
		Score:                s.Score,
		ScoreHuman:           s.ScoreHuman,
		ScoreCraft:           s.ScoreCraft,
		ScoreCraftCold:       s.ScoreCraftCold,
		ScoreTuring:          s.ScoreTuring,
		ScoreGate:            s.ScoreGate,
		ScorePerf:            s.ScorePerf,
		ScoreSpeed:           s.ScoreSpeed,
		ScoreEfficiency:      s.ScoreEfficiency,
		ScoreOrch:            s.ScoreOrch,
		ScoreAutomation:      s.ScoreAutomation,
		ScoreLow:             lo,
		ScoreHigh:            hi,
		CraftSource:          s.CraftSource,
		RTSource:             s.RTSource,
		CostBasis:            s.CostBasis,
		CostSourceRaw:        s.CostSourceRaw,
		CostEffectiveUSD:     s.CostEffectiveUSD,
		WallValid:            wallOK,
		CostValid:            costOK,
		CostDocumented:       costDoc,
		JudgeValid:           judgeOK,
		MissingStartedAt:     s.MissingStartedAt,
		MissingReasons:       reasons,
		Passed:               s.Passed,
		AvgFPS:               avgFPSPtr,
		Realtime:             s.Realtime,
		WallS:                wallSPtr,
		CostUSD:              costUSDPtr,
		EnergyWh:             energyWhPtr,
		SubagentsSpawned:     s.SubagentsSpawned,
		MaxParallelSubagents: s.MaxParallelSubagents,
		ModularFiles:         s.ModularFiles,
		EffectiveTokPerSec:   s.EffectiveTokPerSec,
		AvgRealismTier:       s.AvgRealismTier,
		TierVotes:            s.TierVotes,
		RealityVotes:         s.RealityVotes,
		FooledCount:          s.FooledCount,
		DistinctVoters:       s.DistinctVoters,
		JudgeScore:           judgeScorePtr,
		JudgeModel:           s.JudgeModel,
		JudgePanel:           s.JudgePanel,
		JudgeStatus:          s.JudgeStatus,
		MixedModels:          s.MixedModels,
		GateVersion:          s.GateVersion,
		Corrections:          s.Corrections,
		Film:                 s.Film,
		TileFilmURL:          s.TileFilmURL,
		Runs:                 s.Runs,
		RunID:                s.RunID,
		ScreenshotURL:        s.ScreenshotURL,
		FailureReason:        s.FailureReason,
	})
}

// maxFailureReasonLen caps SceneScore.FailureReason so scene-chip tooltips stay readable.
const maxFailureReasonLen = 140

// Public failure-summary patterns. Evaluator operation failures (serve, build, install,
// tests, Chrome, video capture, rail.json, browser eval, config files, the off-rail camera
// probe) collapse to a fixed operation summary before any free text is examined, so subprocess
// commands and output never reach the public. In the remaining free text only HTTP(S) URLs and
// numeric ratios are shielded behind \x00 placeholders, and a Go path error
// ("stat <path>: <err>") has its path replaced. If any path marker is then left in the
// unshielded text (a "/", "\", "file:", "~/" or drive letter), the reason is not published:
// only the operation-level fallback is, so no fragment of an ambiguous path can ever leak.
var (
	failureServeTimeout   = regexp.MustCompile(`^serve did not reach HTTP 200\s*(?:\(status=(-?\d+))?`)
	failureServeOp        = regexp.MustCompile(`^(?:start serve|pick port|serve failed)\s*(?::|$)`)
	failureServeStatus    = regexp.MustCompile(`^serve returned HTTP (\d+)\s*(?::|$)`)
	failureOpPrefix       = regexp.MustCompile(`^(build|install|tests) failed(?: \((?:exit )?(-?\d+)\))?\s*(?::|$)`)
	failureChromeLaunch   = regexp.MustCompile(`^chrome launch(?: failed)?\s*(?::|$)`)
	failureVideoCapture   = regexp.MustCompile(`^video capture failed\s*(?::|$)`)
	failureBundle         = regexp.MustCompile(`^the files in the bundle could not be checked\b`)
	failureParseRail      = regexp.MustCompile(`^parse rail\.json\s*(?::|$)`)
	failureBrowserEval    = regexp.MustCompile(`^browser eval error\s*(?::|$)`)
	failureCameraProbe    = regexp.MustCompile(`^off-rail setCamera/getCamera probe failed\s*(?::|$)`)
	failureConfigFile     = regexp.MustCompile(`(?i)\b(?:lmark|realism)\.json\b`)
	failureMissingPattern = regexp.MustCompile(`(?i)no such file|cannot find the (?:file|path)|does not exist`)
	failurePagePrefix     = regexp.MustCompile(`^(?:uncaught )?page error\b`)
	failureConsolePrefix  = regexp.MustCompile(`^console error\b`)
	failureCheckPrefix    = regexp.MustCompile(`^(?:counterfactual intervention "\w+" failed|(?:reload stability|effect of the seed|live playback against seek\(t\)) could not be measured|live playback: play\(\) failed)`)

	failureURLPattern = regexp.MustCompile(`\bhttps?://[^\s"'<>\x00]+`)
	failureRatio      = regexp.MustCompile(`\b\d+\s*/\s*\d+\b`)
	failureGoPathErr  = regexp.MustCompile(`\b(open|stat|lstat|read|readdir|chdir|mkdir|remove|rename|create)\s+(?:[A-Za-z]:[\\/]|\\\\|~/|/)[^:\r\n\x00]+:(\s|$)`)
	failureUnsafe     = regexp.MustCompile(`(?i)file:|[/\\]|~/|(?:^|[^A-Za-z0-9_])[A-Za-z]:`)
)

// summarizePublicFailure builds a single-line, path-free failure summary for public scene
// chips. Structured eval fields come first so raw subprocess commands and arguments never
// reach the public; only otherwise is the stored free-text reason sanitized.
func summarizePublicFailure(ev *runstore.EvalReport) string {
	if ev == nil {
		return ""
	}
	switch {
	case ev.BuildExit != 0:
		return fmt.Sprintf("build failed (exit %d)", ev.BuildExit)
	case ev.InstallExit != 0:
		return fmt.Sprintf("install failed (exit %d)", ev.InstallExit)
	case ev.TestExit != 0:
		return fmt.Sprintf("tests failed (exit %d)", ev.TestExit)
	case ev.HTTPStatus != 0 && ev.HTTPStatus != 200:
		return fmt.Sprintf("serve returned HTTP %d", ev.HTTPStatus)
	case len(ev.DepViolations) > 0:
		return "dependency policy violation"
	case len(ev.ImportViolations) > 0:
		return "import policy violation"
	case len(ev.ZeroAssetViolations) > 0:
		return "zero-asset policy violation"
	case len(ev.RuntimeHookHits) > 0:
		return "runtime hook policy violation"
	case len(ev.DisallowedRequests) > 0:
		return "disallowed network request"
	}
	return sanitizeFailureText(ev.FailureReason)
}

// publicOperationFailure maps an evaluator operation failure to its fixed public summary,
// reporting false when reason is not an operation failure.
func publicOperationFailure(reason string) (string, bool) {
	if m := failureServeTimeout.FindStringSubmatch(reason); m != nil {
		if code, err := strconv.Atoi(m[1]); err == nil && code > 0 && code != http.StatusOK {
			return fmt.Sprintf("serve returned HTTP %d", code), true
		}
		return "serve failed", true
	}
	if m := failureServeStatus.FindStringSubmatch(reason); m != nil {
		return "serve returned HTTP " + m[1], true
	}
	if failureServeOp.MatchString(reason) {
		return "serve failed", true
	}
	if m := failureOpPrefix.FindStringSubmatch(reason); m != nil {
		if m[2] != "" {
			return fmt.Sprintf("%s failed (exit %s)", m[1], m[2]), true
		}
		return m[1] + " failed", true
	}
	switch {
	case failureChromeLaunch.MatchString(reason):
		return "chrome launch failed", true
	case failureVideoCapture.MatchString(reason):
		return "video capture failed", true
	case failureBundle.MatchString(reason):
		return "the files in the bundle could not be checked", true
	case failureParseRail.MatchString(reason):
		return "invalid rail.json", true
	case failureBrowserEval.MatchString(reason):
		return "browser eval error", true
	case failureCameraProbe.MatchString(reason):
		return "off-rail setCamera/getCamera probe failed", true
	}
	if failureConfigFile.MatchString(reason) {
		if failureMissingPattern.MatchString(reason) {
			return "missing lmark.json", true
		}
		if strings.HasPrefix(strings.ToLower(reason), "invalid ") {
			return "invalid lmark.json", true
		}
	}
	return "", false
}

// shieldRatios replaces numeric ratios ("30/60", "1 / 2") with \x00R<n>\x00 placeholders,
// skipping digit runs that are path segments (preceded by a path character or followed by a
// separator, as in "/srv/2024/05/x").
func shieldRatios(text string, ratios *[]string) string {
	var b strings.Builder
	last := 0
	for _, loc := range failureRatio.FindAllStringIndex(text, -1) {
		if loc[0] > 0 && strings.IndexByte(`/\.-~`, text[loc[0]-1]) >= 0 {
			continue
		}
		if loc[1] < len(text) && strings.IndexByte(`/\`, text[loc[1]]) >= 0 {
			continue
		}
		b.WriteString(text[last:loc[0]])
		fmt.Fprintf(&b, "\x00R%d\x00", len(*ratios))
		*ratios = append(*ratios, text[loc[0]:loc[1]])
		last = loc[1]
	}
	b.WriteString(text[last:])
	return b.String()
}

// sanitizeFailureText scrubs a free-text eval failure reason for public display, then
// collapses it to one line of at most maxFailureReasonLen runes, ending in "…" when cut.
// Beyond shielded URLs and ratios and Go path errors, any path marker left in the text makes
// it return the operation-level fallback instead of attempting partial path redaction.
func sanitizeFailureText(reason string) string {
	reason = strings.TrimSpace(strings.ReplaceAll(reason, "\x00", ""))
	if summary, ok := publicOperationFailure(reason); ok {
		return summary
	}
	fallback := "evaluation check failed"
	switch {
	case failurePagePrefix.MatchString(reason):
		fallback = "page error"
	case failureConsolePrefix.MatchString(reason):
		fallback = "console error"
	default:
		if m := failureCheckPrefix.FindString(reason); m != "" {
			fallback = m
		}
	}

	var urls, ratios []string
	reason = failureURLPattern.ReplaceAllStringFunc(reason, func(u string) string {
		urls = append(urls, u)
		return fmt.Sprintf("\x00U%d\x00", len(urls)-1)
	})
	reason = shieldRatios(reason, &ratios)
	reason = failureGoPathErr.ReplaceAllString(reason, "${1} <path>:${2}")
	// Strict invariant: the unshielded text must hold no path marker at all.
	if failureUnsafe.MatchString(reason) {
		return fallback
	}
	for i, u := range urls {
		reason = strings.Replace(reason, fmt.Sprintf("\x00U%d\x00", i), u, 1)
	}
	for i, q := range ratios {
		reason = strings.Replace(reason, fmt.Sprintf("\x00R%d\x00", i), q, 1)
	}
	line := strings.Join(strings.Fields(reason), " ")
	runes := []rune(line)
	if len(runes) <= maxFailureReasonLen {
		return line
	}
	return strings.TrimSpace(string(runes[:maxFailureReasonLen-1])) + "…"
}

type LeaderboardRow struct {
	Rank           int    `json:"rank"`
	RankBest       int    `json:"rank_best"`
	RankWorst      int    `json:"rank_worst"`
	Competitive    bool   `json:"competitive,omitempty"`
	IsReality      bool   `json:"is_reality,omitempty"`
	SystemKey      string `json:"system_key"`
	SuiteVersion   string `json:"suite_version,omitempty"`
	Task           string `json:"task"`
	User           string `json:"user"`
	Harness        string `json:"harness"`
	HarnessVersion string `json:"harness_version,omitempty"`
	Model          string `json:"model"`
	Effort         string `json:"effort,omitempty"`
	Provider       string `json:"provider"`
	IsLocal        bool   `json:"is_local,omitempty"`
	verifiedLocal  bool
	HardwareGPU    string `json:"hardware_gpu,omitempty"`

	// Headline Benchmark Score (0 – 10,000 pts)
	// v1.0: Human 6,000 (Craft 3,000 + Turing 3,000) + Gate 2,500 + FPS 1,500
	// v2.2 (audited): Gate 1,600 + Rendering 400 + Visual Craft 6,200 + Human Reality Test 400 + Delivery Speed 600 + Cost Efficiency 800
	ScoringVersion  string `json:"scoring_version,omitempty"`
	Score           int    `json:"score"`
	ScoreHuman      int    `json:"score_human"`
	ScoreCraft      int    `json:"score_craft"`
	ScoreCraftCold  int    `json:"score_craft_cold"`
	ScoreTuring     int    `json:"score_turing"`
	ScoreGate       int    `json:"score_gate"`
	ScorePerf       int    `json:"score_perf"`
	ScoreSpeed      int    `json:"score_speed"`
	ScoreEfficiency int    `json:"score_efficiency"`
	ScoreOrch       int    `json:"score_orch"`
	ScoreAutomation int    `json:"score_automation"`
	ScoreLow        int    `json:"score_low"`
	ScoreHigh       int    `json:"score_high"`
	CraftSource     string `json:"craft_source,omitempty"`

	// Audited RFC v2.2 provenance, coverage, eligibility, batch wall, and outlier badges
	JudgeCount             int      `json:"judge_count"`
	JudgeModels            []string `json:"judge_models,omitempty"`
	JudgeStatus            string   `json:"judge_status,omitempty"`
	JudgePanel             string   `json:"judge_panel,omitempty"`
	*AttemptTally                   // v2.3 only
	MixedModels            bool     `json:"mixed_models,omitempty"`
	GateVersions           []int    `json:"gate_versions,omitempty"` // of its passed scenes; none if all have the first
	wrongGate              bool
	Provisional            bool     `json:"provisional"`
	Eligible               bool     `json:"eligible"`
	ExclusionReasons       []string `json:"exclusion_reasons,omitempty"`
	CostBasis              string   `json:"cost_basis,omitempty"`
	CostSourceRaw          string   `json:"cost_source_raw,omitempty"`
	CostCoverage           string   `json:"cost_coverage,omitempty"`
	WallCoverage           string   `json:"wall_coverage,omitempty"`
	SuiteWallVerified      bool     `json:"suite_wall_verified"`
	ThroughputPerHour      float64  `json:"throughput_per_hour,omitempty"`
	AmortizedS             float64  `json:"amortized_s,omitempty"`
	Overlap                float64  `json:"overlap,omitempty"`
	MaxWallS               float64  `json:"max_wall_s,omitempty"`
	RTSource               string   `json:"rt_source,omitempty"`
	DistinctVoters         int      `json:"distinct_voters"`
	MeanCraftQ             float64  `json:"mean_craft_q,omitempty"`
	meanCraftQRaw          float64
	IsOpenWeights          bool     `json:"is_open_weights,omitempty"`
	ParetoFrontier         bool     `json:"pareto_frontier,omitempty"`
	BadgeScope             string   `json:"badge_scope,omitempty"`
	Badges                 []string `json:"badges,omitempty"`
	SelectedRunIDs         []string `json:"selected_run_ids,omitempty"`
	MissingStartedAt       bool     `json:"missing_started_at,omitempty"`
	TotalAttemptedCostUSD  float64  `json:"total_attempted_cost_usd,omitempty"`
	TotalAttemptedEnergyWh float64  `json:"total_attempted_energy_wh,omitempty"`
	RetryRunsCount         int      `json:"retry_runs_count,omitempty"`

	// Equal-weight suite coverage & per-scene breakdown (R1..C2)
	ScenesCompleted int          `json:"scenes_completed"`
	ScenesPassed    int          `json:"scenes_passed"`
	ScenesTotal     int          `json:"scenes_total"`
	AvgSceneScore   int          `json:"avg_scene_score"`
	SceneScores     []SceneScore `json:"scene_scores,omitempty"`

	// Axis 3: Human Realism Judgment (Visual Craft 1–5 + A/B Elo + Strict Fooled-Me %)
	AvgRealismTier  float64 `json:"avg_realism_tier,omitempty"` // 1.0–5.0 mean human realism ladder score
	TierVotes       int     `json:"tier_votes,omitempty"`
	FooledCount     int     `json:"fooled_count"`
	FoolingTotal    int     `json:"fooling_total"`
	FoolingRate     float64 `json:"fooling_rate"`
	FoolingCILow    float64 `json:"fooling_ci_low"`
	FoolingCIHigh   float64 `json:"fooling_ci_high"`
	RealityVotes    int     `json:"reality_votes"`
	VsRealityRate   float64 `json:"vs_reality_win_rate"`
	VsRealityCILow  float64 `json:"vs_reality_ci_low"`
	VsRealityCIHigh float64 `json:"vs_reality_ci_high"`
	VsRealityVotes  int     `json:"vs_reality_votes"`
	TopGiveawayCue  string  `json:"top_giveaway_cue,omitempty"`

	Rating         float64 `json:"rating"`
	CIHalfWidth    float64 `json:"ci_half_width"`
	ArenaRankBest  int     `json:"arena_rank_best,omitempty"`
	ArenaRankWorst int     `json:"arena_rank_worst,omitempty"`
	ArenaOpponents int     `json:"arena_opponents,omitempty"`
	Votes          int     `json:"votes"`
	Wins           int     `json:"wins"`
	Losses         int     `json:"losses"`
	Ties           int     `json:"ties"`
	BothBad        int     `json:"both_bad"`

	// Axis 1: Conformance & Provenance
	RunsCount          int     `json:"runs_count"`
	PassRate           float64 `json:"pass_rate"`
	ZeroAssetRate      float64 `json:"zero_asset_rate"`
	CounterfactualRate float64 `json:"counterfactual_rate,omitempty"`
	AvgWallS           float64 `json:"avg_wall_s"`
	hasWall            bool
	TotalWallS         float64 `json:"total_wall_s,omitempty"`
	SuiteWallS         float64 `json:"suite_wall_s,omitempty"`
	ParallelSpeedup    float64 `json:"parallel_speedup,omitempty"`

	// Axis 4 (v2.0): Parallel Swarm Orchestration
	AvgSubagents         float64 `json:"avg_subagents,omitempty"`
	MaxParallelSubagents int     `json:"max_parallel_subagents,omitempty"`
	AvgModularFiles      float64 `json:"avg_modular_files,omitempty"`
	EffectiveTokPerSec   float64 `json:"effective_tok_per_s,omitempty"`

	// Efficiency & Economics (Cloud Cost USD + Local Energy Wh/Watts)
	AvgCostUSD             float64  `json:"avg_cost_usd,omitempty"`
	TotalCostUSD           float64  `json:"total_cost_usd,omitempty"`
	CostSource             string   `json:"cost_source,omitempty"`
	HasCost                bool     `json:"has_cost,omitempty"`
	AvgEnergyWh            float64  `json:"avg_energy_wh,omitempty"`
	TotalEnergyWh          float64  `json:"total_energy_wh,omitempty"`
	AvgWatts               float64  `json:"avg_watts,omitempty"`
	ElectricityUSD         float64  `json:"electricity_usd,omitempty"`
	HasEnergy              bool     `json:"has_energy,omitempty"`
	AvgInputTokens         int64    `json:"avg_input_tokens,omitempty"`
	AvgOutputTokens        int64    `json:"avg_output_tokens,omitempty"`
	TotalOutputTokens      int64    `json:"total_output_tokens,omitempty"`
	VisualPer100Wh         float64  `json:"visual_per_100wh,omitempty"`
	VisualPerMTok          float64  `json:"visual_per_mtok,omitempty"`
	SubagentCompletionRate *float64 `json:"subagent_completion_rate,omitempty"`

	// Axis 2: Real-Time Performance (separate badge — never blocks judging)
	AvgFPS           float64 `json:"avg_fps,omitempty"`
	hasFPS           bool
	P95FrameMs       float64 `json:"p95_frame_ms,omitempty"`
	hasP95           bool
	IsRealtime       bool    `json:"is_realtime"`
	AvgJudgeScore    float64 `json:"avg_judge_score,omitempty"`
	avgJudgeScoreSet bool
	JudgeModel       string               `json:"judge_model,omitempty"`
	LatestRunID      string               `json:"latest_run_id"`
	HasVideo         bool                 `json:"has_video"`
	Recipe           *runstore.RecipeInfo `json:"recipe,omitempty"`
}

// leaderboardRowV10 mirrors the frozen Suite 1.0 JSON wire schema byte-for-byte.
type leaderboardRowV10 struct {
	Rank                   int                  `json:"rank"`
	RankBest               int                  `json:"rank_best"`
	RankWorst              int                  `json:"rank_worst"`
	IsReality              bool                 `json:"is_reality,omitempty"`
	SystemKey              string               `json:"system_key"`
	SuiteVersion           string               `json:"suite_version,omitempty"`
	Task                   string               `json:"task"`
	User                   string               `json:"user"`
	Harness                string               `json:"harness"`
	HarnessVersion         string               `json:"harness_version,omitempty"`
	Model                  string               `json:"model"`
	Effort                 string               `json:"effort,omitempty"`
	Provider               string               `json:"provider"`
	IsLocal                bool                 `json:"is_local,omitempty"`
	Score                  int                  `json:"score"`
	ScoreHuman             int                  `json:"score_human"`
	ScoreCraft             int                  `json:"score_craft"`
	ScoreTuring            int                  `json:"score_turing"`
	ScoreGate              int                  `json:"score_gate"`
	ScorePerf              int                  `json:"score_perf"`
	ScoreSpeed             int                  `json:"score_speed,omitempty"`
	ScoreOrch              int                  `json:"score_orch,omitempty"`
	ScenesCompleted        int                  `json:"scenes_completed"`
	ScenesPassed           int                  `json:"scenes_passed"`
	ScenesTotal            int                  `json:"scenes_total"`
	AvgSceneScore          int                  `json:"avg_scene_score"`
	SceneScores            []SceneScore         `json:"scene_scores,omitempty"`
	AvgRealismTier         float64              `json:"avg_realism_tier,omitempty"`
	TierVotes              int                  `json:"tier_votes,omitempty"`
	FooledCount            int                  `json:"fooled_count"`
	FoolingTotal           int                  `json:"fooling_total"`
	FoolingRate            float64              `json:"fooling_rate"`
	FoolingCILow           float64              `json:"fooling_ci_low"`
	FoolingCIHigh          float64              `json:"fooling_ci_high"`
	RealityVotes           int                  `json:"reality_votes"`
	VsRealityRate          float64              `json:"vs_reality_win_rate"`
	VsRealityCILow         float64              `json:"vs_reality_ci_low"`
	VsRealityCIHigh        float64              `json:"vs_reality_ci_high"`
	VsRealityVotes         int                  `json:"vs_reality_votes"`
	TopGiveawayCue         string               `json:"top_giveaway_cue,omitempty"`
	Rating                 float64              `json:"rating"`
	CIHalfWidth            float64              `json:"ci_half_width"`
	Votes                  int                  `json:"votes"`
	Wins                   int                  `json:"wins"`
	Losses                 int                  `json:"losses"`
	Ties                   int                  `json:"ties"`
	BothBad                int                  `json:"both_bad"`
	RunsCount              int                  `json:"runs_count"`
	PassRate               float64              `json:"pass_rate"`
	ZeroAssetRate          float64              `json:"zero_asset_rate"`
	CounterfactualRate     float64              `json:"counterfactual_rate,omitempty"`
	AvgWallS               float64              `json:"avg_wall_s"`
	TotalWallS             float64              `json:"total_wall_s,omitempty"`
	SuiteWallS             float64              `json:"suite_wall_s,omitempty"`
	ParallelSpeedup        float64              `json:"parallel_speedup,omitempty"`
	AvgSubagents           float64              `json:"avg_subagents,omitempty"`
	MaxParallelSubagents   int                  `json:"max_parallel_subagents,omitempty"`
	AvgModularFiles        float64              `json:"avg_modular_files,omitempty"`
	EffectiveTokPerSec     float64              `json:"effective_tok_per_s,omitempty"`
	AvgCostUSD             float64              `json:"avg_cost_usd,omitempty"`
	TotalCostUSD           float64              `json:"total_cost_usd,omitempty"`
	CostSource             string               `json:"cost_source,omitempty"`
	HasCost                bool                 `json:"has_cost,omitempty"`
	AvgEnergyWh            float64              `json:"avg_energy_wh,omitempty"`
	TotalEnergyWh          float64              `json:"total_energy_wh,omitempty"`
	AvgWatts               float64              `json:"avg_watts,omitempty"`
	ElectricityUSD         float64              `json:"electricity_usd,omitempty"`
	HasEnergy              bool                 `json:"has_energy,omitempty"`
	AvgInputTokens         int64                `json:"avg_input_tokens,omitempty"`
	AvgOutputTokens        int64                `json:"avg_output_tokens,omitempty"`
	TotalOutputTokens      int64                `json:"total_output_tokens,omitempty"`
	VisualPer100Wh         float64              `json:"visual_per_100wh,omitempty"`
	VisualPerMTok          float64              `json:"visual_per_mtok,omitempty"`
	SubagentCompletionRate *float64             `json:"subagent_completion_rate,omitempty"`
	AvgFPS                 float64              `json:"avg_fps,omitempty"`
	P95FrameMs             float64              `json:"p95_frame_ms,omitempty"`
	IsRealtime             bool                 `json:"is_realtime"`
	AvgJudgeScore          float64              `json:"avg_judge_score,omitempty"`
	JudgeModel             string               `json:"judge_model,omitempty"`
	LatestRunID            string               `json:"latest_run_id"`
	HasVideo               bool                 `json:"has_video"`
	Recipe                 *runstore.RecipeInfo `json:"recipe,omitempty"`
}

// leaderboardRowV22 defines the Suite 2.0 RFC v2.2 JSON wire schema with explicit missingness,
// non-null empty arrays, and preserved measured J=0.
type leaderboardRowV22 struct {
	Rank                   int                  `json:"rank"`
	RankBest               int                  `json:"rank_best"`
	RankWorst              int                  `json:"rank_worst"`
	Competitive            bool                 `json:"competitive"`
	IsReality              bool                 `json:"is_reality,omitempty"`
	SystemKey              string               `json:"system_key"`
	SuiteVersion           string               `json:"suite_version,omitempty"`
	Task                   string               `json:"task"`
	User                   string               `json:"user"`
	Harness                string               `json:"harness"`
	HarnessVersion         string               `json:"harness_version,omitempty"`
	Model                  string               `json:"model"`
	Effort                 string               `json:"effort,omitempty"`
	Provider               string               `json:"provider"`
	IsLocal                bool                 `json:"is_local,omitempty"`
	HardwareGPU            string               `json:"hardware_gpu,omitempty"`
	ScoringVersion         string               `json:"scoring_version"`
	Score                  int                  `json:"score"`
	ScoreHuman             int                  `json:"score_human"`
	ScoreCraft             int                  `json:"score_craft"`
	ScoreCraftCold         int                  `json:"score_craft_cold"`
	ScoreTuring            int                  `json:"score_turing"`
	ScoreGate              int                  `json:"score_gate"`
	ScorePerf              int                  `json:"score_perf"`
	ScoreSpeed             int                  `json:"score_speed"`
	ScoreEfficiency        int                  `json:"score_efficiency"`
	ScoreOrch              int                  `json:"score_orch"`
	ScoreAutomation        int                  `json:"score_automation"`
	ScoreLow               int                  `json:"score_low"`
	ScoreHigh              int                  `json:"score_high"`
	CraftSource            string               `json:"craft_source"`
	JudgeCount             int                  `json:"judge_count"`
	JudgeModels            []string             `json:"judge_models"`
	JudgeStatus            string               `json:"judge_status"`
	JudgePanel             string               `json:"judge_panel,omitempty"`
	*AttemptTally                               // v2.3 only
	MixedModels            bool                 `json:"mixed_models,omitempty"`
	GateVersions           []int                `json:"gate_versions,omitempty"`
	Provisional            bool                 `json:"provisional"`
	Eligible               bool                 `json:"eligible"`
	ExclusionReasons       []string             `json:"exclusion_reasons"`
	CostBasis              string               `json:"cost_basis"`
	CostSourceRaw          string               `json:"cost_source_raw,omitempty"`
	CostCoverage           string               `json:"cost_coverage"`
	WallCoverage           string               `json:"wall_coverage"`
	SuiteWallVerified      bool                 `json:"suite_wall_verified"`
	ThroughputPerHour      float64              `json:"throughput_per_hour,omitempty"`
	AmortizedS             float64              `json:"amortized_s,omitempty"`
	Overlap                float64              `json:"overlap,omitempty"`
	MaxWallS               float64              `json:"max_wall_s,omitempty"`
	RTSource               string               `json:"rt_source,omitempty"`
	DistinctVoters         int                  `json:"distinct_voters"`
	MeanCraftQ             float64              `json:"mean_craft_q,omitempty"`
	IsOpenWeights          bool                 `json:"is_open_weights,omitempty"`
	ParetoFrontier         bool                 `json:"pareto_frontier,omitempty"`
	BadgeScope             string               `json:"badge_scope,omitempty"`
	Badges                 []string             `json:"badges"`
	SelectedRunIDs         []string             `json:"selected_run_ids"`
	MissingStartedAt       bool                 `json:"missing_started_at,omitempty"`
	TotalAttemptedCostUSD  float64              `json:"total_attempted_cost_usd,omitempty"`
	TotalAttemptedEnergyWh float64              `json:"total_attempted_energy_wh,omitempty"`
	RetryRunsCount         int                  `json:"retry_runs_count,omitempty"`
	ScenesCompleted        int                  `json:"scenes_completed"`
	ScenesPassed           int                  `json:"scenes_passed"`
	ScenesTotal            int                  `json:"scenes_total"`
	AvgSceneScore          int                  `json:"avg_scene_score"`
	SceneScores            []SceneScore         `json:"scene_scores"`
	AvgRealismTier         float64              `json:"avg_realism_tier,omitempty"`
	TierVotes              int                  `json:"tier_votes,omitempty"`
	FooledCount            int                  `json:"fooled_count"`
	FoolingTotal           int                  `json:"fooling_total"`
	FoolingRate            float64              `json:"fooling_rate"`
	FoolingCILow           float64              `json:"fooling_ci_low"`
	FoolingCIHigh          float64              `json:"fooling_ci_high"`
	RealityVotes           int                  `json:"reality_votes"`
	VsRealityRate          float64              `json:"vs_reality_win_rate"`
	VsRealityCILow         float64              `json:"vs_reality_ci_low"`
	VsRealityCIHigh        float64              `json:"vs_reality_ci_high"`
	VsRealityVotes         int                  `json:"vs_reality_votes"`
	TopGiveawayCue         string               `json:"top_giveaway_cue,omitempty"`
	Rating                 float64              `json:"rating"`
	CIHalfWidth            float64              `json:"ci_half_width"`
	ArenaRankBest          int                  `json:"arena_rank_best,omitempty"`
	ArenaRankWorst         int                  `json:"arena_rank_worst,omitempty"`
	ArenaOpponents         int                  `json:"arena_opponents,omitempty"`
	Votes                  int                  `json:"votes"`
	Wins                   int                  `json:"wins"`
	Losses                 int                  `json:"losses"`
	Ties                   int                  `json:"ties"`
	BothBad                int                  `json:"both_bad"`
	RunsCount              int                  `json:"runs_count"`
	PassRate               float64              `json:"pass_rate"`
	ZeroAssetRate          float64              `json:"zero_asset_rate"`
	CounterfactualRate     float64              `json:"counterfactual_rate,omitempty"`
	AvgWallS               *float64             `json:"avg_wall_s"`
	TotalWallS             *float64             `json:"total_wall_s"`
	SuiteWallS             float64              `json:"suite_wall_s,omitempty"`
	ParallelSpeedup        float64              `json:"parallel_speedup,omitempty"`
	AvgSubagents           float64              `json:"avg_subagents,omitempty"`
	MaxParallelSubagents   int                  `json:"max_parallel_subagents,omitempty"`
	AvgModularFiles        float64              `json:"avg_modular_files,omitempty"`
	EffectiveTokPerSec     float64              `json:"effective_tok_per_s,omitempty"`
	AvgCostUSD             *float64             `json:"avg_cost_usd"`
	TotalCostUSD           *float64             `json:"total_cost_usd"`
	CostSource             string               `json:"cost_source,omitempty"`
	HasCost                bool                 `json:"has_cost,omitempty"`
	AvgEnergyWh            *float64             `json:"avg_energy_wh"`
	TotalEnergyWh          *float64             `json:"total_energy_wh"`
	AvgWatts               float64              `json:"avg_watts,omitempty"`
	ElectricityUSD         float64              `json:"electricity_usd,omitempty"`
	HasEnergy              bool                 `json:"has_energy,omitempty"`
	AvgInputTokens         int64                `json:"avg_input_tokens,omitempty"`
	AvgOutputTokens        int64                `json:"avg_output_tokens,omitempty"`
	TotalOutputTokens      int64                `json:"total_output_tokens,omitempty"`
	VisualPer100Wh         float64              `json:"visual_per_100wh,omitempty"`
	VisualPerMTok          float64              `json:"visual_per_mtok,omitempty"`
	SubagentCompletionRate *float64             `json:"subagent_completion_rate,omitempty"`
	AvgFPS                 *float64             `json:"avg_fps"`
	P95FrameMs             *float64             `json:"p95_frame_ms"`
	IsRealtime             bool                 `json:"is_realtime"`
	AvgJudgeScore          *float64             `json:"avg_judge_score"`
	JudgeModel             string               `json:"judge_model,omitempty"`
	LatestRunID            string               `json:"latest_run_id"`
	HasVideo               bool                 `json:"has_video"`
	Recipe                 *runstore.RecipeInfo `json:"recipe,omitempty"`
}

func (r LeaderboardRow) MarshalJSON() ([]byte, error) {
	if !isSuite2Scoring(r.ScoringVersion) {
		return json.Marshal(leaderboardRowV10{
			Rank:                   r.Rank,
			RankBest:               r.RankBest,
			RankWorst:              r.RankWorst,
			IsReality:              r.IsReality,
			SystemKey:              r.SystemKey,
			SuiteVersion:           r.SuiteVersion,
			Task:                   r.Task,
			User:                   r.User,
			Harness:                r.Harness,
			HarnessVersion:         r.HarnessVersion,
			Model:                  r.Model,
			Effort:                 r.Effort,
			Provider:               r.Provider,
			IsLocal:                r.IsLocal,
			Score:                  r.Score,
			ScoreHuman:             r.ScoreHuman,
			ScoreCraft:             r.ScoreCraft,
			ScoreTuring:            r.ScoreTuring,
			ScoreGate:              r.ScoreGate,
			ScorePerf:              r.ScorePerf,
			ScoreSpeed:             r.ScoreSpeed,
			ScoreOrch:              r.ScoreOrch,
			ScenesCompleted:        r.ScenesCompleted,
			ScenesPassed:           r.ScenesPassed,
			ScenesTotal:            r.ScenesTotal,
			AvgSceneScore:          r.AvgSceneScore,
			SceneScores:            r.SceneScores,
			AvgRealismTier:         r.AvgRealismTier,
			TierVotes:              r.TierVotes,
			FooledCount:            r.FooledCount,
			FoolingTotal:           r.FoolingTotal,
			FoolingRate:            r.FoolingRate,
			FoolingCILow:           r.FoolingCILow,
			FoolingCIHigh:          r.FoolingCIHigh,
			RealityVotes:           r.RealityVotes,
			VsRealityRate:          r.VsRealityRate,
			VsRealityCILow:         r.VsRealityCILow,
			VsRealityCIHigh:        r.VsRealityCIHigh,
			VsRealityVotes:         r.VsRealityVotes,
			TopGiveawayCue:         r.TopGiveawayCue,
			Rating:                 r.Rating,
			CIHalfWidth:            r.CIHalfWidth,
			Votes:                  r.Votes,
			Wins:                   r.Wins,
			Losses:                 r.Losses,
			Ties:                   r.Ties,
			BothBad:                r.BothBad,
			RunsCount:              r.RunsCount,
			PassRate:               r.PassRate,
			ZeroAssetRate:          r.ZeroAssetRate,
			CounterfactualRate:     r.CounterfactualRate,
			AvgWallS:               r.AvgWallS,
			TotalWallS:             r.TotalWallS,
			SuiteWallS:             r.SuiteWallS,
			ParallelSpeedup:        r.ParallelSpeedup,
			AvgSubagents:           r.AvgSubagents,
			MaxParallelSubagents:   r.MaxParallelSubagents,
			AvgModularFiles:        r.AvgModularFiles,
			EffectiveTokPerSec:     r.EffectiveTokPerSec,
			AvgCostUSD:             r.AvgCostUSD,
			TotalCostUSD:           r.TotalCostUSD,
			CostSource:             r.CostSource,
			HasCost:                r.HasCost,
			AvgEnergyWh:            r.AvgEnergyWh,
			TotalEnergyWh:          r.TotalEnergyWh,
			AvgWatts:               r.AvgWatts,
			ElectricityUSD:         r.ElectricityUSD,
			HasEnergy:              r.HasEnergy,
			AvgInputTokens:         r.AvgInputTokens,
			AvgOutputTokens:        r.AvgOutputTokens,
			TotalOutputTokens:      r.TotalOutputTokens,
			VisualPer100Wh:         r.VisualPer100Wh,
			VisualPerMTok:          r.VisualPerMTok,
			SubagentCompletionRate: r.SubagentCompletionRate,
			AvgFPS:                 r.AvgFPS,
			P95FrameMs:             r.P95FrameMs,
			IsRealtime:             r.IsRealtime,
			AvgJudgeScore:          r.AvgJudgeScore,
			JudgeModel:             r.JudgeModel,
			LatestRunID:            r.LatestRunID,
			HasVideo:               r.HasVideo,
			Recipe:                 stripV22FieldsForLegacyRecipe(r.Recipe),
		})
	}
	jm := r.JudgeModels
	if jm == nil {
		jm = []string{}
	}
	ex := r.ExclusionReasons
	if ex == nil {
		ex = []string{}
	}
	badges := r.Badges
	if badges == nil {
		badges = []string{}
	}
	selIDs := r.SelectedRunIDs
	if selIDs == nil {
		selIDs = []string{}
	}
	scs := r.SceneScores
	if scs == nil {
		scs = []SceneScore{}
	}
	var avgJudgePtr *float64
	if r.avgJudgeScoreSet || r.JudgeCount > 0 {
		v := r.AvgJudgeScore
		avgJudgePtr = &v
	}
	var avgWallPtr, totalWallPtr, avgCostPtr, totalCostPtr, avgEnergyPtr, totalEnergyPtr, avgFPSPtr, p95Ptr *float64
	if r.hasWall || r.AvgWallS > 0 {
		v := r.AvgWallS
		avgWallPtr = &v
	}
	if r.hasWall || r.TotalWallS > 0 {
		v := r.TotalWallS
		totalWallPtr = &v
	}
	if r.HasCost && r.AvgCostUSD > 0 {
		v := r.AvgCostUSD
		avgCostPtr = &v
	}
	if r.HasCost && r.TotalCostUSD > 0 {
		v := r.TotalCostUSD
		totalCostPtr = &v
	}
	if r.HasEnergy && r.AvgEnergyWh > 0 {
		v := r.AvgEnergyWh
		avgEnergyPtr = &v
	}
	if r.HasEnergy && r.TotalEnergyWh > 0 {
		v := r.TotalEnergyWh
		totalEnergyPtr = &v
	}
	if r.hasFPS || r.AvgFPS > 0 {
		v := r.AvgFPS
		avgFPSPtr = &v
	}
	if r.hasP95 || r.P95FrameMs > 0 {
		v := r.P95FrameMs
		p95Ptr = &v
	}
	return json.Marshal(leaderboardRowV22{
		Rank:                   r.Rank,
		RankBest:               r.RankBest,
		RankWorst:              r.RankWorst,
		Competitive:            r.Competitive,
		IsReality:              r.IsReality,
		SystemKey:              r.SystemKey,
		SuiteVersion:           r.SuiteVersion,
		Task:                   r.Task,
		User:                   r.User,
		Harness:                r.Harness,
		HarnessVersion:         r.HarnessVersion,
		Model:                  r.Model,
		Effort:                 r.Effort,
		Provider:               r.Provider,
		IsLocal:                r.IsLocal,
		HardwareGPU:            r.HardwareGPU,
		ScoringVersion:         r.ScoringVersion,
		Score:                  r.Score,
		ScoreHuman:             r.ScoreHuman,
		ScoreCraft:             r.ScoreCraft,
		ScoreCraftCold:         r.ScoreCraftCold,
		ScoreTuring:            r.ScoreTuring,
		ScoreGate:              r.ScoreGate,
		ScorePerf:              r.ScorePerf,
		ScoreSpeed:             r.ScoreSpeed,
		ScoreEfficiency:        r.ScoreEfficiency,
		ScoreOrch:              r.ScoreOrch,
		ScoreAutomation:        r.ScoreAutomation,
		ScoreLow:               r.ScoreLow,
		ScoreHigh:              r.ScoreHigh,
		CraftSource:            r.CraftSource,
		JudgeCount:             r.JudgeCount,
		JudgeModels:            jm,
		JudgeStatus:            r.JudgeStatus,
		JudgePanel:             r.JudgePanel,
		AttemptTally:           r.AttemptTally,
		MixedModels:            r.MixedModels,
		GateVersions:           r.GateVersions,
		Provisional:            r.Provisional,
		Eligible:               r.Eligible,
		ExclusionReasons:       ex,
		CostBasis:              r.CostBasis,
		CostSourceRaw:          r.CostSourceRaw,
		CostCoverage:           r.CostCoverage,
		WallCoverage:           r.WallCoverage,
		SuiteWallVerified:      r.SuiteWallVerified,
		ThroughputPerHour:      r.ThroughputPerHour,
		AmortizedS:             r.AmortizedS,
		Overlap:                r.Overlap,
		MaxWallS:               r.MaxWallS,
		RTSource:               r.RTSource,
		DistinctVoters:         r.DistinctVoters,
		MeanCraftQ:             r.MeanCraftQ,
		IsOpenWeights:          r.IsOpenWeights,
		ParetoFrontier:         r.ParetoFrontier,
		BadgeScope:             r.BadgeScope,
		Badges:                 badges,
		SelectedRunIDs:         selIDs,
		MissingStartedAt:       r.MissingStartedAt,
		TotalAttemptedCostUSD:  r.TotalAttemptedCostUSD,
		TotalAttemptedEnergyWh: r.TotalAttemptedEnergyWh,
		RetryRunsCount:         r.RetryRunsCount,
		ScenesCompleted:        r.ScenesCompleted,
		ScenesPassed:           r.ScenesPassed,
		ScenesTotal:            r.ScenesTotal,
		AvgSceneScore:          r.AvgSceneScore,
		SceneScores:            scs,
		AvgRealismTier:         r.AvgRealismTier,
		TierVotes:              r.TierVotes,
		FooledCount:            r.FooledCount,
		FoolingTotal:           r.FoolingTotal,
		FoolingRate:            r.FoolingRate,
		FoolingCILow:           r.FoolingCILow,
		FoolingCIHigh:          r.FoolingCIHigh,
		RealityVotes:           r.RealityVotes,
		VsRealityRate:          r.VsRealityRate,
		VsRealityCILow:         r.VsRealityCILow,
		VsRealityCIHigh:        r.VsRealityCIHigh,
		VsRealityVotes:         r.VsRealityVotes,
		TopGiveawayCue:         r.TopGiveawayCue,
		Rating:                 r.Rating,
		CIHalfWidth:            r.CIHalfWidth,
		ArenaRankBest:          r.ArenaRankBest,
		ArenaRankWorst:         r.ArenaRankWorst,
		ArenaOpponents:         r.ArenaOpponents,
		Votes:                  r.Votes,
		Wins:                   r.Wins,
		Losses:                 r.Losses,
		Ties:                   r.Ties,
		BothBad:                r.BothBad,
		RunsCount:              r.RunsCount,
		PassRate:               r.PassRate,
		ZeroAssetRate:          r.ZeroAssetRate,
		CounterfactualRate:     r.CounterfactualRate,
		AvgWallS:               avgWallPtr,
		TotalWallS:             totalWallPtr,
		SuiteWallS:             r.SuiteWallS,
		ParallelSpeedup:        r.ParallelSpeedup,
		AvgSubagents:           r.AvgSubagents,
		MaxParallelSubagents:   r.MaxParallelSubagents,
		AvgModularFiles:        r.AvgModularFiles,
		EffectiveTokPerSec:     r.EffectiveTokPerSec,
		AvgCostUSD:             avgCostPtr,
		TotalCostUSD:           totalCostPtr,
		CostSource:             r.CostSource,
		HasCost:                r.HasCost,
		AvgEnergyWh:            avgEnergyPtr,
		TotalEnergyWh:          totalEnergyPtr,
		AvgWatts:               r.AvgWatts,
		ElectricityUSD:         r.ElectricityUSD,
		HasEnergy:              r.HasEnergy,
		AvgInputTokens:         r.AvgInputTokens,
		AvgOutputTokens:        r.AvgOutputTokens,
		TotalOutputTokens:      r.TotalOutputTokens,
		VisualPer100Wh:         r.VisualPer100Wh,
		VisualPerMTok:          r.VisualPerMTok,
		SubagentCompletionRate: r.SubagentCompletionRate,
		AvgFPS:                 avgFPSPtr,
		P95FrameMs:             p95Ptr,
		IsRealtime:             r.IsRealtime,
		AvgJudgeScore:          avgJudgePtr,
		JudgeModel:             r.JudgeModel,
		LatestRunID:            r.LatestRunID,
		HasVideo:               r.HasVideo,
		Recipe:                 r.Recipe,
	})
}

func parseVoteCutoff(q url.Values) (time.Time, error) {
	raw := strings.TrimSpace(q.Get("vote_cutoff"))
	if raw == "" {
		return time.Now().UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid vote_cutoff %q (want RFC3339 timestamp)", raw)
}

func (s *Server) handleLeaderboard(w http.ResponseWriter, r *http.Request) {
	suiteFilter := strings.TrimSpace(r.URL.Query().Get("suite"))
	voteTier, tierFilter, err := s.parseLeaderboardTiers(r.URL.Query())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	voteCutoff, err := parseVoteCutoff(r.URL.Query())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	voteCutoffStr := voteCutoff.UTC().Format(time.RFC3339Nano)
	taskFilter := strings.TrimSpace(r.URL.Query().Get("task"))
	harnessFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("harness")))
	deployFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("deployment"))) // "" | "cloud" | "local"
	userFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("user")))
	modelFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("model")))
	realtimeOnly := r.URL.Query().Get("realtime") == "1" || r.URL.Query().Get("realtime") == "true"
	completeOnly := r.URL.Query().Get("complete") == "1" || r.URL.Query().Get("complete") == "true"
	bestPerModel := r.URL.Query().Get("best_per_model") == "1" || r.URL.Query().Get("best_per_model") == "true"
	batchOnly := r.URL.Query().Get("batch_only") == "1" || r.URL.Query().Get("batch_only") == "true" ||
		r.URL.Query().Get("verified_batch") == "1" || r.URL.Query().Get("verified_batch") == "true"
	selectionParam := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("selection")))
	exploratory := selectionParam == v22SelectionBestOfHistory ||
		r.URL.Query().Get("exploratory") == "1" || r.URL.Query().Get("exploratory") == "true"
	attemptSelectionMode := v22SelectionEarliestPinned
	if exploratory {
		attemptSelectionMode = v22SelectionBestOfHistory
	}

	scoring, err := s.scoringVersion(r.URL.Query())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	if suiteFilter != "" && suiteFilter != "all" && suiteFilter != tasks.SuiteVersionV2 {
		scoring = scoringVersionV22 // v2.3 is for Suite 2.0 only, and so are its files
	}
	scored, err := s.scoredRuns(r, scoring, taskFilter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error()) // names no path, see scoredRuns
		return
	}
	rawAllRuns, configKey := scored.runs, setupKeyOf(scoring)
	visibleAllRuns := s.filterVisibleRuns(rawAllRuns)
	taskTiers := map[string]string{}
	if tList, err := tasks.List(); err == nil {
		for _, t := range tList {
			if t.Scene != nil {
				taskTiers[t.ID] = t.Scene.Tier
			}
		}
	}

	activeScenes, scoreMode := activeScenesForFilter(taskFilter, tierFilter, taskTiers)
	activeSceneSet := map[string]bool{}
	for _, sm := range activeScenes {
		activeSceneSet[sm.ID] = true
	}

	// Collect all suite versions present among visible runs (always include "1.0")
	suiteSet := map[string]bool{"1.0": true}
	for _, b := range visibleAllRuns {
		if sv := strings.TrimSpace(b.Meta.SuiteVersion); sv != "" {
			suiteSet[sv] = true
		}
	}
	var suites []string
	for sv := range suiteSet {
		suites = append(suites, sv)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(suites)))
	if suiteFilter == "" {
		suiteFilter = "all"
	}

	// Build one shared verified run-specific Reality vote ledger for Suite 2.0 BEFORE UI filters
	// frozen at voteCutoff so detail, task view, and leaderboard share identical deduplicated votes.
	allVotes, err := s.opts.Store.ListVotes(taskFilter)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeErr(w, http.StatusInternalServerError, "could not read the vote ledger")
		return
	}
	allVotes = ratedVotes(allVotes)
	rawAllRealityVotes, err := s.opts.Store.ListRealityVotes("")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeErr(w, http.StatusInternalServerError, "could not read the reality vote ledger")
		return
	}
	var allRealityVotes []runstore.RealityVote
	var v22RealityVotes []runstore.RealityVote
	for _, rv := range rawAllRealityVotes {
		if taskFilter == "" || rv.Task == taskFilter {
			allRealityVotes = append(allRealityVotes, rv)
		}
		if taskFilter == "" || strings.TrimSpace(rv.Task) == taskFilter {
			v22RealityVotes = append(v22RealityVotes, rv)
		}
	}
	v22Ledger := buildV22RealityLedger(rawAllRuns, v22RealityVotes, voteCutoff)

	// Partition runs strictly by suite version and (for Suite 2.0) hardware identity.
	// CRITICAL (HIGH #3): For Suite 2.0, pin earliest attempts across ALL stored runs BEFORE
	// public visibility filtering (ValidRunsOnly), search/route-alias filtering (model/harness/user),
	// and realtimeOnly so hidden failures or search filters NEVER promote a later retry!
	// CRITICAL (HIGH #2): Collect separate unfiltered Arena rosters for BOTH Suite 1.0 and
	// Suite 2.0 so mixed suite=all boards isolate and preserve opponents symmetrically for both
	// versions while keeping standalone Suite 1.0 behavior byte-for-byte unchanged.
	var runs []runstore.RunBundle
	visibleFilteredRunCount := 0
	runToGroup := map[string]string{}
	runToTask := map[string]string{}
	var arenaScopeRunsV2 []runstore.RunBundle
	arenaRunToGroupV2 := map[string]string{}
	arenaRunToTaskV2 := map[string]string{}
	var arenaScopeRunsV1 []runstore.RunBundle
	arenaRunToGroupV1 := map[string]string{}
	arenaRunToTaskV1 := map[string]string{}
	matchesSearchRun := func(b runstore.RunBundle) bool {
		if harnessFilter != "" && strings.ToLower(b.Meta.Harness) != harnessFilter {
			return false
		}
		if userFilter != "" && !strings.Contains(strings.ToLower(b.Meta.User), userFilter) {
			return false
		}
		if modelFilter != "" && !strings.Contains(strings.ToLower(b.Meta.Model), modelFilter) &&
			!strings.Contains(strings.ToLower(b.Meta.PublicModel()), modelFilter) {
			return false
		}
		return true
	}
	for _, b := range rawAllRuns {
		sv := effectiveSuiteVersion(b.Meta.SuiteVersion)
		if suiteFilter != "all" && sv != suiteFilter {
			continue
		}
		if tierFilter != "" && strings.ToLower(taskTiers[b.Meta.Task]) != tierFilter {
			continue
		}
		sk := b.Meta.SystemKey()
		if sv == tasks.SuiteVersionV2 {
			sk = configKey(b.Meta)
		}
		gk := sk + "\x00" + sv
		vis := s.isRunVisible(b)
		if sv == tasks.SuiteVersionV2 {
			if vis && !isPublishedFailure(b.Meta) {
				arenaScopeRunsV2 = append(arenaScopeRunsV2, b)
				arenaRunToGroupV2[b.Meta.ID] = gk
				arenaRunToTaskV2[b.Meta.ID] = b.Meta.Task
				if pubID := runstore.PublicRunID(b.Meta); pubID != "" && pubID != b.Meta.ID {
					arenaRunToGroupV2[pubID] = gk
					arenaRunToTaskV2[pubID] = b.Meta.Task
				}
			}
			// Keep ALL Suite 2.0 runs in the config pool before visibility/search so pinning
			// happens strictly before filters (HIGH #3).
			runs = append(runs, b)
			runToGroup[b.Meta.ID] = gk
			runToTask[b.Meta.ID] = b.Meta.Task
			if vis && matchesSearchRun(b) {
				visibleFilteredRunCount++
			}
			continue
		}
		// Suite 1.0: frozen legacy visibility & filtering, plus unfiltered roster for mixed boards.
		if !vis {
			continue
		}
		arenaScopeRunsV1 = append(arenaScopeRunsV1, b)
		arenaRunToGroupV1[b.Meta.ID] = gk
		arenaRunToTaskV1[b.Meta.ID] = b.Meta.Task
		if pubID := runstore.PublicRunID(b.Meta); pubID != "" && pubID != b.Meta.ID {
			arenaRunToGroupV1[pubID] = gk
			arenaRunToTaskV1[pubID] = b.Meta.Task
		}
		if !matchesSearchRun(b) {
			continue
		}
		if realtimeOnly {
			if b.Eval == nil || b.Eval.Realtime == nil || !*b.Eval.Realtime {
				continue
			}
		}
		runs = append(runs, b)
		visibleFilteredRunCount++
		runToGroup[b.Meta.ID] = gk
		runToTask[b.Meta.ID] = b.Meta.Task
	}

	// Vote tiers: public-passkey counts only votes from verified humans; all adds the unverified
	// (and legacy, tier-less) votes. Both counts are reported whatever tier is selected.
	var votes []runstore.VoteRecord
	verifiedVotes, unverifiedVotes := 0, 0
	for _, v := range allVotes {
		vSuite := strings.TrimSpace(v.SuiteVersion)
		if suiteFilter != "all" && vSuite != "" && vSuite != suiteFilter {
			continue
		}
		if tierFilter != "" && strings.ToLower(taskTiers[strings.TrimSpace(v.Task)]) != tierFilter {
			continue
		}
		verified := runstore.IsVerifiedVoterTier(v.VoterTier)
		if verified {
			verifiedVotes++
		} else {
			unverifiedVotes++
		}
		if voteTier == voteTierPublic && !verified {
			continue
		}
		votes = append(votes, v)
	}

	var realityVotes []runstore.RealityVote
	verifiedRealityVotes, unverifiedRealityVotes := 0, 0
	for _, rv := range allRealityVotes {
		rvSuite := strings.TrimSpace(rv.SuiteVersion)
		if suiteFilter != "all" && rvSuite != "" && rvSuite != suiteFilter {
			continue
		}
		if tierFilter != "" && strings.ToLower(taskTiers[strings.TrimSpace(rv.Task)]) != tierFilter {
			continue
		}
		if (suiteFilter == tasks.SuiteVersionV2 || rvSuite == tasks.SuiteVersionV2) &&
			!voteCutoff.IsZero() && !rv.CreatedAt.IsZero() && rv.CreatedAt.After(voteCutoff) {
			continue
		}
		verified := runstore.IsVerifiedVoterTier(rv.VoterTier)
		if verified {
			verifiedRealityVotes++
		} else {
			unverifiedRealityVotes++
		}
		if voteTier == voteTierPublic && !verified {
			continue
		}
		realityVotes = append(realityVotes, rv)
	}
	rawRealTakes, _ := s.opts.Store.ListRealTakes(taskFilter)
	realTakes := rawRealTakes
	if suiteFilter != "all" {
		filtered := make([]runstore.RealTake, 0, len(rawRealTakes))
		for _, rt := range rawRealTakes {
			if effectiveSuiteVersion(rt.SuiteVersion) == suiteFilter {
				filtered = append(filtered, rt)
			}
		}
		realTakes = filtered
	}

	type sceneAgg struct {
		runs          int
		bestRun       *runstore.RunBundle
		bestTech      int
		bestPassed    bool
		bestFPS       float64
		bestV22       v22SceneResult
		rvTotal       int
		rvGuessedReal int
		tierSum       float64
		tierN         int
		foolTotal     int
		fooledCount   int
		vsRealTotal   int
		vsRealWins    int
		arenaVotes    int
		arenaWins     int
		arenaLosses   int
		arenaTies     int
	}

	type sysAgg struct {
		groupKey       string
		key            string
		suiteVersion   string
		task           string
		meta           runstore.RunMeta
		runs           []runstore.RunBundle
		visibleRuns    int
		matchesSearch  bool
		byScene        map[string]*sceneAgg
		passed         int
		evaled         int
		zeroAssetPass  int
		zeroAssetN     int
		cfPass         int
		cfN            int
		realtimePass   int
		wallSum        float64
		fpsSum         float64
		fpsN           int
		p95Sum         float64
		p95N           int
		judgeSum       float64
		judgeN         int
		judgeModel     string
		costSum        float64
		costN          int
		costSource     string
		energyWhSum    float64
		energyN        int
		wattsSum       float64
		elecUSDSum     float64
		inTokSum       int64
		outTokSum      int64
		tokN           int
		isLocal        bool
		hasVideo       bool
		latestID       string
		rvTotal        int
		rvGuessedReal  int
		tierSum        float64
		tierN          int
		foolTotal      int
		fooledCount    int
		vsRealTotal    int
		vsRealWins     int
		giveawayCounts map[string]int
	}

	getSceneAgg := func(agg *sysAgg, taskID string) *sceneAgg {
		sa, ok := agg.byScene[taskID]
		if !ok {
			sa = &sceneAgg{}
			agg.byScene[taskID] = sa
		}
		return sa
	}

	var allStoreRunsForSharedEnergy []runstore.RunBundle
	loadedFullStoreForSharedEnergy := false
	ensureSharedEnergyPool := func() []runstore.RunBundle {
		if scoring == scoringVersionV23 {
			return scored.all
		}
		if taskFilter == "" {
			return rawAllRuns
		}
		if !loadedFullStoreForSharedEnergy {
			loadedFullStoreForSharedEnergy = true
			if list, lerr := s.opts.Store.List(""); lerr == nil {
				allStoreRunsForSharedEnergy = list
			}
		}
		return allStoreRunsForSharedEnergy
	}
	suiteBatchCache := scored.batches
	suiteEnergyCache := map[string]v22SuiteEnergyResolution{}
	resolveSuiteEnergyForCfg := func(cfgKey, sid string) v22SuiteEnergyResolution {
		sid = strings.TrimSpace(sid)
		if sid == "" {
			return v22SuiteEnergyResolution{}
		}
		cacheKey := cfgKey + "\x00" + sid
		if cached, ok := suiteEnergyCache[cacheKey]; ok {
			return cached
		}
		res := resolveSuiteEnergyV22(s.opts.Store, suiteBatchCache, configKey, cfgKey, sid, ensureSharedEnergyPool())
		suiteEnergyCache[cacheKey] = res
		return res
	}
	reconcileV22SceneResult := func(cfgKey string, run *runstore.RunBundle, res *v22SceneResult) {
		if run == nil || run.Meta.Energy == nil || res.Cost.Basis != "electricity" {
			return
		}
		sid := runSuiteIDV22(run.Meta)
		if sid == "" {
			if run.Meta.Energy.SharedBatch || isFinitePos(run.Meta.Energy.SuiteEnergyWh) {
				applyUnreconciledSharedEnergyV22(res)
			}
			return
		}
		sres := resolveSuiteEnergyForCfg(cfgKey, sid)
		if sres.NeedsRecon && !sres.Reconciled {
			applyUnreconciledSharedEnergyV22(res)
		}
	}

	bySys := map[string]*sysAgg{}
	var v1RosterSystems []string
	v1RosterSeen := map[string]bool{}
	var v1RosterBuilds []rating.Build

	for _, b := range runs {
		sv := effectiveSuiteVersion(b.Meta.SuiteVersion)
		sk := b.Meta.SystemKey()
		if sv == tasks.SuiteVersionV2 {
			sk = configKey(b.Meta)
		}
		gk := sk + "\x00" + sv
		agg, ok := bySys[gk]
		if !ok {
			metaCopy := b.Meta
			metaCopy.SuiteVersion = sv
			agg = &sysAgg{
				groupKey:       gk,
				key:            sk,
				suiteVersion:   sv,
				task:           b.Meta.Task,
				meta:           metaCopy,
				matchesSearch:  harnessFilter == "" && userFilter == "" && modelFilter == "",
				byScene:        map[string]*sceneAgg{},
				latestID:       runstore.PublicRunID(b.Meta),
				giveawayCounts: map[string]int{},
			}
			bySys[gk] = agg
		}
		vis := s.isRunVisible(b)
		if vis {
			agg.visibleRuns++
			if matchesSearchRun(b) {
				agg.matchesSearch = true
			}
		} else if !s.opts.ValidRunsOnly && matchesSearchRun(b) {
			agg.matchesSearch = true
		}
		agg.runs = append(agg.runs, b)
		agg.wallSum += b.Meta.WallSeconds
		if b.Meta.Usage != nil {
			if b.Meta.Usage.IsLocal {
				agg.isLocal = true
			}
			if b.Meta.Usage.CostUSD > 0 {
				agg.costSum += b.Meta.Usage.CostUSD
				agg.costN++
				if agg.costSource == "" || b.Meta.Usage.CostSource == "harness" {
					agg.costSource = b.Meta.Usage.CostSource
				}
			}
			if b.Meta.Usage.InputTokens > 0 || b.Meta.Usage.OutputTokens > 0 {
				agg.inTokSum += b.Meta.Usage.InputTokens + b.Meta.Usage.CachedInputTokens
				agg.outTokSum += b.Meta.Usage.OutputTokens
				agg.tokN++
			}
		}
		if b.Meta.Energy != nil && b.Meta.Energy.EnergyWh > 0 {
			agg.isLocal = true
			agg.energyWhSum += b.Meta.Energy.EnergyWh
			agg.wattsSum += b.Meta.Energy.AvgWatts
			agg.elecUSDSum += b.Meta.Energy.ElectricityUSD
			agg.energyN++
		}
		if b.Meta.EffectiveIsLocal() {
			agg.isLocal = true
		}
		if b.Meta.Recipe != nil {
			if agg.meta.Recipe == nil {
				agg.meta.Recipe = b.Meta.Recipe
			}
			if b.Meta.Recipe.HardwareGPUs != "" {
				agg.isLocal = true
			}
		}
		if b.Eval != nil {
			agg.evaled++
			if b.Eval.Passed && (sv != tasks.SuiteVersionV2 || !b.Eval.StarterUnmodified) {
				agg.passed++
			}
			if b.Eval.ZeroAssetOK != nil {
				agg.zeroAssetN++
				if *b.Eval.ZeroAssetOK {
					agg.zeroAssetPass++
				}
			}
			if b.Eval.CounterfactualOK != nil {
				agg.cfN++
				if *b.Eval.CounterfactualOK {
					agg.cfPass++
				}
			}
			if b.Eval.Realtime != nil && *b.Eval.Realtime {
				agg.realtimePass++
			}
			if b.Eval.AvgFPS > 0 {
				agg.fpsSum += b.Eval.AvgFPS
				agg.fpsN++
			}
			if b.Eval.P95FrameMs > 0 {
				agg.p95Sum += b.Eval.P95FrameMs
				agg.p95N++
			}
			if b.Eval.VideoFile != "" {
				agg.hasVideo = true
			}
		}
		if b.Judge != nil {
			agg.judgeSum += b.Judge.Overall
			agg.judgeN++
			if agg.judgeModel == "" {
				agg.judgeModel = strings.TrimSpace(b.Judge.JudgeModel)
			}
		}

		// Pin/select attempt per (configuration, suite_version, scene):
		// - Suite 2.0 default: earliest non-zero StartedAt then canonical run ID ASC (BEFORE judging/filters!)
		// - Suite 2.0 exploratory (selection=best_of_history): best scored candidate
		// - Suite 1.0: frozen legacy selection
		sa := getSceneAgg(agg, b.Meta.Task)
		sa.runs++
		if sv == tasks.SuiteVersionV2 {
			if exploratory {
				if vis {
					candRes := scoreScene(scoring, &b, v22Ledger.forRun(b.Meta.ID))
					reconcileV22SceneResult(agg.key, &b, &candRes)
					if isBetterSceneRunV22(sa.bestRun, sa.bestV22, b, candRes) {
						bCopy := b
						sa.bestRun = &bCopy
						sa.bestV22 = candRes
						sa.bestPassed = candRes.Passed
						sa.bestTech = candRes.Total
						sa.bestFPS = candRes.AvgFPS
					}
				}
			} else if isEarlierPinnedAttemptV22(sa.bestRun, b) {
				bCopy := b
				sa.bestRun = &bCopy
			}
		} else {
			candPassed, candTech, candFPS := sceneRunSelectionScore(b)
			if isBetterSceneRun(sa.bestRun, sa.bestPassed, sa.bestTech, sa.bestFPS, b, candPassed, candTech, candFPS) {
				bCopy := b
				sa.bestRun = &bCopy
				sa.bestPassed = candPassed
				sa.bestTech = candTech
				sa.bestFPS = candFPS
			}
			if !v1RosterSeen[gk] {
				v1RosterSeen[gk] = true
				v1RosterSystems = append(v1RosterSystems, gk)
			}
			loc := b.Meta.SourceLOC
			v1RosterBuilds = append(v1RosterBuilds, rating.Build{Run: b.Meta.ID, System: gk, LOC: &loc})
		}
	}

	// Score pinned Suite 2.0 attempts AFTER pinning is complete (so judging never alters attempt pinning),
	// and reconcile shared_batch energy allocations against metered suite_energy_wh BEFORE awarding (HIGH #6).
	if !exploratory {
		for _, agg := range bySys {
			if agg.suiteVersion != tasks.SuiteVersionV2 {
				continue
			}
			for _, sa := range agg.byScene {
				if sa.bestRun != nil {
					res := scoreScene(scoring, sa.bestRun, v22Ledger.forRun(sa.bestRun.Meta.ID))
					if !s.isRunVisible(*sa.bestRun) {
						// Hidden pinned attempt in public mode: retain the pin and attempted totals,
						// but never score hidden attempts as passing/eligible or expose their telemetry.
						res.Passed = false
						res.Gate, res.Perf, res.Craft, res.CraftCold, res.CraftHigh = 0, 0, 0, 0, 0
						res.Turing, res.Human, res.Speed, res.Efficiency, res.Orch = 0, 0, 0, 0, 0
						res.Total, res.AutomationTotal, res.TotalLow, res.TotalHigh = 0, 0, 0, 0
						res.AvgFPS = 0
						res.Realtime = false
						res.RTSource = ""
						res.JudgeValid = false
						res.JudgeScore = 0
						res.JudgeModel = ""
						res.Judging = judgeVerdict{}
						res.WallValid = false
						res.WallS = 0
						res.Cost = v22CostResolution{Basis: "missing"}
						res.UnreconciledSharedEnergy = false
						res.TierVotes, res.AvgTier, res.RealityVotes, res.FooledCount, res.DistinctVot = 0, 0, 0, 0, 0
					} else {
						reconcileV22SceneResult(agg.key, sa.bestRun, &res)
					}
					sa.bestV22 = res
					sa.bestPassed = res.Passed
					sa.bestTech = res.Total
					sa.bestFPS = res.AvgFPS
				}
			}
		}
	}

	// Build strictly partitioned Suite 2.0 unfiltered Arena roster (isolated from Suite 1.0!).
	var v2RosterSystems []string
	v2RosterSeen := map[string]bool{}
	var v2RosterBuilds []rating.Build
	v2BuildSeen := map[string]bool{}
	for _, b := range arenaScopeRunsV2 {
		gk := arenaRunToGroupV2[b.Meta.ID]
		if !v2RosterSeen[gk] {
			v2RosterSeen[gk] = true
			v2RosterSystems = append(v2RosterSystems, gk)
		}
		if !v2BuildSeen[b.Meta.ID] {
			v2BuildSeen[b.Meta.ID] = true
			loc := b.Meta.SourceLOC
			v2RosterBuilds = append(v2RosterBuilds, rating.Build{Run: b.Meta.ID, System: gk, LOC: &loc})
		}
		if pubID := runstore.PublicRunID(b.Meta); pubID != "" && pubID != b.Meta.ID && !v2BuildSeen[pubID] {
			v2BuildSeen[pubID] = true
			loc := b.Meta.SourceLOC
			v2RosterBuilds = append(v2RosterBuilds, rating.Build{Run: pubID, System: gk, LOC: &loc})
		}
	}

	// On mixed suite=all boards (where Suite 2.0 runs are also present), build a symmetric
	// unfiltered Arena opponent roster for Suite 1.0 too so ?suite=all&model=old preserves
	// Suite 1.0 Arena votes, while keeping standalone Suite 1.0 behavior byte-for-byte identical (HIGH #2).
	v1FitSystems := v1RosterSystems
	v1FitBuilds := v1RosterBuilds
	v1FitTaskLookup := runToTask
	if suiteFilter == "all" && len(arenaScopeRunsV2) > 0 && len(arenaScopeRunsV1) > 0 {
		var v1UnfSystems []string
		v1UnfSeen := map[string]bool{}
		var v1UnfBuilds []rating.Build
		v1UnfBuildSeen := map[string]bool{}
		for _, b := range arenaScopeRunsV1 {
			gk := arenaRunToGroupV1[b.Meta.ID]
			if !v1UnfSeen[gk] {
				v1UnfSeen[gk] = true
				v1UnfSystems = append(v1UnfSystems, gk)
			}
			if !v1UnfBuildSeen[b.Meta.ID] {
				v1UnfBuildSeen[b.Meta.ID] = true
				loc := b.Meta.SourceLOC
				v1UnfBuilds = append(v1UnfBuilds, rating.Build{Run: b.Meta.ID, System: gk, LOC: &loc})
			}
			if pubID := runstore.PublicRunID(b.Meta); pubID != "" && pubID != b.Meta.ID && !v1UnfBuildSeen[pubID] {
				v1UnfBuildSeen[pubID] = true
				loc := b.Meta.SourceLOC
				v1UnfBuilds = append(v1UnfBuilds, rating.Build{Run: pubID, System: gk, LOC: &loc})
			}
		}
		v1FitSystems = v1UnfSystems
		v1FitBuilds = v1UnfBuilds
		v1FitTaskLookup = arenaRunToTaskV1
	}

	// Tally single-clip Human Eval votes (1–5 Realism Ladder + strict Fooled-Me) for Suite 1.0 & real controls
	realClipVotes := 0
	realClipCalledReal := 0
	for _, rv := range realityVotes {
		isFooled := rv.RealismTier == 5 || (rv.RealismTier == 0 && rv.Guess == "real")
		if rv.IsReal {
			if !voteCutoff.IsZero() && !rv.CreatedAt.IsZero() && rv.CreatedAt.After(voteCutoff) {
				continue
			}
			realClipVotes++
			if isFooled {
				realClipCalledReal++
			}
			continue
		}
		if gk, ok := runToGroup[rv.ClipID]; ok {
			if agg, ok := bySys[gk]; ok && agg.suiteVersion != tasks.SuiteVersionV2 {
				agg.rvTotal++
				agg.foolTotal++
				if isFooled {
					agg.rvGuessedReal++
					agg.fooledCount++
				}
				if rv.RealismTier >= 1 && rv.RealismTier <= 5 {
					agg.tierSum += float64(rv.RealismTier)
					agg.tierN++
				}
				if rv.GiveawayCue != "" {
					agg.giveawayCounts[rv.GiveawayCue]++
				}
				sceneID := rv.Task
				if sceneID == "" {
					sceneID = runToTask[rv.ClipID]
				}
				if sceneID != "" {
					sa := getSceneAgg(agg, sceneID)
					sa.rvTotal++
					sa.foolTotal++
					if isFooled {
						sa.rvGuessedReal++
						sa.fooledCount++
					}
					if rv.RealismTier >= 1 && rv.RealismTier <= 5 {
						sa.tierSum += float64(rv.RealismTier)
						sa.tierN++
					}
				}
			}
		}
	}

	// Compute strictly per-suite-version Bradley-Terry + Elo + direct vs-Reality tallies so
	// Suite 1.0 and Suite 2.0 Arena channels NEVER contaminate each other on suite=all.
	const realitySysKey = "Reality (Camera Footage)"
	type arenaFitResult struct {
		btScores    map[string]rating.Row
		btCounts    map[string]rating.Tally
		eloFallback map[string]float64
		sceneElo    map[string]map[string]float64
		opponents   map[string]map[string]bool
	}
	runArenaFit := func(isV2 bool, systems []string, builds []rating.Build, taskLookup map[string]string) arenaFitResult {
		out := arenaFitResult{
			btScores:    map[string]rating.Row{},
			btCounts:    map[string]rating.Tally{},
			eloFallback: map[string]float64{},
			sceneElo:    map[string]map[string]float64{},
			opponents:   map[string]map[string]bool{},
		}
		if len(systems) == 0 || len(votes) == 0 {
			return out
		}
		aiBuildSys := make(map[string]string, len(builds))
		for _, b := range builds {
			aiBuildSys[b.Run] = b.System
		}
		var suiteVotes []runstore.VoteRecord
		hasReality := false
		for _, v := range votes {
			if isV2 {
				if !voteCutoff.IsZero() && !v.CreatedAt.IsZero() && v.CreatedAt.After(voteCutoff) {
					continue
				}
				if v.SuiteVersion != "" && v.SuiteVersion != tasks.SuiteVersionV2 {
					continue
				}
			} else {
				if v.SuiteVersion == tasks.SuiteVersionV2 {
					continue
				}
			}
			_, okA := aiBuildSys[v.RunA]
			_, okB := aiBuildSys[v.RunB]
			if !okA && !v.IsRealA {
				continue
			}
			if !okB && !v.IsRealB {
				continue
			}
			if v.IsRealA && v.IsRealB {
				continue
			}
			if v.IsRealA || v.IsRealB {
				hasReality = true
			}
			suiteVotes = append(suiteVotes, v)
		}
		if len(suiteVotes) == 0 {
			return out
		}
		fitSystems := append([]string(nil), systems...)
		fitBuilds := append([]rating.Build(nil), builds...)
		if hasReality {
			fitSystems = append(fitSystems, realitySysKey)
			for _, rt := range realTakes {
				rtIsV2 := effectiveSuiteVersion(rt.SuiteVersion) == tasks.SuiteVersionV2
				if rtIsV2 != isV2 {
					continue
				}
				fitBuilds = append(fitBuilds, rating.Build{Run: "real:" + rt.ID, System: realitySysKey})
			}
		}
		if len(fitSystems) < 2 {
			return out
		}
		roster := rating.Roster{Systems: fitSystems, Builds: fitBuilds}
		buildSys := make(map[string]string, len(fitBuilds))
		for _, b := range fitBuilds {
			buildSys[b.Run] = b.System
		}
		for _, sk := range fitSystems {
			out.eloFallback[sk] = 1000.0
		}
		var ballots []rating.Ballot
		verifiedBallots := map[[3]string]bool{}
		for _, v := range suiteVotes {
			sceneID := v.Task
			if sceneID == "" {
				if t := taskLookup[v.RunA]; t != "" {
					sceneID = t
				} else {
					sceneID = taskLookup[v.RunB]
				}
			}

			// Direct AI vs Reality tallies
			if v.IsRealA != v.IsRealB && v.Outcome != "both_bad" {
				if v.IsRealA {
					if gk, ok := aiBuildSys[v.RunB]; ok {
						if agg := bySys[gk]; agg != nil {
							agg.vsRealTotal++
							if v.Outcome == "B" {
								agg.vsRealWins++
							}
							if sceneID != "" {
								sa := getSceneAgg(agg, sceneID)
								sa.vsRealTotal++
								if v.Outcome == "B" {
									sa.vsRealWins++
								}
							}
						}
					}
				} else {
					if gk, ok := aiBuildSys[v.RunA]; ok {
						if agg := bySys[gk]; agg != nil {
							agg.vsRealTotal++
							if v.Outcome == "A" {
								agg.vsRealWins++
							}
							if sceneID != "" {
								sa := getSceneAgg(agg, sceneID)
								sa.vsRealTotal++
								if v.Outcome == "A" {
									sa.vsRealWins++
								}
							}
						}
					}
				}
			}

			saSys, oka := buildSys[v.RunA]
			sbSys, okb := buildSys[v.RunB]
			if !oka || !okb || saSys == sbSys {
				continue
			}
			if out.opponents[saSys] == nil {
				out.opponents[saSys] = map[string]bool{}
			}
			if out.opponents[sbSys] == nil {
				out.opponents[sbSys] = map[string]bool{}
			}
			out.opponents[saSys][sbSys] = true
			out.opponents[sbSys][saSys] = true

			ballotVoter := ""
			if runstore.IsVerifiedVoterTier(v.VoterTier) && v.Voter != "" {
				lo, hi := v.RunA, v.RunB
				if lo > hi {
					lo, hi = hi, lo
				}
				if key := [3]string{lo, hi, v.Voter}; !verifiedBallots[key] {
					verifiedBallots[key] = true
					ballotVoter = v.Voter
				}
			} else {
				voterKey := v.Voter
				if voterKey == "" {
					voterKey = "anon"
				}
				ballotVoter = voterKey + "#" + v.ID
			}
			if ballotVoter != "" {
				ballots = append(ballots, rating.Ballot{
					A:       v.RunA,
					B:       v.RunB,
					Voter:   ballotVoter,
					Outcome: rating.Outcome(v.Outcome),
				})
			}
			if sceneID != "" {
				if agg := bySys[saSys]; agg != nil {
					sa := getSceneAgg(agg, sceneID)
					sa.arenaVotes++
					switch v.Outcome {
					case "A":
						sa.arenaWins++
					case "B":
						sa.arenaLosses++
					case "tie":
						sa.arenaTies++
					}
					if !isV2 && !v.IsRealA {
						agg.foolTotal++
						sa.foolTotal++
						if v.FooledA {
							agg.fooledCount++
							sa.fooledCount++
						}
					}
				}
				if agg := bySys[sbSys]; agg != nil {
					sa := getSceneAgg(agg, sceneID)
					sa.arenaVotes++
					switch v.Outcome {
					case "B":
						sa.arenaWins++
					case "A":
						sa.arenaLosses++
					case "tie":
						sa.arenaTies++
					}
					if !isV2 && !v.IsRealB {
						agg.foolTotal++
						sa.foolTotal++
						if v.FooledB {
							agg.fooledCount++
							sa.fooledCount++
						}
					}
				}
			} else if !isV2 {
				if !v.IsRealA {
					if agg := bySys[saSys]; agg != nil {
						agg.foolTotal++
						if v.FooledA {
							agg.fooledCount++
						}
					}
				}
				if !v.IsRealB {
					if agg := bySys[sbSys]; agg != nil {
						agg.foolTotal++
						if v.FooledB {
							agg.fooledCount++
						}
					}
				}
			}
			if v.Outcome != "both_bad" {
				ra, rb := out.eloFallback[saSys], out.eloFallback[sbSys]
				ea := 1.0 / (1.0 + math.Pow(10, (rb-ra)/400.0))
				saScore := 0.5
				if v.Outcome == "A" {
					saScore = 1.0
				} else if v.Outcome == "B" {
					saScore = 0.0
				}
				const k = 32.0
				out.eloFallback[saSys] = ra + k*(saScore-ea)
				out.eloFallback[sbSys] = rb + k*((1.0-saScore)-(1.0-ea))

				if sceneID != "" {
					m, ok := out.sceneElo[sceneID]
					if !ok {
						m = map[string]float64{}
						out.sceneElo[sceneID] = m
					}
					sra, okA := m[saSys]
					if !okA {
						sra = 1000.0
					}
					srb, okB := m[sbSys]
					if !okB {
						srb = 1000.0
					}
					sea := 1.0 / (1.0 + math.Pow(10, (srb-sra)/400.0))
					m[saSys] = sra + k*(saScore-sea)
					m[sbSys] = srb + k*((1.0-saScore)-(1.0-sea))
				}
			}
		}
		if len(ballots) > 0 {
			if rec, err := rating.Aggregate(roster, ballots); err == nil {
				if res, err := rating.Evaluate(roster, rec, rating.CutPolicy{Tier: rating.Validated}); err == nil {
					for _, row := range res.Systems.Rows {
						out.btScores[row.ID] = row
					}
					out.btCounts = res.Systems.Counts
				}
			}
		}
		return out
	}

	arenaV2 := runArenaFit(true, v2RosterSystems, v2RosterBuilds, arenaRunToTaskV2)
	arenaV1 := runArenaFit(false, v1FitSystems, v1FitBuilds, v1FitTaskLookup)

	rows := make([]LeaderboardRow, 0, len(bySys)+1)
	hasV2Rows, hasV1Rows := false, false
	for _, agg := range bySys {
		isV2Row := agg.suiteVersion == tasks.SuiteVersionV2
		if isV2Row {
			if !agg.matchesSearch {
				continue
			}
			if s.opts.ValidRunsOnly && agg.visibleRuns == 0 {
				continue
			}
		}

		// For Suite 2.0, derive locality, open-weights license, recipe, hardware, and visible
		// evidence strictly across ALL selected runs (HIGH #3, #6, #7)!
		var selectedMetaRecipe *runstore.RecipeInfo
		selectedHardwareGPU := ""
		selectedLatestRunID := ""
		v2AllSelectedVerifiedLocal := false
		v2AllSelectedSanitizeLocal := false
		v2AllSelectedOpenWeights := false
		v2HasVisibleVideo := false
		if isV2Row {
			pinnedCount := 0
			verifiedLocalCount := 0
			sanitizeLocalCount := 0
			openWeightsCount := 0
			collectSelected := func(b *runstore.RunBundle) {
				pinnedCount++
				if isVerifiedLocalInference(b.Meta) {
					verifiedLocalCount++
					sanitizeLocalCount++
				} else if hasExplicitLocalRoutePrefix(b.Meta) {
					sanitizeLocalCount++
				}
				if isVerifiedOpenWeightsRun(b.Meta) {
					openWeightsCount++
				}
				if s.isRunVisible(*b) {
					if selectedLatestRunID == "" {
						selectedLatestRunID = runstore.PublicRunID(b.Meta)
					}
					if selectedMetaRecipe == nil && b.Meta.Recipe != nil {
						selectedMetaRecipe = b.Meta.Recipe
					}
					if selectedHardwareGPU == "" {
						selectedHardwareGPU = v22DisplayHardwareGPU(b.Meta)
					}
					if b.Eval != nil && b.Eval.VideoFile != "" {
						v2HasVisibleVideo = true
					}
				}
			}
			for _, sm := range activeScenes {
				if sa := agg.byScene[sm.ID]; sa != nil && sa.bestRun != nil {
					collectSelected(sa.bestRun)
				}
			}
			// Fallback to any pinned scene (e.g. custom-only row) in stable task order
			if pinnedCount == 0 {
				var tids []string
				for tid := range agg.byScene {
					tids = append(tids, tid)
				}
				sort.Strings(tids)
				for _, tid := range tids {
					if sa := agg.byScene[tid]; sa != nil && sa.bestRun != nil {
						collectSelected(sa.bestRun)
					}
				}
			}
			v2AllSelectedVerifiedLocal = pinnedCount > 0 && verifiedLocalCount == pinnedCount
			v2AllSelectedSanitizeLocal = pinnedCount > 0 && sanitizeLocalCount == pinnedCount
			v2AllSelectedOpenWeights = pinnedCount > 0 && openWeightsCount == pinnedCount
		}

		rowIsLocal := agg.isLocal
		rowRecipe := agg.meta.Recipe
		rowLatestID := agg.latestID
		rowHasVideo := agg.hasVideo
		if isV2Row {
			rowIsLocal = v2AllSelectedVerifiedLocal
			rowRecipe = selectedMetaRecipe
			rowLatestID = selectedLatestRunID
			rowHasVideo = v2HasVisibleVideo
		}
		if deployFilter == "local" && !rowIsLocal {
			continue
		}
		if deployFilter == "cloud" && rowIsLocal {
			continue
		}
		if isV2Row {
			hasV2Rows = true
		} else {
			hasV1Rows = true
		}
		pubModel := agg.meta.PublicModel()
		r := LeaderboardRow{
			SystemKey:      agg.key,
			SuiteVersion:   agg.suiteVersion,
			Task:           agg.task,
			User:           agg.meta.User,
			Harness:        agg.meta.Harness,
			HarnessVersion: agg.meta.HarnessVersion,
			Model:          pubModel,
			Effort:         agg.meta.Effort,
			Provider:       inferProvider(agg.meta.Harness, pubModel, rowIsLocal),
			IsLocal:        rowIsLocal,
			Rating:         1000,
			RunsCount:      len(agg.runs),
			AvgWallS:       math.Round((agg.wallSum/float64(len(agg.runs)))*10) / 10,
			IsRealtime:     agg.realtimePass > 0,
			LatestRunID:    rowLatestID,
			HasVideo:       rowHasVideo,
			Recipe:         runstore.SanitizeRecipeForPublic(rowRecipe, rowIsLocal || (isV2Row && v2AllSelectedSanitizeLocal) || (!isV2Row && agg.isLocal)),
			RealityVotes:   agg.rvTotal,
			TierVotes:      agg.tierN,
			FooledCount:    agg.fooledCount,
			FoolingTotal:   agg.foolTotal,
			VsRealityVotes: agg.vsRealTotal,
			ScenesTotal:    len(activeScenes),
		}
		if isV2Row {
			r.ScoringVersion = scoringVersionV22 // relabelled with the requested version at the end
			if scoring == scoringVersionV23 {
				r.JudgePanel = currentSeason.Panel.ID
				r.AttemptTally = scored.tallyOf(agg.key, func(task string) bool {
					return tierFilter == "" || strings.ToLower(taskTiers[task]) == tierFilter
				})
			}
			r.verifiedLocal = v2AllSelectedVerifiedLocal
			r.HardwareGPU = selectedHardwareGPU
			r.IsOpenWeights = v2AllSelectedOpenWeights
		}
		if agg.evaled > 0 {
			r.PassRate = math.Round((float64(agg.passed)/float64(agg.evaled))*1000) / 10
		}
		if agg.zeroAssetN > 0 {
			r.ZeroAssetRate = math.Round((float64(agg.zeroAssetPass)/float64(agg.zeroAssetN))*1000) / 10
		}
		if agg.cfN > 0 {
			r.CounterfactualRate = math.Round((float64(agg.cfPass)/float64(agg.cfN))*1000) / 10
		}
		if !isV2Row {
			if agg.fpsN > 0 {
				r.AvgFPS = math.Round((agg.fpsSum/float64(agg.fpsN))*10) / 10
				r.hasFPS = true
			}
			if agg.p95N > 0 {
				r.P95FrameMs = math.Round((agg.p95Sum/float64(agg.p95N))*10) / 10
				r.hasP95 = true
			}
			if agg.judgeN > 0 {
				r.AvgJudgeScore = math.Round((agg.judgeSum/float64(agg.judgeN))*10) / 10
				r.JudgeModel = agg.judgeModel
			}
			if agg.tierN > 0 {
				r.AvgRealismTier = math.Round((agg.tierSum/float64(agg.tierN))*100) / 100
			}
			if agg.costN > 0 {
				r.HasCost = true
				r.AvgCostUSD = math.Round((agg.costSum/float64(agg.costN))*10000) / 10000
				r.CostSource = agg.costSource
			}
			if agg.energyN > 0 {
				r.HasEnergy = true
				r.AvgEnergyWh = math.Round((agg.energyWhSum/float64(agg.energyN))*100) / 100
				r.AvgWatts = math.Round((agg.wattsSum/float64(agg.energyN))*10) / 10
				// Suite 1.0 frozen precision (5 decimals, e.g. 0.00087)
				r.ElectricityUSD = math.Round((agg.elecUSDSum/float64(agg.energyN))*100000) / 100000
			}
		}
		if agg.tokN > 0 {
			r.AvgInputTokens = agg.inTokSum / int64(agg.tokN)
			r.AvgOutputTokens = agg.outTokSum / int64(agg.tokN)
		}
		if !isV2Row && agg.foolTotal > 0 {
			p, lo, hi := wilson95(agg.fooledCount, agg.foolTotal)
			r.FoolingRate = roundPct(p)
			r.FoolingCILow = roundPct(lo)
			r.FoolingCIHigh = roundPct(hi)
			r.TopGiveawayCue = topKey(agg.giveawayCounts)
		}
		if agg.vsRealTotal > 0 {
			p, lo, hi := wilson95(agg.vsRealWins, agg.vsRealTotal)
			r.VsRealityRate = roundPct(p)
			r.VsRealityCILow = roundPct(lo)
			r.VsRealityCIHigh = roundPct(hi)
		}

		// Attach strictly suite-partitioned Arena ratings; for Suite 2.0 keep Arena rank intervals
		// separate from score tie bounds (HIGH #8)!
		fit := arenaV1
		if isV2Row {
			fit = arenaV2
		}
		if t, ok := fit.btCounts[agg.groupKey]; ok {
			r.Wins = t.Wins
			r.Losses = t.Losses
			r.Ties = t.Ties
			r.BothBad = t.BothBad
			r.Votes = t.Total()
		}
		if opp, ok := fit.opponents[agg.groupKey]; ok {
			r.ArenaOpponents = len(opp)
		}
		if br, ok := fit.btScores[agg.groupKey]; ok {
			r.Rating = math.Round(br.Value*10) / 10
			r.CIHalfWidth = math.Round(((br.Upper-br.Lower)/2.0)*10) / 10
			if isV2Row {
				r.ArenaRankBest = br.Rank.Best
				r.ArenaRankWorst = br.Rank.Worst
			} else {
				r.RankBest = br.Rank.Best
				r.RankWorst = br.Rank.Worst
			}
		} else if er, ok := fit.eloFallback[agg.groupKey]; ok && r.Votes > 0 {
			r.Rating = math.Round(er*10) / 10
		}

		// Compute per-scene deduplicated breakdown (R1..C2) & equal-weight Suite Index
		sceneScores := make([]SceneScore, 0, len(activeScenes))
		var sumHuman, sumCraft, sumCraftCold, sumCraftHigh, sumTuring, sumGate, sumPerf, sumSpeed, sumEfficiency, sumOrch, sumAutomation, sumCompletedTotal int
		var bestWallSum, bestWallMax, bestCostSum, bestEnergySum, bestJudgeSum float64
		var bestFPSSum, bestP95Sum, bestWattsSum, bestElecUSDSum float64
		var bestWallN, bestCostN, bestEnergyN, bestJudgeN, selectedBestN, bestOutTokN int
		var bestFPSN, bestP95N, bestWattsN, bestElecUSDN int
		var bestOutTokSum int64
		var subSuccSum, subFailSum int
		var invalidSubCounts bool
		var bestJudgeModel string
		var subSum, modSum, tokSSum, maxSuiteWallS float64
		var subN, modN, tokSN, maxParSub int
		completedCount := 0
		passedCount := 0
		pendingEvalCount := 0
		lastCompletedTask := ""
		// Suite 2.0 provenance & coverage trackers
		selectedByTask := map[string]*runstore.RunBundle{}
		selectedRunIDs := make([]string, 0, len(activeScenes))
		craftSourceSet := map[string]bool{}
		judgeModelSet := map[string]bool{}
		judgingPartial, judgingError := false, false
		rtSourceSet := map[string]bool{}
		costBasisCounts := map[string]int{}
		costSourceRawSet := map[string]bool{}
		seenSharedEnergySuites := map[string]bool{}
		v22WallValidPassed := 0
		v22CostValidPassed := 0
		v22CostDocumentedPassed := 0
		v22JudgeValidPassed := 0
		v22RTPassed := 0
		v22CraftQSum := 0.0
		v22Voters := map[string]bool{}
		v22GiveawayCounts := map[string]int{}
		v22TierVotes, v22RealityVotes, v22FooledCount := 0, 0, 0
		v22TierSum := 0.0
		v22HasCustomOnly := false
		v22MissingStartedAt := false

		recordBestPareto := func(b *runstore.RunBundle) {
			if b == nil {
				return
			}
			selectedBestN++
			if b.Meta.Usage != nil && b.Meta.Usage.OutputTokens > 0 {
				bestOutTokSum += b.Meta.Usage.OutputTokens
				bestOutTokN++
			}
			if orch := b.Meta.Orchestration; orch != nil {
				if orch.SubagentsSucceeded < 0 || orch.SubagentsFailed < 0 {
					invalidSubCounts = true
				} else {
					subSuccSum += orch.SubagentsSucceeded
					subFailSum += orch.SubagentsFailed
				}
			}
		}

		for _, sm := range activeScenes {
			ss := SceneScore{
				ID:    sm.ID,
				Label: sm.Label,
				Tier:  sm.Tier,
			}
			if isV2Row {
				ss.ScoringVersion = scoringVersionV22
			}
			if sa := agg.byScene[sm.ID]; sa != nil && sa.runs > 0 {
				ss.Completed = true
				ss.Runs = sa.runs
				completedCount++
				lastCompletedTask = sm.ID
				pinVisible := false
				if sa.bestRun != nil {
					selectedByTask[sm.ID] = sa.bestRun
					pinVisible = s.isRunVisible(*sa.bestRun)
					if pinVisible {
						ss.RunID = runstore.PublicRunID(sa.bestRun.Meta)
						selectedRunIDs = append(selectedRunIDs, ss.RunID)
						ss.ScreenshotURL = s.pickRunScreenshotURL(*sa.bestRun, ss.RunID)
						if scoring == scoringVersionV23 { // the answers of older versions stay as they were published
							ss.TileFilmURL = s.tileFilmURL(*sa.bestRun, ss.RunID)
							ss.Film = s.hasFilm(sa.bestRun)
						}
					}
					ss.Evaluated = sa.bestRun.Eval != nil
					if !ss.Evaluated {
						pendingEvalCount++
					}
					if !isV2Row || pinVisible {
						recordBestPareto(sa.bestRun)
						if sa.bestRun.Eval != nil {
							if isFinitePos(sa.bestRun.Eval.AvgFPS) {
								bestFPSSum += sa.bestRun.Eval.AvgFPS
								bestFPSN++
							}
							if isFinitePos(sa.bestRun.Eval.P95FrameMs) {
								bestP95Sum += sa.bestRun.Eval.P95FrameMs
								bestP95N++
							}
						}
						if isFinitePos(sa.bestRun.Meta.WallSeconds) {
							ss.WallS = sa.bestRun.Meta.WallSeconds
							bestWallSum += ss.WallS
							bestWallN++
							if ss.WallS > bestWallMax {
								bestWallMax = ss.WallS
							}
						}
						if sa.bestRun.Meta.Energy != nil {
							en := sa.bestRun.Meta.Energy
							if isFinitePos(en.AvgWatts) {
								bestWattsSum += en.AvgWatts
								bestWattsN++
							}
							if isFinitePos(en.ElectricityUSD) {
								bestElecUSDSum += en.ElectricityUSD
								bestElecUSDN++
							}
							sid := runSuiteIDV22(sa.bestRun.Meta)
							var sres v22SuiteEnergyResolution
							if isV2Row && sid != "" {
								sres = resolveSuiteEnergyForCfg(agg.key, sid)
							}
							if isV2Row && sid != "" && sres.NeedsRecon && sres.HasMeter {
								if !seenSharedEnergySuites[sid] {
									seenSharedEnergySuites[sid] = true
									bestEnergySum += sres.MeteredWh
								}
								if isFinitePos(en.EnergyWh) {
									ss.EnergyWh = en.EnergyWh
								}
								bestEnergyN++
							} else if isFinitePos(en.EnergyWh) {
								ss.EnergyWh = en.EnergyWh
								bestEnergySum += ss.EnergyWh
								bestEnergyN++
							}
						}
						if orch := sa.bestRun.Meta.Orchestration; orch != nil {
							ss.SubagentsSpawned = orch.SubagentsSpawned
							ss.MaxParallelSubagents = orch.MaxParallelSubagents
							ss.ModularFiles = orch.ModularFilesCreated
							ss.EffectiveTokPerSec = orch.EffectiveTokPerSec
							if orch.SubagentsSpawned > 0 || isV2Row {
								subSum += float64(orch.SubagentsSpawned)
								subN++
							}
							if orch.MaxParallelSubagents > maxParSub {
								maxParSub = orch.MaxParallelSubagents
							}
							if orch.ModularFilesCreated > 0 || isV2Row {
								modSum += float64(orch.ModularFilesCreated)
								modN++
							}
							if orch.EffectiveTokPerSec > 0 {
								tokSSum += orch.EffectiveTokPerSec
								tokSN++
							}
							if orch.SuiteWallSeconds > maxSuiteWallS {
								maxSuiteWallS = orch.SuiteWallSeconds
							}
						}
					}
				}

				if isV2Row {
					// Audited RFC v2.2 scoring path (uses exact run-specific deduplicated ledger)
					res := sa.bestV22
					ss.Passed = res.Passed
					ss.MissingStartedAt = res.MissingStartedAt
					if res.MissingStartedAt {
						v22MissingStartedAt = true
					}
					ss.ScoreGate = res.Gate
					ss.ScorePerf = res.Perf
					ss.ScoreCraft = res.Craft
					ss.ScoreCraftCold = res.CraftCold
					ss.ScoreTuring = res.Turing
					ss.ScoreHuman = res.Human
					ss.ScoreSpeed = res.Speed
					ss.ScoreEfficiency = res.Efficiency
					ss.ScoreOrch = 0
					ss.ScoreAutomation = res.AutomationTotal
					ss.Score = res.Total
					lo, hi := res.TotalLow, res.TotalHigh
					ss.ScoreLow = &lo
					ss.ScoreHigh = &hi
					ss.CraftSource = res.CraftSource
					ss.Realtime = res.Realtime
					ss.RTSource = res.RTSource
					ss.CostBasis = res.Cost.Basis
					ss.CostSourceRaw = res.Cost.SourceRaw
					wallOK := res.WallValid
					costOK := res.Cost.Valid
					costDoc := res.Cost.Documented
					judgeOK := res.JudgeValid
					ss.WallValid = &wallOK
					ss.CostValid = &costOK
					ss.CostDocumented = &costDoc
					ss.JudgeValid = &judgeOK
					ss.JudgePanel, ss.JudgeStatus = res.Judging.panel, res.Judging.status
					ss.MixedModels = res.Mixed
					r.MixedModels = r.MixedModels || res.Mixed
					ss.GateVersion = shownGate(res.GateVersion)
					r.wrongGate = r.wrongGate || res.WrongGate
					if res.GateVersion != 0 {
						r.GateVersions = append(r.GateVersions, res.GateVersion)
					}
					judgingPartial = judgingPartial || res.Judging.status == "partial"
					judgingError = judgingError || res.Judging.status == "error"
					if pinVisible && sa.bestRun != nil {
						ss.Corrections = scored.corrections.notes(sa.bestRun.Meta)
					}

					var missReasons []string
					if res.MissingStartedAt {
						missReasons = append(missReasons, "missing_started_at")
					}
					if !res.Evaluated {
						missReasons = append(missReasons, "pending_eval")
					} else if !res.Passed {
						missReasons = append(missReasons, "failed_eval")
					} else {
						if !res.JudgeValid {
							missReasons = append(missReasons, "missing_judge")
						}
						if !res.WallValid {
							missReasons = append(missReasons, "missing_wall")
						}
						if res.AvgFPS <= 0 {
							missReasons = append(missReasons, "missing_fps")
						}
						if !res.Cost.Valid {
							if res.UnreconciledSharedEnergy {
								missReasons = append(missReasons, "unreconciled_shared_energy")
							}
							missReasons = append(missReasons, "missing_or_unverified_cost")
						} else if !res.Cost.Documented {
							missReasons = append(missReasons, "unverified_cost_provenance")
						}
						if ss.EnergyWh <= 0 {
							missReasons = append(missReasons, "missing_energy")
						}
					}
					ss.MissingReasons = missReasons

					if res.Cost.Valid {
						cUSD := roundToDecimals(res.Cost.USD, 6)
						ss.CostEffectiveUSD = &cUSD
						ss.CostUSD = cUSD
					} else if pinVisible && sa.bestRun != nil && sa.bestRun.Meta.Usage != nil && isFinitePos(sa.bestRun.Meta.Usage.CostUSD) {
						ss.CostUSD = roundToDecimals(sa.bestRun.Meta.Usage.CostUSD, 6)
					}
					if pinVisible && res.AvgFPS > 0 {
						ss.AvgFPS = math.Round(res.AvgFPS*10) / 10
					}
					if !ss.Passed && sa.bestRun != nil && sa.bestRun.Eval != nil && pinVisible {
						ss.FailureReason = summarizePublicFailure(sa.bestRun.Eval)
					}
					if pinVisible && res.JudgeValid {
						ss.JudgeScore = math.Round(res.JudgeScore*10) / 10
						ss.judgeScoreSet = true
						ss.JudgeModel = res.JudgeModel
						bestJudgeSum += res.JudgeScore
						bestJudgeN++
						if bestJudgeModel == "" && res.JudgeModel != "" {
							bestJudgeModel = res.JudgeModel
						}
					}
					if res.TierVotes > 0 {
						ss.TierVotes = res.TierVotes
						ss.AvgRealismTier = math.Round(res.AvgTier*100) / 100
					}
					ss.RealityVotes = res.RealityVotes
					ss.FooledCount = res.FooledCount
					ss.DistinctVoters = res.DistinctVot

					if pinVisible && sa.bestRun != nil {
						if rv := v22Ledger.forRun(sa.bestRun.Meta.ID); rv != nil {
							v22TierVotes += rv.TierCount
							v22TierSum += rv.TierSum
							v22RealityVotes += rv.RealityTotal
							v22FooledCount += rv.FooledCount
							for voter := range rv.Voters {
								v22Voters[voter] = true
							}
							for cue, cnt := range rv.GiveawayCounts {
								v22GiveawayCounts[cue] += cnt
							}
						}
					}

					if res.CraftSource != "" {
						craftSourceSet[res.CraftSource] = true
					}
					if res.Passed {
						if res.RTSource != "" {
							rtSourceSet[res.RTSource] = true
						}
						if res.Realtime {
							v22RTPassed++
						}
						if res.WallValid {
							v22WallValidPassed++
						}
						costBasisCounts[res.Cost.Basis]++
						if res.Cost.SourceRaw != "" {
							costSourceRawSet[res.Cost.SourceRaw] = true
						}
						if res.Cost.Valid {
							v22CostValidPassed++
							bestCostSum += res.Cost.USD
							bestCostN++
						}
						if res.Cost.Documented {
							v22CostDocumentedPassed++
						}
						if res.JudgeValid {
							v22JudgeValidPassed++
							for _, model := range res.Judging.models {
								if cm := canonicalJudgeCohortKey(model); cm != "" {
									judgeModelSet[cm] = true
								}
							}
						}
						v22CraftQSum += res.CraftQ
					}
				} else {
					// Suite 1.0 (frozen, byte-for-byte unchanged)
					if sa.bestRun != nil {
						if sa.bestRun.Meta.Usage != nil && sa.bestRun.Meta.Usage.CostUSD > 0 {
							ss.CostUSD = sa.bestRun.Meta.Usage.CostUSD
							bestCostSum += ss.CostUSD
							bestCostN++
						}
						passed, gate, perf, fps := evalTechScore(sa.bestRun.Eval)
						ss.Passed = passed
						ss.ScoreGate = gate
						ss.ScorePerf = perf
						ss.AvgFPS = math.Round(fps*10) / 10
						if !ss.Passed && sa.bestRun.Eval != nil {
							ss.FailureReason = summarizePublicFailure(sa.bestRun.Eval)
						}
						if sa.bestRun.Eval != nil && sa.bestRun.Eval.Realtime != nil && *sa.bestRun.Eval.Realtime {
							ss.Realtime = true
						}
						if sa.bestRun.Judge != nil {
							ss.JudgeScore = math.Round(sa.bestRun.Judge.Overall*10) / 10
							ss.JudgeModel = strings.TrimSpace(sa.bestRun.Judge.JudgeModel)
							bestJudgeSum += sa.bestRun.Judge.Overall
							bestJudgeN++
							if bestJudgeModel == "" && ss.JudgeModel != "" {
								bestJudgeModel = ss.JudgeModel
							}
						}
					}
					sceneRating := r.Rating
					if scoreMode != "single_scene" {
						if m, ok := arenaV1.sceneElo[sm.ID]; ok {
							if sr, ok2 := m[agg.groupKey]; ok2 {
								sceneRating = sr
							}
						}
					}
					var avgTier, foolPct float64
					if sa.tierN > 0 {
						avgTier = sa.tierSum / float64(sa.tierN)
						ss.AvgRealismTier = math.Round(avgTier*100) / 100
						ss.TierVotes = sa.tierN
					}
					if sa.foolTotal > 0 {
						foolPct = (float64(sa.fooledCount) / float64(sa.foolTotal)) * 100.0
					}
					ss.ScoreCraft, ss.ScoreTuring = computeHumanScoreV2(
						sa.tierN, avgTier,
						sa.arenaWins, sa.arenaLosses, sa.arenaTies, sceneRating,
						sa.foolTotal, foolPct,
					)
					ss.ScoreHuman = ss.ScoreCraft + ss.ScoreTuring
					ss.Score = ss.ScoreGate + ss.ScorePerf + ss.ScoreHuman + ss.ScoreSpeed + ss.ScoreEfficiency + ss.ScoreOrch
				}

				sumCraft += ss.ScoreCraft
				if isV2Row {
					sumCraftCold += sa.bestV22.CraftCold
					sumCraftHigh += sa.bestV22.CraftHigh
					sumAutomation += sa.bestV22.AutomationTotal
				} else {
					sumCraftHigh += ss.ScoreCraft
				}
				sumTuring += ss.ScoreTuring
				sumHuman += ss.ScoreHuman
				sumGate += ss.ScoreGate
				sumPerf += ss.ScorePerf
				sumSpeed += ss.ScoreSpeed
				sumEfficiency += ss.ScoreEfficiency
				sumOrch += ss.ScoreOrch
				sumCompletedTotal += ss.Score
			} else if isV2Row {
				// Explicit missingness bounds & flags on missing Suite 2.0 slots (MEDIUM #1)
				lo, hi := 0, 0
				f := false
				ss.ScoreLow = &lo
				ss.ScoreHigh = &hi
				ss.CraftSource = "missing"
				ss.CostBasis = "missing"
				ss.WallValid = &f
				ss.CostValid = &f
				ss.CostDocumented = &f
				ss.JudgeValid = &f
				ss.MissingReasons = []string{"missing_scene"}
			}
			if ss.Completed && ss.Passed {
				passedCount++
			}
			sceneScores = append(sceneScores, ss)
		}

		// Custom tasks outside canonical scenes:
		// Suite 2.0 strictly EXCLUDES custom tasks from canonical totals & awards.
		// Suite 1.0 preserves existing custom-only fallback behavior.
		if completedCount == 0 && len(agg.byScene) > 0 {
			if isV2Row {
				v22HasCustomOnly = true
			} else {
				for tid, sa := range agg.byScene {
					if activeSceneSet[tid] || sa.runs == 0 {
						continue
					}
					var bestEval *runstore.EvalReport
					if sa.bestRun != nil {
						recordBestPareto(sa.bestRun)
						bestEval = sa.bestRun.Eval
						if sa.bestRun.Meta.Energy != nil && sa.bestRun.Meta.Energy.EnergyWh > 0 {
							bestEnergySum += sa.bestRun.Meta.Energy.EnergyWh
							bestEnergyN++
						}
						if sa.bestRun.Judge != nil {
							bestJudgeSum += sa.bestRun.Judge.Overall
							bestJudgeN++
						}
					}
					passed, gate, perf, _ := evalTechScore(bestEval)
					var avgTier, foolPct float64
					if sa.tierN > 0 {
						avgTier = sa.tierSum / float64(sa.tierN)
					}
					if sa.foolTotal > 0 {
						foolPct = (float64(sa.fooledCount) / float64(sa.foolTotal)) * 100.0
					}
					craft, turing := computeHumanScoreV2(sa.tierN, avgTier, sa.arenaWins, sa.arenaLosses, sa.arenaTies, r.Rating, sa.foolTotal, foolPct)
					sumGate += gate
					sumPerf += perf
					sumCraft += craft
					sumCraftHigh += craft
					sumTuring += turing
					sumHuman += craft + turing
					sumCompletedTotal += gate + perf + craft + turing
					completedCount++
					if passed {
						passedCount++
					}
					lastCompletedTask = tid
				}
			}
		}

		if bestWallN > 0 {
			r.TotalWallS = math.Round(bestWallSum*10) / 10
			r.AvgWallS = math.Round((bestWallSum/float64(bestWallN))*10) / 10
			r.hasWall = true
			if isV2Row {
				r.MaxWallS = math.Round(bestWallMax*10) / 10
			}
		} else if isV2Row {
			r.AvgWallS = 0
			r.TotalWallS = 0
			r.hasWall = false
		}
		if isV2Row {
			if bestFPSN > 0 {
				r.AvgFPS = math.Round((bestFPSSum/float64(bestFPSN))*10) / 10
				r.hasFPS = true
			}
			if bestP95N > 0 {
				r.P95FrameMs = math.Round((bestP95Sum/float64(bestP95N))*10) / 10
				r.hasP95 = true
			}
		}
		if isV2Row {
			sw := verifySuiteWallV22(s.opts.Store, selectedByTask)
			r.SuiteWallVerified = sw.Verified
			if sw.Verified {
				r.SuiteWallS = sw.SuiteWallS
				r.ThroughputPerHour = sw.ThroughputPerHour
				r.AmortizedS = sw.AmortizedS
				r.Overlap = sw.Overlap
				r.ParallelSpeedup = sw.Overlap
			} else if maxSuiteWallS > 0 && scoreMode == "single_scene" {
				// Preserve single-scene raw telemetry without marking batch verified
				r.SuiteWallS = math.Round(maxSuiteWallS*10) / 10
			}
		} else if maxSuiteWallS > 0 {
			r.SuiteWallS = math.Round(maxSuiteWallS*10) / 10
			if r.TotalWallS > 0 {
				r.ParallelSpeedup = math.Round((r.TotalWallS/r.SuiteWallS)*100) / 100
			}
		}
		if subN > 0 {
			r.AvgSubagents = math.Round((subSum/float64(subN))*10) / 10
		}
		r.MaxParallelSubagents = maxParSub
		if modN > 0 {
			r.AvgModularFiles = math.Round((modSum/float64(modN))*10) / 10
		}
		if tokSN > 0 {
			r.EffectiveTokPerSec = math.Round((tokSSum/float64(tokSN))*10) / 10
		}
		if isV2Row {
			if bestCostN > 0 {
				r.HasCost = true
				r.AvgCostUSD = roundToDecimals(bestCostSum/float64(bestCostN), 6)
				// Never present a partial sum as a complete bill
				if len(activeScenes) > 0 && bestCostN == len(activeScenes) {
					r.TotalCostUSD = roundToDecimals(bestCostSum, 6)
				}
			}
			// Account separately for failed attempts and retries across all runs in this config (HIGH #6).
			// For shared-batch or suite.json-metered runs, count the true metered suite energy and its
			// electricity cost ONCE per suite_id so under-allocated per-scene splits never hide spend!
			var attemptedCostSum, attemptedEnergySum float64
			attemptedSharedEnergySuites := map[string]bool{}
			attemptedSharedCostSuites := map[string]bool{}
			for i := range agg.runs {
				run := &agg.runs[i]
				c := resolveSceneCostV22(run.Meta)
				sid := runSuiteIDV22(run.Meta)
				var sres v22SuiteEnergyResolution
				if sid != "" {
					sres = resolveSuiteEnergyForCfg(agg.key, sid)
				}
				if sid != "" && sres.NeedsRecon && sres.HasMeter {
					if !attemptedSharedEnergySuites[sid] {
						attemptedSharedEnergySuites[sid] = true
						attemptedEnergySum += sres.MeteredWh
					}
					if c.Basis == "electricity" {
						if !attemptedSharedCostSuites[sid] {
							attemptedSharedCostSuites[sid] = true
							attemptedCostSum += sres.MeteredWh * referenceKWhRateUSD / 1000.0
						}
					} else if c.Valid && isFinitePos(c.USD) {
						attemptedCostSum += c.USD
					}
				} else {
					if c.Valid && isFinitePos(c.USD) {
						attemptedCostSum += c.USD
					}
					if run.Meta.Energy != nil && isFinitePos(run.Meta.Energy.EnergyWh) {
						attemptedEnergySum += run.Meta.Energy.EnergyWh
					}
				}
			}
			if attemptedCostSum > 0 {
				r.TotalAttemptedCostUSD = roundToDecimals(attemptedCostSum, 6)
			}
			if attemptedEnergySum > 0 {
				r.TotalAttemptedEnergyWh = math.Round(attemptedEnergySum*100) / 100
			}
			if len(agg.runs) > completedCount {
				r.RetryRunsCount = len(agg.runs) - completedCount
			}
			r.SelectedRunIDs = selectedRunIDs
			r.MissingStartedAt = v22MissingStartedAt
		} else if bestCostN > 0 {
			r.TotalCostUSD = math.Round(bestCostSum*10000) / 10000
			r.AvgCostUSD = math.Round((bestCostSum/float64(bestCostN))*10000) / 10000
		}
		if bestEnergyN > 0 && bestEnergySum > 0 {
			r.HasEnergy = true
			r.TotalEnergyWh = math.Round(bestEnergySum*100) / 100
			r.AvgEnergyWh = math.Round((bestEnergySum/float64(bestEnergyN))*100) / 100
			if isV2Row {
				if bestWattsN > 0 {
					r.AvgWatts = math.Round((bestWattsSum/float64(bestWattsN))*10) / 10
				}
				if len(seenSharedEnergySuites) > 0 && r.verifiedLocal {
					r.ElectricityUSD = roundToDecimals((bestEnergySum*referenceKWhRateUSD/1000.0)/float64(bestEnergyN), 6)
				} else if bestElecUSDN > 0 {
					r.ElectricityUSD = roundToDecimals(bestElecUSDSum/float64(bestElecUSDN), 6)
				}
			}
		}
		if bestJudgeN > 0 {
			r.AvgJudgeScore = math.Round((bestJudgeSum/float64(bestJudgeN))*10) / 10
			r.avgJudgeScoreSet = true
			if bestJudgeModel != "" {
				r.JudgeModel = bestJudgeModel
			}
		}
		if completedCount > 0 && selectedBestN == completedCount && bestOutTokN == selectedBestN && bestOutTokSum > 0 {
			r.TotalOutputTokens = bestOutTokSum
		}
		if completedCount > 0 && selectedBestN == completedCount && bestJudgeN == selectedBestN {
			if bestEnergyN == selectedBestN && bestEnergySum > 0 {
				r.VisualPer100Wh = math.Round(((bestJudgeSum*100.0)/bestEnergySum)*100) / 100
			}
			if bestOutTokN == selectedBestN && bestOutTokSum > 0 {
				r.VisualPerMTok = math.Round(((bestJudgeSum*1e6)/float64(bestOutTokSum))*100) / 100
			}
		}
		if !invalidSubCounts && (subSuccSum+subFailSum) > 0 {
			rate := math.Round((float64(subSuccSum)/float64(subSuccSum+subFailSum))*1000) / 10
			r.SubagentCompletionRate = &rate
		}

		r.SceneScores = sceneScores
		r.ScenesCompleted = completedCount
		r.ScenesPassed = passedCount
		if completedCount > 1 {
			r.Task = "multi-scene"
		} else if completedCount == 1 && lastCompletedTask != "" {
			r.Task = lastCompletedTask
		}
		if completedCount > 0 {
			r.AvgSceneScore = roundHalfUp(float64(sumCompletedTotal) / float64(completedCount))
		}

		if isV2Row {
			// Audited RFC v2.2 suite aggregation & metadata (never falls back to legacy scorer)
			r.IsRealtime = passedCount > 0 && v22RTPassed == passedCount
			r.RealityVotes = v22RealityVotes
			r.TierVotes = v22TierVotes
			r.FooledCount = v22FooledCount
			r.FoolingTotal = v22RealityVotes
			r.DistinctVoters = len(v22Voters)
			if v22TierVotes > 0 {
				r.AvgRealismTier = math.Round((v22TierSum/float64(v22TierVotes))*100) / 100
			}
			if v22RealityVotes > 0 {
				p, lo, hi := wilson95(v22FooledCount, v22RealityVotes)
				r.FoolingRate = roundPct(p)
				r.FoolingCILow = roundPct(lo)
				r.FoolingCIHigh = roundPct(hi)
				r.TopGiveawayCue = topKey(v22GiveawayCounts)
			}

			if len(activeScenes) > 0 {
				denom := float64(len(activeScenes))
				r.ScoreGate = roundHalfUp(float64(sumGate) / denom)
				r.ScorePerf = roundHalfUp(float64(sumPerf) / denom)
				r.ScoreCraft = roundHalfUp(float64(sumCraft) / denom)
				r.ScoreCraftCold = roundHalfUp(float64(sumCraftCold) / denom)
				r.ScoreTuring = roundHalfUp(float64(sumTuring) / denom)
				r.ScoreHuman = r.ScoreCraft + r.ScoreTuring
				r.ScoreSpeed = roundHalfUp(float64(sumSpeed) / denom)
				r.ScoreEfficiency = roundHalfUp(float64(sumEfficiency) / denom)
				r.ScoreOrch = 0
				r.Score = r.ScoreGate + r.ScorePerf + r.ScoreCraft + r.ScoreTuring + r.ScoreSpeed + r.ScoreEfficiency
				r.ScoreAutomation = r.ScoreGate + r.ScorePerf + r.ScoreCraftCold + r.ScoreSpeed + r.ScoreEfficiency
				craftHighSuite := roundHalfUp(float64(sumCraftHigh) / denom)
				r.ScoreLow = r.Score
				r.ScoreHigh = r.ScoreGate + r.ScorePerf + craftHighSuite + r.ScoreTuring + r.ScoreSpeed + r.ScoreEfficiency
				if passedCount > 0 {
					r.meanCraftQRaw = (v22CraftQSum / denom) * 100.0
					r.MeanCraftQ = roundToDecimals(r.meanCraftQRaw, 2)
				}
			}
			_ = sumAutomation

			// Craft source across canonical scenes ("mixed" when heterogeneous)
			if len(craftSourceSet) == 1 {
				for src := range craftSourceSet {
					r.CraftSource = src
				}
			} else if len(craftSourceSet) > 1 {
				r.CraftSource = "mixed"
			} else {
				r.CraftSource = "missing"
			}

			// RT source across evaluated passed scenes
			if len(rtSourceSet) == 1 {
				for src := range rtSourceSet {
					r.RTSource = src
				}
			} else if len(rtSourceSet) > 1 {
				r.RTSource = "mixed"
			}

			// Judge provenance
			r.JudgeCount = v22JudgeValidPassed
			r.JudgeModels = make([]string, 0, len(judgeModelSet))
			for jm := range judgeModelSet {
				r.JudgeModels = append(r.JudgeModels, jm)
			}
			sort.Strings(r.JudgeModels)
			if r.JudgeModel == "" && len(r.JudgeModels) > 0 {
				r.JudgeModel = r.JudgeModels[0]
			}
			// One panel judges every v2.3 row, so several judges are only a problem in v2.2.
			mixedJudges := len(r.JudgeModels) > 1 && scoring == scoringVersionV22
			switch {
			case passedCount == 0:
				r.JudgeStatus = "none"
			case judgingError:
				r.JudgeStatus = "error"
			case v22JudgeValidPassed == 0 && !judgingPartial:
				r.JudgeStatus = "pending"
			case v22JudgeValidPassed < len(activeScenes):
				r.JudgeStatus = "partial"
			case mixedJudges:
				r.JudgeStatus = "mixed_judges"
			default:
				r.JudgeStatus = "complete"
			}

			// Cost & wall coverage, retained source provenance, and cost basis
			r.WallCoverage = fmt.Sprintf("%d/%d", v22WallValidPassed, len(activeScenes))
			r.CostCoverage = fmt.Sprintf("%d/%d", v22CostValidPassed, len(activeScenes))
			if len(costSourceRawSet) > 0 {
				rawList := make([]string, 0, len(costSourceRawSet))
				for rs := range costSourceRawSet {
					rawList = append(rawList, rs)
				}
				sort.Strings(rawList)
				r.CostSourceRaw = strings.Join(rawList, ",")
			}
			if v22CostValidPassed == 0 {
				if costBasisCounts["partial"] > 0 {
					r.CostBasis = "partial"
				} else if costBasisCounts["unverified"] > 0 {
					r.CostBasis = "unverified"
				} else {
					r.CostBasis = "missing"
				}
			} else if v22CostValidPassed < passedCount {
				r.CostBasis = "partial"
			} else if costBasisCounts["provisional_proxy"] > 0 {
				r.CostBasis = "provisional_proxy"
			} else {
				var validBases []string
				for basis, cnt := range costBasisCounts {
					if cnt > 0 && isDocumentedCostBasis(basis) {
						validBases = append(validBases, basis)
					}
				}
				sort.Strings(validBases)
				if len(validBases) == 1 {
					r.CostBasis = validBases[0]
				} else if len(validBases) > 1 {
					r.CostBasis = "hybrid"
				}
			}
			r.CostSource = r.CostBasis

			// Eligibility & exclusion reasons (strict documented cost & timestamp provenance)
			reasons := make([]string, 0)
			if exploratory {
				reasons = append(reasons, "exploratory_selection")
			}
			if v22HasCustomOnly {
				reasons = append(reasons, "non_canonical_only")
			}
			for _, sm := range activeScenes {
				if !isCanonicalSceneID(sm.ID) {
					reasons = append(reasons, "non_canonical_task")
					break
				}
			}
			if v22MissingStartedAt {
				reasons = append(reasons, "missing_started_at")
			}
			if pendingEvalCount > 0 {
				reasons = append(reasons, "pending_eval")
			}
			if scoreMode != "suite_index" || len(activeScenes) != 5 || passedCount < 5 {
				reasons = append(reasons, "incomplete_passes")
			}
			if v22JudgeValidPassed < len(activeScenes) {
				reasons = append(reasons, "incomplete_judging")
			}
			if mixedJudges {
				reasons = append(reasons, "mixed_row_judges")
			}
			if v22WallValidPassed < len(activeScenes) {
				reasons = append(reasons, "incomplete_wall")
			}
			if v22CostValidPassed < len(activeScenes) {
				reasons = append(reasons, "incomplete_cost")
			} else if v22CostDocumentedPassed < len(activeScenes) {
				reasons = append(reasons, "unverified_cost_provenance")
			}
			if r.MixedModels {
				reasons = append(reasons, "mixed_models")
			}
			if r.needsReview() {
				reasons = append(reasons, "unclassified_failure")
			}
			if r.wrongGate {
				reasons = append(reasons, "wrong_gate")
			}
			r.GateVersions = shownGates(r.GateVersions)
			r.ExclusionReasons = reasons
			if len(reasons) == 0 {
				r.Eligible = true
				r.Competitive = true
			}
		} else if len(activeScenes) > 0 {
			// Suite 1.0 (frozen, byte-for-byte unchanged)
			denom := float64(len(activeScenes))
			r.ScoreCraft = int(math.Round(float64(sumCraft) / denom))
			r.ScoreTuring = int(math.Round(float64(sumTuring) / denom))
			r.ScoreHuman = r.ScoreCraft + r.ScoreTuring
			r.ScoreGate = int(math.Round(float64(sumGate) / denom))
			r.ScorePerf = int(math.Round(float64(sumPerf) / denom))
			r.ScoreSpeed = int(math.Round(float64(sumSpeed) / denom))
			r.ScoreEfficiency = int(math.Round(float64(sumEfficiency) / denom))
			r.ScoreOrch = int(math.Round(float64(sumOrch) / denom))
			r.Score = r.ScoreHuman + r.ScoreGate + r.ScorePerf + r.ScoreSpeed + r.ScoreEfficiency + r.ScoreOrch
			r.ScoreLow = r.Score
			r.ScoreHigh = r.Score
		} else {
			computeRealismScore(&r)
			r.ScoreLow = r.Score
			r.ScoreHigh = r.Score
		}

		rows = append(rows, r)
	}

	// Apply post-pinning row constraints (realtimeOnly for Suite 2.0, completeOnly, batchOnly)
	// AFTER pinning (so filters NEVER swap selected attempts!) and BEFORE category winner,
	// Pareto frontier, and best_per_model collapse so filtered-out rows cannot win categories
	// or populate the frontier (MEDIUM #3)!
	if realtimeOnly || completeOnly || batchOnly {
		filtered := make([]LeaderboardRow, 0, len(rows))
		for _, r := range rows {
			if r.IsReality {
				filtered = append(filtered, r)
				continue
			}
			if realtimeOnly && r.ScoringVersion == scoringVersionV22 {
				if r.ScenesPassed == 0 || !r.IsRealtime {
					continue
				}
			}
			if completeOnly {
				if !(r.ScenesTotal > 0 && r.ScenesCompleted >= r.ScenesTotal && r.ScenesPassed >= r.ScenesTotal) {
					continue
				}
			}
			if batchOnly && r.ScoringVersion == scoringVersionV22 {
				if !r.SuiteWallVerified {
					continue
				}
			}
			filtered = append(filtered, r)
		}
		rows = filtered
	}

	// Cross-judge comparability check & Pinned Outlier Category Badges on the matching Suite 2.0
	// configuration set BEFORE best_per_model collapse. Official competitive ranks (rank >= 1)
	// strictly require 5/5 canonical passes in a non-provisional comparable cohort (HIGH #8)!
	boardJudgeSet := map[string]bool{}
	for _, r := range rows {
		if r.ScoringVersion == scoringVersionV22 && !r.IsReality {
			for _, jm := range r.JudgeModels {
				boardJudgeSet[jm] = true
			}
		}
	}
	boardJudgeModels := make([]string, 0, len(boardJudgeSet))
	for jm := range boardJudgeSet {
		boardJudgeModels = append(boardJudgeModels, jm)
	}
	sort.Strings(boardJudgeModels)
	crossJudgeHeterogeneous := len(boardJudgeModels) > 1 && scoring == scoringVersionV22
	boardProvisional := crossJudgeHeterogeneous || exploratory
	boardProvisionalReason, needReview := "", false
	if exploratory {
		boardProvisionalReason = "Exploratory best-of-history attempt selection is active; official ranks use earliest pinned attempts."
	} else if crossJudgeHeterogeneous {
		boardProvisionalReason = fmt.Sprintf("Uncalibrated cross-judge panel (%s); scores and comparative badges are provisional.", strings.Join(boardJudgeModels, ", "))
	}
	for i := range rows {
		if rows[i].ScoringVersion == scoringVersionV22 && !rows[i].IsReality {
			rows[i].Provisional = crossJudgeHeterogeneous || exploratory || !rows[i].Eligible || rows[i].CostBasis == "provisional_proxy"
			if crossJudgeHeterogeneous || exploratory {
				rows[i].Competitive = false
			}
			boardProvisional = boardProvisional || rows[i].Provisional
			needReview = needReview || rows[i].needsReview()
			onlyReview := rows[i].needsReview() && len(rows[i].ExclusionReasons) == 1 && rows[i].CostBasis != "provisional_proxy"
			if rows[i].Provisional && !onlyReview && boardProvisionalReason == "" {
				boardProvisionalReason = "Some configurations have pending evaluation, partial judging, or incomplete telemetry."
			}
		}
	}
	if needReview {
		boardProvisionalReason = strings.TrimSpace(boardProvisionalReason + " A configuration with an unclassified failure is not ranked until someone classifies it.")
	}
	categories, paretoConfigs := computeV22OutlierCategoriesAndBadges(rows, scoreMode, crossJudgeHeterogeneous || exploratory, voteCutoffStr)

	// Add Reality reference row when real camera takes or cutoff-filtered real votes exist (kept outside competition!)
	refV2 := suiteFilter == tasks.SuiteVersionV2 || (suiteFilter == "all" && hasV2Rows && !hasV1Rows)
	refControlVotes := realClipVotes
	if refV2 {
		refControlVotes = v22Ledger.realControlTotal
	}
	var realityRow *LeaderboardRow
	if len(realTakes) > 0 || refControlVotes > 0 {
		refGate, refPerf, refCraft, refTuring, refSpeed, refEfficiency, refOrch := 2500, 1500, 3000, 3000, 0, 0, 0
		refVersion := ""
		if refV2 {
			refGate, refPerf, refCraft, refTuring, refSpeed, refEfficiency, refOrch = v22MaxGate, v22MaxPerf, v22MaxCraft, v22MaxTuring, v22MaxSpeed, v22MaxEfficiency, 0
			refVersion = scoringVersionV22
		}
		realSceneScores := make([]SceneScore, 0, len(activeScenes))
		for _, sm := range activeScenes {
			lo, hi := 10000, 10000
			t := true
			realSceneScores = append(realSceneScores, SceneScore{
				ID:              sm.ID,
				Label:           sm.Label,
				Tier:            sm.Tier,
				ScoringVersion:  refVersion,
				Completed:       true,
				Evaluated:       true,
				Score:           10000,
				ScoreHuman:      refCraft + refTuring,
				ScoreCraft:      refCraft,
				ScoreCraftCold:  refCraft,
				ScoreTuring:     refTuring,
				ScoreGate:       refGate,
				ScorePerf:       refPerf,
				ScoreSpeed:      refSpeed,
				ScoreEfficiency: refEfficiency,
				ScoreOrch:       refOrch,
				ScoreAutomation: 10000 - refTuring,
				ScoreLow:        &lo,
				ScoreHigh:       &hi,
				WallValid:       &t,
				CostValid:       &t,
				CostDocumented:  &t,
				JudgeValid:      &t,
				Passed:          true,
				Realtime:        true,
			})
		}
		rr := LeaderboardRow{
			IsReality:        true,
			Competitive:      false,
			SystemKey:        realitySysKey,
			SuiteVersion:     suiteFilter,
			ScoringVersion:   refVersion,
			Task:             taskFilter,
			User:             "reference",
			Harness:          "real-camera",
			Model:            "Reality (Ground Truth)",
			Provider:         "Reality",
			Rating:           1000,
			RunsCount:        len(realTakes),
			PassRate:         100,
			ZeroAssetRate:    100,
			IsRealtime:       true,
			HasVideo:         len(realTakes) > 0,
			RealityVotes:     refControlVotes,
			AvgRealismTier:   5.0,
			ScenesCompleted:  len(activeScenes),
			ScenesPassed:     len(realSceneScores),
			ScenesTotal:      len(activeScenes),
			AvgSceneScore:    10000,
			SceneScores:      realSceneScores,
			Eligible:         false,
			ExclusionReasons: []string{"reference_footage"},
		}
		if refV2 {
			rr.RealityVotes = v22Ledger.realControlTotal
			if v22Ledger.realControlTotal > 0 {
				p, lo, hi := wilson95(v22Ledger.realControlReal, v22Ledger.realControlTotal)
				rr.FoolingRate = roundPct(p)
				rr.FoolingCILow = roundPct(lo)
				rr.FoolingCIHigh = roundPct(hi)
			}
		} else if realClipVotes > 0 {
			p, lo, hi := wilson95(realClipCalledReal, realClipVotes)
			rr.FoolingRate = roundPct(p)
			rr.FoolingCILow = roundPct(lo)
			rr.FoolingCIHigh = roundPct(hi)
		}
		refFit := arenaV1
		if refV2 {
			refFit = arenaV2
		}
		if br, ok := refFit.btScores[realitySysKey]; ok {
			rr.Rating = math.Round(br.Value*10) / 10
			rr.CIHalfWidth = math.Round(((br.Upper-br.Lower)/2.0)*10) / 10
		} else if er, ok := refFit.eloFallback[realitySysKey]; ok {
			rr.Rating = math.Round(er*10) / 10
		}
		if t, ok := refFit.btCounts[realitySysKey]; ok {
			rr.Wins, rr.Losses, rr.Ties, rr.BothBad, rr.Votes = t.Wins, t.Losses, t.Ties, t.BothBad, t.Total()
		}
		rr.ScoreGate = refGate
		rr.ScorePerf = refPerf
		rr.ScoreCraft = refCraft
		rr.ScoreCraftCold = refCraft
		rr.ScoreTuring = refTuring
		rr.ScoreHuman = refCraft + refTuring
		rr.ScoreSpeed = refSpeed
		rr.ScoreEfficiency = refEfficiency
		rr.ScoreOrch = refOrch
		rr.ScoreAutomation = 10000 - refTuring
		rr.Score = 10000
		rr.ScoreLow = 10000
		rr.ScoreHigh = 10000
		realityRow = &rr
	}

	// Partition sorting, best_per_model collapse, and ranking strictly PER SUITE VERSION (HIGH #2 & #8)
	// so adding a Suite 1.0 run on suite=all NEVER alters Suite 2.0 ranks, ties, or ordering!
	var v2Rows []LeaderboardRow
	var v1Rows []LeaderboardRow
	for _, row := range rows {
		if row.ScoringVersion == scoringVersionV22 {
			v2Rows = append(v2Rows, row)
		} else {
			v1Rows = append(v1Rows, row)
		}
	}

	// 1. Suite 2.0 (v2.2): competitive rows first (Score DESC, SystemKey ASC), then preview rows (Score DESC, SystemKey ASC).
	sort.Slice(v2Rows, func(i, j int) bool {
		if v2Rows[i].Competitive != v2Rows[j].Competitive {
			return v2Rows[i].Competitive
		}
		if v2Rows[i].Score != v2Rows[j].Score {
			return v2Rows[i].Score > v2Rows[j].Score
		}
		return v2Rows[i].SystemKey < v2Rows[j].SystemKey
	})
	if bestPerModel {
		seenModels := make(map[string]bool, len(v2Rows))
		deduped := make([]LeaderboardRow, 0, len(v2Rows))
		for _, row := range v2Rows {
			mk := leaderboardModelKey(row)
			if seenModels[mk] {
				continue
			}
			seenModels[mk] = true
			deduped = append(deduped, row)
		}
		v2Rows = deduped
	}
	// Official competitive ranks (>=1 with equal-score tie splitting) ONLY for competitive rows;
	// preview / pending / incomplete rows receive rank = 0 (HIGH #8)!
	aiPos := 0
	for i := 0; i < len(v2Rows); {
		if !v2Rows[i].Competitive {
			v2Rows[i].Rank = 0
			v2Rows[i].RankBest = 0
			v2Rows[i].RankWorst = 0
			i++
			continue
		}
		tieStartPos := aiPos + 1
		j := i
		for j < len(v2Rows) && v2Rows[j].Competitive && v2Rows[j].Score == v2Rows[i].Score {
			aiPos++
			j++
		}
		tieEndPos := aiPos
		for k := i; k < j; k++ {
			v2Rows[k].Rank = tieStartPos
			v2Rows[k].RankBest = tieStartPos
			v2Rows[k].RankWorst = tieEndPos
		}
		i = j
	}

	// 2. Suite 1.0 (frozen legacy sorting, collapse, and ranking — isolated from Suite 2.0)
	sort.Slice(v1Rows, func(i, j int) bool {
		if v1Rows[i].Score != v1Rows[j].Score {
			return v1Rows[i].Score > v1Rows[j].Score
		}
		if v1Rows[i].ScenesCompleted != v1Rows[j].ScenesCompleted {
			return v1Rows[i].ScenesCompleted > v1Rows[j].ScenesCompleted
		}
		if v1Rows[i].Rating != v1Rows[j].Rating {
			return v1Rows[i].Rating > v1Rows[j].Rating
		}
		if v1Rows[i].AvgJudgeScore != v1Rows[j].AvgJudgeScore {
			return v1Rows[i].AvgJudgeScore > v1Rows[j].AvgJudgeScore
		}
		if v1Rows[i].AvgWallS != v1Rows[j].AvgWallS {
			return v1Rows[i].AvgWallS < v1Rows[j].AvgWallS
		}
		if v1Rows[i].SystemKey != v1Rows[j].SystemKey {
			return v1Rows[i].SystemKey < v1Rows[j].SystemKey
		}
		return v1Rows[i].SuiteVersion > v1Rows[j].SuiteVersion
	})
	if bestPerModel {
		seenModels := make(map[string]bool, len(v1Rows))
		deduped := make([]LeaderboardRow, 0, len(v1Rows))
		for _, row := range v1Rows {
			mk := leaderboardModelKey(row) + "\x00" + row.SuiteVersion
			if seenModels[mk] {
				continue
			}
			seenModels[mk] = true
			deduped = append(deduped, row)
		}
		v1Rows = deduped
	}
	v1Rank := 0
	for i := range v1Rows {
		v1Rank++
		v1Rows[i].Rank = v1Rank
		if v1Rows[i].RankBest == 0 {
			v1Rows[i].RankBest = v1Rank
			v1Rows[i].RankWorst = v1Rank
		}
	}

	// Assemble final rows: Reality reference first (rank=0), then Suite 2.0 partition, then Suite 1.0 partition.
	finalRows := make([]LeaderboardRow, 0, len(v2Rows)+len(v1Rows)+1)
	if realityRow != nil {
		finalRows = append(finalRows, *realityRow)
	}
	finalRows = append(finalRows, v2Rows...)
	finalRows = append(finalRows, v1Rows...)
	for i := range finalRows {
		if row := &finalRows[i]; row.ScoringVersion == scoringVersionV22 {
			row.ScoringVersion = scoring
			for j := range row.SceneScores {
				row.SceneScores[j].ScoringVersion = scoring
			}
		}
	}

	respBody := map[string]any{
		"active_suite":             suiteFilter,
		"suite_versions":           suites,
		"task":                     taskFilter,
		"mode":                     scoreMode,
		"scenes_total":             len(activeScenes),
		"has_real_takes":           len(realTakes) > 0,
		"total_runs":               visibleFilteredRunCount,
		"total_votes":              len(votes),
		"total_reality_votes":      len(realityVotes),
		"vote_tier":                voteTier,
		"verified_votes":           verifiedVotes,
		"unverified_votes":         unverifiedVotes,
		"verified_reality_votes":   verifiedRealityVotes,
		"unverified_reality_votes": unverifiedRealityVotes,
		"rows":                     finalRows,
	}
	// Expose Suite 2.0 panel metadata whenever Suite 2.0 is requested OR present (even on mixed suite=all!),
	// while keeping Suite 1.0 responses 100% free of v2.2 keys (HIGH #1 & HIGH #2).
	if suiteFilter == tasks.SuiteVersionV2 || hasV2Rows {
		respBody["scoring_version"] = scoring
		if scoring == scoringVersionV23 {
			respBody["season"] = currentSeason.ID
			respBody["judge_panel"] = currentSeason.Panel.ID
		}
		respBody["provisional"] = boardProvisional
		if boardProvisionalReason != "" {
			respBody["provisional_reason"] = boardProvisionalReason
		}
		if gates := gatesOfRows(finalRows); len(gates) > 0 {
			respBody["gate_versions"] = gates
		}
		respBody["judge_models"] = boardJudgeModels
		respBody["badge_scope"] = v22BadgeScopeAllConfigs
		respBody["categories"] = categories
		respBody["pareto_frontier_configs"] = paretoConfigs
		respBody["vote_cutoff_at"] = voteCutoffStr
		respBody["attempt_selection"] = attemptSelectionMode
		respBody["exploratory"] = exploratory
		if v22Ledger.realControlTotal > 0 {
			p, _, _ := wilson95(v22Ledger.realControlReal, v22Ledger.realControlTotal)
			respBody["real_control_votes"] = v22Ledger.realControlTotal
			respBody["real_control_rate"] = roundPct(p)
		}
		if len(scored.corrections.unmatched) > 0 {
			respBody["corrections_unmatched"] = scored.corrections.unmatched
		}
	}
	writeJSON(w, http.StatusOK, respBody)
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	taskFilter := strings.TrimSpace(r.URL.Query().Get("task"))
	suiteFilter := strings.TrimSpace(r.URL.Query().Get("suite"))
	list := s.opts.Store.List
	if r.URL.Query().Get("failures") == "1" {
		list = s.failureRecords
	}
	runs, err := list(taskFilter)
	if err != nil {
		code, msg := publicLoadError(r, err)
		writeErr(w, code, msg)
		return
	}
	runs = s.filterVisibleRuns(runs)
	if suiteFilter != "" && suiteFilter != "all" {
		var filtered []runstore.RunBundle
		for _, b := range runs {
			if b.Meta.SuiteVersion == suiteFilter {
				filtered = append(filtered, b)
			}
		}
		runs = filtered
	}
	out := make([]runstore.RunBundle, len(runs))
	for i := range runs {
		b := *publicBundle(&runs[i])
		if effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 && b.Judge != nil {
			jr := *b.Judge
			jr.OverallMissing = false
			b.Judge = &jr
		}
		out[i] = b
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": out})
}

func (s *Server) handleRunDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/runs/")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing run id")
		return
	}
	load := s.loadRun
	if runstore.IsFailureID(id) {
		load = s.loadFailure
	}
	b, err := load(id)
	if err != nil {
		code, msg := publicLoadError(r, err)
		writeErr(w, code, msg)
		return
	}
	if !s.isRunVisible(b) {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	scoring, err := s.scoringVersion(r.URL.Query())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Votes reference the stored ID; the public ID is only projected into the response.
	pub := publicBundle(&b)
	isV2Run := effectiveSuiteVersion(b.Meta.SuiteVersion) == tasks.SuiteVersionV2
	out := map[string]any{"meta": pub.Meta, "eval": pub.Eval}
	var scored scoredStore
	stored := b.Meta
	if isV2Run && scoring == scoringVersionV23 {
		if scored, err = s.scoredRuns(r, scoring, ""); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		scored.corrections.correct(&b)
		if len(scored.corrections.unmatched) > 0 {
			out["corrections_unmatched"] = scored.corrections.unmatched
		}
	}
	if isV2Run {
		// Suite 2.0 (RFC v2.2): share the EXACT same run-specific deduplicated Reality ledger,
		// error handling, and cutoff snapshot as handleLeaderboard so detail == selected leaderboard scene.
		voteCutoff, err := parseVoteCutoff(r.URL.Query())
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		rvs, err := s.opts.Store.ListRealityVotes("")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			writeErr(w, http.StatusInternalServerError, "could not read the reality vote ledger")
			return
		}
		ledger := buildV22RealityLedger([]runstore.RunBundle{b}, rvs, voteCutoff)
		res := scoreScene(scoring, &b, ledger.forRun(b.Meta.ID))
		if b.Meta.Energy != nil && res.Cost.Basis == "electricity" {
			sid := runSuiteIDV22(b.Meta)
			if sid == "" {
				if b.Meta.Energy.SharedBatch || isFinitePos(b.Meta.Energy.SuiteEnergyWh) {
					applyUnreconciledSharedEnergyV22(&res)
				}
			} else {
				list, configKey := scored.all, setupKeyOf(scoring)
				if scoring != scoringVersionV23 {
					list, _ = s.opts.Store.List("")
				}
				sres := resolveSuiteEnergyV22(s.opts.Store, scored.batches, configKey, configKey(b.Meta), sid, list)
				if sres.NeedsRecon && !sres.Reconciled {
					applyUnreconciledSharedEnergyV22(&res)
				}
			}
		}

		var foolRate, foolLo, foolHi float64
		if res.RealityVotes > 0 {
			p, lo, hi := wilson95(res.FooledCount, res.RealityVotes)
			foolRate = roundPct(p)
			foolLo = roundPct(lo)
			foolHi = roundPct(hi)
		}
		avgTier := 0.0
		if res.TierVotes > 0 {
			avgTier = math.Round(res.AvgTier*100) / 100
		}
		judgeCount := 0
		judgeModels := []string{}
		judgeStatus := "none"
		var judgeScorePtr *float64
		if res.Passed {
			if res.JudgeValid {
				judgeCount = len(res.Judging.models)
				js := math.Round(res.JudgeScore*10) / 10
				judgeScorePtr = &js
				for _, model := range res.Judging.models {
					if cm := canonicalJudgeCohortKey(model); cm != "" {
						judgeModels = append(judgeModels, cm)
					}
				}
				judgeStatus = "complete"
			} else {
				judgeStatus = "pending"
				if res.Judging.status != "" {
					judgeStatus = res.Judging.status
				}
			}
		}
		wallCov := "0/1"
		if res.Passed && res.WallValid {
			wallCov = "1/1"
		}
		costCov := "0/1"
		if res.Passed && res.Cost.Valid {
			costCov = "1/1"
		}
		var costEffPtr *float64
		if res.Cost.Valid {
			cUSD := roundToDecimals(res.Cost.USD, 6)
			costEffPtr = &cUSD
		}
		exclusionReasons := []string{}
		if !isCanonicalSceneID(b.Meta.Task) {
			exclusionReasons = append(exclusionReasons, "non_canonical_task")
		}
		if res.MissingStartedAt {
			exclusionReasons = append(exclusionReasons, "missing_started_at")
		}
		if !res.Evaluated {
			exclusionReasons = append(exclusionReasons, "pending_eval")
		}
		if !res.Passed {
			exclusionReasons = append(exclusionReasons, "incomplete_passes")
		}
		if !res.JudgeValid {
			exclusionReasons = append(exclusionReasons, "incomplete_judging")
		}
		if !res.WallValid {
			exclusionReasons = append(exclusionReasons, "incomplete_wall")
		}
		if !res.Cost.Valid {
			exclusionReasons = append(exclusionReasons, "incomplete_cost")
		} else if !res.Cost.Documented {
			exclusionReasons = append(exclusionReasons, "unverified_cost_provenance")
		}
		if res.Mixed {
			exclusionReasons = append(exclusionReasons, "mixed_models")
		}
		if res.WrongGate {
			exclusionReasons = append(exclusionReasons, "wrong_gate")
		}
		eligible := len(exclusionReasons) == 0
		provisional := !eligible || res.Cost.Basis == "provisional_proxy"

		// Preserve all existing short aliases alongside canonical v2.2 fields.
		scoreOut := map[string]any{
			"scoring_version":    scoring,
			"total":              res.Total,
			"human":              res.Human,
			"craft":              res.Craft,
			"turing":             res.Turing,
			"gate":               res.Gate,
			"perf":               res.Perf,
			"speed":              res.Speed,
			"efficiency":         res.Efficiency,
			"orch":               0,
			"score_human":        res.Human,
			"score_craft":        res.Craft,
			"score_craft_cold":   res.CraftCold,
			"score_turing":       res.Turing,
			"score_gate":         res.Gate,
			"score_perf":         res.Perf,
			"score_speed":        res.Speed,
			"score_efficiency":   res.Efficiency,
			"score_orch":         0,
			"score_automation":   res.AutomationTotal,
			"score_low":          res.TotalLow,
			"score_high":         res.TotalHigh,
			"craft_source":       res.CraftSource,
			"judge_count":        judgeCount,
			"judge_models":       judgeModels,
			"judge_status":       judgeStatus,
			"judge_valid":        res.JudgeValid,
			"judge_score":        judgeScorePtr,
			"wall_valid":         res.WallValid,
			"cost_valid":         res.Cost.Valid,
			"cost_documented":    res.Cost.Documented,
			"cost_effective_usd": costEffPtr,
			"cost_source_raw":    res.Cost.SourceRaw,
			"missing_started_at": res.MissingStartedAt,
			"provisional":        provisional,
			"eligible":           eligible,
			"exclusion_reasons":  exclusionReasons,
			"cost_basis":         res.Cost.Basis,
			"cost_coverage":      costCov,
			"wall_coverage":      wallCov,
			"rt_source":          res.RTSource,
			"distinct_voters":    res.DistinctVot,
			"avg_realism_tier":   avgTier,
			"tier_votes":         res.TierVotes,
			"fooled_count":       res.FooledCount,
			"fooling_total":      res.RealityVotes,
			"fooling_rate":       foolRate,
			"fooling_ci_low":     foolLo,
			"fooling_ci_high":    foolHi,
			"reality_votes":      res.RealityVotes,
			"vote_cutoff_at":     voteCutoff.UTC().Format(time.RFC3339Nano),
		}
		var pubJudge *runstore.JudgeReport
		if jValid, _, _ := validateStoredJudgeForV22(&b); jValid {
			pubJudge = pub.Judge
		}
		out["judge"], out["score"] = pubJudge, scoreOut
		if scoring == scoringVersionV23 {
			verdict := currentSeason.Panel.judge(&b)
			scoreOut["judge_panel"] = verdict.panel
			out["judges"] = verdict.reports
			scoreOut["energy_status"] = scored.corrections.energyStatus(stored, b.Meta)
			scoreOut["usage"] = publicBundle(&b).Meta.Usage
			scoreOut["mixed_models"] = res.Mixed
			if category := failureCategory(b); category != "" && category != unevaluated {
				scoreOut["failure_category"] = category
			}
			scoreOut["corrections"] = scored.corrections.notes(b.Meta)
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	// Suite 1.0 (frozen, byte-for-byte unchanged)
	row := LeaderboardRow{Rating: 1000}
	if b.Eval != nil {
		if b.Eval.Passed {
			row.PassRate = 100
		}
		if !b.Eval.SoftwareGL {
			row.AvgFPS = b.Eval.AvgFPS
			if b.Eval.Realtime != nil && *b.Eval.Realtime {
				row.IsRealtime = true
			}
		}
	}
	var tot, fooled, tierN int
	var tierSum float64
	if rvs, err := s.opts.Store.ListRealityVotes(b.Meta.Task); err == nil {
		for _, rv := range rvs {
			if rv.ClipID == b.Meta.ID || rv.ClipID == pub.Meta.ID {
				tot++
				if rv.RealismTier == 5 || (rv.RealismTier == 0 && rv.Guess == "real") {
					fooled++
				}
				if rv.RealismTier >= 1 && rv.RealismTier <= 5 {
					tierSum += float64(rv.RealismTier)
					tierN++
				}
			}
		}
	}
	if vs, err := s.opts.Store.ListVotes(b.Meta.Task); err == nil {
		for _, v := range ratedVotes(vs) {
			if v.RunA == b.Meta.ID || v.RunA == pub.Meta.ID {
				tot++
				if v.FooledA {
					fooled++
				}
				switch v.Outcome {
				case "A":
					row.Wins++
				case "B":
					row.Losses++
				case "tie":
					row.Ties++
				}
				row.Votes++
			} else if v.RunB == b.Meta.ID || v.RunB == pub.Meta.ID {
				tot++
				if v.FooledB {
					fooled++
				}
				switch v.Outcome {
				case "B":
					row.Wins++
				case "A":
					row.Losses++
				case "tie":
					row.Ties++
				}
				row.Votes++
			}
		}
	}
	if tierN > 0 {
		row.TierVotes = tierN
		row.AvgRealismTier = math.Round((tierSum/float64(tierN))*100) / 100
	}
	if tot > 0 {
		p, lo, hi := wilson95(fooled, tot)
		row.RealityVotes = tot
		row.FoolingTotal = tot
		row.FooledCount = fooled
		row.FoolingRate = roundPct(p)
		row.FoolingCILow = roundPct(lo)
		row.FoolingCIHigh = roundPct(hi)
	}
	computeRealismScore(&row)
	var legacyJudge *runstore.JudgeReport
	if pub.Judge != nil {
		jr := *pub.Judge
		jr.OverallMissing = false
		legacyJudge = &jr
	}
	out["judge"] = legacyJudge
	out["score"] = map[string]any{
		"total":            row.Score,
		"human":            row.ScoreHuman,
		"craft":            row.ScoreCraft,
		"turing":           row.ScoreTuring,
		"gate":             row.ScoreGate,
		"perf":             row.ScorePerf,
		"speed":            row.ScoreSpeed,
		"orch":             row.ScoreOrch,
		"avg_realism_tier": row.AvgRealismTier,
		"tier_votes":       row.TierVotes,
		"fooling_rate":     row.FoolingRate,
		"fooling_ci_low":   row.FoolingCILow,
		"fooling_ci_high":  row.FoolingCIHigh,
		"reality_votes":    row.RealityVotes,
	}
	writeJSON(w, http.StatusOK, out)
}

// computeRealismScore computes the headline 0–10,000 Realism-Bench score from the 3 axes:
//   - Gate Conformance (0–2,500): Zero-Asset + Rail + 4-Probe Determinism + Counterfactual + 3D Off-Rail
//   - Real-Time Graphics (0–1,500): smooth 0..60 FPS HW scaling (0–1,200) + Real-Time badge bonus (+300)
//   - Human Realism (0–6,000):
//   - Visual Realism Craft (0–3,000): 1–5 Realism Ladder (0–2,000) + A/B Craft Preference (0–1,000)
//   - Reality Fooling / Turing Bonus (0–3,000): strict explicit Fooled-Me % up to 50% ceiling
func computeRealismScore(r *LeaderboardRow) {
	gate := int(math.Round(math.Max(0, math.Min(100, r.PassRate)) / 100.0 * 2500.0))

	perf := 0
	if r.AvgFPS > 0 {
		fpsFrac := math.Min(1.0, r.AvgFPS/60.0)
		perf = int(math.Round(fpsFrac * 1200.0))
	}
	if r.IsRealtime {
		perf += 300
	}
	if perf > 1500 {
		perf = 1500
	}

	foolTotal := r.FoolingTotal
	if foolTotal == 0 {
		foolTotal = r.RealityVotes
	}
	craft, turing := computeHumanScoreV2(r.TierVotes, r.AvgRealismTier, r.Wins, r.Losses, r.Ties, r.Rating, foolTotal, r.FoolingRate)

	r.ScoreGate = gate
	r.ScorePerf = perf
	r.ScoreCraft = craft
	r.ScoreTuring = turing
	r.ScoreHuman = craft + turing
	r.Score = gate + perf + craft + turing
}

// computeHumanScoreV2 separates Visual Craft (0..3,000) from strict Reality Fooling (0..3,000).
// Critically: losing an A/B battle never grants free points (0W, 0T => 0 craft arena points),
// and winning an A/B battle never counts as fooling a human for real camera footage.
func computeHumanScoreV2(
	tierVotes int, avgTier float64,
	arenaWins, arenaLosses, arenaTies int, ratingVal float64,
	foolTotal int, foolingRate float64,
) (craft int, turing int) {
	craftTier := 0.0
	if tierVotes > 0 && avgTier >= 1.0 {
		frac := math.Max(0, math.Min(1.0, (avgTier-1.0)/4.0))
		craftTier = frac * 2000.0
	}
	craftArena := 0.0
	decided := arenaWins + arenaLosses + arenaTies
	if decided > 0 && (arenaWins > 0 || arenaTies > 0) {
		winRate := (float64(arenaWins) + 0.5*float64(arenaTies)) / float64(decided)
		eloProb := 1.0 / (1.0 + math.Exp(-(ratingVal-1000.0)/120.0))
		blended := 0.5*winRate + 0.5*eloProb
		// Shrink small sample sizes so 1 win gives a modest signal, growing with evidence
		conf := float64(decided) / (float64(decided) + 2.0)
		craftArena = math.Max(0, math.Min(1.0, blended*conf)) * 1000.0
	}
	craft = int(math.Round(craftTier + craftArena))
	if craft > 3000 {
		craft = 3000
	}
	if foolTotal > 0 && foolingRate > 0 {
		// 50% fooled = indistinguishable from real camera footage -> full 3,000 Turing bonus
		turing = int(math.Round(math.Min(1.0, foolingRate/50.0) * 3000.0))
	}
	if turing > 3000 {
		turing = 3000
	}
	return craft, turing
}

func inferProvider(harness, model string, isLocal bool) string {
	m := strings.ToLower(strings.TrimSpace(model))
	h := strings.ToLower(strings.TrimSpace(harness))
	switch {
	case strings.Contains(m, "claude") || strings.Contains(m, "anthropic") || h == "claude":
		return "Anthropic"
	case strings.Contains(m, "gpt-") || strings.Contains(m, "openai") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4") || h == "codex":
		return "OpenAI"
	case strings.Contains(m, "gemini") || strings.Contains(m, "google") || h == "agy" || h == "gemini":
		return "Google"
	case strings.Contains(m, "deepseek"):
		return "DeepSeek"
	case strings.Contains(m, "qwen") || strings.Contains(m, "alibaba"):
		return "Alibaba"
	case strings.Contains(m, "inkling") || strings.Contains(m, "thinkingmachines"):
		return "Thinking Machines"
	case strings.Contains(m, "llama") || strings.Contains(m, "meta") || strings.Contains(m, "muse"):
		return "Meta"
	case strings.Contains(m, "grok") || strings.Contains(m, "xai"):
		return "xAI"
	case strings.Contains(m, "mistral"):
		return "Mistral"
	case strings.Contains(m, "kimi") || strings.Contains(m, "moonshot"):
		return "Kimi"
	case strings.Contains(m, "nemotron") || strings.Contains(m, "nvidia"):
		return "NVIDIA"
	case isLocal:
		return "Local"
	default:
		return "Other"
	}
}

// evalTechScore computes frozen Suite 1.0 technical score: Gate 2,500 + Perf 1,500 (1,200 FPS + 300 Realtime).
func evalTechScore(ev *runstore.EvalReport) (passed bool, gate int, perf int, avgFPS float64) {
	if ev == nil {
		return false, 0, 0, 0
	}
	passed = ev.Passed
	avgFPS = ev.AvgFPS
	if passed {
		gate = 2500
	}
	if !ev.SoftwareGL {
		if ev.AvgFPS > 0 {
			fpsFrac := math.Min(1.0, ev.AvgFPS/60.0)
			perf = int(math.Round(fpsFrac * 1200.0))
		}
		if ev.Realtime != nil && *ev.Realtime {
			perf += 300
		}
		if perf > 1500 {
			perf = 1500
		}
	}
	return passed, gate, perf, avgFPS
}

// sceneRunSelectionScore computes the frozen Suite 1.0 per-run technical selection score.
func sceneRunSelectionScore(b runstore.RunBundle) (passed bool, tech int, fps float64) {
	passed, gate, perf, fps := evalTechScore(b.Eval)
	return passed, gate + perf, fps
}

func isBetterSceneRun(cur *runstore.RunBundle, curPassed bool, curTech int, curFPS float64, cand runstore.RunBundle, candPassed bool, candTech int, candFPS float64) bool {
	if cur == nil {
		return true
	}
	if candPassed != curPassed {
		return candPassed
	}
	if candTech != curTech {
		return candTech > curTech
	}
	if candFPS != curFPS {
		return candFPS > curFPS
	}
	return cand.Meta.EndedAt.After(cur.Meta.EndedAt)
}

// --- Blind Pairwise A/B Arena (/api/v1/arena/*) ---

func canonicalPairKey(task, seg, sysA, sysB string) string {
	if seg == "" {
		seg = "full"
	}
	if sysA > sysB {
		sysA, sysB = sysB, sysA
	}
	return task + "|" + seg + "|" + sysA + "||" + sysB
}

func (s *Server) handleArenaPair(w http.ResponseWriter, r *http.Request) {
	// The pair ID is single-use and tied to this voter: never let a cache replay it.
	w.Header().Set("Cache-Control", "no-store")
	suiteFilter := strings.TrimSpace(r.URL.Query().Get("suite"))
	taskFilter := strings.TrimSpace(r.URL.Query().Get("task"))
	vid, ok := s.resolveVoter(w, r, false)
	if !ok {
		return
	}
	voter := strings.TrimSpace(r.URL.Query().Get("voter"))
	if vid.verified {
		voter = vid.voter // a verified voter's history is keyed by their hash, never a client value
	}
	allowRepeats := r.URL.Query().Get("allow_repeats") == "1" || r.URL.Query().Get("allow_repeats") == "true"

	rawRuns, err := s.opts.Store.List(taskFilter)
	if err != nil {
		code, msg := publicLoadError(r, err)
		writeErr(w, code, msg)
		return
	}
	realTakes, _ := s.opts.Store.ListRealTakes(taskFilter)
	allVotes, _ := s.opts.Store.ListVotes(taskFilter)

	// Blind clips have no ?scoring=, so they tell setups apart as the default version does.
	arenaKeyForRun := func(b runstore.RunBundle) string {
		if effectiveSuiteVersion(b.Meta.SuiteVersion) == tasks.SuiteVersionV2 {
			return setupKeyOf(defaultScoringVersion)(b.Meta)
		}
		return b.Meta.SystemKey()
	}

	// Map every run ID to its config/system key (for tallying previous votes across re-runs)
	runToSys := map[string]string{}
	for _, b := range rawRuns {
		runToSys[b.Meta.ID] = arenaKeyForRun(b)
	}
	for _, rt := range realTakes {
		runToSys["real:"+rt.ID] = "real:" + rt.ID
	}

	globalPairVotes := map[string]int{}
	voterSeenPairs := map[string]bool{}
	for _, v := range allVotes {
		if suiteFilter != "" && suiteFilter != "all" && strings.TrimSpace(v.SuiteVersion) != "" && strings.TrimSpace(v.SuiteVersion) != suiteFilter {
			continue
		}
		sa := runToSys[v.RunA]
		if sa == "" {
			sa = v.RunA
		}
		sb := runToSys[v.RunB]
		if sb == "" {
			sb = v.RunB
		}
		if sa == sb {
			continue
		}
		pk := canonicalPairKey(v.Task, v.Segment, sa, sb)
		if countsInRating(v) {
			globalPairVotes[pk]++
		}
		if voter != "" && v.Voter == voter && runstore.IsVerifiedVoterTier(v.VoterTier) == vid.verified {
			voterSeenPairs[pk] = true
		}
	}

	// Pin attempts per (task, configuration, suite):
	// - Suite 2.0: pin earliest-start-then-ID BEFORE visibility and video checks so hidden failed
	//   earliest attempts are suppressed WITHOUT promoting a later passing retry (HIGH #3).
	// - Suite 1.0: keep legacy visibility-filtered best valid-video selection unchanged.
	type bestEntry struct {
		run    runstore.RunBundle
		passed bool
		tech   int
		fps    float64
	}
	v2PinnedByTaskCfg := map[string]map[string]*runstore.RunBundle{}
	bestByTaskSys := map[string]map[string]bestEntry{}
	for _, b := range rawRuns {
		sv := effectiveSuiteVersion(b.Meta.SuiteVersion)
		if suiteFilter != "" && suiteFilter != "all" && sv != suiteFilter {
			continue
		}
		if sv == tasks.SuiteVersionV2 {
			byCfg, ok := v2PinnedByTaskCfg[b.Meta.Task]
			if !ok {
				byCfg = map[string]*runstore.RunBundle{}
				v2PinnedByTaskCfg[b.Meta.Task] = byCfg
			}
			ck := arenaKeyForRun(b)
			if isEarlierPinnedAttemptV22(byCfg[ck], b) {
				bCopy := b
				byCfg[ck] = &bCopy
			}
			continue
		}
		if !s.isRunVisible(b) {
			continue
		}
		if b.Eval == nil || b.Eval.VideoFile == "" {
			continue
		}
		if !s.hasValidRunVideo(b, b.Eval.VideoFile) {
			continue
		}
		passed, tech, fps := sceneRunSelectionScore(b)
		bySys, ok := bestByTaskSys[b.Meta.Task]
		if !ok {
			bySys = map[string]bestEntry{}
			bestByTaskSys[b.Meta.Task] = bySys
		}
		sk := b.Meta.SystemKey() + "\x00" + sv
		cur, exists := bySys[sk]
		var curPtr *runstore.RunBundle
		if exists {
			rCopy := cur.run
			curPtr = &rCopy
		}
		if isBetterSceneRun(curPtr, cur.passed, cur.tech, cur.fps, b, passed, tech, fps) {
			bySys[sk] = bestEntry{run: b, passed: passed, tech: tech, fps: fps}
		}
	}
	for tid, byCfg := range v2PinnedByTaskCfg {
		for ck, pinned := range byCfg {
			if pinned == nil || !s.isRunVisible(*pinned) || pinned.Eval == nil || pinned.Eval.VideoFile == "" {
				continue
			}
			if !s.hasValidRunVideo(*pinned, pinned.Eval.VideoFile) {
				continue
			}
			bySys, ok := bestByTaskSys[tid]
			if !ok {
				bySys = map[string]bestEntry{}
				bestByTaskSys[tid] = bySys
			}
			bySys[ck+"\x00"+tasks.SuiteVersionV2] = bestEntry{run: *pinned, passed: pinned.Eval.Passed}
		}
	}

	byTaskReal := map[string][]runstore.RealTake{}
	for _, rt := range realTakes {
		if suiteFilter != "" && suiteFilter != "all" && effectiveSuiteVersion(rt.SuiteVersion) != suiteFilter {
			continue
		}
		if s.hasValidRealTakeVideo(rt) {
			byTaskReal[rt.Task] = append(byTaskReal[rt.Task], rt)
		}
	}

	type pairCand struct {
		key      string
		suiteVer string
		task     string
		seg      string
		sideA    arenaSide
		sideB    arenaSide
	}
	var allCands []pairCand

	for tid, bySys := range bestByTaskSys {
		var aiRuns []runstore.RunBundle
		for _, e := range bySys {
			aiRuns = append(aiRuns, e.run)
		}
		sort.Slice(aiRuns, func(i, j int) bool {
			svI, svJ := effectiveSuiteVersion(aiRuns[i].Meta.SuiteVersion), effectiveSuiteVersion(aiRuns[j].Meta.SuiteVersion)
			if svI != svJ {
				return svI < svJ
			}
			kI, kJ := arenaKeyForRun(aiRuns[i]), arenaKeyForRun(aiRuns[j])
			if kI != kJ {
				return kI < kJ
			}
			return aiRuns[i].Meta.ID < aiRuns[j].Meta.ID
		})

		// 1. All unique AI vs AI pairs strictly WITHIN the same suite version (HIGH #2)
		for i := 0; i < len(aiRuns); i++ {
			for j := i + 1; j < len(aiRuns); j++ {
				a, b := aiRuns[i], aiRuns[j]
				svA := effectiveSuiteVersion(a.Meta.SuiteVersion)
				svB := effectiveSuiteVersion(b.Meta.SuiteVersion)
				if svA != svB {
					continue
				}
				segs := s.sharedSegments(a, b)
				for _, seg := range segs {
					vidA, segA := s.pickRunVideo(a, seg)
					vidB, _ := s.pickRunVideo(b, seg)
					if vidA == "" || vidB == "" {
						continue
					}
					aCopy, bCopy := a, b
					allCands = append(allCands, pairCand{
						key:      canonicalPairKey(tid, segA, arenaKeyForRun(a), arenaKeyForRun(b)),
						suiteVer: svA,
						task:     tid,
						seg:      segA,
						sideA:    arenaSide{IsReal: false, ClipID: aCopy.Meta.ID, VideoRel: vidA, Run: &aCopy},
						sideB:    arenaSide{IsReal: false, ClipID: bCopy.Meta.ID, VideoRel: vidB, Run: &bCopy},
					})
				}
			}
		}

		// 2. All unique AI vs Reality pairs strictly WITHIN matching effective suite version (HIGH #2)
		for _, rt := range byTaskReal[tid] {
			rtSV := effectiveSuiteVersion(rt.SuiteVersion)
			for _, ai := range aiRuns {
				aiSV := effectiveSuiteVersion(ai.Meta.SuiteVersion)
				if rtSV != aiSV {
					continue
				}
				aiCopy := ai
				rtCopy := rt
				aiVid, seg := s.pickRunVideo(ai, rt.Segment)
				if aiVid == "" {
					continue
				}
				realClipID := "real:" + rtCopy.ID
				allCands = append(allCands, pairCand{
					key:      canonicalPairKey(tid, seg, arenaKeyForRun(ai), realClipID),
					suiteVer: aiSV,
					task:     tid,
					seg:      seg,
					sideA:    arenaSide{IsReal: true, ClipID: realClipID, VideoRel: rtCopy.VideoFile, RealTake: &rtCopy},
					sideB:    arenaSide{IsReal: false, ClipID: aiCopy.Meta.ID, VideoRel: aiVid, Run: &aiCopy},
				})
			}
		}
	}

	totalPairs := len(allCands)
	if totalPairs == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"available":       false,
			"all_done":        false,
			"total_pairs":     0,
			"judged_by_voter": 0,
			"remaining":       0,
			"reason":          "Need at least 2 distinct models with showcase.mp4 (or 1 AI run + 1 real camera take) on the same scene to start a blind A/B battle.",
		})
		return
	}

	mark, openKey := voterMark(vid, voter), "" // see handOut
	s.mu.Lock()
	if p := s.pairs[r.URL.Query().Get("after")]; p != nil && p.HandOut.leaveOut(mark, p.Voted) {
		openKey = p.Key
	}
	s.mu.Unlock()

	var eligible []pairCand
	judgedCount := 0
	for _, c := range allCands {
		if voterSeenPairs[c.key] {
			judgedCount++
			if !allowRepeats {
				continue
			}
		}
		if c.key != openKey {
			eligible = append(eligible, c)
		}
	}
	remaining := totalPairs - judgedCount
	if len(eligible) == 0 && remaining > 0 {
		// The counts already say this much: only the open one is left.
		writeJSON(w, http.StatusOK, map[string]any{
			"available":       false,
			"all_done":        false,
			"total_pairs":     totalPairs,
			"judged_by_voter": judgedCount,
			"remaining":       remaining,
			"reason":          "The pair you have open is the last one.",
		})
		return
	}
	if len(eligible) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"available":       false,
			"all_done":        true,
			"total_pairs":     totalPairs,
			"judged_by_voter": judgedCount,
			"remaining":       0,
			"reason":          fmt.Sprintf("You've judged all %d unique A/B matchups for this filter! Check the updated Leaderboard or switch scenes.", totalPairs),
		})
		return
	}

	// Prioritize least-voted matchups globally for balanced Bradley-Terry coverage
	minVotes := math.MaxInt
	for _, c := range eligible {
		if vc := globalPairVotes[c.key]; vc < minVotes {
			minVotes = vc
		}
	}
	var best []pairCand
	for _, c := range eligible {
		if globalPairVotes[c.key] == minVotes {
			best = append(best, c)
		}
	}
	chosen := best[mrand.IntN(len(best))]

	// Randomize left/right presentation to eliminate positional bias
	sideA, sideB := chosen.sideA, chosen.sideB
	if mrand.IntN(2) == 1 {
		sideA, sideB = sideB, sideA
	}

	pairID := randomHex(12)
	light := s.lightTogether(sideA, sideB) && s.takesHaveLight(realTakes)
	s.mu.Lock()
	cutoff := time.Now().Add(-2 * time.Hour)
	for k, p := range s.pairs {
		if p.CreatedAt.Before(cutoff) {
			delete(s.pairs, k)
		}
	}
	s.pairs[pairID] = &blindPair{
		ID:           pairID,
		Key:          chosen.key,
		Light:        light,
		SuiteVersion: chosen.suiteVer,
		Task:         chosen.task,
		Segment:      chosen.seg,
		SideA:        sideA,
		SideB:        sideB,
		CreatedAt:    time.Now(),
		HandOut:      handOut{voter: mark},
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"available":       true,
		"all_done":        false,
		"pair_id":         pairID,
		"suite_version":   chosen.suiteVer,
		"task":            chosen.task,
		"segment":         chosen.seg,
		"side_a":          map[string]string{"video_url": "/api/v1/arena/video/" + pairID + "/a"},
		"side_b":          map[string]string{"video_url": "/api/v1/arena/video/" + pairID + "/b"},
		"light":           light,
		"total_pairs":     totalPairs,
		"judged_by_voter": judgedCount,
		"remaining":       remaining,
	})
}

func (s *Server) sharedSegments(a, b runstore.RunBundle) []string {
	if a.Eval != nil && b.Eval != nil && len(a.Eval.SegmentVideos) > 0 && len(b.Eval.SegmentVideos) > 0 {
		setB := map[string]bool{}
		for _, rel := range b.Eval.SegmentVideos {
			if !s.hasValidRunVideo(b, rel) {
				continue
			}
			base := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
			setB[base] = true
		}
		var shared []string
		for _, rel := range a.Eval.SegmentVideos {
			if !s.hasValidRunVideo(a, rel) {
				continue
			}
			base := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
			if setB[base] {
				shared = append(shared, base)
			}
		}
		if len(shared) > 0 {
			return shared
		}
	}
	return []string{""}
}

func (s *Server) pickRunVideo(b runstore.RunBundle, wantSeg string) (string, string) {
	if wantSeg != "" && b.Eval != nil {
		for _, rel := range b.Eval.SegmentVideos {
			if !s.hasValidRunVideo(b, rel) {
				continue
			}
			base := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
			if base == wantSeg {
				return rel, base
			}
		}
	}
	if b.Eval != nil && s.hasValidRunVideo(b, b.Eval.VideoFile) {
		return b.Eval.VideoFile, "full"
	}
	return "", ""
}

func (s *Server) handleArenaMedia(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/arena/video/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		writeErr(w, http.StatusBadRequest, "invalid arena video path")
		return
	}
	pairID, sideName := parts[0], parts[1]
	p, ok := s.openPair(pairID, s.filmVoter(r))
	if !ok {
		w.Header().Set("Cache-Control", "no-store")
		writeErr(w, http.StatusNotFound, "pair not found")
		return
	}
	var side arenaSide
	switch sideName {
	case "a":
		side = p.SideA
	case "b":
		side = p.SideB
	default:
		writeErr(w, http.StatusBadRequest, "side must be a or b")
		return
	}
	if _, ok := s.resolveBlindRun(p.SideA); !ok {
		w.Header().Set("Cache-Control", "no-store")
		writeErr(w, http.StatusNotFound, "video unavailable")
		return
	}
	if _, ok := s.resolveBlindRun(p.SideB); !ok {
		w.Header().Set("Cache-Control", "no-store")
		writeErr(w, http.StatusNotFound, "video unavailable")
		return
	}
	s.serveBlindVideo(w, r, side, p.Light)
}

func (s *Server) handleArenaVote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	vid, ok := s.resolveVoter(w, r, true)
	if !ok {
		return
	}
	var req struct {
		PairID  string `json:"pair_id"`
		Outcome string `json:"outcome"` // "A" | "B" | "tie" | "both_bad"
		FooledA bool   `json:"fooled_a"`
		FooledB bool   `json:"fooled_b"`
		Voter   string `json:"voter"`
		VoteKey string `json:"vote_key"`
		Layout  string `json:"layout"` // "stacked" | "side"
		WatchMs int64  `json:"watch_ms"`
	}
	if !decodeVoteBody(w, r, &req) {
		return
	}
	if !voteFieldsWithinLimit(w, map[string]string{"pair_id": req.PairID, "outcome": req.Outcome, "voter": req.Voter, "vote_key": req.VoteKey}) {
		return
	}
	switch req.Outcome {
	case "A", "B", "tie", "both_bad":
	default:
		writeErr(w, http.StatusBadRequest, "outcome must be A, B, tie, or both_bad")
		return
	}

	voter := strings.TrimSpace(req.Voter)
	if vid.verified {
		voter = vid.voter
	}
	p, ok := s.openPair(req.PairID, voterMark(vid, voter))
	if !ok {
		writeErr(w, http.StatusNotFound, "pair expired or not found")
		return
	}
	if voter == "" {
		voter = nobody
	}
	// Everything that reads runs or old votes comes before the lock.
	liveRunA, okA := s.resolveBlindRun(p.SideA)
	liveRunB, okB := s.resolveBlindRun(p.SideB)
	if !okA || !okB {
		writeErr(w, http.StatusNotFound, "pair expired or not found")
		return
	}
	d, err := s.feedData()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not check earlier votes")
		return
	}
	vote := runstore.VoteRecord{
		ID:           randomHex(8),
		SuiteVersion: p.SuiteVersion,
		Task:         p.Task,
		Segment:      p.Segment,
		RunA:         p.SideA.ClipID,
		RunB:         p.SideB.ClipID,
		IsRealA:      p.SideA.IsReal,
		IsRealB:      p.SideB.IsReal,
		Outcome:      req.Outcome,
		FooledA:      req.FooledA,
		FooledB:      req.FooledB,
		Voter:        voter,
		ArenaID:      votingArenaID,
		VoterTier:    vid.tier,
		Light:        p.Light,
		CreatedAt:    time.Now().UTC(),
	}
	if p.Nonce != nil {
		vote.Round, vote.Pair, vote.Key = p.Round, hex.EncodeToString(p.Nonce[:]), req.VoteKey
		if req.Layout == "stacked" || req.Layout == "side" {
			vote.Layout = req.Layout
		}
		if req.WatchMs > 0 && req.WatchMs <= time.Hour.Milliseconds() {
			vote.WatchMs = req.WatchMs
		}
	}
	vote, refused, err := s.recordVote(p, d, vote)
	if err != nil {
		writeStoreErr(w, r, "could not store the vote", err)
		return
	}
	if refused != "" {
		writeErr(w, http.StatusConflict, refused)
		return
	}
	reveal := map[string]any{
		"recorded":    true,
		"vote_id":     vote.ID,
		"outcome":     vote.Outcome,
		"voter_tier":  vote.VoterTier,
		"fooled_a":    vote.FooledA,
		"fooled_b":    vote.FooledB,
		"is_real_a":   p.SideA.IsReal,
		"is_real_b":   p.SideB.IsReal,
		"reveal_a":    publicBundle(liveRunA),
		"reveal_b":    publicBundle(liveRunB),
		"real_take_a": p.SideA.RealTake,
		"real_take_b": p.SideB.RealTake,
	}
	if p.Nonce != nil {
		reveal["others"] = otherVoters(s.votes.on(filmsOf(vote)), vote)
	}
	writeJSON(w, http.StatusOK, reveal)
}

// recordVote stores a vote unless its pair was judged before, or its verified voter knows the
// matchup. The same vote sent again carries the same key: it is not stored again, and the stored
// one is returned. The lock covers only what decides that and the new line. The votes are read inside
// it, so a vote that somebody else has stored a moment ago counts, too.
func (s *Server) recordVote(p *blindPair, d *feedData, vote runstore.VoteRecord) (stored runstore.VoteRecord, refused string, err error) {
	s.arenaVoteMu.Lock()
	defer s.arenaVoteMu.Unlock()
	if err := s.votes.update(); err != nil {
		return vote, "", err
	}
	if p.Nonce != nil {
		// The stored votes decide, so nothing can forget that a pair was judged.
		if old, ok := s.votes.answer(*p.Nonce); ok {
			if old.Key != "" && old.Key == vote.Key {
				return old, "", nil
			}
			return old, "pair already voted", nil
		}
	} else if p.Voted {
		return vote, "pair already voted", nil
	}
	if runstore.IsVerifiedVoterTier(vote.VoterTier) && d.duplicate(s.votes.of(ballotOwner(true, vote.Voter)), p) {
		return vote, "you already voted on this matchup", nil
	}
	if err := s.votes.append(vote); err != nil {
		return vote, "", err
	}
	s.mu.Lock()
	p.Voted = true
	s.mu.Unlock()
	return vote, "", nil
}

// submitMemory is how much of a submission is held in memory. Files beyond it go to the
// temporary folder.
var submitMemory int64 = 512 << 20

func (s *Server) handleSubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if !s.opts.AllowSubmit {
		writeErr(w, http.StatusForbidden, "submissions disabled on this server")
		return
	}
	if s.opts.SubmitToken != "" {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if auth != s.opts.SubmitToken {
			writeErr(w, http.StatusUnauthorized, "invalid submission token")
			return
		}
	}
	defer s.runsChanged()
	if r.ContentLength > maxRunBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, runFullText())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRunBytes)
	if err := r.ParseMultipartForm(submitMemory); err != nil {
		if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, runFullText())
			return
		}
		if errors.Is(err, multipart.ErrMessageTooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "the text fields of the submission are too large")
			return
		}
		if pathErr := (*os.PathError)(nil); errors.As(err, &pathErr) {
			writeStoreErr(w, r, "failed to store submission", err)
			return
		}
		writeErr(w, http.StatusBadRequest, "invalid multipart form: "+err.Error())
		return
	}
	query := r.URL.Query()
	if query.Has("meta") || (r.MultipartForm != nil && len(r.MultipartForm.File["meta"]) > 0) {
		writeErr(w, http.StatusBadRequest, "meta must be sent as a single multipart form field")
		return
	}
	var metaVals []string
	if r.MultipartForm != nil {
		metaVals = r.MultipartForm.Value["meta"]
	}
	if len(metaVals) == 0 || strings.TrimSpace(metaVals[0]) == "" {
		writeErr(w, http.StatusBadRequest, "missing meta JSON")
		return
	}
	if len(metaVals) != 1 {
		writeErr(w, http.StatusBadRequest, "meta must be sent as a single multipart form field")
		return
	}
	metaRaw := metaVals[0]
	for _, name := range []string{"meta", "eval"} {
		if v := r.MultipartForm.Value[name]; len(v) > 0 && len(v[0]) > maxReportBytes {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the %s field is larger than %d MB", name, maxReportBytes>>20))
			return
		}
	}
	var meta runstore.RunMeta
	if err := decodeSingleJSON(metaRaw, &meta); err != nil || meta.Task == "" || meta.User == "" || meta.Harness == "" {
		writeErr(w, http.StatusBadRequest, "meta must include task, user, harness, and model")
		return
	}
	if !runstore.ValidTaskName(meta.Task) {
		writeErr(w, http.StatusBadRequest, "invalid task name")
		return
	}
	if meta.SuiteVersion == "" {
		meta.SuiteVersion = "1.0"
	}
	if err := meta.CheckNames(); err != nil {
		writeErr(w, http.StatusBadRequest, "submission rejected: "+err.Error())
		return
	}
	// Only the server derives comparison aliases, from the transmitted model, recipe and
	// producing route. A client-supplied route is kept only as one more comparison identity
	// (sanitizing canonicalizes it and adds it to the aliases); it never replaces the model.
	meta.ModelAliases = nil
	if strings.TrimSpace(meta.ProducingRoute) == "" {
		meta.ProducingRoute = meta.Model
	}
	if err := meta.Usage.CheckModelsServed(); err != nil {
		writeErr(w, http.StatusBadRequest, "submission rejected: "+err.Error())
		return
	}
	rawMeta := meta
	meta = runstore.SanitizeMetaForPublic(meta)
	meta.PublicID = "" // only the server pins a public alias

	// Fail-closed publication gate: reject placeholder/unresolved model names and any missing,
	// duplicate, query-string, file-part, malformed, or failing eval report before touching disk
	// (zero orphan run directories).
	if !isPublishableModel(rawMeta, meta) {
		writeErr(w, http.StatusUnprocessableEntity, "submission rejected: model must name a specific model, not a placeholder")
		return
	}
	if meta.Failure != nil {
		s.submitFailure(w, r, meta)
		return
	}
	if query.Has("eval") || (r.MultipartForm != nil && len(r.MultipartForm.File["eval"]) > 0) {
		writeErr(w, http.StatusUnprocessableEntity, "submission rejected: only valid passing runs (eval.passed=true) may be published")
		return
	}
	var evalVals []string
	if r.MultipartForm != nil {
		evalVals = r.MultipartForm.Value["eval"]
	}
	if len(evalVals) != 1 {
		writeErr(w, http.StatusUnprocessableEntity, "submission rejected: only valid passing runs (eval.passed=true) may be published")
		return
	}
	evalRaw := strings.TrimSpace(evalVals[0])
	var ev runstore.EvalReport
	if evalRaw == "" || decodeSingleJSON(evalRaw, &ev) != nil || !ev.Passed {
		writeErr(w, http.StatusUnprocessableEntity, "submission rejected: only valid passing runs (eval.passed=true) may be published")
		return
	}
	if ev.StarterUnmodified {
		writeErr(w, http.StatusUnprocessableEntity, "submission rejected: unmodified starter scene (starter_unmodified=true) cannot be published")
		return
	}
	if got, want := ev.Gate(), expectedGate(meta); got != want {
		writeErr(w, http.StatusUnprocessableEntity, fmt.Sprintf(
			"submission rejected: the start time of this run asks for version %d of the checks, but its report is from version %d. Update realism-bench to the release of this server, evaluate the run again and publish it then", want, got))
		return
	}

	// Validate an attached judge report before anything touches disk, so a malformed or
	// self-judging report is refused without leaving an orphan run directory. A judge field
	// that is present but empty is a malformed report, not an absent one. The report is
	// compared against the submitted metadata as well as the sanitized one, because a recipe
	// replaces the submitted model route during sanitization.
	if query.Has("judge") || (r.MultipartForm != nil && len(r.MultipartForm.File["judge"]) > 0) {
		writeErr(w, http.StatusBadRequest, "judge must be sent as a single multipart form field")
		return
	}
	var judge *runstore.JudgeReport
	judgeSourceBound := false
	if r.MultipartForm != nil {
		if vals, present := r.MultipartForm.Value["judge"]; present {
			if len(vals) != 1 {
				writeErr(w, http.StatusBadRequest, "judge must be sent as a single multipart form field")
				return
			}
			jr, err := decodeJudgeReport(strings.NewReader(vals[0]))
			if err != nil {
				writeJudgeErr(w, err)
				return
			}
			// Validate source run_id binding BEFORE assigning a new cloud run ID so a wrong-ID
			// or unbound judge report can never be laundered into a valid judgment on upload (HIGH #4).
			srcID := strings.TrimSpace(rawMeta.ID)
			if jrID := strings.TrimSpace(jr.RunID); jrID != "" {
				if srcID == "" || (jrID != srcID && jrID != runstore.PublicRunID(rawMeta)) {
					writeErr(w, http.StatusBadRequest, "judge report run_id does not match submitted run")
					return
				}
				judgeSourceBound = true
			}
			for _, m := range []runstore.RunMeta{rawMeta, meta} {
				if err := validateJudgeReport(jr, m); err != nil {
					writeErr(w, http.StatusBadRequest, err.Error())
					return
				}
			}
			judge = &jr
		}
	}

	for _, kind := range []string{"video", "screenshots", "offrail", "segments"} {
		// A file without a name arrives as a text field. Any other name will do for the video.
		if len(r.MultipartForm.Value[kind]) > 0 || kind != "video" && slices.ContainsFunc(r.MultipartForm.File[kind], func(fh *multipart.FileHeader) bool {
			return storedName(fh.Filename) == ""
		}) {
			writeErr(w, http.StatusBadRequest, "missing or invalid file name in "+kind)
			return
		}
	}

	runID, dir, err := s.opts.Store.NewRunDir(meta.Task, meta.Harness, meta.Model)
	if err != nil {
		writeStoreErr(w, r, "failed to store submission", err)
		return
	}
	meta.ID, ev.RunID = runID, runID
	if judge != nil {
		judge.RunID = ""
		if judgeSourceBound || (effectiveSuiteVersion(meta.SuiteVersion) != tasks.SuiteVersionV2 && strings.TrimSpace(rawMeta.ID) == "") {
			judge.RunID = runID
		}
	}
	if err := s.saveSubmission(dir, r.MultipartForm.File, meta, ev, judge); err != nil {
		_ = os.RemoveAll(dir)
		writeSaveErr(w, r, "failed to store submission", err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":             true,
		"run_id":         runID,
		"url":            "/runs/" + runID,
		"chunked_upload": true,
	})
}

// storedName gives the name under which a file of a run is stored, or "" if the sent name cannot be used. A folder in
// front of the name does not matter.
func storedName(sent string) string {
	name := filepath.Base(strings.TrimSpace(sent)) // "." if it is empty
	if name == "." || name == ".." || name == string(filepath.Separator) || len(name) > 255 || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	return name
}

// saveSubmission fills the folder of a new run. It is a run only with meta.json, which comes last. The names of the
// files have been checked.
func (s *Server) saveSubmission(dir string, files map[string][]*multipart.FileHeader, meta runstore.RunMeta, ev runstore.EvalReport, judge *runstore.JudgeReport) error {
	save := func(target string, fh *multipart.FileHeader) error {
		f, err := fh.Open()
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = s.saveFile(dir, target, 0, fh.Size, f)
		return err
	}
	if video := files["video"]; len(video) > 0 {
		if err := save(filepath.Join(dir, "showcase.mp4"), video[0]); err != nil {
			return err
		}
	}
	for _, kind := range []string{"screenshots", "offrail", "segments"} {
		for _, fh := range files[kind] {
			if err := save(filepath.Join(dir, kind, storedName(fh.Filename)), fh); err != nil {
				return err
			}
		}
	}

	u := s.beginUpload(dir)
	defer u.end()
	u.run.mu.Lock()
	defer u.run.mu.Unlock()
	if err := u.saveJSON("eval.json", ev); err != nil {
		return err
	}
	if judge != nil {
		if err := u.saveJSON("judge.json", judge); err != nil {
			return err
		}
	}
	return u.saveJSON("meta.json", meta)
}

// decodeSingleJSON decodes exactly one JSON value from raw into dst, rejecting any trailing
// non-whitespace tokens.
func decodeSingleJSON(raw string, dst any) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

// decodeStrictSingleJSON decodes exactly one JSON value from raw into dst, rejecting both
// unknown object fields and any trailing non-whitespace tokens.
func decodeStrictSingleJSON(raw string, dst any) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

// isPublishableModel reports whether a submission's model identifies a concrete, non-placeholder
// model both after sanitization and in its authoritative raw source (Recipe.Model when declared,
// otherwise rawMeta.Model).
func isPublishableModel(rawMeta, sanitizedMeta runstore.RunMeta) bool {
	isConcrete := func(model string) bool {
		return judgeModelKeys(model) != nil && !runstore.IsPlaceholderModel(model)
	}
	if !isConcrete(sanitizedMeta.Model) {
		return false
	}
	if rawMeta.Recipe != nil && strings.TrimSpace(rawMeta.Recipe.Model) != "" {
		return isConcrete(rawMeta.Recipe.Model)
	}
	return isConcrete(rawMeta.Model)
}

// judgeEffortSuffixes are reasoning-effort or speed suffixes that name the same weights: every
// effort a harness accepts or runner telemetry records (minimal through ultra) plus "fast".
var judgeEffortSuffixes = []string{"-minimal", "-low", "-medium", "-high", "-xhigh", "-max", "-ultra", "-fast"}

// judgeModelKeys returns the comparable identities of a model route: its lowercased canonical
// name and its leaf segment (after the last "/"), each with effort suffixes stripped. It returns
// nil for an empty, whitespace-only, slash-only or "default" route, and for any route whose leaf
// is "default" ("local/default", "openai/default-high"), which names no particular model.
func judgeModelKeys(model string) []string {
	canon := strings.ToLower(runstore.CanonicalModel(model, nil, false))
	if canon == "" || canon == "default" {
		return nil
	}
	strip := func(v string) string {
		for changed := true; changed; {
			changed = false
			for _, suf := range judgeEffortSuffixes {
				if len(v) > len(suf) && strings.HasSuffix(v, suf) {
					v = strings.TrimSuffix(v, suf)
					changed = true
				}
			}
		}
		return v
	}
	leaf := canon
	if i := strings.LastIndex(canon, "/"); i >= 0 {
		leaf = canon[i+1:]
	}
	if strip(canon) == "default" || strip(leaf) == "default" {
		return nil
	}
	return []string{strip(canon), strip(leaf)}
}

// maxJudgeBytes is the limit for one judge report, on every way to send one. The largest so far has 10 KB.
const maxJudgeBytes = 512 << 10

var errJudgeTooLarge = fmt.Errorf("the judge report is larger than %d KB", maxJudgeBytes>>10)

func writeJudgeErr(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, errJudgeTooLarge) {
		code = http.StatusRequestEntityTooLarge
	}
	writeErr(w, code, err.Error())
}

// decodeJudgeReport decodes a judge report from JSON and requires "overall" to be present as a
// number: a missing or null score would otherwise decode as a legitimate 0.
func decodeJudgeReport(r io.Reader) (runstore.JudgeReport, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxJudgeBytes+1))
	if err != nil {
		return runstore.JudgeReport{}, fmt.Errorf("invalid judge JSON: %v", err)
	}
	if len(raw) > maxJudgeBytes {
		return runstore.JudgeReport{}, errJudgeTooLarge
	}
	if strings.TrimSpace(string(raw)) == "" {
		return runstore.JudgeReport{}, fmt.Errorf("invalid judge JSON: empty report")
	}
	var jr runstore.JudgeReport
	if err := json.Unmarshal(raw, &jr); err != nil {
		return runstore.JudgeReport{}, fmt.Errorf("invalid judge JSON: %v", err)
	}
	var presence struct {
		Overall *float64 `json:"overall"`
	}
	if err := json.Unmarshal(raw, &presence); err != nil || presence.Overall == nil {
		return runstore.JudgeReport{}, fmt.Errorf("judge report must include a numeric overall score")
	}
	return jr, nil
}

// validateJudgeReportShape runs the checks that need no stored run: overall must be a finite
// score in [0, 100] and judge_model must identify a concrete model.
func validateJudgeReportShape(jr runstore.JudgeReport) error {
	if math.IsNaN(jr.Overall) || math.IsInf(jr.Overall, 0) || jr.Overall < 0 || jr.Overall > 100 {
		return fmt.Errorf("judge report overall must be a number in [0, 100]")
	}
	if jr.JudgeModel == "" {
		return fmt.Errorf("judge report must include judge_model")
	}
	if len(judgeModelKeys(jr.JudgeModel)) == 0 {
		return fmt.Errorf("judge_model must identify a concrete model")
	}
	return nil
}

// validateJudgeReport checks a judge report before it is stored against a run: overall must be a
// finite score in [0, 100], judge_model must identify a concrete model, and the judge must not
// be the model that produced the run (compared on canonical name and leaf, ignoring case and
// effort suffixes) under any of the run's identities: its public model, stored model, recipe
// model, producing route and server-recorded aliases. judge_harness stays optional.
func validateJudgeReport(jr runstore.JudgeReport, meta runstore.RunMeta) error {
	if err := validateJudgeReportShape(jr); err != nil {
		return err
	}
	return validateJudgeIndependence(jr, meta)
}

// validateJudgeIndependence reports whether the judge is one of the run's identities, for a
// report whose shape validateJudgeReportShape already accepted.
func validateJudgeIndependence(jr runstore.JudgeReport, meta runstore.RunMeta) error {
	judgeKeys := judgeModelKeys(jr.JudgeModel)
	runKeys := map[string]bool{}
	add := func(keys []string) {
		for _, k := range keys {
			runKeys[k] = true
		}
	}
	add(judgeModelKeys(meta.PublicModel()))
	add(judgeModelKeys(meta.Model))
	if meta.Recipe != nil && strings.TrimSpace(meta.Recipe.Model) != "" {
		add(judgeModelKeys(meta.Recipe.Model))
	}
	for _, alias := range meta.ModelAliases {
		add(judgeModelKeys(alias))
	}
	if strings.TrimSpace(meta.ProducingRoute) != "" {
		add(judgeModelKeys(meta.ProducingRoute))
	}
	if meta.Orchestration != nil {
		for _, roleModel := range []string{
			meta.Orchestration.OrchestratorModel,
			meta.Orchestration.WorkerModel,
			meta.Orchestration.VerifierModel,
		} {
			if strings.TrimSpace(roleModel) == "" {
				continue
			}
			add(judgeModelKeys(roleModel))
			if clean := runstore.SanitizeRoleModelForPublic(roleModel); clean != "" {
				add(judgeModelKeys(clean))
			}
		}
	}
	for _, k := range judgeKeys {
		if runKeys[k] {
			return fmt.Errorf("judge model must be independent from evaluated model")
		}
	}
	return nil
}

func (s *Server) handleSubmitFile(w http.ResponseWriter, r *http.Request) {
	if !s.opts.AllowSubmit {
		writeErr(w, http.StatusForbidden, "submissions disabled on this server")
		return
	}
	if s.opts.SubmitToken != "" {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if auth != s.opts.SubmitToken {
			writeErr(w, http.StatusUnauthorized, "invalid submission token")
			return
		}
	}
	defer s.runsChanged()
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/submissions/")
	if strings.HasSuffix(rest, "/recipe") {
		if r.Method != http.MethodPatch && r.Method != http.MethodPut && r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "PATCH required")
			return
		}
		runID := strings.TrimSuffix(rest, "/recipe")
		// The body is read before the PATCH lock is taken, so a slow client never holds it.
		body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid recipe JSON: "+err.Error())
			return
		}
		// Decoding and stateless checks also run before the lock, which only guards the
		// load-validate-save sequence against the stored run.
		var rec runstore.RecipeInfo
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&rec); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid recipe JSON: "+err.Error())
			return
		}
		if strings.TrimSpace(rec.ID) == "" && strings.TrimSpace(rec.Badge) == "" && strings.TrimSpace(rec.Engine) == "" {
			writeErr(w, http.StatusBadRequest, "recipe must include id, badge, or engine")
			return
		}
		if err := rec.CheckNames(); err != nil {
			writeErr(w, http.StatusBadRequest, "recipe rejected: "+err.Error())
			return
		}
		// The lock covers only the load-validate-save sequence; the response is written
		// after it is released, so a slow reader never delays PATCHes of other runs.
		savedMeta, code, msg := func() (runstore.RunMeta, int, string) {
			b, run, unlock, err := s.lockRun(runID)
			if err != nil {
				code, msg := publicLoadError(r, err)
				return runstore.RunMeta{}, code, msg
			}
			defer unlock()
			// Pin the alias the run is published under before replacing the recipe: the
			// derivation reads the declared models, so a new recipe could otherwise turn a
			// published link into 404 and reveal the host-bearing raw ID.
			prevModel := b.Meta.PublicModel()
			if prevPub := runstore.PublicRunID(b.Meta); prevPub != b.Meta.ID && strings.TrimSpace(b.Meta.PublicID) == "" {
				b.Meta.PublicID = prevPub
			}
			proposedRaw := b.Meta
			recCopy := rec
			proposedRaw.Recipe = &recCopy
			// Sanitize with the run's full locality (including the new recipe's GPUs) so a
			// private host prefix in the declared model is never stored or returned.
			proposedSanitized := runstore.SanitizeMetaForPublic(proposedRaw)
			if !isPublishableModel(proposedRaw, proposedSanitized) {
				return runstore.RunMeta{}, http.StatusUnprocessableEntity, "recipe rejected: model must name a specific model, not a placeholder"
			}
			b.Meta.Recipe = proposedSanitized.Recipe
			if strings.TrimSpace(rec.HardwareGPUs) != "" {
				b.Meta.Hardware.GPU = strings.TrimSpace(rec.HardwareGPUs)
				if rec.HardwareVRAMGiB > 0 {
					b.Meta.Hardware.GPUVRAM = fmt.Sprintf("%d GiB", rec.HardwareVRAMGiB)
				}
			}
			// The run keeps every identity it was known by, so a judge attached now or later
			// is compared against the model it was evaluated as before this recipe, too.
			if newModel := b.Meta.PublicModel(); prevModel != newModel && prevModel != "" && prevModel != "default" {
				b.Meta.ModelAliases = runstore.AddModelAliases(b.Meta.ModelAliases, prevModel)
			}
			// A recipe that declares the attached judge's own model would make that report a
			// self-judgment: refuse it before anything is saved.
			if b.Judge != nil {
				if err := validateJudgeReport(*b.Judge, b.Meta); err != nil {
					return runstore.RunMeta{}, http.StatusBadRequest, "recipe conflicts with the attached judge report: " + err.Error()
				}
			}
			if err := run.saveJSON("meta.json", b.Meta); err != nil {
				code, msg := saveError(r, "could not store the recipe", err)
				return runstore.RunMeta{}, code, msg
			}
			return b.Meta, http.StatusOK, ""
		}()
		if msg != "" {
			writeErr(w, code, msg)
			return
		}
		// The saved metadata is this request's own copy: the response is projected from it
		// after the lock is released.
		writeJSON(w, code, map[string]any{
			"ok":     true,
			"run_id": runstore.PublicRunID(savedMeta),
			"recipe": savedMeta.Recipe,
		})
		return
	}
	if runID, ok := strings.CutSuffix(rest, "/judges"); ok {
		s.handlePanelReport(w, r, runID)
		return
	}
	if strings.HasSuffix(rest, "/judge") {
		if r.Method != http.MethodPatch && r.Method != http.MethodPut && r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "PATCH required")
			return
		}
		runID := strings.TrimSuffix(rest, "/judge")
		// The body is read before the PATCH lock is taken, so a slow client never holds it.
		// Decoding and the run-independent checks also run before the lock, which only
		// guards the load-validate-save sequence against the stored run.
		jr, err := decodeJudgeReport(r.Body)
		if err != nil {
			writeJudgeErr(w, err)
			return
		}
		if err := validateJudgeReportShape(jr); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// The shape was validated above; under the lock only the stored-state independence
		// check runs, and the response is written after the lock is released.
		savedMeta, savedJudge, code, msg := func() (runstore.RunMeta, runstore.JudgeReport, int, string) {
			b, run, unlock, err := s.lockRun(runID)
			if err != nil {
				code, msg := publicLoadError(r, err)
				return runstore.RunMeta{}, runstore.JudgeReport{}, code, msg
			}
			defer unlock()
			if err := validateJudgeIndependence(jr, b.Meta); err != nil {
				return runstore.RunMeta{}, runstore.JudgeReport{}, http.StatusBadRequest, err.Error()
			}
			jr.RunID = b.Meta.ID
			if jr.JudgedAt.IsZero() {
				jr.JudgedAt = time.Now().UTC()
			}
			if err := run.saveJSON("judge.json", jr); err != nil {
				code, msg := saveError(r, "could not store the judge report", err)
				return runstore.RunMeta{}, runstore.JudgeReport{}, code, msg
			}
			return b.Meta, jr, http.StatusOK, ""
		}()
		if msg != "" {
			writeErr(w, code, msg)
			return
		}
		// The stored report keeps the raw run ID; the response, built after the lock is
		// released, projects the public one.
		pubID := runstore.PublicRunID(savedMeta)
		savedJudge.RunID = pubID
		writeJSON(w, code, map[string]any{
			"ok":     true,
			"run_id": pubID,
			"judge":  savedJudge,
		})
		return
	}
	if strings.HasSuffix(rest, "/orchestration") {
		if r.Method != http.MethodPatch && r.Method != http.MethodPut && r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "PATCH required")
			return
		}
		runID := strings.TrimSuffix(rest, "/orchestration")
		// The body is read before the PATCH lock is taken, so a slow client never holds it.
		body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid orchestration JSON: failed to read request body")
			return
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			writeErr(w, http.StatusBadRequest, "invalid orchestration JSON: empty payload")
			return
		}
		var rawFields map[string]json.RawMessage
		if err := decodeSingleJSON(string(trimmed), &rawFields); err != nil || rawFields == nil {
			writeErr(w, http.StatusBadRequest, "invalid orchestration JSON: expected JSON object")
			return
		}
		var orch runstore.OrchestrationInfo
		if err := decodeStrictSingleJSON(string(trimmed), &orch); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid orchestration JSON: "+err.Error())
			return
		}
		hasTelemetryField := false
		for k, v := range rawFields {
			if strings.EqualFold(k, "orchestrator_model_source") {
				continue
			}
			tv := bytes.TrimSpace(v)
			if len(tv) == 0 || bytes.Equal(tv, []byte("null")) {
				continue
			}
			hasTelemetryField = true
			break
		}
		if !hasTelemetryField {
			writeErr(w, http.StatusBadRequest, "invalid orchestration payload: at least one recognized non-null telemetry field is required")
			return
		}
		if orch.SuiteConcurrency < 0 || orch.SubagentsSpawned < 0 || orch.MaxParallelSubagents < 0 ||
			orch.ParallelToolBatches < 0 || orch.ToolCallsTotal < 0 || orch.ModularFilesCreated < 0 ||
			orch.SubagentsSucceeded < 0 || orch.SubagentsFailed < 0 || orch.WorkerHandoffs < 0 ||
			orch.Escalations < 0 || orch.VerifierRounds < 0 || orch.VerifierRescues < 0 ||
			math.IsNaN(orch.SuiteWallSeconds) || math.IsInf(orch.SuiteWallSeconds, 0) || orch.SuiteWallSeconds < 0 ||
			math.IsNaN(orch.EffectiveTokPerSec) || math.IsInf(orch.EffectiveTokPerSec, 0) || orch.EffectiveTokPerSec < 0 {
			writeErr(w, http.StatusBadRequest, "invalid orchestration payload: negative or non-finite metric")
			return
		}
		savedMeta, code, msg := func() (runstore.RunMeta, int, string) {
			b, run, unlock, err := s.lockRun(runID)
			if err != nil {
				code, msg := publicLoadError(r, err)
				return runstore.RunMeta{}, code, msg
			}
			defer unlock()
			// Pin the public alias before updating orchestration metadata.
			if prevPub := runstore.PublicRunID(b.Meta); prevPub != b.Meta.ID && strings.TrimSpace(b.Meta.PublicID) == "" {
				b.Meta.PublicID = prevPub
			}
			if b.Judge != nil {
				proposedRaw := b.Meta
				orchCopy := orch
				proposedRaw.Orchestration = &orchCopy
				if err := validateJudgeReport(*b.Judge, proposedRaw); err != nil {
					return runstore.RunMeta{}, http.StatusBadRequest, "orchestration conflicts with the attached judge report: " + err.Error()
				}
			}
			b.Meta.Orchestration = runstore.SanitizeOrchestrationForPublic(&orch)
			if b.Judge != nil {
				if err := validateJudgeReport(*b.Judge, b.Meta); err != nil {
					return runstore.RunMeta{}, http.StatusBadRequest, "orchestration conflicts with the attached judge report: " + err.Error()
				}
			}
			if err := run.saveJSON("meta.json", b.Meta); err != nil {
				code, msg := saveError(r, "could not store the orchestration", err)
				return runstore.RunMeta{}, code, msg
			}
			return b.Meta, http.StatusOK, ""
		}()
		if msg != "" {
			writeErr(w, code, msg)
			return
		}
		writeJSON(w, code, map[string]any{
			"ok":            true,
			"run_id":        runstore.PublicRunID(savedMeta),
			"orchestration": savedMeta.Orchestration,
		})
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if !strings.HasSuffix(rest, "/file") {
		writeErr(w, http.StatusNotFound, "unknown submissions sub-endpoint")
		return
	}
	runID := strings.TrimSuffix(rest, "/file")
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	dir, err := s.opts.Store.RunDir(runID)
	if err != nil && (kind == "web" || kind == "tile" || kind == "light") {
		// A backfill only knows the public run IDs that the API lists.
		if b, lerr := s.loadRun(runID); lerr == nil {
			dir, err = b.Dir, nil
		}
	}
	if err != nil {
		code, msg := publicLoadError(r, err)
		writeErr(w, code, msg)
		return
	}

	rawName := strings.TrimSpace(r.URL.Query().Get("name"))
	name := storedName(rawName)
	var target string
	switch kind {
	case "web":
		s.saveSmallCopy(w, r, dir, webCopy())
		return
	case "tile":
		s.saveSmallCopy(w, r, dir, tileFilm())
		return
	case "light":
		clip, ok := lightClip(filepath.Base(filepath.Dir(dir)), rawName)
		if !ok {
			writeErr(w, http.StatusBadRequest, "name must be a segment of this scene, such as seg_0.mp4")
			return
		}
		s.saveSmallCopy(w, r, dir, clip)
		return
	case "video":
		target = filepath.Join(dir, "showcase.mp4")
	case "screenshots", "offrail", "segments":
		if name == "" {
			writeErr(w, http.StatusBadRequest, "missing or invalid file name")
			return
		}
		target = filepath.Join(dir, kind, name)
	default:
		writeErr(w, http.StatusBadRequest, "kind must be video, web, tile, light, screenshots, offrail, or segments")
		return
	}

	body, length, answer := io.Reader(r.Body), r.ContentLength, "written"
	var offset int64
	if copyFrom := strings.TrimSpace(r.URL.Query().Get("copy_from")); copyFrom != "" {
		if kind != "segments" || copyFrom != "showcase.mp4" {
			writeErr(w, http.StatusBadRequest, "copy_from only supports showcase.mp4 -> segments")
			return
		}
		src, err := os.Open(filepath.Join(dir, "showcase.mp4"))
		if err != nil {
			writeErr(w, http.StatusNotFound, "showcase.mp4 not uploaded yet")
			return
		}
		defer src.Close()
		st, err := src.Stat()
		if err != nil {
			writeStoreErr(w, r, "could not store the file", err)
			return
		}
		body, length, answer = src, st.Size(), "copied"
	} else if offStr := strings.TrimSpace(r.URL.Query().Get("offset")); offStr != "" {
		parsed, err := strconv.ParseInt(offStr, 10, 64)
		if err != nil || parsed < 0 {
			writeErr(w, http.StatusBadRequest, "invalid offset")
			return
		}
		offset = parsed
	}

	// Any write to a film makes its small copy stale.
	var stale []smallCopy
	switch kind {
	case "video":
		stale = []smallCopy{webCopy(), tileFilm()}
	case "segments":
		stale = []smallCopy{{dir: runstore.LightDir, name: name}}
	}
	n, err := s.saveFile(dir, target, offset, length, body, stale...)
	if err != nil {
		writeSaveErr(w, r, "could not store the file", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, answer: n})
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/preview/")
	var (
		b      runstore.RunBundle
		loaded bool
	)
	if s.opts.ValidRunsOnly {
		var err error
		b, err = s.loadExactPublicRun(id)
		if err != nil {
			writeErr(w, http.StatusNotFound, "run not found")
			return
		}
		loaded = true
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if !s.opts.EnableLive {
		writeErr(w, http.StatusForbidden, "live previews are only available in local realism-bench view mode")
		return
	}
	if !loaded {
		var err error
		b, err = s.loadPublicRun(id)
		if err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
	}
	inst, err := s.preview.Start(b.Meta.ID, filepath.Join(b.Dir, "workspace"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"url": inst.URL, "port": inst.Port})
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	notFound := func() { writeErr(w, http.StatusNotFound, "media not found") }
	// Every malformed media path is a 404: encoded dots, slashes or backslashes, "..", "\\",
	// and empty segments from leading, trailing or duplicate slashes. The path is validated
	// as sent, never trimmed or cleaned first.
	if hasEncodedMediaSeparator(r.URL.RawPath) || hasEncodedMediaSeparator(r.URL.EscapedPath()) {
		notFound()
		return
	}
	rel, ok := strings.CutPrefix(r.URL.Path, "/media/")
	if !ok || rel == "" || strings.Contains(rel, "..") || strings.Contains(rel, "\\") {
		notFound()
		return
	}
	// "<task>/<run-id-or-public-id>/<asset>": resolve the one selected run and serve the asset
	// from inside that run's directory only, for raw and public IDs alike.
	parts := strings.SplitN(rel, "/", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		notFound()
		return
	}
	// Only published media assets are served; stored records (meta.json, eval.json,
	// judge.json) and workspace files stay private for raw and public IDs alike.
	if !isAllowedPublicMediaAsset(parts[2]) {
		notFound()
		return
	}
	if isSharePicture(r, parts[2]) {
		// Also for a 404. Caches between here and a preview must follow when a run is withdrawn.
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	reqID := parts[0] + "/" + parts[1]
	b, ok := s.runAt(reqID)
	if !ok {
		notFound()
		return
	}
	f, relRunDir, st, err := s.openRunMedia(b, parts[2])
	if err != nil {
		notFound()
		return
	}
	defer f.Close()
	if s.films.redirect(w, r, relRunDir, parts[2], st) {
		return
	}
	key := newFrameKey(b, parts[2], st)
	if s.frames != nil && s.frames.serveSmallFrame(w, r, key, f) {
		return
	}
	http.ServeContent(w, r, path.Base(parts[2]), st.ModTime(), f)
}

// openRunMedia opens a file of a run, and also returns the run's directory below RunsDir. The caller
// has checked that the run is visible and that rel names a public asset.
func (s *Server) openRunMedia(b runstore.RunBundle, rel string) (*os.File, string, os.FileInfo, error) {
	relRunDir, err := s.relRunDir(b.Dir)
	if err != nil {
		return nil, "", nil, err
	}
	// openMediaNoFollow refuses a symlink in any component (run directory, media subdirectory
	// and the file itself) and anything but a regular file, so no link can redirect an
	// allowlisted name to a private record, a sibling run or a file outside the store.
	f, err := openMediaNoFollow(s.opts.Store.RunsDir(), relRunDir, rel)
	if err != nil {
		return nil, "", nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = os.ErrInvalid
	}
	if err != nil {
		_ = f.Close()
		return nil, "", nil, err
	}
	return f, relRunDir, st, nil
}

// hasEncodedMediaSeparator reports whether an escaped URL path encodes a dot, a slash or a
// backslash (%2e, %2f, %5c in any case), which a media path never needs.
func hasEncodedMediaSeparator(escaped string) bool {
	lower := strings.ToLower(escaped)
	return strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c")
}

// isAllowedPublicMediaAsset reports whether assetRel, relative to a run directory, names a
// public media asset: a top-level video (showcase.mp4), a screenshots/ or offrail/ image, a
// segments/ video, the web copy or the tile film. Everything else, including the stored run records and the light
// clips of the rating pages, is refused.
func isAllowedPublicMediaAsset(assetRel string) bool {
	if assetRel == "" || strings.Contains(assetRel, "\\") || strings.Contains(assetRel, "..") {
		return false
	}
	segs := strings.Split(assetRel, "/")
	for _, seg := range segs {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	hasExt := func(name string, exts ...string) bool {
		lower := strings.ToLower(name)
		for _, ext := range exts {
			if strings.HasSuffix(lower, ext) {
				return true
			}
		}
		return false
	}
	if assetRel == runstore.WebCopyFile || assetRel == runstore.TileFilmFile {
		return true
	}
	switch len(segs) {
	case 1:
		return hasExt(segs[0], ".mp4", ".webm")
	case 2:
		switch segs[0] {
		case "screenshots", "offrail":
			return hasExt(segs[1], ".png", ".jpg", ".jpeg", ".webp")
		case "segments":
			return hasExt(segs[1], ".mp4", ".webm")
		}
	}
	return false
}

// isAllowedVideoAsset reports whether assetRel, relative to a run or real-take directory,
// names an allowlisted video file: a top-level .mp4/.webm (e.g. showcase.mp4 or take.mp4) or a
// segments/<name>.mp4/.webm. Paths with "..", backslashes, leading/trailing slashes, empty
// segments, or dot-prefixed segments are refused. So are the web copy, the tile film and the light clips: a report
// must not name those as its films.
func isAllowedVideoAsset(assetRel string) bool {
	if !isAllowedPublicMediaAsset(assetRel) {
		return false
	}
	segs := strings.Split(assetRel, "/")
	switch len(segs) {
	case 1:
		return true
	case 2:
		return segs[0] == "segments"
	default:
		return false
	}
}

func videoContentType(rel string) string {
	switch strings.ToLower(path.Ext(rel)) {
	case ".webm":
		return "video/webm"
	default:
		return "video/mp4"
	}
}

// relDirUnder returns targetDir relative to rootDir, refusing any directory that does not lie
// strictly inside rootDir.
func relDirUnder(rootDir, targetDir string) (string, error) {
	rel, err := filepath.Rel(rootDir, targetDir)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("directory %q is outside root %q", targetDir, rootDir)
	}
	return rel, nil
}

// relRunDir returns runDir relative to the store's runs root, refusing a run directory that
// does not lie strictly inside Store.RunsDir().
func (s *Server) relRunDir(runDir string) (string, error) {
	return relDirUnder(s.opts.Store.RunsDir(), runDir)
}

// relRealTakeDir returns rtDir relative to the store's real_takes root, refusing a directory
// that does not lie strictly inside Store.RealTakesDir().
func (s *Server) relRealTakeDir(rtDir string) (string, error) {
	return relDirUnder(s.opts.Store.RealTakesDir(), rtDir)
}

// openRunVideoNoFollow opens a run's video asset strictly under Store.RunsDir() via
// openMediaNoFollow after validating videoRel against the video allowlist.
func (s *Server) openRunVideoNoFollow(b runstore.RunBundle, videoRel string) (*os.File, os.FileInfo, error) {
	if !isAllowedVideoAsset(videoRel) {
		return nil, nil, fmt.Errorf("disallowed run video path %q", videoRel)
	}
	relRunDir, err := s.relRunDir(b.Dir)
	if err != nil {
		return nil, nil, err
	}
	f, err := openMediaNoFollow(s.opts.Store.RunsDir(), relRunDir, videoRel)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("video %q is not a regular file", videoRel)
	}
	return f, st, nil
}

// openRealTakeVideoNoFollow opens a real camera take's video strictly under
// Store.RealTakesDir() via openMediaNoFollow after validating videoRel against the video allowlist.
func (s *Server) openRealTakeVideoNoFollow(rt runstore.RealTake, videoRel string) (*os.File, os.FileInfo, error) {
	if !isAllowedVideoAsset(videoRel) {
		return nil, nil, fmt.Errorf("disallowed real take video path %q", videoRel)
	}
	relRTDir, err := s.relRealTakeDir(rt.Dir)
	if err != nil {
		return nil, nil, err
	}
	f, err := openMediaNoFollow(s.opts.Store.RealTakesDir(), relRTDir, videoRel)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("real take video %q is not a regular file", videoRel)
	}
	return f, st, nil
}

func (s *Server) hasValidRunVideo(b runstore.RunBundle, videoRel string) bool {
	f, st, err := s.openRunVideoNoFollow(b, videoRel)
	if err != nil {
		return false
	}
	_ = f.Close()
	return st.Size() > 0
}

func isAllowedImageAsset(assetRel string) bool {
	if !isAllowedPublicMediaAsset(assetRel) {
		return false
	}
	segs := strings.Split(assetRel, "/")
	return len(segs) == 2 && (segs[0] == "screenshots" || segs[0] == "offrail")
}

func (s *Server) hasValidRunImage(b runstore.RunBundle, imageRel string) bool {
	if !isAllowedImageAsset(imageRel) || s.opts.Store == nil {
		return false
	}
	relRunDir, err := s.relRunDir(b.Dir)
	if err != nil {
		return false
	}
	f, err := openMediaNoFollow(s.opts.Store.RunsDir(), relRunDir, imageRel)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	return st.Size() > 0
}

func (s *Server) pickRunScreenshotURL(b runstore.RunBundle, pubRunID string) string {
	rel := s.pickRunScreenshot(b)
	if rel == "" || pubRunID == "" {
		return ""
	}
	return "/media/" + escapePath(pubRunID+"/"+rel)
}

func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// pickRunScreenshot returns the frame that stands for the run, relative to the run directory.
func (s *Server) pickRunScreenshot(b runstore.RunBundle) string {
	if b.Eval == nil {
		return ""
	}
	var ordered []string
	seen := map[string]bool{}
	addList := func(list []string) {
		if len(list) == 0 {
			return
		}
		// Prefer the middle checkpoint frame first (representative mid-scene shot), then fall back to 0..N.
		mid := len(list) / 2
		candidates := make([]string, 0, len(list))
		candidates = append(candidates, list[mid])
		for i, rel := range list {
			if i != mid {
				candidates = append(candidates, rel)
			}
		}
		for _, rel := range candidates {
			if rel != "" && !seen[rel] {
				seen[rel] = true
				ordered = append(ordered, rel)
			}
		}
	}
	addList(b.Eval.CheckpointShots)
	addList(b.Eval.Screenshots)
	for _, rel := range ordered {
		if s.hasValidRunImage(b, rel) {
			return rel
		}
	}
	return ""
}

func leaderboardModelKey(r LeaderboardRow) string {
	if r.Recipe != nil && strings.TrimSpace(r.Recipe.Model) != "" {
		return strings.ToLower(strings.TrimSpace(r.Recipe.Model))
	}
	m := strings.ToLower(strings.TrimSpace(r.Model))
	if m == "" {
		return strings.ToLower(strings.TrimSpace(r.SystemKey))
	}
	eff := strings.ToLower(strings.TrimSpace(r.Effort))
	if eff != "" && strings.HasSuffix(m, "-"+eff) && len(m) > len(eff)+1 {
		m = strings.TrimSuffix(m, "-"+eff)
	}
	return m
}

func (s *Server) hasValidRealTakeVideo(rt runstore.RealTake) bool {
	f, st, err := s.openRealTakeVideoNoFollow(rt, rt.VideoFile)
	if err != nil {
		return false
	}
	_ = f.Close()
	return st.Size() > 0
}

// serveBlindVideo streams a blind arena or reality clip through descriptor-pinned
// openMediaNoFollow confinement with zero Last-Modified, Cache-Control: no-store, and nosniff.
// A light clip that has gone since the pair was handed out is an error, never replaced by the full
// video: the other side may still be light.
func (s *Server) serveBlindVideo(w http.ResponseWriter, r *http.Request, side arenaSide, light bool) {
	notFound := func() {
		w.Header().Set("Cache-Control", "no-store")
		writeErr(w, http.StatusNotFound, "video unavailable")
	}
	if side.VideoRel == "" {
		notFound()
		return
	}
	var (
		f   *os.File
		err error
	)
	run, ok := s.resolveBlindRun(side)
	if !ok || (side.IsReal && side.RealTake == nil) || (!side.IsReal && run == nil) {
		notFound()
		return
	}
	switch {
	case light:
		f, _, err = s.openLightClip(side)
	case side.IsReal:
		f, _, err = s.openRealTakeVideoNoFollow(*side.RealTake, side.VideoRel)
	default:
		f, _, err = s.openRunVideoNoFollow(*run, side.VideoRel)
	}
	if err != nil {
		notFound()
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", videoContentType(side.VideoRel))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(noStoreResponseWriter{w}, r, "", time.Time{}, f)
}

// mediaComponents splits the run directory and media path into the directory steps below the
// runs root and the leaf file name, refusing empty, "." and ".." components.
func mediaComponents(relRunDir, mediaRel string) ([]string, string, error) {
	dirs := strings.Split(filepath.ToSlash(relRunDir), "/")
	media := strings.Split(mediaRel, "/")
	dirs = append(dirs, media[:len(media)-1]...)
	leaf := media[len(media)-1]
	for _, seg := range append(dirs, leaf) {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "/\\\x00") {
			return nil, "", fmt.Errorf("invalid media path component %q", seg)
		}
	}
	return dirs, leaf, nil
}

func (s *Server) handleRobotsTxt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(
		"User-agent: *\n" +
			"Allow: /\n" +
			"Disallow: /api/v1/admin/\n" +
			"Disallow: /api/v1/auth/\n" +
			"Disallow: /api/v1/submissions\n\n" +
			"Sitemap: https://realism.automagik.si/sitemap.xml\n",
	))
}

func (s *Server) handleSitemapXML(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(
		`<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
			`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n" +
			`  <url><loc>https://realism.automagik.si/</loc><changefreq>daily</changefreq><priority>1.0</priority></url>` + "\n" +
			`  <url><loc>https://realism.automagik.si/vote</loc><changefreq>daily</changefreq><priority>0.9</priority></url>` + "\n" +
			`  <url><loc>https://realism.automagik.si/your-model</loc><changefreq>daily</changefreq><priority>0.8</priority></url>` + "\n" +
			`  <url><loc>https://realism.automagik.si/compare</loc><changefreq>daily</changefreq><priority>0.8</priority></url>` + "\n" +
			`  <url><loc>https://realism.automagik.si/rate</loc><changefreq>daily</changefreq><priority>0.8</priority></url>` + "\n" +
			`  <url><loc>https://realism.automagik.si/about</loc><changefreq>weekly</changefreq><priority>0.7</priority></url>` + "\n" +
			`</urlset>` + "\n",
	))
}

func (s *Server) handleLLMsTxt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(
		"# Realism Mark (realism-bench)\n\n" +
			"> Zero-asset procedural 3D WebGL2/WebGPU visual coding benchmark and blind human Turing arena for AI coding agents.\n\n" +
			"- Live Benchmark & Arena: https://realism.automagik.si\n" +
			"- Suite: v2.0, scoring v2.3 (0-10,000 points per scene: Conformance Gate 1,600 + Rendering 400 + Visual Craft 6,200 + Human Reality Test 400 + Delivery Speed 600 + Cost Efficiency 800; orchestration is telemetry only and earns no points)\n" +
			"- Judging: a fixed panel of three AI judges scores Visual Craft without being told which model made the scene, and no judge scores a run of its own model family; verified human ratings blend in when they exist. Only verified human ratings count toward the score. Side-by-side picks feed a separate Arena rating with no weight in the score.\n" +
			"- On realism.automagik.si today: verified voting is not switched on yet, so human ratings do not change scores. A setup with incomplete evidence, for example an unknown cost, keeps its score but has no rank.\n" +
			"- Rules: Pinned three@0.187.0 + custom GLSL/WGSL, zero external textures/meshes/fonts/images, deterministic rail & causal counterfactual physics gates.\n\n" +
			"## Public JSON API\n\n" +
			"- Leaderboard (Suite v2.0, complete best-per-model): https://realism.automagik.si/api/v1/leaderboard?suite=2.0&best_per_model=1&complete=1\n" +
			"- Add scoring=v2.2 to the leaderboard or to one run for the scores before v2.3\n" +
			"- Service Health: https://realism.automagik.si/api/v1/health\n" +
			"- Scene Ladder: https://realism.automagik.si/api/v1/tasks\n" +
			"- Evaluated Runs: https://realism.automagik.si/api/v1/runs\n\n" +
			"## Official Links\n\n" +
			"- Automagik: https://automagik.si\n" +
			"- WeUnfold: https://weunfold.ai\n" +
			"- Source Repository: https://github.com/automagik-si/realism-bench\n",
	))
}

func (s *Server) spaHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeErr(w, http.StatusNotFound, "api endpoint not found")
			return
		}
		if s.opts.WebFS == nil {
			http.Error(w, "web frontend not embedded", http.StatusNotFound)
			return
		}
		fileSrv := http.FileServer(http.FS(s.opts.WebFS))
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		const fresh = "no-cache" // scores change, and a page names the files of its build
		if p == "index.html" {
			w.Header().Set("Cache-Control", fresh)
		}
		if f, err := s.opts.WebFS.Open(p); err == nil {
			_ = f.Close()
			fileSrv.ServeHTTP(w, r)
			return
		}
		raw, err := fs.ReadFile(s.opts.WebFS, "index.html")
		if err != nil {
			http.Error(w, "index.html missing", http.StatusNotFound)
			return
		}
		w.Header().Set("Cache-Control", fresh)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(s.withPageTags(raw, r))
	})
}

// wilson95 computes proportion p and its exact 95% Wilson score confidence interval [lo, hi] in [0, 1].
func wilson95(k, n int) (p, lo, hi float64) {
	if n <= 0 {
		return 0, 0, 0
	}
	nf := float64(n)
	p = float64(k) / nf
	const z = 1.959963984540054
	z2 := z * z
	denom := 1.0 + z2/nf
	center := (p + z2/(2.0*nf)) / denom
	half := (z * math.Sqrt((p*(1.0-p)+z2/(4.0*nf))/nf)) / denom
	lo = math.Max(0, center-half)
	hi = math.Min(1, center+half)
	return p, lo, hi
}

func roundPct(v float64) float64 {
	return math.Round(v*1000) / 10
}

func topKey(m map[string]int) string {
	bestK := ""
	bestV := 0
	for k, v := range m {
		if v > bestV {
			bestK, bestV = k, v
		}
	}
	return bestK
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = crand.Read(b)
	return hex.EncodeToString(b)
}
