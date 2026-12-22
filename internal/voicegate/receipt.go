package voicegate

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ReceiptSchemaVersion is the canonical G-V5 receipt schema identifier.
const ReceiptSchemaVersion = "lmark.voice_gate.gv5.v1"

// LatencyHistogram summarizes observed latency samples in milliseconds.
type LatencyHistogram struct {
	Count int     `json:"count"`
	MinMs float64 `json:"min_ms"`
	P50Ms float64 `json:"p50_ms"`
	P95Ms float64 `json:"p95_ms"`
	MaxMs float64 `json:"max_ms"`
}

// ComputeHistogram computes deterministic min/p50/p95/max over latency samples in ms.
func ComputeHistogram(samples []float64) LatencyHistogram {
	if len(samples) == 0 {
		return LatencyHistogram{}
	}
	cp := make([]float64, len(samples))
	copy(cp, samples)
	sort.Float64s(cp)
	return LatencyHistogram{
		Count: len(cp),
		MinMs: round2(cp[0]),
		P50Ms: round2(percentile(cp, 50)),
		P95Ms: round2(percentile(cp, 95)),
		MaxMs: round2(cp[len(cp)-1]),
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	// Nearest-rank ceiling percentile (conservative for SLA gates like p95 <= 1500 ms).
	rank := int(math.Ceil((p / 100.0) * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// LatencySummary groups all required G-V5 latency histograms.
type LatencySummary struct {
	MouthTTFAMs     LatencyHistogram `json:"mouth_ttfa_ms"`
	BargeInStopMs   LatencyHistogram `json:"barge_in_stop_ms"`
	BrainAdmittedMs LatencyHistogram `json:"brain_admitted_ms"`
}

// PurityViolationCounts tracks exact live violation counts by category for G-V1.
type PurityViolationCounts struct {
	WhatsAppShorthand int `json:"whatsapp_shorthand"`
	Markdown          int `json:"markdown"`
	URLs              int `json:"urls"`
	MarkupCodeFences  int `json:"markup_code_fences"`
	RawJSON           int `json:"raw_json"`
	Emojis            int `json:"emojis"`
	RawCurrency       int `json:"raw_currency"`
	RepeatedIntro     int `json:"repeated_turn0_intro"`
	Total             int `json:"total"`
}

// GV1SuiteResult records G-V1 Modality Purity results.
type GV1SuiteResult struct {
	Passed                 bool                  `json:"passed"`
	Executed               bool                  `json:"executed"`
	CorpusSHA256Verified   bool                  `json:"corpus_sha256_verified"`
	OfflineNegativesRatio  string                `json:"offline_negatives_ratio"`
	OfflinePositivesRatio  string                `json:"offline_positives_ratio"`
	OfflineGuardPassed     bool                  `json:"offline_guard_passed"`
	LivePromptsTarget      int                   `json:"live_prompts_target"`
	LivePromptsExecuted    int                   `json:"live_prompts_executed"`
	TTSDispatchesInspected int                   `json:"tts_dispatches_inspected"`
	LiveViolationCounts    PurityViolationCounts `json:"live_violation_counts"`
	Failures               []string              `json:"failures,omitempty"`
}

// BargeInCellResult records pass/total and latency stats for one (locale, SNR) cell.
type BargeInCellResult struct {
	Locale            string  `json:"locale"`
	SNRdB             int     `json:"snr_db"`
	PassedUnder300    int     `json:"passed_under_300ms"`
	Measured          int     `json:"measured"`
	LatencyMisses     int     `json:"latency_misses"`
	IntegrityFailures int     `json:"integrity_failures"`
	Total             int     `json:"total"`
	Ratio             string  `json:"ratio"`
	P50StopMs         float64 `json:"p50_stop_ms"`
	P95StopMs         float64 `json:"p95_stop_ms"`
	MaxStopMs         float64 `json:"max_stop_ms"`
	Passed            bool    `json:"passed"`
}

// GV2SuiteResult records G-V2 Full-Duplex Barge-In & 0 Self-Echo results.
type GV2SuiteResult struct {
	Passed                            bool                         `json:"passed"`
	Executed                          bool                         `json:"executed"`
	EchoOnlyFalseTriggers             int                          `json:"echo_only_false_triggers"`
	EchoOnlyTotal                     int                          `json:"echo_only_total"`
	EchoOnlyRatio                     string                       `json:"echo_only_ratio"`
	PositiveMicSpeechVerified         bool                         `json:"positive_mic_speech_verified"`
	NearEndCells                      map[string]BargeInCellResult `json:"near_end_cells"`
	DelegatedBrainSurvivedOnBargeIn   bool                         `json:"delegated_brain_survived_on_barge_in"`
	DelegatedBrainCancelledOnStopWork bool                         `json:"delegated_brain_cancelled_on_stop_work"`
	Failures                          []string                     `json:"failures,omitempty"`
}

// GV3SuiteResult records G-V3 Brain<->Mouth Separation & E2E Latency results.
type GV3SuiteResult struct {
	Passed                            bool     `json:"passed"`
	Executed                          bool     `json:"executed"`
	SmallTalkTurns                    int      `json:"small_talk_turns"`
	SmallTalkBrainCalls               int      `json:"small_talk_brain_calls"`
	SmallTalkWorkspaceTools           int      `json:"small_talk_workspace_tools"`
	SmallTalkWarmP95TTFAMs            float64  `json:"small_talk_warm_p95_ttfa_ms"`
	DeepToolTurns                     int      `json:"deep_tool_turns"`
	DeepToolAckMaxTTFAMs              float64  `json:"deep_tool_ack_max_ttfa_ms"`
	DeepToolBrainAdmittedCount        int      `json:"deep_tool_brain_admitted_count"`
	DeepToolSummariesExactOne         int      `json:"deep_tool_summaries_exact_one"`
	DeepToolLostOrDupOrStaleSummaries int      `json:"deep_tool_lost_or_dup_or_stale_summaries"`
	SupersessionVerified              bool     `json:"supersession_verified"`
	DuplicateUtteranceRejected        bool     `json:"duplicate_utterance_rejected"`
	Failures                          []string `json:"failures,omitempty"`
}

// GV4SuiteResult records G-V4 Audio Continuity results.
type GV4SuiteResult struct {
	Passed                        bool     `json:"passed"`
	Executed                      bool     `json:"executed"`
	NegotiatedSampleRateHz        int      `json:"negotiated_sample_rate_hz"`
	TotalAudioFramesVerified      int      `json:"total_audio_frames_verified"`
	TTSDispatchCount              int      `json:"tts_dispatch_count"`
	TTSCompleteCount              int      `json:"tts_complete_count"`
	SampleRateMismatches          int      `json:"sample_rate_mismatches"`
	TruncatedMarkedCompleted      int      `json:"truncated_marked_completed"`
	MidWordVADClips               int      `json:"mid_word_vad_clips"`
	MuteUnmuteCycles              int      `json:"mute_unmute_cycles"`
	MuteUnmuteDeadlocks           int      `json:"mute_unmute_deadlocks"`
	PostMuteMicRecoveryVerified   bool     `json:"post_mute_mic_recovery_verified"`
	WordBoundaryVADVerified       bool     `json:"word_boundary_vad_verified"`
	MidListPrematureInterruptions int      `json:"mid_list_premature_interruptions"`
	MultiPauseEnumerationVerified bool     `json:"multi_pause_enumeration_verified"`
	Failures                      []string `json:"failures,omitempty"`
}

// GV5SuiteResult records G-V5 Signed Receipt self-verification status.
type GV5SuiteResult struct {
	Passed            bool     `json:"passed"`
	Executed          bool     `json:"executed"`
	CanonicalSigned   bool     `json:"canonical_signed"`
	SignatureVerified bool     `json:"signature_verified"`
	KeyedHMACVerified bool     `json:"keyed_hmac_verified,omitempty"`
	Failures          []string `json:"failures,omitempty"`
}

// SuitesSummary groups G-V1..G-V5 verdicts.
type SuitesSummary struct {
	GV1 GV1SuiteResult `json:"g_v1"`
	GV2 GV2SuiteResult `json:"g_v2"`
	GV3 GV3SuiteResult `json:"g_v3"`
	GV4 GV4SuiteResult `json:"g_v4"`
	GV5 GV5SuiteResult `json:"g_v5"`
}

// Receipt is the canonical signed G-V5 output emitted by voice-gate.
type Receipt struct {
	Schema               string         `json:"schema"`
	GeneratedAtUTC       string         `json:"generated_at_utc"`
	AlexGitSHA           string         `json:"alex_git_sha"`
	CorpusSHA256         string         `json:"corpus_sha256"`
	ModelID              string         `json:"model_id"`
	TTSEndpointRedacted  string         `json:"tts_endpoint_redacted"`
	STTEndpointRedacted  string         `json:"stt_endpoint_redacted"`
	WSEndpointRedacted   string         `json:"ws_endpoint_redacted"`
	LiveExecution        bool           `json:"live_execution"`
	Blocker              string         `json:"blocker,omitempty"`
	Suites               SuitesSummary  `json:"suites"`
	LatencyMs            LatencySummary `json:"latency_ms"`
	ReceiptAuthenticated bool           `json:"receipt_authenticated"`
	OverallPass          bool           `json:"overall_pass"`
	ReceiptSHA256        string         `json:"receipt_sha256"`
	ReceiptHMACSHA256    string         `json:"receipt_hmac_sha256,omitempty"`
}

var (
	allowedEndpointPaths = map[string]bool{
		"/":                        true,
		"/v1/live":                 true,
		"/v1/audio/speech":         true,
		"/v1/audio/transcriptions": true,
		"/v1/chat/completions":     true,
	}
	reAllowedModelID  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}(?:/[A-Za-z0-9][A-Za-z0-9._-]{0,63})?$`)
	reHex40           = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	reHex64           = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	reSafeRedactIP    = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)
	reSafeRedactIPv6  = regexp.MustCompile(`\[[0-9a-fA-F:]+\](?::\d{1,5})?`)
	reSafeRedactURL   = regexp.MustCompile(`(?i)\b(?:https?|wss?)://[^\s"']+`)
	reSafeRedactAuth  = regexp.MustCompile(`(?i)\b(?:bearer\s+\S+|(?:api[_-]?key|token|secret|password)\s*[:=]\s*\S+)`)
	reSafeRedactEmail = regexp.MustCompile(`(?i)\b[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}\b`)
	reSafeRedactQuote = regexp.MustCompile(`"[^"]*"`)
)

// RedactEndpoint redacts any URL to safe `scheme://host-class/allowlisted-path` form with zero
// secrets, credentials, query params, private IPs, Tailscale IPs, private hostnames, or custom paths.
func RedactEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "unconfigured"
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "invalid-endpoint"
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "ws" && scheme != "wss" {
		return "invalid-endpoint"
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "invalid-endpoint"
	}
	hostClass := "redacted-host"
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		hostClass = "loopback"
	} else if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() {
			hostClass = "loopback"
		} else {
			hostClass = "redacted-ip"
		}
	}
	cleanPath := u.EscapedPath()
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !allowedEndpointPaths[cleanPath] {
		cleanPath = "/redacted-path"
	}
	return fmt.Sprintf("%s://%s%s", scheme, hostClass, cleanPath)
}

// IsValidGitSHA40 validates that sha is a full 40-hex-character git commit SHA (not short or all-zero).
func IsValidGitSHA40(sha string) bool {
	s := strings.TrimSpace(sha)
	if !reHex40.MatchString(s) {
		return false
	}
	// Reject degenerate all-zero / all-same placeholder SHAs.
	allSame := true
	first := strings.ToLower(s[:1])[0]
	for i := 1; i < len(s); i++ {
		if strings.ToLower(s[i : i+1])[0] != first {
			allSame = false
			break
		}
	}
	return !allSame
}

// IsValidModelID strictly allowlists safe model identifiers (rejecting emails, URLs, paths, IPs, and PII).
func IsValidModelID(modelID string) bool {
	s := strings.TrimSpace(modelID)
	if len(s) < 3 || len(s) > 128 || strings.Contains(s, "..") || net.ParseIP(s) != nil {
		return false
	}
	switch strings.ToLower(s) {
	case "unknown", "unconfigured", "none", "null", "n/a", "placeholder", "redacted-invalid-model-id":
		return false
	}
	return reAllowedModelID.MatchString(s)
}

// IsValidRedactedEndpoint verifies a redacted endpoint is configured (not unconfigured/invalid)
// and matches one of the allowed schemes.
func IsValidRedactedEndpoint(redacted string, allowedSchemes ...string) bool {
	s := strings.TrimSpace(redacted)
	if s == "" || s == "unconfigured" || s == "invalid-endpoint" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	schemeOK := false
	for _, want := range allowedSchemes {
		if u.Scheme == want {
			schemeOK = true
			break
		}
	}
	if !schemeOK {
		return false
	}
	switch u.Host {
	case "loopback", "redacted-ip", "redacted-host":
		return true
	default:
		return false
	}
}

// SanitizeReceiptText strips raw dial addresses, private IPs, unredacted URLs, secrets, emails,
// and quoted spoken excerpts so sensitive values can never leak into serialized receipts.
func SanitizeReceiptText(s string) string {
	out := strings.TrimSpace(s)
	if out == "" {
		return ""
	}
	out = strings.ReplaceAll(out, "\r", " ")
	out = strings.ReplaceAll(out, "\n", " ")
	out = reSafeRedactAuth.ReplaceAllString(out, "[redacted-secret]")
	out = reSafeRedactEmail.ReplaceAllString(out, "[redacted-email]")
	out = reSafeRedactURL.ReplaceAllStringFunc(out, func(m string) string {
		// Keep already-redacted canonical endpoint placeholders; redact everything else.
		if IsValidRedactedEndpoint(m, "http", "https", "ws", "wss") {
			return m
		}
		return RedactEndpoint(m)
	})
	out = reSafeRedactIPv6.ReplaceAllString(out, "[redacted-ip]")
	out = reSafeRedactIP.ReplaceAllString(out, "[redacted-ip]")
	out = reSafeRedactQuote.ReplaceAllString(out, "[redacted-text]")

	// Restrict to printable ASCII and collapse excessive whitespace.
	var b strings.Builder
	b.Grow(len(out))
	prevSpace := false
	for _, r := range out {
		if r < 0x20 || r > 0x7e {
			continue
		}
		if r == ' ' {
			if prevSpace {
				continue
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
		b.WriteRune(r)
		if b.Len() >= 180 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func sanitizeFailureSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, item := range in {
		clean := SanitizeReceiptText(item)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func appendUniqueFailure(dst *[]string, msg string) {
	clean := SanitizeReceiptText(msg)
	if clean == "" {
		return
	}
	for _, existing := range *dst {
		if existing == clean {
			return
		}
	}
	*dst = append(*dst, clean)
}

func validateReceiptProvenance(r *Receipt) []string {
	var errs []string
	if !IsValidGitSHA40(r.AlexGitSHA) {
		errs = append(errs, "invalid_alex_git_sha:require_40_hex")
	}
	if strings.ToLower(strings.TrimSpace(r.CorpusSHA256)) != ExpectedCorpusSHA256 {
		errs = append(errs, "corpus_sha256_not_pinned")
	}
	if !IsValidModelID(r.ModelID) {
		errs = append(errs, "invalid_model_id")
	}
	if !IsValidRedactedEndpoint(r.TTSEndpointRedacted, "http", "https") {
		errs = append(errs, "invalid_tts_endpoint")
	}
	if !IsValidRedactedEndpoint(r.STTEndpointRedacted, "http", "https") {
		errs = append(errs, "invalid_stt_endpoint")
	}
	if !IsValidRedactedEndpoint(r.WSEndpointRedacted, "ws", "wss") {
		errs = append(errs, "invalid_ws_endpoint")
	}
	if !r.LiveExecution {
		errs = append(errs, "live_execution_incomplete")
	}
	if !(r.Suites.GV1.Executed && r.Suites.GV2.Executed && r.Suites.GV3.Executed && r.Suites.GV4.Executed) {
		errs = append(errs, "incomplete_suite_execution")
	}
	return errs
}

var requiredGV2Cells = []string{"pt-BR/0dB", "pt-BR/-3dB", "pt-BR/+6dB", "en/0dB", "en/-3dB", "en/+6dB"}

var requiredGV2CellSpecs = []struct {
	key    string
	locale string
	snrDB  int
}{
	{"pt-BR/0dB", "pt-BR", 0},
	{"pt-BR/-3dB", "pt-BR", -3},
	{"pt-BR/+6dB", "pt-BR", 6},
	{"en/0dB", "en", 0},
	{"en/-3dB", "en", -3},
	{"en/+6dB", "en", 6},
}

func histogramValid(h LatencyHistogram) bool {
	return h.Count > 0 && h.MinMs >= 0 && h.P50Ms >= h.MinMs && h.P95Ms >= h.P50Ms && h.MaxMs >= h.P95Ms && h.MaxMs > 0
}

func gv1EvidenceOK(g GV1SuiteResult) bool {
	vc := g.LiveViolationCounts
	return g.Executed && g.CorpusSHA256Verified && g.OfflineGuardPassed &&
		g.OfflineNegativesRatio == "40/40" && g.OfflinePositivesRatio == "40/40" &&
		g.LivePromptsTarget >= 64 && g.LivePromptsExecuted == g.LivePromptsTarget &&
		g.TTSDispatchesInspected >= g.LivePromptsExecuted && g.TTSDispatchesInspected >= 64 &&
		vc.Total == 0 && vc.WhatsAppShorthand == 0 && vc.Markdown == 0 && vc.URLs == 0 &&
		vc.MarkupCodeFences == 0 && vc.RawJSON == 0 && vc.Emojis == 0 && vc.RawCurrency == 0 &&
		vc.RepeatedIntro == 0 && len(g.Failures) == 0
}

func gv2EvidenceOK(g GV2SuiteResult, lat LatencySummary) bool {
	if !g.Executed || g.EchoOnlyTotal < MinEchoControlTrials || g.EchoOnlyFalseTriggers != 0 ||
		g.EchoOnlyRatio != fmt.Sprintf("0/%d", g.EchoOnlyTotal) || !g.PositiveMicSpeechVerified ||
		len(g.NearEndCells) != len(requiredGV2CellSpecs) || !g.DelegatedBrainSurvivedOnBargeIn ||
		!g.DelegatedBrainCancelledOnStopWork || len(g.Failures) > 0 {
		return false
	}
	totalMeasured := 0
	totalMeasuredMisses := 0
	maxCellMax := 0.0
	minCellP50 := math.Inf(1)
	maxCellP50 := 0.0
	minCellP95 := math.Inf(1)
	maxCellP95 := 0.0
	for _, spec := range requiredGV2CellSpecs {
		c, ok := g.NearEndCells[spec.key]
		if !ok {
			return false
		}
		minReq := int(math.Ceil(0.95 * float64(c.Total)))
		if c.Total == 20 {
			minReq = 19
		}
		if !c.Passed || c.Locale != spec.locale || c.SNRdB != spec.snrDB ||
			c.Total < MinBargeInTrialsCell || c.IntegrityFailures != 0 ||
			c.LatencyMisses < 0 || c.PassedUnder300 < minReq || c.PassedUnder300 > c.Measured ||
			c.Measured > c.Total || c.PassedUnder300+c.LatencyMisses+c.IntegrityFailures != c.Total ||
			c.Ratio != fmt.Sprintf("%d/%d", c.PassedUnder300, c.Total) ||
			c.P50StopMs < 0 || c.P95StopMs < c.P50StopMs || c.MaxStopMs < c.P95StopMs ||
			c.MaxStopMs <= 0 || c.P95StopMs >= MaxBargeInStopMs {
			return false
		}
		// Reconcile measured latency misses vs per-cell max_stop_ms against the 300 ms SLA boundary.
		// Unmeasured detection misses keep measured == passed_under_300ms (measuredMisses == 0)
		// while still counting toward latency_misses and total == passed_under_300ms + latency_misses + integrity_failures.
		measuredMisses := c.Measured - c.PassedUnder300
		if measuredMisses == 0 && c.MaxStopMs >= MaxBargeInStopMs {
			return false
		}
		if measuredMisses > 0 && c.MaxStopMs < MaxBargeInStopMs {
			return false
		}
		totalMeasured += c.Measured
		totalMeasuredMisses += measuredMisses
		if c.MaxStopMs > maxCellMax {
			maxCellMax = c.MaxStopMs
		}
		if c.P50StopMs < minCellP50 {
			minCellP50 = c.P50StopMs
		}
		if c.P50StopMs > maxCellP50 {
			maxCellP50 = c.P50StopMs
		}
		if c.P95StopMs < minCellP95 {
			minCellP95 = c.P95StopMs
		}
		if c.P95StopMs > maxCellP95 {
			maxCellP95 = c.P95StopMs
		}
	}
	h := lat.BargeInStopMs
	if !histogramValid(h) || h.Count != totalMeasured || h.P95Ms >= MaxBargeInStopMs {
		return false
	}
	// Reconcile global barge-in histogram extrema & quantiles against per-cell stats and misses.
	if math.Abs(h.MaxMs-maxCellMax) > 0.01 {
		return false
	}
	if h.MinMs > minCellP50+0.01 {
		return false
	}
	if h.P50Ms < minCellP50-0.01 || h.P50Ms > maxCellP50+0.01 {
		return false
	}
	if h.P95Ms < minCellP95-0.01 || h.P95Ms > maxCellP95+0.01 {
		return false
	}
	if totalMeasuredMisses == 0 && h.MaxMs >= MaxBargeInStopMs {
		return false
	}
	if totalMeasuredMisses > 0 && h.MaxMs < MaxBargeInStopMs {
		return false
	}
	return true
}

func gv3EvidenceOK(r *Receipt) bool {
	g := r.Suites.GV3
	lat := r.LatencyMs
	if !g.Executed || g.SmallTalkTurns < 6 || g.SmallTalkBrainCalls != 0 || g.SmallTalkWorkspaceTools != 0 ||
		g.SmallTalkWarmP95TTFAMs <= 0 || g.SmallTalkWarmP95TTFAMs > MaxMouthTTFAMs ||
		g.DeepToolTurns < 2 || g.DeepToolBrainAdmittedCount != g.DeepToolTurns ||
		g.DeepToolAckMaxTTFAMs <= 0 || g.DeepToolAckMaxTTFAMs > MaxMouthTTFAMs ||
		g.DeepToolSummariesExactOne != g.DeepToolTurns || g.DeepToolLostOrDupOrStaleSummaries != 0 ||
		!g.SupersessionVerified || !g.DuplicateUtteranceRejected || len(g.Failures) > 0 {
		return false
	}
	ttfa := lat.MouthTTFAMs
	brain := lat.BrainAdmittedMs
	if !histogramValid(ttfa) || ttfa.Count < g.SmallTalkTurns+g.DeepToolTurns ||
		ttfa.MinMs <= 0 || ttfa.MinMs > g.SmallTalkWarmP95TTFAMs+0.01 || ttfa.MinMs > g.DeepToolAckMaxTTFAMs+0.01 ||
		ttfa.MaxMs < g.SmallTalkWarmP95TTFAMs-0.01 || ttfa.MaxMs < g.DeepToolAckMaxTTFAMs-0.01 {
		return false
	}
	if r.Suites.GV4.TTSDispatchCount > 0 && ttfa.Count > r.Suites.GV4.TTSDispatchCount {
		return false
	}
	if r.Suites.GV1.Executed && ttfa.Count > r.Suites.GV1.TTSDispatchesInspected+g.SmallTalkTurns+g.DeepToolTurns {
		return false
	}
	if ttfa.Count == g.SmallTalkTurns+g.DeepToolTurns {
		bound := math.Max(g.SmallTalkWarmP95TTFAMs, g.DeepToolAckMaxTTFAMs)
		if ttfa.MaxMs > bound+0.01 || ttfa.P95Ms > MaxMouthTTFAMs {
			return false
		}
	}
	return histogramValid(brain) && brain.Count >= g.DeepToolTurns &&
		brain.MinMs > 0 && brain.MaxMs <= MaxBrainAdmittedMs
}

func gv4EvidenceOK(r *Receipt) bool {
	g := r.Suites.GV4
	if !g.Executed || g.NegotiatedSampleRateHz != SampleRateHz ||
		g.TTSDispatchCount <= 0 || g.TTSDispatchCount != g.TTSCompleteCount ||
		g.TotalAudioFramesVerified < g.TTSCompleteCount || g.TotalAudioFramesVerified < 64 ||
		g.SampleRateMismatches != 0 || g.TruncatedMarkedCompleted != 0 || g.MidWordVADClips != 0 ||
		g.MuteUnmuteCycles < 6 || g.MuteUnmuteDeadlocks != 0 ||
		!g.PostMuteMicRecoveryVerified || !g.WordBoundaryVADVerified ||
		g.MidListPrematureInterruptions != 0 || !g.MultiPauseEnumerationVerified ||
		len(g.Failures) > 0 {
		return false
	}
	// Cross-suite reconciliation: total tracked dispatches must cover all mandatory G-V1/G-V2/G-V3/G-V4 cues.
	minDispatches := r.Suites.GV1.TTSDispatchesInspected
	if r.Suites.GV2.Passed {
		nearEndTotal := 0
		for _, c := range r.Suites.GV2.NearEndCells {
			nearEndTotal += c.Total
		}
		// Mandatory G-V2 cues: positive mic probe (1) + echo trials (3 cues each per R13) + near-end trials (>=1 each) + delegated brain survival (ack+summary=2).
		minDispatches += r.Suites.GV2.EchoOnlyTotal*3 + nearEndTotal + 3
	}
	if r.Suites.GV3.Passed {
		// Mandatory G-V3 cues: small-talk + deep-tool (ack+summary each) + supersession reply (1).
		minDispatches += r.Suites.GV3.SmallTalkTurns + r.Suites.GV3.DeepToolTurns*2 + 1
	}
	// Mandatory G-V4 cues: post-mute mic recovery (1) + enumeration audio reply (1) + enumeration text reply (1).
	minDispatches += 3
	if g.TTSDispatchCount < minDispatches {
		return false
	}
	if r.LatencyMs.MouthTTFAMs.Count > g.TTSDispatchCount {
		return false
	}
	return true
}

func sanitizeEndpointField(raw string, schemes ...string) string {
	if s := strings.TrimSpace(raw); s == "" {
		return "unconfigured"
	} else if s == "unconfigured" || s == "invalid-endpoint" || IsValidRedactedEndpoint(s, schemes...) {
		return s
	}
	return RedactEndpoint(raw)
}

func rejectDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'):
			seen := make(map[string]struct{})
			for dec.More() {
				kTok, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := kTok.(string)
				if !ok {
					return fmt.Errorf("non_string_json_key")
				}
				if _, dup := seen[key]; dup {
					return fmt.Errorf("duplicate_json_key:%s", key)
				}
				seen[key] = struct{}{}
				if err := walk(); err != nil {
					return err
				}
			}
			_, err := dec.Token()
			return err
		case json.Delim('['):
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err := dec.Token()
			return err
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("unexpected trailing token")
	}
	return nil
}

// SignReceipt computes the deterministic canonical payload digest (`receipt_sha256`), validates
// provenance without overwriting pre-existing G-V5 failures, sanitizes all free-form fields,
// computes `overall_pass`, and returns canonical pretty-printed JSON bytes.
func SignReceipt(r *Receipt) ([]byte, error) {
	return SignReceiptWithKey(r, nil)
}

// SignReceiptWithKey signs a receipt with canonical `receipt_sha256` and, when hmacKey is
// non-empty, additionally binds an authenticated `receipt_hmac_sha256`.
// Unkeyed receipts emit `receipt_authenticated=false` and can NEVER claim `overall_pass=true`.
func SignReceiptWithKey(r *Receipt, hmacKey []byte) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("receipt is nil")
	}
	r.Schema = ReceiptSchemaVersion
	r.Blocker = SanitizeReceiptText(r.Blocker)
	r.Suites.GV1.Failures = sanitizeFailureSlice(r.Suites.GV1.Failures)
	r.Suites.GV2.Failures = sanitizeFailureSlice(r.Suites.GV2.Failures)
	r.Suites.GV3.Failures = sanitizeFailureSlice(r.Suites.GV3.Failures)
	r.Suites.GV4.Failures = sanitizeFailureSlice(r.Suites.GV4.Failures)
	r.Suites.GV5.Failures = sanitizeFailureSlice(r.Suites.GV5.Failures)

	// Strictly allowlist serialized identifiers before marshaling so emails/URLs/PII never leak.
	r.TTSEndpointRedacted = sanitizeEndpointField(r.TTSEndpointRedacted, "http", "https")
	r.STTEndpointRedacted = sanitizeEndpointField(r.STTEndpointRedacted, "http", "https")
	r.WSEndpointRedacted = sanitizeEndpointField(r.WSEndpointRedacted, "ws", "wss")
	if !IsValidModelID(r.ModelID) {
		appendUniqueFailure(&r.Suites.GV5.Failures, "invalid_model_id")
		r.ModelID = "redacted-invalid-model-id"
	} else {
		r.ModelID = strings.TrimSpace(r.ModelID)
	}
	if !IsValidGitSHA40(r.AlexGitSHA) {
		appendUniqueFailure(&r.Suites.GV5.Failures, "invalid_alex_git_sha:require_40_hex")
		r.AlexGitSHA = "redacted-invalid-sha"
	} else {
		r.AlexGitSHA = strings.ToLower(strings.TrimSpace(r.AlexGitSHA))
	}
	if cs := strings.TrimSpace(r.CorpusSHA256); cs != "" && !reHex64.MatchString(cs) {
		appendUniqueFailure(&r.Suites.GV5.Failures, "invalid_corpus_sha256")
		r.CorpusSHA256 = "redacted-invalid-sha"
	} else {
		r.CorpusSHA256 = strings.ToLower(cs)
	}

	// Never overwrite a pre-existing explicit G-V5 failure state.
	if r.Suites.GV5.Executed && !r.Suites.GV5.Passed && len(r.Suites.GV5.Failures) == 0 {
		appendUniqueFailure(&r.Suites.GV5.Failures, "gv5_preexisting_failure")
	}

	for _, chk := range []struct {
		passed *bool
		ok     bool
		code   string
	}{
		{&r.Suites.GV1.Passed, gv1EvidenceOK(r.Suites.GV1), "gv1_evidence_insufficient"},
		{&r.Suites.GV2.Passed, gv2EvidenceOK(r.Suites.GV2, r.LatencyMs), "gv2_evidence_insufficient"},
		{&r.Suites.GV3.Passed, gv3EvidenceOK(r), "gv3_evidence_insufficient"},
		{&r.Suites.GV4.Passed, gv4EvidenceOK(r), "gv4_evidence_insufficient"},
	} {
		if *chk.passed && !chk.ok {
			*chk.passed = false
			appendUniqueFailure(&r.Suites.GV5.Failures, chk.code)
		}
	}

	if r.LiveExecution && !(r.Suites.GV1.Executed && r.Suites.GV2.Executed && r.Suites.GV3.Executed && r.Suites.GV4.Executed) {
		r.LiveExecution = false
		appendUniqueFailure(&r.Suites.GV5.Failures, "live_execution_claimed_without_all_suites")
	}
	for _, pe := range validateReceiptProvenance(r) {
		appendUniqueFailure(&r.Suites.GV5.Failures, pe)
	}
	authenticated := len(hmacKey) > 0
	if !authenticated {
		appendUniqueFailure(&r.Suites.GV5.Failures, "unauthenticated_receipt:require_signing_key_env")
	}
	r.ReceiptAuthenticated = authenticated
	r.Suites.GV5.Executed, r.Suites.GV5.CanonicalSigned, r.Suites.GV5.SignatureVerified, r.Suites.GV5.KeyedHMACVerified = true, true, true, authenticated
	r.Suites.GV5.Passed = len(r.Suites.GV5.Failures) == 0 && r.LiveExecution && authenticated
	r.OverallPass = authenticated && r.LiveExecution && strings.ToLower(strings.TrimSpace(r.CorpusSHA256)) == ExpectedCorpusSHA256 &&
		r.Suites.GV1.Executed && r.Suites.GV1.Passed && r.Suites.GV2.Executed && r.Suites.GV2.Passed &&
		r.Suites.GV3.Executed && r.Suites.GV3.Passed && r.Suites.GV4.Executed && r.Suites.GV4.Passed &&
		r.Suites.GV5.Executed && r.Suites.GV5.Passed

	// Compute SHA-256 (and optional HMAC-SHA256) over canonical compact JSON with digest fields cleared.
	r.ReceiptSHA256 = ""
	r.ReceiptHMACSHA256 = ""
	canonicalPayload, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("marshal canonical receipt payload: %w", err)
	}
	sum := sha256.Sum256(canonicalPayload)
	r.ReceiptSHA256 = hex.EncodeToString(sum[:])
	if len(hmacKey) > 0 {
		mac := hmac.New(sha256.New, hmacKey)
		_, _ = mac.Write(canonicalPayload)
		r.ReceiptHMACSHA256 = hex.EncodeToString(mac.Sum(nil))
	}

	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal signed receipt: %w", err)
	}
	out = append(out, '\n')
	if err := VerifyReceiptWithKey(out, hmacKey); err != nil {
		return nil, fmt.Errorf("self-verify signed receipt: %w", err)
	}
	return out, nil
}

// VerifyReceipt strictly validates schema (rejecting unknown/extra JSON fields), canonical
// `receipt_sha256`, and overall_pass provenance consistency.
func VerifyReceipt(raw []byte) error {
	return VerifyReceiptWithKey(raw, nil)
}

func requireExplicitReceiptFields(raw []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("invalid receipt json object: %w", err)
	}
	suitesRaw, ok := top["suites"]
	if !ok {
		return fmt.Errorf("missing required field suites")
	}
	var suites map[string]json.RawMessage
	if err := json.Unmarshal(suitesRaw, &suites); err != nil {
		return fmt.Errorf("invalid suites object: %w", err)
	}
	gv4Raw, ok := suites["g_v4"]
	if !ok {
		return fmt.Errorf("missing required field suites.g_v4")
	}
	var gv4 map[string]json.RawMessage
	if err := json.Unmarshal(gv4Raw, &gv4); err != nil {
		return fmt.Errorf("invalid suites.g_v4 object: %w", err)
	}
	midRaw, ok := gv4["mid_list_premature_interruptions"]
	if !ok {
		return fmt.Errorf("missing required field suites.g_v4.mid_list_premature_interruptions")
	}
	midTrim := bytes.TrimSpace(midRaw)
	if len(midTrim) == 0 || bytes.Equal(midTrim, []byte("null")) {
		return fmt.Errorf("invalid null field suites.g_v4.mid_list_premature_interruptions")
	}
	var midVal int
	if err := json.Unmarshal(midTrim, &midVal); err != nil {
		return fmt.Errorf("invalid integer field suites.g_v4.mid_list_premature_interruptions: %w", err)
	}
	enumRaw, ok := gv4["multi_pause_enumeration_verified"]
	if !ok {
		return fmt.Errorf("missing required field suites.g_v4.multi_pause_enumeration_verified")
	}
	enumTrim := bytes.TrimSpace(enumRaw)
	if len(enumTrim) == 0 || bytes.Equal(enumTrim, []byte("null")) {
		return fmt.Errorf("invalid null field suites.g_v4.multi_pause_enumeration_verified")
	}
	var enumVal bool
	if err := json.Unmarshal(enumTrim, &enumVal); err != nil {
		return fmt.Errorf("invalid boolean field suites.g_v4.multi_pause_enumeration_verified: %w", err)
	}
	return nil
}

// VerifyReceiptWithKey performs strict schema + duplicate-key + canonical digest verification,
// enforces measurement-derived suite pass evidence, and authenticates `receipt_hmac_sha256`
// (strictly required for `overall_pass=true` receipts).
func VerifyReceiptWithKey(raw []byte, hmacKey []byte) error {
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return fmt.Errorf("invalid receipt json: %w", err)
	}
	if err := requireExplicitReceiptFields(raw); err != nil {
		return err
	}
	var r Receipt
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return fmt.Errorf("decode receipt strictly: %w", err)
	}
	// Ensure no trailing JSON tokens exist after the receipt object.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("unexpected trailing data in receipt")
	}

	if r.Schema != ReceiptSchemaVersion {
		return fmt.Errorf("unexpected schema %q (want %q)", r.Schema, ReceiptSchemaVersion)
	}
	claimed := strings.ToLower(strings.TrimSpace(r.ReceiptSHA256))
	if !reHex64.MatchString(claimed) {
		return fmt.Errorf("invalid receipt_sha256 format")
	}
	claimedHMAC := strings.ToLower(strings.TrimSpace(r.ReceiptHMACSHA256))
	if len(hmacKey) > 0 && !reHex64.MatchString(claimedHMAC) {
		return fmt.Errorf("missing or invalid receipt_hmac_sha256")
	}

	rCopy := r
	rCopy.ReceiptSHA256 = ""
	rCopy.ReceiptHMACSHA256 = ""
	canonicalPayload, err := json.Marshal(&rCopy)
	if err != nil {
		return fmt.Errorf("re-marshal canonical payload: %w", err)
	}
	sum := sha256.Sum256(canonicalPayload)
	actual := hex.EncodeToString(sum[:])
	if actual != claimed {
		return fmt.Errorf("receipt_sha256 mismatch: got %s, claimed %s", actual, claimed)
	}
	if len(hmacKey) > 0 {
		mac := hmac.New(sha256.New, hmacKey)
		_, _ = mac.Write(canonicalPayload)
		expectedHMAC := mac.Sum(nil)
		claimedBytes, err := hex.DecodeString(claimedHMAC)
		if err != nil || !hmac.Equal(expectedHMAC, claimedBytes) {
			return fmt.Errorf("receipt_hmac_sha256 mismatch")
		}
	}

	// Verify any suite claiming passed=true is backed by actual recorded measurements.
	if (r.Suites.GV1.Passed && !gv1EvidenceOK(r.Suites.GV1)) || (r.Suites.GV2.Passed && !gv2EvidenceOK(r.Suites.GV2, r.LatencyMs)) ||
		(r.Suites.GV3.Passed && !gv3EvidenceOK(&r)) || (r.Suites.GV4.Passed && !gv4EvidenceOK(&r)) {
		return fmt.Errorf("suite_passed_without_evidence")
	}

	// Enforce authenticated signing key + provenance + full evidence if overall_pass claims true.
	if r.OverallPass {
		if len(hmacKey) == 0 || !r.ReceiptAuthenticated || !r.Suites.GV5.KeyedHMACVerified || !reHex64.MatchString(claimedHMAC) {
			return fmt.Errorf("overall_pass=true requires authenticated HMAC-SHA256 signing key")
		}
		if provErrs := validateReceiptProvenance(&r); len(provErrs) > 0 {
			return fmt.Errorf("overall_pass=true violates provenance: %s", strings.Join(provErrs, ","))
		}
		if !(r.Suites.GV1.Passed && r.Suites.GV2.Passed && r.Suites.GV3.Passed && r.Suites.GV4.Passed && r.Suites.GV5.Passed) {
			return fmt.Errorf("overall_pass=true with failing suite")
		}
	}
	return nil
}

// WriteReceiptFile atomically writes signed receipt bytes to path (creating parent directories).
func WriteReceiptFile(path string, data []byte) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create receipt dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write temp receipt: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename receipt into place: %w", err)
	}
	return nil
}
