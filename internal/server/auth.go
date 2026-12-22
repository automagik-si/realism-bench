package server

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/idauth"
	"github.com/automagik-si/realism-bench/v2/internal/rating"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// votingArenaID separates this arena's voter hashes from every other Automagik ID consumer.
const votingArenaID = "visual-realism"

const (
	voteTierPublic = string(rating.Public) // "public-passkey"
	voteTierAll    = "all"
)

var (
	errAuthMalformed    = errors.New("malformed Authorization header: expected 'Bearer <id_token>'")
	errAuthUnconfigured = errors.New("verified voting is not configured on this server")
	errAuthInvalid      = errors.New("invalid or expired id token")
	errAuthPasskey      = errors.New("passkey (WebAuthn) sign-in required")
	errAuthRequired     = errors.New("a verified passkey sign-in is required to vote")
	errSessionInvalid   = errors.New("invalid or expired voter session: sign in again")
	errCSRFOrigin       = errors.New("cross-site request refused: Origin header missing or not allowed")
	errSessionArena     = errors.New("voter session was not issued for this arena: sign in again")
)

const (
	authMethodBearer = "bearer"
	authMethodCookie = "cookie"
)

// voterIdentity is who a vote request speaks for. A verified voter is known only by the salted
// per-arena hash of their Automagik ID subject; the subject itself never leaves this file.
type voterIdentity struct {
	voter     string // salted voter hash when verified, else empty
	tier      string // runstore.VoterTierPublicPasskey | runstore.VoterTierUnverified
	verified  bool
	issuer    string
	expiresAt time.Time
	method    string // authMethodBearer | authMethodCookie when verified
}

// bearerIdentity verifies the request's Authorization header. present reports whether the
// header was sent at all; when it was, any failure is an error and never a silent downgrade.
func (s *Server) bearerIdentity(r *http.Request) (id idauth.VerifiedIdentity, present bool, err error) {
	vals, present := r.Header["Authorization"]
	if !present {
		return idauth.VerifiedIdentity{}, false, nil
	}
	if len(vals) != 1 {
		return idauth.VerifiedIdentity{}, true, errAuthMalformed
	}
	scheme, tok, ok := strings.Cut(vals[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return idauth.VerifiedIdentity{}, true, errAuthMalformed
	}
	v := s.idVerifier()
	if v == nil {
		return idauth.VerifiedIdentity{}, true, errAuthUnconfigured
	}
	id, err = v.VerifyPasskey(r.Context(), tok)
	if errors.Is(err, idauth.ErrPasskeyRequired) {
		return idauth.VerifiedIdentity{}, true, errAuthPasskey
	}
	if err != nil {
		return idauth.VerifiedIdentity{}, true, errAuthInvalid
	}
	return id, true, nil
}

// idVerifier is the verifier whose salt keys voter hashes: IDVerifier, else the OAuth client's.
func (s *Server) idVerifier() *idauth.Verifier {
	if s.opts.IDVerifier != nil {
		return s.opts.IDVerifier
	}
	if s.opts.OAuth != nil {
		return s.opts.OAuth.Verifier()
	}
	return nil
}

func isMutatingMethod(m string) bool {
	return m != http.MethodGet && m != http.MethodHead && m != http.MethodOptions
}

// authResult is a verified passkey login, known only by its salted voter hash for this arena.
type authResult struct {
	voter     string
	issuer    string
	expiresAt time.Time
	method    string // authMethodBearer | authMethodCookie
}

// authenticate resolves who r speaks for, in strict precedence:
//  1. an Authorization header must carry a valid passkey Bearer token (never falls back to a cookie);
//  2. else a voter session cookie, which on a mutating method also needs an allowlisted Origin;
//  3. else nobody (present=false).
//
// The cookie is read from the raw Cookie headers: a duplicate, empty or malformed session cookie
// is present and invalid, never absent. On failure it returns the status to answer with (401, or
// 403 for a cross-site cookie request).
func (s *Server) authenticate(r *http.Request) (res authResult, present bool, status int, err error) {
	return s.authenticateArena(r, votingArenaID)
}

// authenticateArena is authenticate for any arena: the voter hash is the one keyed by arenaID.
// A valid session cookie that carries no hash for a manifest arena fails closed with 403 (the
// visual-realism arena keeps its 401 + cleared cookie); it is never downgraded to unverified.
func (s *Server) authenticateArena(r *http.Request, arenaID string) (res authResult, present bool, status int, err error) {
	id, present, err := s.bearerIdentity(r)
	if present {
		if err != nil {
			return authResult{}, true, http.StatusUnauthorized, err
		}
		return authResult{
			voter:     s.idVerifier().VoterHash(arenaID, id),
			issuer:    id.Issuer,
			expiresAt: id.ExpiresAt,
			method:    authMethodBearer,
		}, true, http.StatusOK, nil
	}
	if s.opts.OAuth == nil {
		return authResult{}, false, http.StatusOK, nil
	}
	session, present, err := s.opts.OAuth.VerifySessionCookie(r)
	if !present {
		return authResult{}, false, http.StatusOK, nil
	}
	// An invalid, expired, tampered or duplicated cookie is answered with 401 and cleared before
	// the Origin check: it carries no authority, so refusing it can never be a CSRF mutation.
	if err != nil {
		return authResult{}, true, http.StatusUnauthorized, errSessionInvalid
	}
	if isMutatingMethod(r.Method) && !s.isAllowedOrigin(r.Header.Get("Origin")) {
		return authResult{}, true, http.StatusForbidden, errCSRFOrigin
	}
	voter, ok := session.VoterHash(arenaID)
	if !ok {
		if arenaID != votingArenaID {
			return authResult{}, true, http.StatusForbidden, errSessionArena
		}
		return authResult{}, true, http.StatusUnauthorized, errSessionInvalid
	}
	return authResult{
		voter:     voter,
		issuer:    session.Issuer,
		expiresAt: session.ExpiresAt,
		method:    authMethodCookie,
	}, true, http.StatusOK, nil
}

// writeAuthFailure answers a failed authenticate call.
func (s *Server) writeAuthFailure(w http.ResponseWriter, status int, err error) {
	if status == http.StatusForbidden {
		w.Header().Set("Cache-Control", "no-store")
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	if errors.Is(err, errSessionInvalid) && s.opts.OAuth != nil {
		http.SetCookie(w, s.opts.OAuth.ClearSessionCookie())
	}
	writeUnauthorized(w, err)
}

// resolveVoter returns the voter a judging request speaks for, or writes 401/403 and returns
// false. A request with an Authorization header must carry a valid passkey token; otherwise a
// voter session cookie must be valid (and, on a vote, come from an allowlisted Origin). A request
// with neither is unverified, and refused outright on vote submission when RequireVerifiedVotes
// is set. A bad credential is always an error, never a silent downgrade to unverified.
func (s *Server) resolveVoter(w http.ResponseWriter, r *http.Request, submittingVote bool) (voterIdentity, bool) {
	return s.resolveVoterArena(w, r, votingArenaID, submittingVote)
}

// resolveVoterArena is resolveVoter for any arena, with voter hashes keyed by arenaID.
func (s *Server) resolveVoterArena(w http.ResponseWriter, r *http.Request, arenaID string, submittingVote bool) (voterIdentity, bool) {
	res, present, status, err := s.authenticateArena(r, arenaID)
	if err != nil {
		s.writeAuthFailure(w, status, err)
		return voterIdentity{}, false
	}
	if !present {
		if submittingVote && s.opts.RequireVerifiedVotes {
			writeUnauthorized(w, errAuthRequired)
			return voterIdentity{}, false
		}
		return voterIdentity{tier: runstore.VoterTierUnverified}, true
	}
	return voterIdentity{
		voter:     res.voter,
		tier:      runstore.VoterTierPublicPasskey,
		verified:  true,
		issuer:    res.issuer,
		expiresAt: res.expiresAt,
		method:    res.method,
	}, true
}

func writeUnauthorized(w http.ResponseWriter, err error) {
	challenge := `Bearer realm="automagik-id"`
	switch {
	case errors.Is(err, errAuthPasskey):
		challenge += `, error="insufficient_user_authentication"`
	case errors.Is(err, errAuthInvalid), errors.Is(err, errAuthMalformed):
		challenge += `, error="invalid_token"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
	w.Header().Set("Cache-Control", "no-store")
	writeErr(w, http.StatusUnauthorized, err.Error())
}

// handleAuthMe reports whether the request carries a valid passkey login, by Bearer token or
// voter session cookie. It never returns the subject, the cookie or any profile data.
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	res, present, status, err := s.authenticate(r)
	if err == nil && !present {
		status, err = http.StatusUnauthorized, errors.New("not signed in: missing bearer token or voter session")
		if s.idVerifier() == nil {
			err = errAuthUnconfigured
		}
	}
	if err != nil {
		s.writeAuthFailure(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"verified":    true,
		"tier":        voteTierPublic,
		"issuer":      res.issuer,
		"expires_at":  res.expiresAt.UTC().Format(time.RFC3339),
		"auth_method": res.method,
	})
}

// --- Automagik ID login (backend-for-frontend) ---

// handleAuthLogin starts an Automagik ID passkey login and redirects the browser to the IdP.
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	if s.opts.OAuth == nil {
		writeErr(w, http.StatusServiceUnavailable, "sign-in is not configured on this server")
		return
	}
	authURL, flow, err := s.opts.OAuth.StartLogin(r.URL.Query().Get("return_to"))
	if errors.Is(err, idauth.ErrInvalidReturnTo) {
		writeErr(w, http.StatusBadRequest, "return_to is not an allowed url")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not start sign-in")
		return
	}
	http.SetCookie(w, flow)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// handleAuthCallback finishes a login on the registered redirect URI, sets the voter session
// cookie and returns the browser to the page it came from. Errors carry a fixed code only.
func (s *Server) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	if s.opts.OAuth == nil {
		http.SetCookie(w, &http.Cookie{
			Name: idauth.DefaultFlowCookieName, Path: idauth.FlowCookiePath, MaxAge: -1,
			HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
		})
		writeErr(w, http.StatusServiceUnavailable, "sign-in is not configured on this server")
		return
	}
	returnTo, session, clearFlow, status, err := s.opts.OAuth.CompleteCallback(r.Context(), r)
	http.SetCookie(w, clearFlow)
	if err != nil {
		code := "sign_in_failed"
		var ce *idauth.CallbackError
		if errors.As(err, &ce) {
			code = ce.Code
		}
		if status < 400 {
			status = http.StatusUnauthorized
		}
		writeErr(w, status, code)
		return
	}
	http.SetCookie(w, session)
	http.Redirect(w, r, returnTo, http.StatusFound)
}

// handleAuthLogout clears the voter session cookie. Cookies ride along on cross-site form posts,
// so it requires an allowlisted Origin like every other cookie-authenticated mutation.
func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if !s.isAllowedOrigin(r.Header.Get("Origin")) {
		writeErr(w, http.StatusForbidden, errCSRFOrigin.Error())
		return
	}
	if s.opts.OAuth != nil {
		http.SetCookie(w, s.opts.OAuth.ClearSessionCookie())
	} else {
		http.SetCookie(w, &http.Cookie{
			Name: idauth.DefaultSessionCookieName, Path: idauth.SessionCookiePath, MaxAge: -1,
			HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"logged_out": true})
}

// --- One verified human, one vote ---

func segmentOrFull(seg string) string {
	if seg == "" {
		return "full"
	}
	return seg
}

func arenaSideSystem(side arenaSide) string {
	if side.Run != nil {
		return side.Run.Meta.SystemKey()
	}
	return side.ClipID
}

// verifiedArenaDuplicate reports whether voter already cast a verified vote on p's canonical
// (suite, task, segment, system A, system B) matchup. The caller holds voteMu.
func (s *Server) verifiedArenaDuplicate(voter string, p *blindPair) (bool, error) {
	votes, err := s.opts.Store.ListVotes(p.Task)
	if err != nil {
		return false, err
	}
	seg := segmentOrFull(p.Segment)
	var mine []runstore.VoteRecord
	for _, v := range votes {
		if runstore.IsVerifiedVoterTier(v.VoterTier) && v.Voter == voter && v.SuiteVersion == p.SuiteVersion &&
			v.Task == p.Task && segmentOrFull(v.Segment) == seg {
			mine = append(mine, v)
		}
	}
	if len(mine) == 0 {
		return false, nil
	}
	runs, err := s.opts.Store.List(p.Task)
	if err != nil {
		return false, err
	}
	runToSys := make(map[string]string, len(runs))
	for _, b := range runs {
		runToSys[b.Meta.ID] = b.Meta.SystemKey()
	}
	sysOf := func(clip string) string {
		if sk := runToSys[clip]; sk != "" {
			return sk
		}
		return clip
	}
	want := canonicalPairKey(p.Task, seg, arenaSideSystem(p.SideA), arenaSideSystem(p.SideB))
	for _, v := range mine {
		if canonicalPairKey(v.Task, seg, sysOf(v.RunA), sysOf(v.RunB)) == want {
			return true, nil
		}
	}
	return false, nil
}

// verifiedRealityDuplicate reports whether voter already cast a verified vote on ch's
// (suite, task, segment, clip). The caller holds voteMu.
func (s *Server) verifiedRealityDuplicate(voter string, ch *realityChallenge) (bool, error) {
	votes, err := s.opts.Store.ListRealityVotes(ch.Task)
	if err != nil {
		return false, err
	}
	seg := segmentOrFull(ch.Segment)
	for _, rv := range votes {
		if runstore.IsVerifiedVoterTier(rv.VoterTier) && rv.Voter == voter && rv.SuiteVersion == ch.SuiteVersion &&
			rv.Task == ch.Task && segmentOrFull(rv.Segment) == seg && rv.ClipID == ch.Clip.ClipID {
			return true, nil
		}
	}
	return false, nil
}

// --- Leaderboard tiers ---

// parseLeaderboardTiers splits ?tier= into the vote tier (public-passkey | all) and the legacy scene
// tier filter (anchored | cinema | holdout); ?vote_tier= sets the vote tier explicitly.
func (s *Server) parseLeaderboardTiers(q url.Values) (voteTier, sceneTier string, err error) {
	voteTier = voteTierAll
	if s.idVerifier() != nil {
		voteTier = voteTierPublic
	}
	switch t := strings.ToLower(strings.TrimSpace(q.Get("tier"))); t {
	case "":
	case voteTierPublic, voteTierAll:
		voteTier = t
	case "anchored", "cinema", "holdout":
		sceneTier = t
	default:
		return "", "", errors.New("tier must be public-passkey, all, anchored, cinema or holdout")
	}
	switch t := strings.ToLower(strings.TrimSpace(q.Get("vote_tier"))); t {
	case "":
	case voteTierPublic, voteTierAll:
		voteTier = t
	default:
		return "", "", errors.New("vote_tier must be public-passkey or all")
	}
	return voteTier, sceneTier, nil
}

// --- CORS ---

func isAuthPath(p string) bool {
	return p == "/api/v1/auth" || strings.HasPrefix(p, "/api/v1/auth/")
}

// withCORS grants credentialed cross-origin access only to allowlisted origins. Any other origin
// gets an anonymous wildcard on public reads and nothing at all on auth routes or mutations.
func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Add("Vary", "Origin")
		origin := r.Header.Get("Origin")
		method := r.Method
		if method == http.MethodOptions {
			if m := strings.TrimSpace(r.Header.Get("Access-Control-Request-Method")); m != "" {
				method = strings.ToUpper(m)
			}
		}
		switch {
		case origin != "" && s.isAllowedOrigin(origin):
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Credentials", "true")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		case !isAuthPath(r.URL.Path) && (method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions):
			h.Set("Access-Control-Allow-Origin", "*")
			h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Content-Type")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isAllowedOrigin reports whether origin may make credentialed requests: it gates CORS and the
// Origin check that protects cookie-authenticated mutations against cross-site request forgery.
func (s *Server) isAllowedOrigin(origin string) bool {
	if len(s.allowedOrigins) > 0 {
		return s.allowedOrigins[origin]
	}
	return defaultOriginAllowed(origin)
}

// defaultOriginAllowed accepts https://automagik.si and https://<labels>.automagik.si without a
// port, plus http://localhost[:port], http://127.0.0.1[:port] and http://[::1][:port] for local
// development. The
// origin must be exactly scheme://host[:port], lowercase, with no userinfo, path, query or fragment.
func defaultOriginAllowed(origin string) bool {
	if origin != strings.ToLower(origin) {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Opaque != "" || u.Path != "" || u.RawPath != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || origin != u.Scheme+"://"+u.Host {
		return false
	}
	host, port := u.Hostname(), u.Port()
	switch u.Scheme {
	case "https":
		if port != "" || strings.HasSuffix(u.Host, ":") {
			return false
		}
		if host == "automagik.si" {
			return true
		}
		sub, ok := strings.CutSuffix(host, ".automagik.si")
		return ok && len(host) <= 253 && validDNSLabels(sub)
	case "http":
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			return false
		}
		if strings.HasSuffix(u.Host, ":") {
			return false
		}
		if port == "" {
			return true
		}
		n, err := strconv.Atoi(port)
		return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
	}
	return false
}

func validDNSLabels(s string) bool {
	if s == "" {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func compileAllowedOrigins(list []string) map[string]bool {
	out := map[string]bool{}
	for _, o := range list {
		if o = strings.TrimSpace(o); o != "" && o != "*" && o != "null" {
			out[o] = true
		}
	}
	return out
}
