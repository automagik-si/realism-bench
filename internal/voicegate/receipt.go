package voicegate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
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
	Passed                   bool                  `json:"passed"`
	Executed                 bool                  `json:"executed"`
	CorpusSHA256Verified     bool                  `json:"corpus_sha256_verified"`
	OfflineNegativesRatio    string                `json:"offline_negatives_ratio"`
	OfflinePositivesRatio    string                `json:"offline_positives_ratio"`
	OfflineGuardPassed       bool                  `json:"offline_guard_passed"`
	LivePromptsTarget        int                   `json:"live_prompts_target"`
	LivePromptsExecuted      int                   `json:"live_prompts_executed"`
	TTSDispatchesInspected   int                   `json:"tts_dispatches_inspected"`
	LiveViolationCounts      PurityViolationCounts `json:"live_violation_counts"`
	Failures                 []string              `json:"failures,omitempty"`
}

// BargeInCellResult records pass/total and latency stats for one (locale, SNR) cell.
type BargeInCellResult struct {
	Locale          string  `json:"locale"`
	SNRdB           int     `json:"snr_db"`
	PassedUnder300  int     `json:"passed_under_300ms"`
	Total           int     `json:"total"`
	Ratio           string  `json:"ratio"`
	P50StopMs       float64 `json:"p50_stop_ms"`
	P95StopMs       float64 `json:"p95_stop_ms"`
	MaxStopMs       float64 `json:"max_stop_ms"`
	Passed          bool    `json:"passed"`
}

// GV2SuiteResult records G-V2 Full-Duplex Barge-In & 0 Self-Echo results.
type GV2SuiteResult struct {
	Passed                            bool                         `json:"passed"`
	Executed                          bool                         `json:"executed"`
	EchoOnlyFalseTriggers             int                          `json:"echo_only_false_triggers"`
	EchoOnlyTotal                     int                          `json:"echo_only_total"`
	EchoOnlyRatio                     string                       `json:"echo_only_ratio"`
	NearEndCells                      map[string]BargeInCellResult `json:"near_end_cells"`
	DelegatedBrainSurvivedOnBargeIn   bool                         `json:"delegated_brain_survived_on_barge_in"`
	DelegatedBrainCancelledOnStopWork bool                         `json:"delegated_brain_cancelled_on_stop_work"`
	Failures                          []string                     `json:"failures,omitempty"`
}

// GV3SuiteResult records G-V3 Brain<->Mouth Separation & E2E Latency results.
type GV3SuiteResult struct {
	Passed                              bool     `json:"passed"`
	Executed                            bool     `json:"executed"`
	SmallTalkTurns                      int      `json:"small_talk_turns"`
	SmallTalkBrainCalls                 int      `json:"small_talk_brain_calls"`
	SmallTalkWorkspaceTools             int      `json:"small_talk_workspace_tools"`
	SmallTalkWarmP95TTFAMs              float64  `json:"small_talk_warm_p95_ttfa_ms"`
	DeepToolTurns                       int      `json:"deep_tool_turns"`
	DeepToolAckMaxTTFAMs                float64  `json:"deep_tool_ack_max_ttfa_ms"`
	DeepToolBrainAdmittedCount          int      `json:"deep_tool_brain_admitted_count"`
	DeepToolSummariesExactOne           int      `json:"deep_tool_summaries_exact_one"`
	DeepToolLostOrDupOrStaleSummaries   int      `json:"deep_tool_lost_or_dup_or_stale_summaries"`
	Failures                            []string `json:"failures,omitempty"`
}

// GV4SuiteResult records G-V4 Audio Continuity results.
type GV4SuiteResult struct {
	Passed                   bool     `json:"passed"`
	Executed                 bool     `json:"executed"`
	NegotiatedSampleRateHz   int      `json:"negotiated_sample_rate_hz"`
	TotalAudioFramesVerified int      `json:"total_audio_frames_verified"`
	TTSDispatchCount         int      `json:"tts_dispatch_count"`
	TTSCompleteCount         int      `json:"tts_complete_count"`
	SampleRateMismatches     int      `json:"sample_rate_mismatches"`
	TruncatedMarkedCompleted int      `json:"truncated_marked_completed"`
	MidWordVADClips          int      `json:"mid_word_vad_clips"`
	MuteUnmuteCycles         int      `json:"mute_unmute_cycles"`
	MuteUnmuteDeadlocks      int      `json:"mute_unmute_deadlocks"`
	Failures                 []string `json:"failures,omitempty"`
}

// GV5SuiteResult records G-V5 Signed Receipt self-verification status.
type GV5SuiteResult struct {
	Passed            bool     `json:"passed"`
	Executed          bool     `json:"executed"`
	CanonicalSigned   bool     `json:"canonical_signed"`
	SignatureVerified bool     `json:"signature_verified"`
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
	Schema              string         `json:"schema"`
	GeneratedAtUTC      string         `json:"generated_at_utc"`
	AlexGitSHA          string         `json:"alex_git_sha"`
	CorpusSHA256        string         `json:"corpus_sha256"`
	ModelID             string         `json:"model_id"`
	TTSEndpointRedacted string         `json:"tts_endpoint_redacted"`
	STTEndpointRedacted string         `json:"stt_endpoint_redacted,omitempty"`
	WSEndpointRedacted  string         `json:"ws_endpoint_redacted"`
	LiveExecution       bool           `json:"live_execution"`
	Blocker             string         `json:"blocker,omitempty"`
	Suites              SuitesSummary  `json:"suites"`
	LatencyMs           LatencySummary `json:"latency_ms"`
	OverallPass         bool           `json:"overall_pass"`
	ReceiptSHA256       string         `json:"receipt_sha256"`
}

// RedactEndpoint redacts any URL to safe `scheme://host-class/path` form with zero secrets,
// credentials, query params, private IPs, Tailscale IPs, or private hostnames.
func RedactEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "unconfigured"
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" {
		return "invalid-endpoint"
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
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
	return fmt.Sprintf("%s://%s%s", scheme, hostClass, cleanPath)
}

// SignReceipt computes the deterministic canonical payload digest (`receipt_sha256`), populates
// G-V5 status, computes `overall_pass`, and returns canonical pretty-printed JSON bytes.
func SignReceipt(r *Receipt) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("receipt is nil")
	}
	r.Schema = ReceiptSchemaVersion
	r.Suites.GV5.Executed = true
	r.Suites.GV5.CanonicalSigned = true
	r.Suites.GV5.SignatureVerified = true
	r.Suites.GV5.Passed = r.AlexGitSHA != "" &&
		r.CorpusSHA256 != "" &&
		r.ModelID != "" &&
		r.TTSEndpointRedacted != "" &&
		r.LiveExecution

	if !r.LiveExecution && len(r.Suites.GV5.Failures) == 0 {
		r.Suites.GV5.Failures = append(r.Suites.GV5.Failures, "live execution did not complete")
	}

	r.OverallPass = r.LiveExecution &&
		r.Suites.GV1.Executed && r.Suites.GV1.Passed &&
		r.Suites.GV2.Executed && r.Suites.GV2.Passed &&
		r.Suites.GV3.Executed && r.Suites.GV3.Passed &&
		r.Suites.GV4.Executed && r.Suites.GV4.Passed &&
		r.Suites.GV5.Executed && r.Suites.GV5.Passed

	// Compute SHA-256 over canonical compact JSON with receipt_sha256 cleared.
	r.ReceiptSHA256 = ""
	canonicalPayload, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("marshal canonical receipt payload: %w", err)
	}
	sum := sha256.Sum256(canonicalPayload)
	r.ReceiptSHA256 = hex.EncodeToString(sum[:])

	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal signed receipt: %w", err)
	}
	out = append(out, '\n')
	if err := VerifyReceipt(out); err != nil {
		return nil, fmt.Errorf("self-verify signed receipt: %w", err)
	}
	return out, nil
}

// VerifyReceipt validates the schema, required fields, and canonical `receipt_sha256` signature.
func VerifyReceipt(raw []byte) error {
	var r Receipt
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("unmarshal receipt: %w", err)
	}
	if r.Schema != ReceiptSchemaVersion {
		return fmt.Errorf("unexpected schema %q (want %q)", r.Schema, ReceiptSchemaVersion)
	}
	claimed := strings.ToLower(strings.TrimSpace(r.ReceiptSHA256))
	if len(claimed) != 64 {
		return fmt.Errorf("invalid receipt_sha256 length: %d", len(claimed))
	}
	r.ReceiptSHA256 = ""
	canonicalPayload, err := json.Marshal(&r)
	if err != nil {
		return fmt.Errorf("re-marshal canonical payload: %w", err)
	}
	sum := sha256.Sum256(canonicalPayload)
	actual := hex.EncodeToString(sum[:])
	if actual != claimed {
		return fmt.Errorf("receipt_sha256 mismatch: got %s, claimed %s", actual, claimed)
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
