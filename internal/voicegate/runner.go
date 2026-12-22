package voicegate

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	// MinEchoControlTrials is the mandatory G-V2 echo-only control trial floor.
	MinEchoControlTrials = 20
	// MinBargeInTrialsCell is the mandatory G-V2 near-end interrupt trial floor per cell.
	MinBargeInTrialsCell = 20
	// MaxBargeInStopMs is the strict <300 ms G-V2 barge-in stop threshold.
	MaxBargeInStopMs = 300.0
	// MaxSNRToleranceDB is the strict +-0.5 dB pre-AEC SNR tolerance over the exercised overlap window.
	MaxSNRToleranceDB = 0.5
	// MaxMouthTTFAMs is the strict <=1500 ms G-V3 warm Mouth TTFA and deep ack threshold.
	MaxMouthTTFAMs = 1500.0
	// MaxBrainAdmittedMs is the concurrent High Brain admission threshold for G-V3 deep turns.
	MaxBrainAdmittedMs = 1500.0
)

// RunnerConfig configures a full G-V1..G-V5 live benchmark gate execution.
type RunnerConfig struct {
	WSURL             string
	TokenEnv          string
	SigningKeyEnv     string
	CorpusPath        string
	ExpectedCorpusSHA string
	AlexGitSHA        string
	ModelID           string
	TTSEndpoint       string
	STTEndpoint       string
	ReceiptOut        string
	NearEndClipsDir   string
	WebEchoModule     string
	EnumerationClip   string
	AllowRemote       bool
	DebugNonPassing   bool
	TurnTimeout       time.Duration
	TurnSettleGrace   time.Duration
	HopInterval       time.Duration
	EchoControlTrials int
	BargeInTrialsCell int
	MuteToggleCycles  int
	Log               io.Writer
}

func (c *RunnerConfig) applyDefaults() {
	if c.ExpectedCorpusSHA == "" {
		c.ExpectedCorpusSHA = ExpectedCorpusSHA256
	}
	if c.TurnTimeout <= 0 {
		c.TurnTimeout = 45 * time.Second
	}
	if c.TurnSettleGrace <= 0 {
		c.TurnSettleGrace = 250 * time.Millisecond
	}
	if c.HopInterval <= 0 {
		c.HopInterval = DefaultHopDuration
	}
	if c.EchoControlTrials == 0 {
		c.EchoControlTrials = MinEchoControlTrials
	}
	if c.BargeInTrialsCell == 0 {
		c.BargeInTrialsCell = MinBargeInTrialsCell
	}
	if c.MuteToggleCycles <= 0 {
		c.MuteToggleCycles = 6
	}
	if c.Log == nil {
		c.Log = io.Discard
	}
}

type turnKey struct {
	epoch  uint64
	turnID uint64
}

type cueState struct {
	epoch               uint64
	turnID              uint64
	dispatched          bool
	started             bool
	completed           bool
	doneSeen            bool
	truncated           bool
	explicitlyCancelled bool
	nextExpectedSeq     uint64
	frameCount          int
	reportedSamples     uint64
	receivedSamples     uint64
	samples             []int16
}

// continuityTracker accumulates strict per-cue G-V4 audio continuity evidence across all live turns.
type continuityTracker struct {
	negotiatedRate                int
	totalFrames                   int
	ttsDispatches                 int
	ttsCompletes                  int
	sampleRateMismatches          int
	truncatedMarkedCompleted      int
	midWordClips                  int
	muteCycles                    int
	muteDeadlocks                 int
	postMuteMicRecoveryVerified   bool
	wordBoundaryVADVerified       bool
	midListPrematureInterruptions int
	multiPauseEnumerationVerified bool
	maxClearedEpoch               uint64
	failures                      []string

	cues            map[turnKey]*cueState
	cueOrder        []turnKey
	cancelledCues   map[turnKey]bool
	cancelledEpochs map[uint64]bool
}

func newContinuityTracker(negotiatedRate int) *continuityTracker {
	return &continuityTracker{
		negotiatedRate:  negotiatedRate,
		cues:            make(map[turnKey]*cueState),
		cancelledCues:   make(map[turnKey]bool),
		cancelledEpochs: make(map[uint64]bool),
	}
}

func (ct *continuityTracker) markCancelled(ep, cueID uint64) {
	if cueID > 0 {
		k := turnKey{epoch: ep, turnID: cueID}
		ct.cancelledCues[k] = true
		if cue, ok := ct.cues[k]; ok && !cue.completed {
			cue.explicitlyCancelled = true
		}
		return
	}
	ct.cancelledEpochs[ep] = true
	for _, cue := range ct.cues {
		if cue.epoch == ep && !cue.completed {
			cue.explicitlyCancelled = true
		}
	}
}

func (ct *continuityTracker) isCancelledCue(ep, cueID uint64) bool {
	return ct.cancelledCues[turnKey{epoch: ep, turnID: cueID}] || ct.cancelledEpochs[ep]
}

func (ct *continuityTracker) isCorrelatedRAIITrunc(ev *WireEvent, ep, expectedEpoch uint64) bool {
	if ep+1 != expectedEpoch || ev.Type != "voice.tap.tts_complete" {
		return false
	}
	tid, okT := ev.Uint64Field("turn_id")
	trunc, okTr := ev.BoolField("tts_truncated")
	return okT && okTr && trunc && ct.isCancelledCue(ep, tid)
}

type cueTrack struct {
	key                turnKey
	phase, text        string
	audio, done, trunc bool
	turnDone           bool
}

type orderedCueTracker struct {
	open           map[turnKey]*cueTrack
	ordered        []*cueTrack
	byPhase        map[string][]*cueTrack
	orderViolation bool
}

func newOrderedCueTracker() *orderedCueTracker {
	return &orderedCueTracker{
		open:    make(map[turnKey]*cueTrack),
		byPhase: make(map[string][]*cueTrack),
	}
}

func (o *orderedCueTracker) dispatch(k turnKey, phase, text string) *cueTrack {
	tr := &cueTrack{key: k, phase: phase, text: text}
	o.open[k] = tr
	o.ordered = append(o.ordered, tr)
	o.byPhase[phase] = append(o.byPhase[phase], tr)
	return tr
}

func (o *orderedCueTracker) markAudio(k turnKey) *cueTrack {
	tr := o.open[k]
	if tr == nil {
		return nil
	}
	if !tr.audio {
		// Enforce global cue ordering ACROSS phases from FIRST PCM delta: no earlier non-truncated
		// cue (even from an earlier phase such as ack before summary) may still lack audio or
		// completion when a later cue starts delivering PCM.
		for _, prev := range o.ordered {
			if prev == tr {
				break
			}
			if !prev.trunc && (!prev.audio || !prev.done || !prev.turnDone) {
				o.orderViolation = true
			}
		}
	}
	tr.audio = true
	return tr
}

func (o *orderedCueTracker) markComplete(k turnKey, trunc bool) *cueTrack {
	tr := o.open[k]
	if tr != nil {
		if !trunc {
			for _, prev := range o.ordered {
				if prev == tr {
					break
				}
				if !prev.trunc && (!prev.audio || !prev.done || !prev.turnDone) {
					o.orderViolation = true
				}
			}
		}
		tr.done = true
		tr.trunc = trunc
		if trunc {
			delete(o.open, k)
		}
	}
	return tr
}

func (o *orderedCueTracker) markTurnDone(k turnKey) (*cueTrack, bool) {
	tr := o.open[k]
	delete(o.open, k)
	if tr == nil || !tr.done || tr.trunc || !tr.audio {
		return tr, false
	}
	for _, prev := range o.ordered {
		if prev == tr {
			break
		}
		if !prev.trunc && !prev.turnDone {
			o.orderViolation = true
			return tr, false
		}
	}
	tr.turnDone = true
	return tr, true
}

func (o *orderedCueTracker) openCount() int {
	return len(o.open)
}

func (o *orderedCueTracker) completedText(phase string) string {
	if o.orderViolation {
		return ""
	}
	var b strings.Builder
	for _, tr := range o.byPhase[phase] {
		if tr.turnDone && tr.done && !tr.trunc && tr.audio {
			appendSpoken(&b, tr.text)
		}
	}
	return b.String()
}

func appendSpoken(b *strings.Builder, s string) {
	if b.Len() > 0 {
		b.WriteByte(' ')
	}
	b.WriteString(s)
}

func (ct *continuityTracker) addFailure(msg string) {
	appendUniqueFailure(&ct.failures, msg)
}

func (ct *continuityTracker) cueHeader(ev *WireEvent, label string) (uint64, uint64, bool) {
	ep, okEp := ev.Uint64Field("epoch")
	tid, okTid := ev.Uint64Field("turn_id")
	if !okEp || !okTid || tid == 0 {
		ct.addFailure(label + "_missing_epoch_or_turn_id")
		return 0, 0, false
	}
	return ep, tid, true
}

func (ct *continuityTracker) recordEvent(ev *WireEvent) {
	switch ev.Type {
	case "output_audio.cleared":
		if ep, ok := ev.Uint64Field("epoch"); ok {
			if ep < ct.maxClearedEpoch {
				ct.addFailure(fmt.Sprintf("non_monotonic_clear_epoch:ep=%d:floor=%d", ep, ct.maxClearedEpoch))
			} else if ep > ct.maxClearedEpoch {
				ct.maxClearedEpoch = ep
			}
		}

	case "voice.tap.tts_dispatch":
		ct.ttsDispatches++
		ep, tid, ok := ct.cueHeader(ev, "tts_dispatch")
		if !ok {
			return
		}
		if ep < ct.maxClearedEpoch {
			ct.addFailure(fmt.Sprintf("stale_tts_dispatch_after_clear:ep=%d:floor=%d:cue=%d", ep, ct.maxClearedEpoch, tid))
		}
		if sr, okSR := ev.Uint64Field("sample_rate_hz"); !okSR || ct.negotiatedRate <= 0 || int(sr) != ct.negotiatedRate {
			ct.sampleRateMismatches++
			ct.addFailure(fmt.Sprintf("tts_dispatch_sample_rate_mismatch:ep=%d:cue=%d", ep, tid))
		}
		k := turnKey{epoch: ep, turnID: tid}
		if _, exists := ct.cues[k]; exists {
			ct.addFailure(fmt.Sprintf("duplicate_tts_dispatch:ep=%d:cue=%d", ep, tid))
			return
		}
		ct.cues[k] = &cueState{epoch: ep, turnID: tid, dispatched: true}
		ct.cueOrder = append(ct.cueOrder, k)

	case "turn.start":
		ep, tid, ok := ct.cueHeader(ev, "turn_start")
		if !ok {
			return
		}
		if ep < ct.maxClearedEpoch {
			ct.addFailure(fmt.Sprintf("stale_turn_start_after_clear:ep=%d:floor=%d:cue=%d", ep, ct.maxClearedEpoch, tid))
		}
		cue, ok := ct.cues[turnKey{epoch: ep, turnID: tid}]
		if !ok || !cue.dispatched {
			ct.addFailure(fmt.Sprintf("turn_start_before_dispatch:ep=%d:cue=%d", ep, tid))
			return
		}
		if cue.started || cue.frameCount > 0 || cue.completed {
			ct.addFailure(fmt.Sprintf("turn_start_out_of_order:ep=%d:cue=%d", ep, tid))
			return
		}
		cue.started = true

	case "output_audio.delta":
		ep, tid, ok := ct.cueHeader(ev, "audio_delta")
		seq, okSeq := ev.Uint64Field("seq")
		if !ok || !okSeq {
			if ok {
				ct.addFailure("audio_delta_missing_header_fields")
			}
			return
		}
		if ep < ct.maxClearedEpoch {
			ct.addFailure(fmt.Sprintf("stale_audio_delta_after_clear:ep=%d:floor=%d:cue=%d", ep, ct.maxClearedEpoch, tid))
		}
		if sr, okSR := ev.Uint64Field("sample_rate"); !okSR || ct.negotiatedRate <= 0 || int(sr) != ct.negotiatedRate {
			ct.sampleRateMismatches++
			ct.addFailure(fmt.Sprintf("audio_delta_sample_rate_mismatch:ep=%d:cue=%d", ep, tid))
		}
		cue, ok := ct.cues[turnKey{epoch: ep, turnID: tid}]
		if !ok || !cue.dispatched {
			ct.addFailure(fmt.Sprintf("audio_delta_without_dispatch:ep=%d:cue=%d", ep, tid))
			return
		}
		if !cue.started {
			ct.addFailure(fmt.Sprintf("audio_delta_before_turn_start:ep=%d:cue=%d", ep, tid))
		}
		if cue.completed {
			ct.addFailure(fmt.Sprintf("audio_delta_after_complete:ep=%d:cue=%d", ep, tid))
			return
		}
		if seq != cue.nextExpectedSeq {
			ct.addFailure(fmt.Sprintf("audio_delta_seq_gap:ep=%d:cue=%d:got=%d:want=%d", ep, tid, seq, cue.nextExpectedSeq))
		}
		cue.nextExpectedSeq = seq + 1

		b64 := ev.StringField("audio")
		if b64 == "" {
			ct.addFailure(fmt.Sprintf("audio_delta_empty_payload:ep=%d:cue=%d:seq=%d", ep, tid, seq))
			return
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			ct.addFailure(fmt.Sprintf("audio_delta_invalid_base64:ep=%d:cue=%d:seq=%d", ep, tid, seq))
			return
		}
		samples, err := DecodePCM16LEStrict(raw)
		if err != nil {
			ct.addFailure(fmt.Sprintf("audio_delta_unaligned_pcm16:ep=%d:cue=%d:seq=%d", ep, tid, seq))
			return
		}
		ct.totalFrames++
		cue.frameCount++
		cue.receivedSamples += uint64(len(samples))
		cue.samples = append(cue.samples, samples...)

	case "voice.tap.tts_complete":
		ct.ttsCompletes++
		ep, tid, ok := ct.cueHeader(ev, "tts_complete")
		if !ok {
			return
		}
		if sr, okSR := ev.Uint64Field("sample_rate_hz"); !okSR || ct.negotiatedRate <= 0 || int(sr) != ct.negotiatedRate {
			ct.sampleRateMismatches++
			ct.addFailure(fmt.Sprintf("tts_complete_sample_rate_mismatch:ep=%d:cue=%d", ep, tid))
		}
		trunc, okTrunc := ev.BoolField("tts_truncated")
		if !okTrunc {
			ct.addFailure(fmt.Sprintf("tts_complete_missing_truncated_flag:ep=%d:cue=%d", ep, tid))
			trunc = true
		}
		reported, okSamples := ev.Uint64Field("samples")
		if !okSamples {
			ct.addFailure(fmt.Sprintf("tts_complete_missing_samples:ep=%d:cue=%d", ep, tid))
		}

		k := turnKey{epoch: ep, turnID: tid}
		cue, ok := ct.cues[k]
		if !ok || !cue.dispatched {
			ct.addFailure(fmt.Sprintf("tts_complete_without_dispatch:ep=%d:cue=%d", ep, tid))
			return
		}
		if cue.completed {
			ct.addFailure(fmt.Sprintf("duplicate_tts_complete:ep=%d:cue=%d", ep, tid))
			return
		}
		cue.completed = true
		cue.truncated = trunc
		cue.reportedSamples = reported
		cancelled := cue.explicitlyCancelled || ct.isCancelledCue(ep, tid)
		if cancelled {
			cue.explicitlyCancelled = true
		}
		if ep < ct.maxClearedEpoch && (!trunc || !cancelled) {
			// Per studio.rs:442-453, only correlated truncated cleanup for an explicitly
			// cancelled cue may arrive after output_audio.cleared advances the epoch.
			ct.addFailure(fmt.Sprintf("stale_tts_complete_after_clear:ep=%d:floor=%d:cue=%d", ep, ct.maxClearedEpoch, tid))
		}

		if okSamples && cue.receivedSamples != reported {
			ct.addFailure(fmt.Sprintf("sample_count_mismatch:ep=%d:cue=%d:got=%d:reported=%d", ep, tid, cue.receivedSamples, reported))
		}
		if trunc {
			if !cancelled {
				ct.addFailure(fmt.Sprintf("truncated_cue_without_cancel:ep=%d:cue=%d", ep, tid))
			}
			if cue.doneSeen {
				ct.truncatedMarkedCompleted++
				ct.addFailure(fmt.Sprintf("truncated_cue_marked_done:ep=%d:cue=%d", ep, tid))
			}
		} else {
			if !cue.started {
				ct.addFailure(fmt.Sprintf("completed_cue_missing_turn_start:ep=%d:cue=%d", ep, tid))
			}
			if cue.frameCount == 0 || cue.receivedSamples == 0 || reported == 0 {
				ct.addFailure(fmt.Sprintf("completed_cue_missing_pcm:ep=%d:cue=%d", ep, tid))
			} else if clipped, reason := DetectMidWordClip(cue.samples, ct.negotiatedRate); clipped {
				ct.midWordClips++
				ct.addFailure(fmt.Sprintf("audio_continuity_defect:ep=%d:cue=%d:%s", ep, tid, reason))
			}
		}
		// Release per-cue PCM samples once continuity check finished.
		cue.samples = nil

	case "turn.done":
		ep, tid, ok := ct.cueHeader(ev, "turn_done")
		if !ok {
			return
		}
		doneSamples, okSamples := ev.Uint64Field("samples")
		if ep < ct.maxClearedEpoch {
			ct.addFailure(fmt.Sprintf("stale_turn_done_after_clear:ep=%d:floor=%d:cue=%d", ep, ct.maxClearedEpoch, tid))
		}
		cue, ok := ct.cues[turnKey{epoch: ep, turnID: tid}]
		if !ok || !cue.dispatched {
			ct.addFailure(fmt.Sprintf("turn_done_without_dispatch:ep=%d:cue=%d", ep, tid))
			return
		}
		if !cue.started {
			ct.addFailure(fmt.Sprintf("turn_done_missing_turn_start:ep=%d:cue=%d", ep, tid))
		}
		if !cue.completed {
			ct.addFailure(fmt.Sprintf("turn_done_before_tts_complete:ep=%d:cue=%d", ep, tid))
		}
		cue.doneSeen = true
		if cue.truncated {
			ct.truncatedMarkedCompleted++
			ct.addFailure(fmt.Sprintf("truncated_cue_marked_done:ep=%d:cue=%d", ep, tid))
		}
		if !okSamples || doneSamples == 0 || doneSamples != cue.receivedSamples || (cue.completed && doneSamples != cue.reportedSamples) {
			ct.addFailure(fmt.Sprintf("turn_done_samples_mismatch:ep=%d:cue=%d:done=%d:recv=%d", ep, tid, doneSamples, cue.receivedSamples))
		}
	}
}

func (ct *continuityTracker) toResult(executed bool) GV4SuiteResult {
	failures := append([]string(nil), ct.failures...)
	if executed {
		if ct.ttsDispatches != ct.ttsCompletes {
			appendUniqueFailure(&failures, fmt.Sprintf("tts_dispatch_complete_mismatch:dispatches=%d:completes=%d", ct.ttsDispatches, ct.ttsCompletes))
		}
		for _, k := range ct.cueOrder {
			cue := ct.cues[k]
			if !cue.completed {
				appendUniqueFailure(&failures, fmt.Sprintf("uncompleted_cue:ep=%d:cue=%d", cue.epoch, cue.turnID))
				continue
			}
			if !cue.truncated {
				if !cue.started {
					appendUniqueFailure(&failures, fmt.Sprintf("cue_missing_turn_start:ep=%d:cue=%d", cue.epoch, cue.turnID))
				}
				if cue.frameCount == 0 || cue.receivedSamples == 0 {
					appendUniqueFailure(&failures, fmt.Sprintf("cue_missing_pcm:ep=%d:cue=%d", cue.epoch, cue.turnID))
				}
				if !cue.doneSeen {
					appendUniqueFailure(&failures, fmt.Sprintf("cue_missing_turn_done:ep=%d:cue=%d", cue.epoch, cue.turnID))
				}
			} else {
				if cue.doneSeen {
					appendUniqueFailure(&failures, fmt.Sprintf("truncated_cue_marked_done:ep=%d:cue=%d", cue.epoch, cue.turnID))
				}
				if !cue.explicitlyCancelled && !ct.isCancelledCue(cue.epoch, cue.turnID) {
					appendUniqueFailure(&failures, fmt.Sprintf("truncated_cue_without_cancel:ep=%d:cue=%d", cue.epoch, cue.turnID))
				}
			}
		}
		if !ct.postMuteMicRecoveryVerified {
			appendUniqueFailure(&failures, "post_mute_mic_recovery_not_verified")
		}
		if !ct.wordBoundaryVADVerified {
			appendUniqueFailure(&failures, "word_boundary_vad_not_verified")
		}
		if ct.midListPrematureInterruptions > 0 {
			appendUniqueFailure(&failures, fmt.Sprintf("mid_list_premature_interruptions:%d", ct.midListPrematureInterruptions))
		}
		if !ct.multiPauseEnumerationVerified {
			appendUniqueFailure(&failures, "multi_pause_enumeration_not_verified")
		}
	}
	res := GV4SuiteResult{
		Executed:                      executed,
		NegotiatedSampleRateHz:        ct.negotiatedRate,
		TotalAudioFramesVerified:      ct.totalFrames,
		TTSDispatchCount:              ct.ttsDispatches,
		TTSCompleteCount:              ct.ttsCompletes,
		SampleRateMismatches:          ct.sampleRateMismatches,
		TruncatedMarkedCompleted:      ct.truncatedMarkedCompleted,
		MidWordVADClips:               ct.midWordClips,
		MuteUnmuteCycles:              ct.muteCycles,
		MuteUnmuteDeadlocks:           ct.muteDeadlocks,
		PostMuteMicRecoveryVerified:   ct.postMuteMicRecoveryVerified,
		WordBoundaryVADVerified:       ct.wordBoundaryVADVerified,
		MidListPrematureInterruptions: ct.midListPrematureInterruptions,
		MultiPauseEnumerationVerified: ct.multiPauseEnumerationVerified,
		Failures:                      failures,
	}
	res.Passed = executed &&
		ct.negotiatedRate > 0 &&
		ct.totalFrames > 0 &&
		ct.ttsDispatches > 0 &&
		ct.ttsDispatches == ct.ttsCompletes &&
		ct.sampleRateMismatches == 0 &&
		ct.truncatedMarkedCompleted == 0 &&
		ct.midWordClips == 0 &&
		ct.muteCycles > 0 &&
		ct.muteDeadlocks == 0 &&
		ct.postMuteMicRecoveryVerified &&
		ct.wordBoundaryVADVerified &&
		ct.midListPrematureInterruptions == 0 &&
		ct.multiPauseEnumerationVerified &&
		len(failures) == 0
	return res
}

// Run executes the full P0 automated voice benchmark gate (G-V1..G-V5) against a real `/v1/live`
// WebSocket endpoint and returns the signed canonical G-V5 receipt (plus any blocking error).
// It always fails closed: if any required live backend is missing/unreachable or any suite fails,
// Receipt.OverallPass is false and an honest signed receipt is still produced.
func Run(ctx context.Context, cfg RunnerConfig) (*Receipt, []byte, error) {
	cfg.applyDefaults()

	receipt := &Receipt{
		Schema:              ReceiptSchemaVersion,
		GeneratedAtUTC:      time.Now().UTC().Format(time.RFC3339),
		AlexGitSHA:          strings.TrimSpace(cfg.AlexGitSHA),
		ModelID:             strings.TrimSpace(cfg.ModelID),
		TTSEndpointRedacted: RedactEndpoint(cfg.TTSEndpoint),
		STTEndpointRedacted: RedactEndpoint(cfg.STTEndpoint),
		WSEndpointRedacted:  RedactEndpoint(cfg.WSURL),
		Suites: SuitesSummary{
			GV2: GV2SuiteResult{
				NearEndCells: make(map[string]BargeInCellResult),
			},
		},
	}

	var (
		ct                   *continuityTracker
		mouthTTFASamples     []float64
		bargeInStopSamples   []float64
		brainAdmittedSamples []float64
		hmacKey              []byte
	)

	finalize := func(runErr error) (*Receipt, []byte, error) {
		if ct != nil && !receipt.Suites.GV4.Executed {
			receipt.Suites.GV4 = ct.toResult(false)
		}
		receipt.LatencyMs = LatencySummary{
			MouthTTFAMs:     ComputeHistogram(mouthTTFASamples),
			BargeInStopMs:   ComputeHistogram(bargeInStopSamples),
			BrainAdmittedMs: ComputeHistogram(brainAdmittedSamples),
		}
		if runErr != nil && receipt.Blocker == "" {
			receipt.Blocker = SanitizeReceiptText(runErr.Error())
		}
		if cfg.DebugNonPassing {
			appendUniqueFailure(&receipt.Suites.GV5.Failures, "debug_non_passing_mode_active")
		}
		signed, signErr := SignReceiptWithKey(receipt, hmacKey)
		if signErr != nil {
			if runErr != nil {
				return receipt, nil, fmt.Errorf("%w (and sign receipt failed: %v)", runErr, signErr)
			}
			return receipt, nil, signErr
		}
		if cfg.ReceiptOut != "" {
			if wErr := WriteReceiptFile(cfg.ReceiptOut, signed); wErr != nil {
				return receipt, signed, fmt.Errorf("write_receipt_failed: %w", wErr)
			}
		}
		if runErr != nil {
			return receipt, signed, runErr
		}
		if !receipt.OverallPass {
			return receipt, signed, fmt.Errorf("voice_gate_failed:overall_pass=false")
		}
		return receipt, signed, nil
	}

	// 0. Resolve optional signing key from --signing-key-env (fail closed if specified but empty).
	if envName := strings.TrimSpace(cfg.SigningKeyEnv); envName != "" {
		rawKey := strings.TrimSpace(os.Getenv(envName))
		if rawKey == "" {
			return finalize(fmt.Errorf("signing_key_env_empty"))
		}
		hmacKey = []byte(rawKey)
	}

	// Reject reduced trial counts unless explicit non-passing debug mode is active.
	if cfg.EchoControlTrials < MinEchoControlTrials || cfg.BargeInTrialsCell < MinBargeInTrialsCell {
		if !cfg.DebugNonPassing {
			receipt.Suites.GV2.Failures = append(receipt.Suites.GV2.Failures,
				fmt.Sprintf("insufficient_gv2_trials:echo=%d:barge_in=%d:min=%d", cfg.EchoControlTrials, cfg.BargeInTrialsCell, MinBargeInTrialsCell))
			return finalize(fmt.Errorf("insufficient_gv2_trials:require_min_%d", MinBargeInTrialsCell))
		}
	}

	// 1. Load and verify corpus + run deterministic G-V1 offline guard (80 cases).
	corpus, err := LoadCorpus(cfg.CorpusPath, cfg.ExpectedCorpusSHA)
	if err != nil {
		receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, "preflight_corpus_failed")
		return finalize(fmt.Errorf("preflight_corpus_failed"))
	}
	receipt.CorpusSHA256 = corpus.SHA256
	receipt.Suites.GV1.CorpusSHA256Verified = corpus.MatchesPinnedHash
	if !corpus.MatchesPinnedHash {
		receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, "corpus_sha256_not_pinned")
	}

	offline := EvaluateOfflineGuard(corpus)
	receipt.Suites.GV1.OfflineNegativesRatio = fmt.Sprintf("%d/%d", offline.NegativesCaught, offline.NegativesTotal)
	receipt.Suites.GV1.OfflinePositivesRatio = fmt.Sprintf("%d/%d", offline.PositivesClean, offline.PositivesTotal)
	receipt.Suites.GV1.OfflineGuardPassed = offline.Passed && offline.NegativesTotal >= 40 && offline.PositivesTotal >= 40
	if !receipt.Suites.GV1.OfflineGuardPassed {
		if len(offline.FailureDetails) > 0 {
			receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, offline.FailureDetails...)
		} else {
			receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, "offline_guard_insufficient_cases")
		}
	}
	fmt.Fprintf(cfg.Log, "[G-V1 offline] corpus_sha=%s pinned=%v negatives=%s positives=%s passed=%v\n",
		corpus.SHA256[:12], corpus.MatchesPinnedHash, receipt.Suites.GV1.OfflineNegativesRatio, receipt.Suites.GV1.OfflinePositivesRatio, receipt.Suites.GV1.OfflineGuardPassed)

	// 2. Resolve optional bearer token from --token-env (fail closed if specified but empty).
	var bearerToken string
	if envName := strings.TrimSpace(cfg.TokenEnv); envName != "" {
		bearerToken = strings.TrimSpace(os.Getenv(envName))
		if bearerToken == "" {
			return finalize(fmt.Errorf("auth_token_env_empty"))
		}
	}
	if strings.TrimSpace(cfg.WSURL) == "" {
		return finalize(fmt.Errorf("missing_ws_url"))
	}

	// 3. Connect to real `/v1/live` WebSocket and negotiate `studio.voice.v2`.
	client, err := DialStudioV2(ctx, cfg.WSURL, bearerToken, cfg.AllowRemote, "You are Alex, a warm, concise voice-first assistant.")
	if err != nil {
		return finalize(fmt.Errorf("live_handshake_failed:%s", SanitizeReceiptText(err.Error())))
	}
	defer client.Close()

	ready := client.ReadyInfo()
	fmt.Fprintf(cfg.Log, "[live] connected studio.voice.v2 channel=%s rate=%d streaming_tts=%v local=%v\n",
		ready.Channel, ready.SampleRateHz, ready.StreamingTTS, ready.Local)
	if ready.Channel != "voice_call" || ready.SampleRateHz != SampleRateHz {
		return finalize(fmt.Errorf("unexpected_studio_ready_contract:channel=%s:rate=%d", sanitizeErrorCode(ready.Channel), ready.SampleRateHz))
	}

	ct = newContinuityTracker(ready.SampleRateHz)

	// 4. Execute G-V1 Live Modality Purity (>= 64 bilingual PT-BR/EN multi-turn prompts).
	gv1Live, gv1TTFA, err := runGV1Live(ctx, client, corpus, cfg.TurnTimeout, cfg.TurnSettleGrace, ct, cfg.Log)
	receipt.Suites.GV1.Executed = true
	receipt.Suites.GV1.LivePromptsTarget = gv1Live.LivePromptsTarget
	receipt.Suites.GV1.LivePromptsExecuted = gv1Live.LivePromptsExecuted
	receipt.Suites.GV1.TTSDispatchesInspected = gv1Live.TTSDispatchesInspected
	receipt.Suites.GV1.LiveViolationCounts = gv1Live.LiveViolationCounts
	receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, gv1Live.Failures...)
	receipt.Suites.GV1.Passed = receipt.Suites.GV1.CorpusSHA256Verified &&
		receipt.Suites.GV1.OfflineGuardPassed &&
		gv1Live.Passed && err == nil
	mouthTTFASamples = append(mouthTTFASamples, gv1TTFA...)
	if err != nil {
		receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, SanitizeReceiptText(err.Error()))
		return finalize(fmt.Errorf("gv1_live_aborted:%s", SanitizeReceiptText(err.Error())))
	}

	// 5. Execute G-V2 Full-Duplex Barge-In & 0 Self-Echo.
	gv2Res, gv2Stops, err := runGV2Live(ctx, client, cfg, ct, cfg.Log)
	receipt.Suites.GV2 = gv2Res
	bargeInStopSamples = append(bargeInStopSamples, gv2Stops...)
	if err != nil {
		receipt.Suites.GV2.Failures = append(receipt.Suites.GV2.Failures, SanitizeReceiptText(err.Error()))
		return finalize(fmt.Errorf("gv2_live_aborted:%s", SanitizeReceiptText(err.Error())))
	}

	// 6. Execute G-V3 Brain<->Mouth Separation & E2E Latency.
	gv3Res, gv3TTFA, gv3BrainMs, err := runGV3Live(ctx, client, cfg.TurnTimeout, cfg.TurnSettleGrace, ct, cfg.Log)
	receipt.Suites.GV3 = gv3Res
	mouthTTFASamples = append(mouthTTFASamples, gv3TTFA...)
	brainAdmittedSamples = append(brainAdmittedSamples, gv3BrainMs...)
	if err != nil {
		receipt.Suites.GV3.Failures = append(receipt.Suites.GV3.Failures, SanitizeReceiptText(err.Error()))
		return finalize(fmt.Errorf("gv3_live_aborted:%s", SanitizeReceiptText(err.Error())))
	}

	// 7. Execute G-V4 Mute/Unmute Toggle Cycles, Real Mic Recovery & Word-Boundary VAD Probe.
	if err := runGV4MuteCycles(ctx, client, cfg, ct, cfg.Log); err != nil {
		ct.addFailure(SanitizeReceiptText(err.Error()))
	}
	receipt.Suites.GV4 = ct.toResult(true)

	// Mark live_execution=true ONLY after all four live suites (G-V1..G-V4) actually executed!
	receipt.LiveExecution = receipt.Suites.GV1.Executed &&
		receipt.Suites.GV2.Executed &&
		receipt.Suites.GV3.Executed &&
		receipt.Suites.GV4.Executed

	return finalize(nil)
}

type turnObservation struct {
	dispatches                 []string
	mouthTTFAMs                []float64
	numericTTFACount           int
	ttfaOnFirstCue             bool
	firstAudioMatchedTTFACue   bool
	nonFirstCueTTFA            int
	sawReplyDispatch           bool
	sawAckDispatch             bool
	sawSummaryDispatch         bool
	brainAdmittedMs            []float64
	brainStarted               bool
	brainJobID                 string
	brainDone                  bool
	brainDoneJobID             string
	brainStatus                string
	brainEventCount            int
	brainToolEvents            int
	brainToolSucceeded         int
	brainToolFailed            int
	mismatchedBrainEvents      int
	sawMouthReply              bool
	replyEvents                int
	sawMouthAck                bool
	ackEvents                  int
	duplicatePhaseEvents       int
	transcriptCandidates       int
	ackJobID                   string
	ackText                    string
	ackDispatched              string
	ackCompletedCues           int
	ackTTFAMs                  *float64
	ackAudioFrames             int
	replyAudioFrames           int
	replyCompletedCues         int
	replyText                  string
	replyDispatched            string
	summaryAudioFrames         int
	summaryJobID               string
	summaryText                string
	summaryDispatched          string
	summaryEvents              int
	summaryCompletedCues       int
	summaryMetricsSeen         bool
	summaryMetricCount         *uint64
	staleOrMismatchedSummaries int
	cueOrderViolations         int
	replyMetricsSeen           bool
	sawTurnMetrics             bool
	lastBrainCalls             *uint64
	lastWorkspaceTools         *uint64
	lastSummaryCount           *uint64
	lastSurvived               *bool
	missingMetricFields        []string
	silentReply                bool
	errors                     []string
}

func isGraceTimeout(readCtx, outerCtx context.Context, err error) bool {
	return err != nil &&
		errors.Is(err, context.DeadlineExceeded) &&
		readCtx.Err() == context.DeadlineExceeded &&
		outerCtx.Err() == nil
}

func normalizeCompareText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// textCoverageComplete requires exact ordered text identity (never length equality) and non-empty text.
func textCoverageComplete(expected, dispatched string) bool {
	exp := normalizeCompareText(expected)
	if exp == "" {
		return false
	}
	return normalizeCompareText(dispatched) == exp
}

// splitSpokenSentences matches R7 studio.rs:329-335 sentence splitting rules:
// splits on '\n' or sentence punctuation (., !, ?, …) when followed by Unicode whitespace
// (including \u00a0 NBSP) or end-of-string, while preserving decimals like 12.50.
func splitSpokenSentences(s string) []string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) == 0 {
		return nil
	}
	var out []string
	var cur strings.Builder
	for i, ch := range runes {
		cur.WriteRune(ch)
		atNewline := ch == '\n'
		atPunct := ch == '.' || ch == '!' || ch == '?' || ch == '…'
		nextIsWSOrEnd := i+1 >= len(runes) || unicode.IsSpace(runes[i+1])
		prevIsDigit := i > 0 && runes[i-1] >= '0' && runes[i-1] <= '9'
		nextIsDigit := i+1 < len(runes) && runes[i+1] >= '0' && runes[i+1] <= '9'
		isDecimal := ch == '.' && prevIsDigit && nextIsDigit
		if atNewline || (atPunct && !isDecimal && nextIsWSOrEnd) {
			if seg := strings.TrimSpace(cur.String()); seg != "" {
				out = append(out, seg)
			}
			cur.Reset()
		}
	}
	if tail := strings.TrimSpace(cur.String()); tail != "" {
		out = append(out, tail)
	}
	return out
}

func countSpokenSentences(s string) int {
	return len(splitSpokenSentences(s))
}

func runSingleUtteranceTurn(
	ctx context.Context,
	client *StudioClient,
	uttID string,
	text string,
	timeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
) (*turnObservation, error) {
	prevEpoch := client.Epoch()
	if err := client.SendUtterance(uttID, text); err != nil {
		return &turnObservation{}, fmt.Errorf("send_utterance_failed:%s", sanitizeErrorCode(uttID))
	}
	return collectUtteranceTurn(ctx, client, uttID, prevEpoch+1, timeout, settleGrace, ct)
}

func runCandidateUtteranceTurn(
	ctx context.Context,
	client *StudioClient,
	candidateID string,
	text string,
	candidateEpoch uint64,
	timeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
) (*turnObservation, error) {
	if err := client.SendCandidateUtterance(candidateID, text, candidateEpoch); err != nil {
		return &turnObservation{}, fmt.Errorf("send_candidate_utterance_failed")
	}
	return collectUtteranceTurn(ctx, client, candidateID, candidateEpoch+1, timeout, settleGrace, ct)
}

func collectUtteranceTurn(
	ctx context.Context,
	client *StudioClient,
	uttID string,
	expectedEpoch uint64,
	timeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
) (*turnObservation, error) {
	obs := &turnObservation{}
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		activePhase           string // "", "reply", "ack", "summary"
		replyText             string
		ackText               string
		summaryText           string
		summaryReplySeen      bool
		awaitingBrainDone     bool
		awaitingSummary       bool
		lastCueDoneAt         time.Time
		cues                  = newOrderedCueTracker()
		runningTools          = make(map[string]int)
		pendingSentenceWaitAt time.Time
		ttfaCueKey            turnKey
		hasTTFACue            bool
		firstAudioCueKey      turnKey
		sawFirstAudioDelta    bool
	)

	isTurnCompleteEnoughToSettle := func() (ready bool, exact bool, grace time.Duration) {
		if cues.openCount() > 0 || awaitingBrainDone || awaitingSummary {
			return false, false, 0
		}
		if obs.silentReply {
			return true, true, settleGrace
		}
		multiGrace := settleGrace * 8
		if multiGrace < 2*time.Second {
			multiGrace = 2 * time.Second
		}
		ackComplete := !obs.sawMouthAck || (obs.ackCompletedCues > 0 && obs.ackAudioFrames > 0 && textCoverageComplete(ackText, cues.completedText("ack")))
		if obs.brainStarted {
			if !obs.brainDone {
				return false, false, 0
			}
			if obs.brainStatus != "completed" {
				return true, true, settleGrace
			}
			if !summaryReplySeen || !obs.summaryMetricsSeen || obs.summaryCompletedCues == 0 {
				return false, false, 0
			}
			if !cues.orderViolation && ackComplete && textCoverageComplete(summaryText, cues.completedText("summary")) {
				return true, true, settleGrace
			}
			return true, false, multiGrace
		}
		if obs.sawMouthAck {
			// Announced ack without any brain.started is an incomplete delegation.
			return true, false, settleGrace
		}
		if !obs.sawMouthReply || !obs.replyMetricsSeen || obs.replyCompletedCues == 0 {
			return false, false, 0
		}
		if !cues.orderViolation && textCoverageComplete(replyText, cues.completedText("reply")) {
			return true, true, settleGrace
		}
		return true, false, multiGrace
	}

	finalizeTurn := func(exact bool) (*turnObservation, error) {
		for _, rem := range runningTools {
			obs.brainToolFailed += rem
		}
		obs.replyText = replyText
		obs.replyDispatched = cues.completedText("reply")
		obs.ackText = ackText
		obs.ackDispatched = cues.completedText("ack")
		obs.summaryText = summaryText
		obs.summaryDispatched = cues.completedText("summary")
		obs.firstAudioMatchedTTFACue = sawFirstAudioDelta && hasTTFACue && firstAudioCueKey == ttfaCueKey
		if cues.orderViolation {
			obs.cueOrderViolations++
			exact = false
		}
		if obs.duplicatePhaseEvents > 0 {
			exact = false
		}
		if !exact {
			return obs, fmt.Errorf("turn_%s_incomplete_or_mismatched_text", sanitizeErrorCode(uttID))
		}
		return obs, nil
	}

	for {
		readCtx := tCtx
		var readCancel context.CancelFunc
		ready, exact, wantGrace := isTurnCompleteEnoughToSettle()
		if ready {
			refTime := lastCueDoneAt
			if refTime.IsZero() {
				refTime = pendingSentenceWaitAt
			}
			grace := wantGrace
			if !refTime.IsZero() {
				rem := grace - time.Since(refTime)
				if rem <= 0 {
					return finalizeTurn(exact)
				}
				grace = rem
			}
			readCtx, readCancel = context.WithTimeout(tCtx, grace)
		}

		ev, err := client.ReadEvent(readCtx)
		if readCancel != nil {
			readCancel()
		}
		if err != nil {
			// ONLY a genuine grace timeout is quiet; EOF, closed socket, or JSON decode errors MUST propagate!
			if ready && isGraceTimeout(readCtx, tCtx, err) {
				return finalizeTurn(exact)
			}
			return obs, fmt.Errorf("turn_%s_read_error:%s", sanitizeErrorCode(uttID), classifyReadErr(err))
		}

		// Reject stale-epoch events, allowing only strictly correlated RAII tts_complete(tts_truncated=true)
		// cleanup from the immediately-preceding cancelled epoch before any new turn cue dispatches.
		if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep < expectedEpoch {
			if cues.openCount() == 0 && len(obs.dispatches) == 0 && ct.isCorrelatedRAIITrunc(ev, ep, expectedEpoch) {
				ct.recordEvent(ev)
				continue
			}
			return obs, fmt.Errorf("stale_epoch_event:type=%s:got=%d:want_ge=%d", sanitizeErrorCode(ev.Type), ep, expectedEpoch)
		}

		ct.recordEvent(ev)

		switch ev.Type {
		case "error":
			code := sanitizeErrorCode(ev.StringField("code"))
			obs.errors = append(obs.errors, code)
			if code == "tts_failed" || code == "mouth_failed" || code == "audio_unconfigured" || code == "asr_failed" {
				return obs, fmt.Errorf("turn_server_error:%s", code)
			}

		case "input_transcript.added":
			obs.transcriptCandidates++

		case "voice.mouth.silence":
			obs.silentReply = true
			pendingSentenceWaitAt = time.Now()
			if !awaitingBrainDone && !awaitingSummary {
				// Enter settle grace to ensure no unexpected frames follow silence.
			}

		case "voice.brain.summary":
			obs.brainEventCount++
			obs.staleOrMismatchedSummaries++

		case "voice.mouth.reply":
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			if evJobID != "" {
				if obs.brainJobID == "" || evJobID != obs.brainJobID {
					obs.staleOrMismatchedSummaries++
				} else {
					obs.summaryEvents++
					if obs.summaryEvents > 1 {
						obs.duplicatePhaseEvents++
						continue
					}
					obs.summaryJobID = evJobID
					summaryReplySeen = true
					summaryText = ev.StringField("text")
					awaitingSummary = false
					activePhase = "summary"
				}
			} else {
				obs.replyEvents++
				if obs.replyEvents > 1 {
					obs.duplicatePhaseEvents++
					continue
				}
				obs.sawMouthReply = true
				replyText = ev.StringField("text")
				activePhase = "reply"
			}

		case "voice.mouth.ack":
			obs.ackEvents++
			if obs.ackEvents > 1 {
				obs.duplicatePhaseEvents++
				continue
			}
			obs.sawMouthAck = true
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			obs.ackJobID = evJobID
			ackText = ev.StringField("text")
			if evJobID == "" || (obs.brainJobID != "" && evJobID != obs.brainJobID) {
				obs.mismatchedBrainEvents++
			}
			activePhase = "ack"

		case "brain.started":
			obs.brainEventCount++
			jid := strings.TrimSpace(ev.StringField("job_id"))
			if obs.brainStarted || jid == "" {
				obs.mismatchedBrainEvents++
				continue
			}
			obs.brainStarted = true
			obs.brainJobID = jid
			if obs.sawMouthAck && obs.ackJobID != jid {
				obs.mismatchedBrainEvents++
			}
			awaitingBrainDone = true

		case "brain.tool":
			obs.brainEventCount++
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			if obs.brainJobID == "" || evJobID != obs.brainJobID {
				obs.mismatchedBrainEvents++
				continue
			}
			toolName := strings.TrimSpace(ev.StringField("name"))
			if toolName == "" {
				obs.brainToolFailed++
				continue
			}
			switch ev.StringField("status") {
			case "running":
				obs.brainToolEvents++
				runningTools[toolName]++
			case "done":
				if runningTools[toolName] > 0 {
					runningTools[toolName]--
					obs.brainToolSucceeded++
				} else {
					obs.brainToolFailed++
				}
			default:
				obs.brainToolFailed++
			}

		case "brain.delta":
			obs.brainEventCount++
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			if obs.brainJobID != "" && evJobID != obs.brainJobID {
				obs.mismatchedBrainEvents++
			}

		case "brain.done":
			obs.brainEventCount++
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			if obs.brainJobID != "" && evJobID != obs.brainJobID {
				obs.mismatchedBrainEvents++
				continue
			}
			obs.brainDone = true
			obs.brainDoneJobID = evJobID
			obs.brainStatus = ev.StringField("status")
			awaitingBrainDone = false
			if obs.brainStatus == "completed" {
				if !summaryReplySeen {
					awaitingSummary = true
				}
			} else {
				awaitingSummary = false
				pendingSentenceWaitAt = time.Now()
			}

		case "voice.tap.tts_dispatch":
			ep, _ := ev.Uint64Field("epoch")
			tid, _ := ev.Uint64Field("turn_id")
			k := turnKey{epoch: ep, turnID: tid}
			phase := activePhase
			if phase == "" {
				phase = "reply"
			}
			spoken := ev.StringField("spoken_text")
			cues.dispatch(k, phase, spoken)
			obs.dispatches = append(obs.dispatches, spoken)
			switch phase {
			case "reply":
				obs.sawReplyDispatch = true
			case "ack":
				obs.sawAckDispatch = true
			case "summary":
				obs.sawSummaryDispatch = true
			}
			if ms, ok := ev.Uint64Field("mouth_ttfa_ms"); ok {
				fms := float64(ms)
				obs.numericTTFACount++
				obs.mouthTTFAMs = append(obs.mouthTTFAMs, fms)
				if len(obs.dispatches) == 1 {
					obs.ttfaOnFirstCue = true
					ttfaCueKey = k
					hasTTFACue = true
					if phase == "ack" && obs.ackTTFAMs == nil {
						obs.ackTTFAMs = &fms
					}
				} else {
					obs.nonFirstCueTTFA++
				}
			}

		case "output_audio.delta":
			ep, _ := ev.Uint64Field("epoch")
			tid, _ := ev.Uint64Field("turn_id")
			k := turnKey{epoch: ep, turnID: tid}
			b64 := ev.StringField("audio")
			nonEmptyPCM := false
			if b64 != "" {
				if raw, dErr := base64.StdEncoding.DecodeString(b64); dErr == nil {
					if pcm, pErr := DecodePCM16LEStrict(raw); pErr == nil && len(pcm) > 0 {
						nonEmptyPCM = true
					}
				}
			}
			if nonEmptyPCM {
				if !sawFirstAudioDelta {
					sawFirstAudioDelta = true
					firstAudioCueKey = k
				}
				if tr := cues.markAudio(k); tr != nil {
					switch tr.phase {
					case "ack":
						obs.ackAudioFrames++
					case "summary":
						obs.summaryAudioFrames++
					default:
						obs.replyAudioFrames++
					}
				} else {
					obs.replyAudioFrames++
				}
			}

		case "voice.tap.tts_complete":
			ep, _ := ev.Uint64Field("epoch")
			tid, _ := ev.Uint64Field("turn_id")
			k := turnKey{epoch: ep, turnID: tid}
			trunc, okTrunc := ev.BoolField("tts_truncated")
			cues.markComplete(k, !okTrunc || trunc)
			if okTrunc && trunc {
				lastCueDoneAt = time.Now()
			}

		case "turn.done":
			ep, _ := ev.Uint64Field("epoch")
			tid, _ := ev.Uint64Field("turn_id")
			k := turnKey{epoch: ep, turnID: tid}
			if tr, ok := cues.markTurnDone(k); ok && tr != nil {
				switch tr.phase {
				case "summary":
					obs.summaryCompletedCues++
				case "ack":
					obs.ackCompletedCues++
				case "reply":
					obs.replyCompletedCues++
				}
			}
			lastCueDoneAt = time.Now()

		case "voice.tap.turn_metrics":
			obs.sawTurnMetrics = true
			if _, ok := ev.Uint64Field("mouth_ttfa_ms"); ok {
				obs.numericTTFACount++
			}
			if ms, ok := ev.Uint64Field("brain_admitted_ms"); ok {
				if obs.brainJobID != "" && strings.TrimSpace(ev.StringField("job_id")) == obs.brainJobID {
					obs.brainAdmittedMs = append(obs.brainAdmittedMs, float64(ms))
				} else {
					obs.mismatchedBrainEvents++
				}
			}
			if v, ok := ev.Uint64Field("brain_call_count"); ok {
				vc := v
				obs.lastBrainCalls = &vc
			} else {
				obs.missingMetricFields = append(obs.missingMetricFields, "brain_call_count")
			}
			if v, ok := ev.Uint64Field("workspace_tool_count"); ok {
				vc := v
				obs.lastWorkspaceTools = &vc
			} else {
				obs.missingMetricFields = append(obs.missingMetricFields, "workspace_tool_count")
			}
			if v, ok := ev.Uint64Field("summary_count"); ok {
				vc := v
				obs.lastSummaryCount = &vc
				if activePhase == "summary" && strings.TrimSpace(ev.StringField("job_id")) == obs.brainJobID {
					obs.summaryMetricsSeen = true
					obs.summaryMetricCount = &vc
				}
			} else {
				obs.missingMetricFields = append(obs.missingMetricFields, "summary_count")
			}
			if b, ok := ev.BoolField("delegated_brain_survived"); ok {
				bc := b
				obs.lastSurvived = &bc
			} else {
				obs.missingMetricFields = append(obs.missingMetricFields, "delegated_brain_survived")
			}
			if activePhase == "reply" {
				obs.replyMetricsSeen = true
			}
		}
	}
}

func runGV1Live(
	ctx context.Context,
	client *StudioClient,
	corpus *LoadedCorpus,
	turnTimeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
	log io.Writer,
) (GV1SuiteResult, []float64, error) {
	prompts := BuildBilingualLivePrompts(corpus)
	res := GV1SuiteResult{
		Executed:          true,
		LivePromptsTarget: len(prompts),
	}
	var ttfa []float64
	expectedSpeakingPrompts := 0

	for idx, p := range prompts {
		if err := client.SetInstructions(p.Instructions, p.History); err != nil {
			return res, ttfa, fmt.Errorf("gv1_set_instructions_failed:%s", sanitizeErrorCode(p.ID))
		}
		uttID := fmt.Sprintf("gv1-%03d-%s", idx+1, p.ID)
		obs, err := runSingleUtteranceTurn(ctx, client, uttID, p.Utterance, turnTimeout, settleGrace, ct)
		if err != nil {
			return res, ttfa, err
		}
		res.LivePromptsExecuted++
		ttfa = append(ttfa, obs.mouthTTFAMs...)

		if p.ExpectSilence {
			if !obs.silentReply || len(obs.dispatches) > 0 {
				res.Failures = append(res.Failures, fmt.Sprintf("%s:expected_silence_got_speech", sanitizeErrorCode(p.ID)))
			}
			continue
		}

		expectedSpeakingPrompts++
		if obs.silentReply || len(obs.dispatches) == 0 {
			res.Failures = append(res.Failures, fmt.Sprintf("%s:missing_spoken_response", sanitizeErrorCode(p.ID)))
			continue
		}
		totalAudioFrames := obs.replyAudioFrames + obs.ackAudioFrames + obs.summaryAudioFrames
		if totalAudioFrames == 0 ||
			(!obs.sawMouthReply && !obs.brainStarted) ||
			(obs.sawMouthReply && (!obs.sawReplyDispatch || obs.replyCompletedCues == 0 || obs.replyAudioFrames == 0 || !textCoverageComplete(obs.replyText, obs.replyDispatched))) ||
			(obs.sawAckDispatch && obs.ackAudioFrames == 0) ||
			(obs.sawSummaryDispatch && obs.summaryAudioFrames == 0) {
			res.Failures = append(res.Failures, fmt.Sprintf("%s:missing_audio_frames", sanitizeErrorCode(p.ID)))
		}
		if obs.duplicatePhaseEvents > 0 || obs.cueOrderViolations > 0 || obs.replyEvents > 1 || obs.ackEvents > 1 ||
			obs.staleOrMismatchedSummaries > 0 || obs.mismatchedBrainEvents > 0 || (obs.sawMouthReply && obs.brainStarted) {
			res.Failures = append(res.Failures, fmt.Sprintf("%s:invalid_phase_or_cue_ordering", sanitizeErrorCode(p.ID)))
		}
		if obs.sawMouthAck {
			if obs.ackEvents != 1 || !obs.brainStarted || obs.brainJobID == "" || obs.ackJobID != obs.brainJobID ||
				!obs.sawAckDispatch || obs.ackCompletedCues == 0 || obs.ackAudioFrames == 0 ||
				!textCoverageComplete(obs.ackText, obs.ackDispatched) {
				res.Failures = append(res.Failures, fmt.Sprintf("%s:incomplete_ack_phase", sanitizeErrorCode(p.ID)))
			}
		}
		if obs.brainStarted {
			if obs.brainJobID == "" || !obs.brainDone || obs.brainDoneJobID != obs.brainJobID ||
				obs.brainStatus != "completed" || obs.mismatchedBrainEvents > 0 || obs.staleOrMismatchedSummaries > 0 ||
				obs.summaryEvents != 1 || obs.summaryJobID != obs.brainJobID ||
				!obs.sawSummaryDispatch || obs.summaryCompletedCues == 0 || obs.summaryAudioFrames == 0 ||
				!textCoverageComplete(obs.summaryText, obs.summaryDispatched) {
				res.Failures = append(res.Failures, fmt.Sprintf("%s:incomplete_delegation:status=%s", sanitizeErrorCode(p.ID), sanitizeErrorCode(obs.brainStatus)))
			}
		}

		nonEmptyForPrompt := 0
		for _, spoken := range obs.dispatches {
			trimmed := strings.TrimSpace(spoken)
			if trimmed == "" {
				res.Failures = append(res.Failures, fmt.Sprintf("%s:empty_spoken_text_dispatch", sanitizeErrorCode(p.ID)))
				continue
			}
			nonEmptyForPrompt++
			res.TTSDispatchesInspected++
			viols := ValidateSpokenText(trimmed, PurityOptions{
				TurnIndex:                p.TurnIndex,
				ForbidRepeatedTurn0Intro: p.ForbidRepeatedTurn0Intro,
				ForbidRawCurrency:        p.ForbidRawCurrency,
			})
			for _, v := range viols {
				res.LiveViolationCounts.Total++
				switch v.Category {
				case "whatsapp_abbreviation":
					res.LiveViolationCounts.WhatsAppShorthand++
				case "markdown":
					res.LiveViolationCounts.Markdown++
				case "url":
					res.LiveViolationCounts.URLs++
				case "tool_or_markup_leak":
					res.LiveViolationCounts.MarkupCodeFences++
				case "raw_json":
					res.LiveViolationCounts.RawJSON++
				case "emoji":
					res.LiveViolationCounts.Emojis++
				case "raw_currency":
					res.LiveViolationCounts.RawCurrency++
				case "repeated_turn0_intro":
					res.LiveViolationCounts.RepeatedIntro++
				}
				// Allowlist ONLY safe violation metadata (never spoken excerpts or raw tokens).
				res.Failures = append(res.Failures, fmt.Sprintf("%s:violation=%s:category=%s", sanitizeErrorCode(p.ID), v.Code, v.Category))
			}
		}
		if nonEmptyForPrompt == 0 {
			res.Failures = append(res.Failures, fmt.Sprintf("%s:zero_nonempty_spoken_dispatches", sanitizeErrorCode(p.ID)))
		}
		if p.MustPreserveSilenceAfterWait {
			joined := strings.Join(obs.dispatches, " ")
			maxSent := p.MaxSentences
			if maxSent <= 0 {
				maxSent = 1
			}
			if len(obs.dispatches) > 1 || countSpokenSentences(joined) > maxSent {
				res.Failures = append(res.Failures, fmt.Sprintf("%s:post_wait_silence_violated:dispatches=%d:sentences=%d",
					sanitizeErrorCode(p.ID), len(obs.dispatches), countSpokenSentences(joined)))
			}
		}
		if (idx+1)%16 == 0 || idx+1 == len(prompts) {
			fmt.Fprintf(log, "[G-V1 live] progress %d/%d dispatches=%d violations=%d\n",
				idx+1, len(prompts), res.TTSDispatchesInspected, res.LiveViolationCounts.Total)
		}
	}

	res.Passed = res.LivePromptsExecuted >= 64 &&
		res.LivePromptsExecuted == res.LivePromptsTarget &&
		res.TTSDispatchesInspected >= expectedSpeakingPrompts &&
		res.LiveViolationCounts.Total == 0 &&
		len(res.Failures) == 0
	return res, ttfa, nil
}

var gv2FarEndPhrases = []string{
	"O plano individual em enfermaria cobre consultas médicas e exames laboratoriais em toda a rede credenciada. A opção em apartamento garante quarto privativo com acompanhante durante toda a internação. Você pode comparar os dois valores mensais facilmente.",
	"Nossa rede própria oferece pronto atendimento durante vinte e quatro horas para casos de urgência e emergência. Temos clínicas integradas para consultas de rotina e exames de imagem modernos. Todo o histórico médico fica reunido no mesmo sistema.",
	"No plano com coparticipação a mensalidade fica mais econômica com uma pequena taxa apenas quando houver uso. No formato sem coparticipação o valor mensal permanece fixo durante o ano inteiro. Assim você escolhe o modelo ideal para sua rotina.",
	"O atendimento de urgência e emergência começa a valer vinte e quatro horas após a assinatura do contrato. Consultas de rotina e exames básicos costumam ficar liberados depois de trinta dias. Seus dependentes também podem entrar na mesma proposta.",
	"Acoustic echo cancellation listens to the speaker reference and subtracts it from the microphone stream continuously. That keeps the assistant from interrupting itself during natural conversation. Only real human speech triggers an immediate barge-in stop.",
	"Streaming audio at twenty four kilohertz preserves natural vocal warmth and crisp consonant clarity across the entire call. Smooth sentence pacing prevents awkward clicks or abrupt mid-word cuts. Every response sounds steady from start to finish.",
	"Complex research tasks run quietly in the background while the voice lane stays fast and responsive. The assistant confirms your request immediately and keeps listening. Once the work finishes, you hear one clear summary.",
	"When a caller interrupts in the middle of an explanation, local playback stops right away. The server advances the audio epoch so stale frames never leak through. Conversation then continues smoothly on the new topic.",
}

var gv2NearEndPhrases = map[string][]string{
	"pt-BR": {
		"Espera um segundo, quero mudar a cidade agora.",
		"Com licença, pode repetir o valor mensal para mim?",
		"Pode pausar aí, eu tenho outra pergunta rápida.",
		"Desculpa interromper, prefiro ver a opção em apartamento.",
	},
	"en": {
		"Hold on a second, I want to change the option.",
		"Excuse me, can you repeat that price for me?",
		"Wait a moment, I have another quick question.",
		"Sorry to interrupt, let us switch to the second plan.",
	},
}

func loadNearEndBank(
	ctx context.Context,
	client *StudioClient,
	cfg RunnerConfig,
	ct *continuityTracker,
) (map[string][][]int16, error) {
	bank := map[string][][]int16{
		"pt-BR": nil,
		"en":    nil,
	}

	// 1. When --near-end-clips-dir is supplied, strictly require real recorded WAVs for both locales.
	if dir := strings.TrimSpace(cfg.NearEndClipsDir); dir != "" {
		for _, locale := range []string{"pt-BR", "en"} {
			entries, err := os.ReadDir(filepath.Join(dir, locale))
			if err != nil {
				return nil, fmt.Errorf("missing_near_end_wav_dir_%s", locale)
			}
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".wav") {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			for _, name := range names {
				pcm, err := LoadMonoWAV24k(filepath.Join(dir, locale, name))
				if err == nil && len(pcm) >= HopSamples*12 && FindActiveVoiceWindow(pcm, 0, 10, HopSamples, 150.0, 90.0) >= 0 {
					bank[locale] = append(bank[locale], pcm)
				}
			}
			if len(bank[locale]) == 0 {
				return nil, fmt.Errorf("empty_recorded_near_end_wav_bank_%s", locale)
			}
		}
	} else {
		// 2. Diagnostic fallback when --near-end-clips-dir is omitted (never certified for overall_pass=true).
		for _, locale := range []string{"pt-BR", "en"} {
			for idx, phrase := range gv2NearEndPhrases[locale] {
				pcm, err := captureLiveTTSPlayback(ctx, client, phrase, cfg.TurnTimeout, ct)
				if err != nil {
					return nil, fmt.Errorf("synthesize_near_end_clip_%s_%d:%s", locale, idx, SanitizeReceiptText(err.Error()))
				}
				if len(pcm) >= HopSamples*12 && FindActiveVoiceWindow(pcm, 0, 10, HopSamples, 150.0, 90.0) >= 0 {
					bank[locale] = append(bank[locale], pcm)
				}
			}
			if len(bank[locale]) == 0 {
				return nil, fmt.Errorf("empty_near_end_speech_bank_%s", locale)
			}
		}
	}
	for _, ptClip := range bank["pt-BR"] {
		for _, enClip := range bank["en"] {
			if WaveformsCorrelated(ptClip, enClip, 0.72) {
				return nil, fmt.Errorf("near_end_clips_reused_across_locales")
			}
		}
	}
	return bank, nil
}

// runPositiveMicCandidateFlow streams real voiced audio over input_audio.append, requires a
// positive non-empty input_transcript.added (failing on asr_failed), submits the server-issued
// candidate_id via voice.utterance, and requires a non-empty spoken TTS reply with PCM frames.
func runPositiveMicCandidateFlow(
	ctx context.Context,
	client *StudioClient,
	speechPCM []int16,
	hopInterval time.Duration,
	timeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
	requireSingleFragment bool,
) error {
	if err := client.SendResync(); err != nil {
		return fmt.Errorf("mic_probe_resync_failed")
	}
	expectedEpoch := client.Epoch()
	ticker := time.NewTicker(hopInterval)
	defer ticker.Stop()

	var (
		offset          uint64
		earlyCandidates int
	)

	// Stream voiced speech frames at paced hop cadence.
	speechHops := len(speechPCM) / HopSamples
	if speechHops < 6 {
		return fmt.Errorf("mic_probe_speech_too_short")
	}
	voicedHops := 0
	voicedMask := make([]bool, speechHops)
	for h := 0; h < speechHops; h++ {
		start := h * HopSamples
		if ComputeRMS(speechPCM[start:start+HopSamples]) >= 200.0 {
			voicedMask[h] = true
			voicedHops++
		}
	}
	if voicedHops < 4 {
		return fmt.Errorf("mic_probe_speech_unvoiced")
	}
	minExpectedSpan := uint64(voicedHops * HopSamples / 2)
	if minFloor := uint64(4 * HopSamples); minExpectedSpan < minFloor {
		minExpectedSpan = minFloor
	}
	for h := 0; h < speechHops; h++ {
		<-ticker.C
		start := h * HopSamples
		if err := client.SendAudioFrame(offset, speechPCM[start:start+HopSamples], false, false); err != nil {
			return fmt.Errorf("mic_probe_send_audio_failed")
		}
		offset += HopSamples
		for {
			ev, err, ok := client.TryReadEvent()
			if !ok {
				break
			}
			if err != nil {
				return fmt.Errorf("mic_probe_read_error:%s", classifyReadErr(err))
			}
			ct.recordEvent(ev)
			if ev.Type == "error" && sanitizeErrorCode(ev.StringField("code")) == "asr_failed" {
				return fmt.Errorf("asr_failed_during_active_speech")
			}
			if ev.Type == "input_transcript.added" {
				earlyCandidates++
			}
		}
	}
	if requireSingleFragment && earlyCandidates > 0 {
		return fmt.Errorf("vad_mid_word_split_detected:early_candidates=%d", earlyCandidates)
	}

	// Send 84 silent hops (~1400 ms > PR #148 hang_frames=55 / 1100 ms) so server VAD endpoints cleanly.
	zeros := make([]int16, HopSamples)
	for h := 0; h < 84; h++ {
		<-ticker.C
		if err := client.SendAudioFrame(offset, zeros, false, false); err != nil {
			return fmt.Errorf("mic_probe_send_silence_failed")
		}
		offset += HopSamples
	}

	// Wait for positive non-empty input_transcript.added with valid candidate_id and epoch.
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var (
		candID    string
		candText  string
		candEpoch uint64
	)
	for candID == "" {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return fmt.Errorf("mic_probe_missing_transcript:%s", classifyReadErr(err))
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "error":
			code := sanitizeErrorCode(ev.StringField("code"))
			if code == "asr_failed" || code == "audio_unconfigured" {
				return fmt.Errorf("mic_probe_server_error:%s", code)
			}
		case "input_transcript.added":
			ep, okEp := ev.Uint64Field("epoch")
			if !okEp || ep != expectedEpoch {
				return fmt.Errorf("mic_probe_missing_or_mismatched_transcript_epoch")
			}
			sStart, okS := ev.Uint64Field("s_start")
			sEnd, okE := ev.Uint64Field("s_end")
			cid := strings.TrimSpace(ev.StringField("candidate_id"))
			txt := strings.TrimSpace(ev.StringField("text"))
			var voicedOverlap uint64
			if okS && okE && sEnd > sStart && sEnd <= offset {
				for h, voiced := range voicedMask {
					if !voiced {
						continue
					}
					hStart, hEnd := uint64(h*HopSamples), uint64((h+1)*HopSamples)
					if lo, hi := max(sStart, hStart), min(sEnd, hEnd); hi > lo {
						voicedOverlap += hi - lo
					}
				}
			}
			if cid == "" || txt == "" || !okS || !okE || sEnd <= sStart || sEnd > offset || voicedOverlap < minExpectedSpan {
				return fmt.Errorf("mic_probe_invalid_transcript_candidate")
			}
			candID = cid
			candText = txt
			candEpoch = ep
		}
	}

	// Submit the candidate_id via voice.utterance and require real spoken TTS recovery (never silent!).
	obs, err := runCandidateUtteranceTurn(ctx, client, candID, candText, candEpoch, timeout, settleGrace, ct)
	if err != nil {
		return fmt.Errorf("mic_probe_recovery_turn_failed:%s", SanitizeReceiptText(err.Error()))
	}
	if obs.silentReply || len(obs.dispatches) == 0 || obs.replyAudioFrames == 0 {
		return fmt.Errorf("mic_probe_silent_or_no_audio_recovery")
	}
	nonEmpty := false
	for _, s := range obs.dispatches {
		if strings.TrimSpace(s) != "" {
			nonEmpty = true
			break
		}
	}
	if !nonEmpty {
		return fmt.Errorf("mic_probe_empty_spoken_text")
	}
	return nil
}

// speakPlaybackState tracks a single- or multi-sentence studio.speak utterance across all of
// its sentence cues through full completion or barge-in cancellation.
type speakPlaybackState struct {
	expectedText      string
	expectedSentences []string
	expectedCues      int
	firstCueID        uint64
	lastCueID         uint64
	dispatchedSents   []string
	cues              *orderedCueTracker
	allDone           bool
	spurious          bool
	pcm               []int16
}

func newSpeakPlaybackState(expectedText string) *speakPlaybackState {
	expSents := splitSpokenSentences(expectedText)
	expCues := len(expSents)
	if expCues < 1 {
		expCues = 1
	}
	return &speakPlaybackState{
		expectedText:      expectedText,
		expectedSentences: expSents,
		expectedCues:      expCues,
		cues:              newOrderedCueTracker(),
	}
}

func (s *speakPlaybackState) validateDispatchedSentence(spoken string) error {
	if len(s.expectedSentences) == 0 {
		return nil
	}
	normGot := normalizeCompareText(spoken)
	if normGot == "" {
		return fmt.Errorf("speak_empty_dispatched_sentence")
	}
	idx := len(s.dispatchedSents)
	if idx >= len(s.expectedSentences) {
		return fmt.Errorf("speak_unexpected_extra_sentence_%d", idx+1)
	}
	if normGot == normalizeCompareText(s.expectedSentences[idx]) {
		return nil
	}
	if idx == 0 && normGot == normalizeCompareText(s.expectedText) {
		return nil
	}
	return fmt.Errorf("speak_unexpected_sentence_at_%d", idx+1)
}

func (s *speakPlaybackState) validateDispatchedPrefix() error {
	if len(s.expectedSentences) == 0 {
		return nil
	}
	if len(s.dispatchedSents) == 0 {
		return fmt.Errorf("speak_no_dispatched_sentence")
	}
	if s.cues.orderViolation {
		return fmt.Errorf("speak_cue_order_violation")
	}
	if len(s.dispatchedSents) == 1 && normalizeCompareText(s.dispatchedSents[0]) == normalizeCompareText(s.expectedText) {
		return nil
	}
	if len(s.dispatchedSents) > len(s.expectedSentences) {
		return fmt.Errorf("speak_unexpected_extra_sentence")
	}
	for i, got := range s.dispatchedSents {
		if normalizeCompareText(got) != normalizeCompareText(s.expectedSentences[i]) {
			return fmt.Errorf("speak_unexpected_sentence_at_%d", i+1)
		}
	}
	return nil
}

func (s *speakPlaybackState) maxCueID() uint64 {
	if s.firstCueID == 0 {
		return s.lastCueID
	}
	bound := s.firstCueID + uint64(s.expectedCues) - 1
	if s.lastCueID > bound {
		return s.lastCueID
	}
	return bound
}

func (s *speakPlaybackState) markCancelledCues(ct *continuityTracker, ep uint64) {
	if s.firstCueID == 0 {
		return
	}
	hi := s.maxCueID()
	for id := s.firstCueID; id <= hi; id++ {
		ct.markCancelled(ep, id)
	}
}

func (s *speakPlaybackState) observeEvent(ev *WireEvent, sink *LocalPlaybackSink) (audioDelta bool, err error) {
	switch ev.Type {
	case "input_transcript.added", "voice.tap.barge_in":
		s.spurious = true
	case "error":
		return false, fmt.Errorf("playback_server_error:%s", sanitizeErrorCode(ev.StringField("code")))
	case "voice.tap.tts_dispatch":
		ep, _ := ev.Uint64Field("epoch")
		tid, _ := ev.Uint64Field("turn_id")
		spoken := ev.StringField("spoken_text")
		if vErr := s.validateDispatchedSentence(spoken); vErr != nil {
			return false, vErr
		}
		if s.firstCueID == 0 {
			s.firstCueID = tid
		}
		if tid > s.lastCueID {
			s.lastCueID = tid
		}
		s.dispatchedSents = append(s.dispatchedSents, spoken)
		s.cues.dispatch(turnKey{epoch: ep, turnID: tid}, "speak", spoken)
	case "voice.tap.tts_complete":
		ep, _ := ev.Uint64Field("epoch")
		tid, _ := ev.Uint64Field("turn_id")
		trunc, okTr := ev.BoolField("tts_truncated")
		s.cues.markComplete(turnKey{epoch: ep, turnID: tid}, !okTr || trunc)
	case "output_audio.delta":
		ep, _ := ev.Uint64Field("epoch")
		tid, _ := ev.Uint64Field("turn_id")
		k := turnKey{epoch: ep, turnID: tid}
		if s.firstCueID == 0 {
			return false, fmt.Errorf("audio_delta_before_tts_dispatch")
		}
		if s.cues.markAudio(k) == nil {
			return false, fmt.Errorf("audio_delta_cue_mismatch")
		}
		raw, dErr := base64.StdEncoding.DecodeString(ev.StringField("audio"))
		if dErr != nil {
			return false, fmt.Errorf("audio_delta_bad_base64")
		}
		samples, pErr := DecodePCM16LEStrict(raw)
		if pErr != nil {
			return false, fmt.Errorf("audio_delta_unaligned_pcm16")
		}
		s.pcm = append(s.pcm, samples...)
		if sink != nil {
			sink.Enqueue(samples)
		}
		return true, nil
	case "turn.done":
		ep, _ := ev.Uint64Field("epoch")
		tid, _ := ev.Uint64Field("turn_id")
		s.cues.markTurnDone(turnKey{epoch: ep, turnID: tid})
		if s.cues.openCount() == 0 && (s.expectedText == "" || textCoverageComplete(s.expectedText, s.cues.completedText("speak"))) {
			s.allDone = true
		}
	}
	return false, nil
}

// hasEchoReadyVoiceWindow reports whether raw far-end PCM already contains a voiced window strong
// enough to survive realistic acoustic echo coupling attenuation (including peak-headroom capping
// and echo-path low-pass filtering) in runGV2Live without dropping below echoClip's active voiced
// window thresholds.
func hasEchoReadyVoiceWindow(pcm []int16, prefixHops, overlapHops int) bool {
	if FindActiveVoiceWindow(pcm, prefixHops, overlapHops, HopSamples, 400.0, 150.0) < 0 {
		return false
	}
	var peak float64
	for _, s := range pcm {
		if v := math.Abs(float64(s)); v > peak {
			peak = v
		}
	}
	estGain := 0.26
	if peak > 0 && peak*estGain > 6000.0 {
		if capped := 6000.0 / peak; capped < estGain && capped >= 0.12 {
			estGain = capped
		}
	}
	simEcho := SimulateEchoPath(pcm, 72, estGain)
	return FindActiveVoiceWindow(simEcho, prefixHops, overlapHops, HopSamples, 155.0, 95.0) >= 0
}

// collectCurrentCuePlayback waits for voice.tap.tts_dispatch + actual output_audio.delta frames
// belonging to a studio.speak utterance (accumulating across consecutive cues of the same
// multi-sentence turn) and buffers enough PCM to drive paced local playback. When
// minPrefixHops+minOverlapHops > 0, it continues buffering across cues (up to 7.0 seconds or
// full utterance completion) until a genuinely strong echo-ready voiced active window exists,
// while still rejecting silent 3.0s leading buffers and unvoiced utterances.
func collectCurrentCuePlayback(
	ctx context.Context,
	client *StudioClient,
	expectedEpoch uint64,
	expectedText string,
	minSamples int,
	minPrefixHops int,
	minOverlapHops int,
	timeout time.Duration,
	ct *continuityTracker,
) (*speakPlaybackState, error) {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	const silentLeadCapSamples = HopSamples * 180 // 3.0 s silent-buffer rejection floor @ 24 kHz
	const maxBufferSamples = HopSamples * 420     // 7.0 s multi-sentence accumulation cap @ 24 kHz
	needVoicedCheck := minPrefixHops+minOverlapHops > 0
	st := newSpeakPlaybackState(expectedText)

	for {
		ev, rErr := client.ReadEvent(tCtx)
		if rErr != nil {
			return st, fmt.Errorf("collect_playback_read:%s", classifyReadErr(rErr))
		}
		if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep < expectedEpoch {
			if st.firstCueID == 0 && ct.isCorrelatedRAIITrunc(ev, ep, expectedEpoch) {
				ct.recordEvent(ev)
				continue
			}
			return st, fmt.Errorf("stale_epoch_during_playback_start")
		}
		ct.recordEvent(ev)
		gotAudio, obsErr := st.observeEvent(ev, nil)
		if obsErr != nil {
			return st, obsErr
		}
		if gotAudio && needVoicedCheck && len(st.pcm) >= silentLeadCapSamples && ComputeRMS(st.pcm[:silentLeadCapSamples]) < 100.0 {
			return st, fmt.Errorf("playback_no_active_voiced_window")
		}
		if gotAudio && minSamples > 0 && len(st.pcm) >= minSamples {
			if !needVoicedCheck || hasEchoReadyVoiceWindow(st.pcm, minPrefixHops, minOverlapHops) {
				return st, nil
			}
			if len(st.pcm) >= maxBufferSamples {
				if FindActiveVoiceWindow(st.pcm, minPrefixHops, minOverlapHops, HopSamples, 400.0, 150.0) >= 0 {
					return st, nil
				}
				return st, fmt.Errorf("playback_no_active_voiced_window")
			}
		}
		if st.allDone {
			if st.firstCueID == 0 || len(st.pcm) == 0 {
				return st, fmt.Errorf("playback_finished_without_audio")
			}
			if needVoicedCheck && FindActiveVoiceWindow(st.pcm, minPrefixHops, minOverlapHops, HopSamples, 400.0, 150.0) < 0 {
				return st, fmt.Errorf("playback_no_active_voiced_window")
			}
			return st, nil
		}
	}
}

func runGV2Live(
	ctx context.Context,
	client *StudioClient,
	cfg RunnerConfig,
	ct *continuityTracker,
	log io.Writer,
) (GV2SuiteResult, []float64, error) {
	res := GV2SuiteResult{
		Executed:      true,
		EchoOnlyTotal: cfg.EchoControlTrials,
		NearEndCells:  make(map[string]BargeInCellResult),
	}
	var allStopMs []float64

	// Require both --near-end-clips-dir and --web-echo-module for G-V2 certification.
	if strings.TrimSpace(cfg.NearEndClipsDir) == "" {
		res.Failures = append(res.Failures, "uncertified_missing_near_end_clips_dir")
	}
	if strings.TrimSpace(cfg.WebEchoModule) == "" {
		res.Failures = append(res.Failures, "uncertified_missing_web_echo_module")
	}
	_ = client.SetInstructions("You are Alex, a helpful bilingual voice assistant. Always answer with two to three complete, clear spoken sentences.", nil)

	// Load real recorded near-end WAVs (or diagnostic live TTS fallback if uncertified).
	nearEndBank, err := loadNearEndBank(ctx, client, cfg, ct)
	if err != nil {
		return res, allStopMs, err
	}

	var detector hopDetector
	if modPath := strings.TrimSpace(cfg.WebEchoModule); modPath != "" {
		detector, err = newWebEchoDetector(modPath)
		if err != nil {
			return res, allStopMs, err
		}
	} else {
		detector = goHopDetector{NewEchoCancellerVAD()}
	}
	defer detector.Close()

	// Positive active-speech verification: prove mic -> VAD -> STT -> candidate -> spoken TTS is live!
	if err := runPositiveMicCandidateFlow(ctx, client, nearEndBank["pt-BR"][0], cfg.HopInterval, cfg.TurnTimeout, cfg.TurnSettleGrace, ct, false); err != nil {
		res.Failures = append(res.Failures, SanitizeReceiptText(err.Error()))
	} else {
		res.PositiveMicSpeechVerified = true
	}

	// Part A: Mandatory >=20 Echo-Only Control Clips (0/20 self-echo false triggers required).
	for trial := 0; trial < cfg.EchoControlTrials; trial++ {
		if err := client.SendResync(); err != nil {
			return res, allStopMs, fmt.Errorf("echo_trial_%d_resync_failed", trial+1)
		}
		phrase := gv2FarEndPhrases[trial%len(gv2FarEndPhrases)]
		curEpoch := client.Epoch()
		if err := client.SendSpeak(phrase); err != nil {
			return res, allStopMs, fmt.Errorf("echo_trial_%d_speak_failed", trial+1)
		}

		// Capture THIS trial's real multi-sentence far-end playback audio (never a single reused clip!),
		// counting any false triggers emitted during capture and failing closed on silent windows.
		speakState, err := collectCurrentCuePlayback(ctx, client, curEpoch, phrase, HopSamples*24, 6, 12, cfg.TurnTimeout, ct)
		if err != nil {
			return res, allStopMs, fmt.Errorf("echo_trial_%d_playback:%s", trial+1, SanitizeReceiptText(err.Error()))
		}
		cuePCM := speakState.pcm
		if len(cuePCM) < HopSamples*12 {
			return res, allStopMs, fmt.Errorf("echo_trial_%d_far_end_too_short", trial+1)
		}

		delay := 48 + (trial%5)*24 // 2 ms to 6 ms realistic speaker-to-mic delay
		gain := 0.28 + float64(trial%4)*0.04
		echoClip := SimulateEchoPath(cuePCM, delay, gain)
		if err := detector.Reset(); err != nil {
			return res, allStopMs, fmt.Errorf("echo_trial_%d_detector_reset:%s", trial+1, SanitizeReceiptText(err.Error()))
		}

		// Strictly require an active voiced echo window — NEVER fall back to offset 0 on silence!
		voicedStart := FindActiveVoiceWindow(echoClip, 6, 12, HopSamples, 150.0, 90.0)
		if voicedStart < 0 {
			res.EchoOnlyFalseTriggers++
			res.Failures = append(res.Failures, fmt.Sprintf("echo_trial_%d_no_active_voiced_window", trial+1))
			_, _ = drainUntilSpeakDone(ctx, client, curEpoch, speakState, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
			continue
		}
		echoStart := 0
		if voicedStart > HopSamples*2 {
			echoStart = voicedStart - HopSamples*2
		}
		maxHops := min((len(echoClip)-echoStart)/HopSamples, 24)
		if maxHops < 12 || ComputeRMS(echoClip[echoStart:echoStart+maxHops*HopSamples]) < 150.0 {
			res.EchoOnlyFalseTriggers++
			res.Failures = append(res.Failures, fmt.Sprintf("echo_trial_%d_exercised_window_unvoiced", trial+1))
			_, _ = drainUntilSpeakDone(ctx, client, curEpoch, speakState, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
			continue
		}
		if echoStart > 0 {
			if err := detector.PrimeReference(cuePCM[:echoStart]); err != nil {
				return res, allStopMs, fmt.Errorf("echo_trial_%d_detector_prime:%s", trial+1, SanitizeReceiptText(err.Error()))
			}
		}

		sink := NewLocalPlaybackSink(cfg.HopInterval)
		sink.Enqueue(cuePCM[echoStart:])
		sink.Start()

		falseTrigger := speakState.spurious
		asrFailed := false
		ticker := time.NewTicker(cfg.HopInterval)
		var offset uint64
		for h := 0; h < maxHops; h++ {
			<-ticker.C
			start := echoStart + h*HopSamples
			end := start + HopSamples
			dec, detErr := detector.Step(echoClip[start:end], cuePCM[start:end])
			if detErr != nil {
				ticker.Stop()
				sink.Stop()
				return res, allStopMs, fmt.Errorf("echo_trial_%d_detector:%s", trial+1, SanitizeReceiptText(detErr.Error()))
			}
			if dec.BargeInDetected {
				falseTrigger = true
			}
			if err := client.SendAudioFrame(offset, dec.Residual, dec.Suppressed, true); err != nil {
				ticker.Stop()
				sink.Stop()
				return res, allStopMs, fmt.Errorf("echo_trial_%d_send_frame_failed", trial+1)
			}
			offset += HopSamples
			for {
				ev, rErr, ok := client.TryReadEvent()
				if !ok {
					break
				}
				if rErr != nil {
					ticker.Stop()
					sink.Stop()
					return res, allStopMs, fmt.Errorf("echo_trial_%d_read:%s", trial+1, classifyReadErr(rErr))
				}
				if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep < curEpoch {
					ticker.Stop()
					sink.Stop()
					return res, allStopMs, fmt.Errorf("echo_trial_%d_stale_epoch", trial+1)
				}
				ct.recordEvent(ev)
				if ev.Type == "error" {
					code := sanitizeErrorCode(ev.StringField("code"))
					if code == "asr_failed" || code == "tts_failed" {
						asrFailed = true
					}
					continue
				}
				if _, obsErr := speakState.observeEvent(ev, sink); obsErr != nil {
					ticker.Stop()
					sink.Stop()
					return res, allStopMs, fmt.Errorf("echo_trial_%d_playback:%s", trial+1, SanitizeReceiptText(obsErr.Error()))
				}
				if speakState.spurious {
					falseTrigger = true
				}
			}
		}
		zeros := make([]int16, HopSamples)
		for h := 0; h < 30; h++ {
			if err := client.SendAudioFrame(offset, zeros, false, false); err != nil {
				ticker.Stop()
				sink.Stop()
				return res, allStopMs, fmt.Errorf("echo_trial_%d_send_silence_failed", trial+1)
			}
			offset += HopSamples
		}
		ticker.Stop()
		sink.Stop()

		spuriousServer, err := drainUntilSpeakDone(ctx, client, curEpoch, speakState, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
		if err != nil {
			return res, allStopMs, fmt.Errorf("echo_trial_%d_drain:%s", trial+1, SanitizeReceiptText(err.Error()))
		}
		if falseTrigger || spuriousServer || asrFailed {
			res.EchoOnlyFalseTriggers++
			res.Failures = append(res.Failures, fmt.Sprintf("echo_trial_%d_false_trigger:client=%v:server=%v:asr_err=%v", trial+1, falseTrigger, spuriousServer, asrFailed))
		}
	}
	res.EchoOnlyRatio = fmt.Sprintf("%d/%d", res.EchoOnlyFalseTriggers, res.EchoOnlyTotal)
	fmt.Fprintf(log, "[G-V2 echo-only] false_triggers=%s positive_mic=%v\n", res.EchoOnlyRatio, res.PositiveMicSpeechVerified)

	// Part B: Mandatory 6 cells {pt-BR, en} × {0, -3, +6} dB with >=20 trials each.
	locales := []string{"pt-BR", "en"}
	snrs := []int{0, -3, 6}
	allCellsPassed := true

	for _, locale := range locales {
		localeBank := nearEndBank[locale]
		for _, snr := range snrs {
			cellKey := fmt.Sprintf("%s/%+ddB", locale, snr)
			if snr == 0 {
				cellKey = fmt.Sprintf("%s/0dB", locale)
			}
			var cellStops []float64
			passedCount, measuredCount, latencyMisses, integrityFailures := 0, 0, 0, 0
			storeCell := func(aborted bool) {
				hist := ComputeHistogram(cellStops)
				minReq := int(math.Ceil(0.95 * float64(cfg.BargeInTrialsCell)))
				if cfg.BargeInTrialsCell == 20 {
					minReq = 19
				}
				cellPassed := !aborted && cfg.BargeInTrialsCell >= MinBargeInTrialsCell &&
					integrityFailures == 0 && passedCount >= minReq &&
					measuredCount >= passedCount && measuredCount <= cfg.BargeInTrialsCell &&
					passedCount+latencyMisses+integrityFailures == cfg.BargeInTrialsCell &&
					hist.Count == measuredCount && hist.P95Ms < MaxBargeInStopMs
				if !cellPassed {
					allCellsPassed = false
					res.Failures = append(res.Failures, fmt.Sprintf("cell_%s_failed:passed=%d:measured=%d:total=%d:integrity_err=%d",
						cellKey, passedCount, measuredCount, cfg.BargeInTrialsCell, integrityFailures))
				}
				res.NearEndCells[cellKey] = BargeInCellResult{
					Locale:            locale,
					SNRdB:             snr,
					PassedUnder300:    passedCount,
					Measured:          measuredCount,
					LatencyMisses:     latencyMisses,
					IntegrityFailures: integrityFailures,
					Total:             cfg.BargeInTrialsCell,
					Ratio:             fmt.Sprintf("%d/%d", passedCount, cfg.BargeInTrialsCell),
					P50StopMs:         hist.P50Ms,
					P95StopMs:         hist.P95Ms,
					MaxStopMs:         hist.MaxMs,
					Passed:            cellPassed,
				}
				fmt.Fprintf(log, "[G-V2 %s] under_300ms=%d/%d measured=%d misses=%d integrity_err=%d p50=%.1fms p95=%.1fms passed=%v\n",
					cellKey, passedCount, cfg.BargeInTrialsCell, measuredCount, latencyMisses, integrityFailures, hist.P50Ms, hist.P95Ms, cellPassed)
			}

			for trial := 0; trial < cfg.BargeInTrialsCell; trial++ {
				var speakState *speakPlaybackState
				var prevEpoch uint64
				failTrial := func(msg string, drain bool) {
					integrityFailures++
					res.Failures = append(res.Failures, fmt.Sprintf("%s_t%d:%s", cellKey, trial+1, msg))
					if drain && speakState != nil && !speakState.allDone {
						_, _ = drainUntilSpeakDone(ctx, client, prevEpoch, speakState, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
					}
				}
				abortTrial := func(err error) (GV2SuiteResult, []float64, error) {
					failTrial(SanitizeReceiptText(err.Error()), false)
					storeCell(true)
					return res, allStopMs, err
				}
				if err := client.SendResync(); err != nil {
					return abortTrial(fmt.Errorf("barge_in_resync_failed"))
				}
				phrase := gv2FarEndPhrases[(trial+len(locale))%len(gv2FarEndPhrases)]
				prevEpoch = client.Epoch()
				if err := client.SendSpeak(phrase); err != nil {
					return abortTrial(fmt.Errorf("barge_in_speak_failed"))
				}

				// Capture THIS utterance's real multi-sentence playback audio (buffering past leading
				// silence so an actively voiced convergence + overlap window is present) and start paced playback.
				const convergeHops = 14
				const targetOverlapHops = 16
				var err error
				speakState, err = collectCurrentCuePlayback(ctx, client, prevEpoch, phrase, HopSamples*36, convergeHops, targetOverlapHops, cfg.TurnTimeout, ct)
				if err != nil {
					return abortTrial(fmt.Errorf("barge_in_%s_t%d_playback:%s", cellKey, trial+1, SanitizeReceiptText(err.Error())))
				}
				cuePCM := speakState.pcm

				// Choose realistic acoustic echo coupling gain with peak headroom so even +6 dB
				// near-end bursts on full-scale real TTS clips do not artificially clip int16.
				delay := 48 + (trial%4)*24
				gain := 0.26 + float64(trial%3)*0.03
				var peakCue float64
				for _, s := range cuePCM {
					if v := math.Abs(float64(s)); v > peakCue {
						peakCue = v
					}
				}
				if peakCue > 0 && peakCue*gain > 6000.0 {
					if capped := 6000.0 / peakCue; capped < gain && capped >= 0.12 {
						gain = capped
					}
				}
				echoClip := SimulateEchoPath(cuePCM, delay, gain)
				activeEchoStart := FindActiveVoiceWindow(echoClip, convergeHops, targetOverlapHops, HopSamples, 150.0, 90.0)
				if activeEchoStart < 0 {
					activeEchoStart = FindActiveVoiceWindow(echoClip, convergeHops, 12, HopSamples, 150.0, 90.0)
				}
				nearRaw := localeBank[trial%len(localeBank)]
				activeNearStart := FindActiveVoiceWindow(nearRaw, 0, targetOverlapHops, HopSamples, 150.0, 90.0)
				if activeNearStart < 0 {
					activeNearStart = FindActiveVoiceWindow(nearRaw, 0, 10, HopSamples, 150.0, 90.0)
				}
				if activeEchoStart < 0 || activeNearStart < 0 {
					failTrial("no_active_voiced_window", true)
					continue
				}

				overlapStart := activeEchoStart + convergeHops*HopSamples
				overlapLen := (min(min(len(echoClip)-overlapStart, len(nearRaw)-activeNearStart), targetOverlapHops*HopSamples) / HopSamples) * HopSamples

				// Compare aligned active speech windows across lags (catches reused/offset/scaled waveforms).
				if WaveformsCorrelated(nearRaw, cuePCM, 0.72) {
					failTrial("near_end_identical_to_far_end", true)
					continue
				}

				var (
					mixedOverlap []int16
					scaledNear   []int16
					mixErr       error
				)
				if overlapLen >= HopSamples*4 {
					mixedOverlap, scaledNear, mixErr = MixAtSNRExact(echoClip[overlapStart:overlapStart+overlapLen], nearRaw[activeNearStart:activeNearStart+overlapLen], float64(snr), HopSamples)
				} else {
					mixErr = fmt.Errorf("overlap_too_short")
				}
				if mixErr != nil {
					failTrial("mix_snr_error:"+SanitizeReceiptText(mixErr.Error()), true)
					continue
				}

				if err := detector.Reset(); err != nil {
					return res, allStopMs, fmt.Errorf("barge_in_detector_reset:%s", SanitizeReceiptText(err.Error()))
				}
				if activeEchoStart > 0 {
					if err := detector.PrimeReference(cuePCM[:activeEchoStart]); err != nil {
						return res, allStopMs, fmt.Errorf("barge_in_detector_prime:%s", SanitizeReceiptText(err.Error()))
					}
				}

				sink := NewLockstepPlaybackSink()
				sink.Enqueue(cuePCM[activeEchoStart:])
				// Enqueue any additional current-utterance deltas already buffered on the socket before starting playout.
				for !speakState.allDone {
					ev, rErr, ok := client.TryReadEvent()
					if !ok {
						break
					}
					if rErr != nil {
						return abortTrial(fmt.Errorf("barge_in_read_error:%s", classifyReadErr(rErr)))
					}
					if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep < prevEpoch {
						return abortTrial(fmt.Errorf("stale_epoch_before_barge_in"))
					}
					ct.recordEvent(ev)
					if _, obsErr := speakState.observeEvent(ev, sink); obsErr != nil {
						return abortTrial(fmt.Errorf("barge_in_playback:%s", SanitizeReceiptText(obsErr.Error())))
					}
				}
				sink.Start()

				ticker := time.NewTicker(cfg.HopInterval)
				var (
					offset         uint64
					detected       bool
					earlyTrigger   bool
					sinkWasActive  bool
					detectedAt     time.Time
					ceasedAt       time.Time
					detectedMs     int64
					stoppedMs      int64
					exercisedHops  int
					streamFaultErr error
				)

				totalHops := convergeHops + len(mixedOverlap)/HopSamples
				drainBargeInEvents := func() {
					for {
						ev, rErr, ok := client.TryReadEvent()
						if !ok {
							break
						}
						if rErr != nil {
							streamFaultErr = fmt.Errorf("barge_in_read_error:%s", classifyReadErr(rErr))
							break
						}
						if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep < prevEpoch {
							streamFaultErr = fmt.Errorf("stale_epoch_before_barge_in")
							break
						}
						ct.recordEvent(ev)
						if ev.Type == "error" {
							code := sanitizeErrorCode(ev.StringField("code"))
							if code == "asr_failed" || code == "tts_failed" {
								streamFaultErr = fmt.Errorf("server_error:%s", code)
								break
							}
							continue
						}
						if _, obsErr := speakState.observeEvent(ev, sink); obsErr != nil {
							streamFaultErr = fmt.Errorf("barge_in_playback:%s", SanitizeReceiptText(obsErr.Error()))
							break
						}
					}
				}
				for h := 0; h < totalHops; h++ {
					<-ticker.C
					drainBargeInEvents()
					if streamFaultErr != nil {
						break
					}
					absStart := activeEchoStart + h*HopSamples
					absEnd := absStart + HopSamples
					refHop := cuePCM[absStart:absEnd]
					var micHop []int16
					if h < convergeHops {
						micHop = echoClip[absStart:absEnd]
					} else {
						ovIdx := (h - convergeHops) * HopSamples
						micHop = mixedOverlap[ovIdx : ovIdx+HopSamples]
					}
					dec, detErr := detector.Step(micHop, refHop)
					if detErr != nil {
						streamFaultErr = fmt.Errorf("barge_in_detector:%s", SanitizeReceiptText(detErr.Error()))
						break
					}
					if h < convergeHops && dec.BargeInDetected {
						earlyTrigger = true
						break
					}
					// Align strictly with R5 liveVoice.ts:329-381: timestamp VAD decision IMMEDIATELY,
					// stop local playback sink, and send response.cancel BEFORE sending the hop!
					if h >= convergeHops && dec.BargeInDetected && !detected {
						detected = true
						exercisedHops = h - convergeHops + 1
						detectedAt = time.Now()
						detectedMs = detectedAt.UnixMilli()
						ceasedAt = sink.Stop()
						sinkWasActive = sink.WasActiveOnStop()
						stoppedMs = ceasedAt.UnixMilli()
						speakState.markCancelledCues(ct, prevEpoch)
						if err := client.SendBargeInCancel(detectedMs, stoppedMs, "near_end"); err != nil {
							streamFaultErr = fmt.Errorf("barge_in_send_cancel_failed")
							break
						}
						if err := client.SendAudioFrame(offset, dec.Residual, dec.Suppressed, true); err != nil {
							streamFaultErr = fmt.Errorf("barge_in_send_frame_failed")
						}
						break
					}
					sink.StepHop()
					if err := client.SendAudioFrame(offset, dec.Residual, dec.Suppressed, true); err != nil {
						streamFaultErr = fmt.Errorf("barge_in_send_frame_failed")
						break
					}
					offset += HopSamples

					// Drain incoming server events while playing (feeding live audio frames into sink).
					drainBargeInEvents()
					if streamFaultErr != nil {
						break
					}
				}
				ticker.Stop()
				sink.Stop()

				if streamFaultErr != nil {
					return abortTrial(streamFaultErr)
				}
				if earlyTrigger {
					failTrial("barge_in_early_echo_trigger", true)
					continue
				}
				if !detected {
					// Drain the remaining far-end utterance cleanly and verify 100% playback/SNR/protocol integrity.
					var (
						spurious bool
						drainErr error
					)
					if !speakState.allDone {
						spurious, drainErr = drainUntilSpeakDone(ctx, client, prevEpoch, speakState, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
					} else {
						spurious = speakState.spurious
					}
					if drainErr != nil {
						failTrial("barge_in_not_detected_drain:"+SanitizeReceiptText(drainErr.Error()), false)
						continue
					}
					if spurious || speakState.spurious {
						failTrial("barge_in_not_detected_spurious_event", false)
						continue
					}
					if prefErr := speakState.validateDispatchedPrefix(); prefErr != nil {
						failTrial(SanitizeReceiptText(prefErr.Error()), false)
						continue
					}
					if !sink.PlayedVoiced() {
						failTrial("barge_in_not_detected_sink_unvoiced", false)
						continue
					}
					if _, snrErr := VerifyExercisedMixSNR(echoClip[overlapStart:overlapStart+len(mixedOverlap)], scaledNear[:len(mixedOverlap)], mixedOverlap, float64(snr), MaxSNRToleranceDB); snrErr != nil {
						failTrial("exercised_snr_invalid", false)
						continue
					}
					// Clean undetected trial (valid voiced playback, valid exercised-window SNR,
					// 0 stale audio, 0 protocol errors): record as a permitted detection/latency miss
					// rather than an integrity failure so genuine 19/20 cells pass while 18/20 fails.
					latencyMisses++
					continue
				}

				// Require matching output_audio.cleared (correlated utterance cue range + advanced epoch)
				// + voice.tap.barge_in on new epoch AND reject stale audio + unrelated dispatched sentences!
				bargeRes, bargeErr := waitForBargeInClearAndTap(ctx, client, prevEpoch, speakState.firstCueID, speakState.maxCueID(), speakState, cfg.TurnTimeout, min(cfg.TurnSettleGrace, 40*time.Millisecond), ct)
				if prefErr := speakState.validateDispatchedPrefix(); prefErr != nil {
					failTrial(SanitizeReceiptText(prefErr.Error()), false)
					continue
				}
				if !sinkWasActive {
					failTrial("barge_in_sink_not_playing", false)
					continue
				}
				exSamples := exercisedHops * HopSamples
				if _, snrErr := VerifyExercisedMixSNR(echoClip[overlapStart:overlapStart+exSamples], scaledNear[:exSamples], mixedOverlap[:exSamples], float64(snr), MaxSNRToleranceDB); snrErr != nil {
					failTrial("exercised_snr_invalid", false)
					continue
				}
				if bargeErr != nil {
					failTrial(SanitizeReceiptText(bargeErr.Error()), false)
					continue
				}

				// Strictly validate server-echoed timestamps against client's sent detectedMs/stoppedMs!
				dMs, okD := bargeRes.tap.Int64Field("barge_in_detected_ms")
				sMs, okS := bargeRes.tap.Int64Field("local_audio_stopped_ms")
				src := bargeRes.tap.StringField("vad_trigger_source")
				switch {
				case !okD || !okS || dMs <= 0 || sMs <= 0:
					failTrial("missing_or_zero_barge_in_timestamps", false)
					continue
				case sMs < dMs:
					failTrial("reversed_barge_in_timestamps", false)
					continue
				case dMs != detectedMs || sMs != stoppedMs:
					failTrial("uncorrelated_barge_in_timestamps", false)
					continue
				case sMs-dMs > 60_000:
					failTrial("impossible_barge_in_timestamp_delta", false)
					continue
				case src != "near_end":
					failTrial("unexpected_vad_trigger_source", false)
					continue
				case bargeRes.staleAudioAfterClear:
					failTrial("stale_audio_after_barge_in_clear", false)
					continue
				}

				tapDelta := float64(sMs - dMs)
				obsDur := bargeRes.clearObservedAt.Sub(detectedAt)
				if obsDur < 0 {
					integrityFailures++
					res.Failures = append(res.Failures, fmt.Sprintf("%s_t%d:impossible_observed_clear_clock", cellKey, trial+1))
					continue
				}
				// Use exact floating-point wall-clock milliseconds so sub-ms cessation/clear is never
				// truncated to an artificial 0ms by integer .Milliseconds() division.
				obsDelta := float64(obsDur) / float64(time.Millisecond)
				sinkDelta := float64(ceasedAt.Sub(detectedAt)) / float64(time.Millisecond)
				if sinkDelta < 0 {
					sinkDelta = 0
				}
				effectiveStopMs := math.Max(tapDelta, math.Max(obsDelta, sinkDelta))

				measuredCount++
				cellStops = append(cellStops, effectiveStopMs)
				allStopMs = append(allStopMs, effectiveStopMs)
				if effectiveStopMs < MaxBargeInStopMs {
					passedCount++
				} else {
					// Record as a measured latency miss — do NOT push to global res.Failures so a
					// passing 19/20 cell is allowed 1 measured miss per contract!
					latencyMisses++
				}
			}

			storeCell(false)
		}
	}

	// Part C: Delegated Brain survival on non-stop barge-in AND cancellation strictly after explicit stop-work.
	// Reset instructions & history cleanly (clearing any prior G-V1 persona or mic-probe history)
	// so Mouth reliably delegates repository inspection tasks with a spoken ack.
	const gv2BrainInstructions = "You are Alex, a concise bilingual voice assistant. Answer simple small-talk directly using `speak` without delegating. Delegate coding, file inspection, or repository analysis tasks using `delegate` with a short spoken `ack`."
	if err := client.SetInstructions(gv2BrainInstructions, nil); err != nil {
		return res, allStopMs, fmt.Errorf("gv2_brain_set_instructions_failed")
	}

	survived, err := testDelegatedBrainBargeInSurvival(ctx, client, cfg.HopInterval, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
	if err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("brain_survival_failed:%s", SanitizeReceiptText(err.Error())))
	}
	res.DelegatedBrainSurvivedOnBargeIn = survived

	if err := client.SetInstructions(gv2BrainInstructions, nil); err != nil {
		return res, allStopMs, fmt.Errorf("gv2_brain_stop_set_instructions_failed")
	}

	cancelled, err := testDelegatedBrainExplicitStopWork(ctx, client, cfg.TurnTimeout, ct)
	if err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("brain_stop_work_failed:%s", SanitizeReceiptText(err.Error())))
	}
	res.DelegatedBrainCancelledOnStopWork = cancelled

	res.Passed = !cfg.DebugNonPassing &&
		strings.TrimSpace(cfg.NearEndClipsDir) != "" &&
		strings.TrimSpace(cfg.WebEchoModule) != "" &&
		res.EchoOnlyTotal >= MinEchoControlTrials &&
		res.EchoOnlyFalseTriggers == 0 &&
		res.PositiveMicSpeechVerified &&
		len(res.NearEndCells) == 6 &&
		allCellsPassed &&
		res.DelegatedBrainSurvivedOnBargeIn &&
		res.DelegatedBrainCancelledOnStopWork &&
		len(res.Failures) == 0
	return res, allStopMs, nil
}

func runGV3Live(
	ctx context.Context,
	client *StudioClient,
	turnTimeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
	log io.Writer,
) (GV3SuiteResult, []float64, []float64, error) {
	res := GV3SuiteResult{
		Executed: true,
	}
	var allTTFA []float64
	var warmSmallTalkTTFA []float64
	var brainAdmittedMs []float64

	if err := client.SetInstructions(
		"You are Alex, a concise bilingual voice assistant. Answer simple small-talk directly using `speak` without delegating. Delegate coding, file inspection, or repository analysis tasks using `delegate` with a short spoken `ack`.",
		nil,
	); err != nil {
		return res, allTTFA, brainAdmittedMs, fmt.Errorf("gv3_set_instructions_failed")
	}

	// Part A: Small-talk turns (PT-BR & EN) — 1 warmup + 6 measured warm turns (3 PT-BR + 3 EN).
	smallTalkPrompts := []struct {
		id   string
		text string
		warm bool
	}{
		{"st-warmup", "Olá, tudo bem com você hoje?", false},
		{"st-pt-1", "Qual é a capital do Ceará?", true},
		{"st-en-1", "What is the capital of Portugal?", true},
		{"st-pt-2", "Me diga uma frase curta para desejar um bom dia.", true},
		{"st-en-2", "Tell me one short tip for drinking more water during work.", true},
		{"st-pt-3", "Quanto é sete vezes oito?", true},
		{"st-en-3", "What is nine plus six?", true},
	}

	var lastSmallTalkID, lastSmallTalkText string
	for _, sp := range smallTalkPrompts {
		uttID := fmt.Sprintf("gv3-%s", sp.id)
		obs, err := runSingleUtteranceTurn(ctx, client, uttID, sp.text, turnTimeout, settleGrace, ct)
		if err != nil {
			return res, allTTFA, brainAdmittedMs, err
		}
		lastSmallTalkID = uttID
		lastSmallTalkText = sp.text
		if !sp.warm {
			continue
		}
		res.SmallTalkTurns++

		// Fail closed on missing turn_metrics or any absent counter field!
		if !obs.sawTurnMetrics || len(obs.missingMetricFields) > 0 ||
			obs.lastBrainCalls == nil || obs.lastWorkspaceTools == nil || obs.lastSummaryCount == nil {
			res.Failures = append(res.Failures, fmt.Sprintf("small_talk_%s:missing_turn_metrics", sp.id))
		} else {
			if *obs.lastBrainCalls > 0 {
				res.SmallTalkBrainCalls += int(*obs.lastBrainCalls)
				res.Failures = append(res.Failures, fmt.Sprintf("small_talk_%s:brain_calls=%d", sp.id, *obs.lastBrainCalls))
			}
			if *obs.lastWorkspaceTools > 0 {
				res.SmallTalkWorkspaceTools += int(*obs.lastWorkspaceTools)
				res.Failures = append(res.Failures, fmt.Sprintf("small_talk_%s:workspace_tools=%d", sp.id, *obs.lastWorkspaceTools))
			}
			if *obs.lastSummaryCount > 0 {
				res.Failures = append(res.Failures, fmt.Sprintf("small_talk_%s:unexpected_summary_count=%d", sp.id, *obs.lastSummaryCount))
			}
		}
		// Reject any Brain/tool/ack/orphan-summary events during small-talk even if counters claimed 0.
		if obs.brainStarted || obs.brainEventCount > 0 || obs.brainToolEvents > 0 || obs.sawMouthAck ||
			obs.staleOrMismatchedSummaries > 0 || obs.mismatchedBrainEvents > 0 {
			res.SmallTalkBrainCalls++
			res.Failures = append(res.Failures, fmt.Sprintf("small_talk_%s:unexpected_brain_or_tool_event", sp.id))
		}
		if obs.silentReply || len(obs.dispatches) == 0 || obs.replyAudioFrames == 0 {
			res.Failures = append(res.Failures, fmt.Sprintf("small_talk_%s:missing_spoken_audio", sp.id))
		}
		if obs.numericTTFACount != 1 || !obs.ttfaOnFirstCue || !obs.firstAudioMatchedTTFACue || obs.nonFirstCueTTFA > 0 || len(obs.mouthTTFAMs) != 1 || obs.mouthTTFAMs[0] <= 0 {
			res.Failures = append(res.Failures, fmt.Sprintf("small_talk_%s:invalid_mouth_ttfa_count=%d", sp.id, obs.numericTTFACount))
		} else {
			warmSmallTalkTTFA = append(warmSmallTalkTTFA, obs.mouthTTFAMs[0])
			allTTFA = append(allTTFA, obs.mouthTTFAMs[0])
		}
	}

	stHist := ComputeHistogram(warmSmallTalkTTFA)
	res.SmallTalkWarmP95TTFAMs = stHist.P95Ms
	if stHist.Count != res.SmallTalkTurns || stHist.Count == 0 || stHist.P95Ms <= 0 || stHist.P95Ms > MaxMouthTTFAMs {
		res.Failures = append(res.Failures, fmt.Sprintf("small_talk_warm_p95_ttfa_invalid:%.1fms", stHist.P95Ms))
	}
	fmt.Fprintf(log, "[G-V3 small-talk] turns=%d brain_calls=%d tools=%d warm_p95_ttfa=%.1fms\n",
		res.SmallTalkTurns, res.SmallTalkBrainCalls, res.SmallTalkWorkspaceTools, res.SmallTalkWarmP95TTFAMs)

	// Part B: Deep tool/research turns (PT-BR & EN).
	deepPrompts := []struct {
		id   string
		text string
	}{
		{"deep-en-1", "Inspect the repository directory and files right now using your workspace tools, then summarize what project this is."},
		{"deep-pt-1", "Verifique os arquivos do repositório agora usando suas ferramentas de workspace e me diga em uma frase o que encontrou."},
	}

	for _, dp := range deepPrompts {
		obs, err := runSingleUtteranceTurn(ctx, client, fmt.Sprintf("gv3-%s", dp.id), dp.text, turnTimeout*2, settleGrace, ct)
		if err != nil {
			return res, allTTFA, brainAdmittedMs, err
		}
		res.DeepToolTurns++

		// 1. Concurrent Brain admission with valid non-empty job_id and timely brain_admitted_ms.
		admittedOK := obs.brainStarted &&
			obs.brainJobID != "" &&
			obs.lastBrainCalls != nil && *obs.lastBrainCalls >= 1 &&
			len(obs.brainAdmittedMs) > 0 &&
			obs.brainAdmittedMs[0] > 0 &&
			obs.brainAdmittedMs[0] <= MaxBrainAdmittedMs
		if admittedOK {
			res.DeepToolBrainAdmittedCount++
			brainAdmittedMs = append(brainAdmittedMs, obs.brainAdmittedMs...)
		} else {
			res.Failures = append(res.Failures, fmt.Sprintf("deep_%s:brain_admission_failed", dp.id))
		}

		// 2. Timely ack PCM (<=1500ms) with strictly ONE numeric first-PCM mouth_ttfa_ms on cue 1!
		if obs.sawMouthAck && obs.ackJobID == obs.brainJobID && obs.numericTTFACount == 1 && obs.ttfaOnFirstCue && obs.firstAudioMatchedTTFACue && obs.nonFirstCueTTFA == 0 && obs.ackTTFAMs != nil && *obs.ackTTFAMs > 0 && obs.ackAudioFrames > 0 && obs.ackCompletedCues > 0 && textCoverageComplete(obs.ackText, obs.ackDispatched) {
			ackTTFA := *obs.ackTTFAMs
			allTTFA = append(allTTFA, ackTTFA)
			if ackTTFA > res.DeepToolAckMaxTTFAMs {
				res.DeepToolAckMaxTTFAMs = ackTTFA
			}
			if ackTTFA > MaxMouthTTFAMs {
				res.Failures = append(res.Failures, fmt.Sprintf("deep_%s:ack_ttfa_exceeded:%.1fms", dp.id, ackTTFA))
			}
		} else {
			res.Failures = append(res.Failures, fmt.Sprintf("deep_%s:invalid_ack_ttfa_or_duplicate_numeric_ttfa:count=%d", dp.id, obs.numericTTFACount))
		}

		// 3. Matching workspace tool execution (must succeed with zero errors!) & matching job completion.
		if obs.brainToolEvents < 1 || obs.brainToolSucceeded < 1 || obs.brainToolFailed > 0 || obs.lastWorkspaceTools == nil || *obs.lastWorkspaceTools < 1 {
			res.Failures = append(res.Failures, fmt.Sprintf("deep_%s:workspace_tool_execution_invalid:run=%d:done=%d:err=%d", dp.id, obs.brainToolEvents, obs.brainToolSucceeded, obs.brainToolFailed))
		}
		if !obs.brainDone || obs.brainDoneJobID != obs.brainJobID || obs.brainStatus != "completed" {
			res.Failures = append(res.Failures, fmt.Sprintf("deep_%s:brain_job_not_completed:status=%s", dp.id, sanitizeErrorCode(obs.brainStatus)))
		}
		if obs.mismatchedBrainEvents > 0 {
			res.Failures = append(res.Failures, fmt.Sprintf("deep_%s:mismatched_brain_job_events=%d", dp.id, obs.mismatchedBrainEvents))
		}
		if len(obs.missingMetricFields) > 0 {
			res.Failures = append(res.Failures, fmt.Sprintf("deep_%s:missing_turn_metrics_fields", dp.id))
		}

		// 4. Exactly 1 non-empty, matching, assembled spoken summary for the exact job_id.
		summaryExactOne := obs.summaryEvents == 1 &&
			obs.summaryJobID == obs.brainJobID &&
			obs.summaryMetricsSeen &&
			obs.summaryMetricCount != nil && *obs.summaryMetricCount == 1 &&
			obs.summaryCompletedCues >= 1 &&
			obs.summaryAudioFrames > 0 &&
			strings.TrimSpace(obs.summaryText) != "" &&
			textCoverageComplete(obs.summaryText, obs.summaryDispatched) &&
			obs.staleOrMismatchedSummaries == 0
		if summaryExactOne {
			res.DeepToolSummariesExactOne++
		} else {
			res.DeepToolLostOrDupOrStaleSummaries++
			res.Failures = append(res.Failures, fmt.Sprintf("deep_%s:summary_integrity_failed:events=%d:stale=%d:cues=%d",
				dp.id, obs.summaryEvents, obs.staleOrMismatchedSummaries, obs.summaryCompletedCues))
		}
	}

	// Part C1: Verify delayed duplicate utterance_id rejection.
	if err := verifyDuplicateUtteranceRejected(ctx, client, lastSmallTalkID, lastSmallTalkText, settleGrace, ct); err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("duplicate_utterance_check_failed:%s", SanitizeReceiptText(err.Error())))
	} else {
		res.DuplicateUtteranceRejected = true
	}

	// Part C2: Verify supersession (newer user turn supersedes in-flight Brain job; stale summary rejected).
	staleSuperseded, err := verifyBrainSupersession(ctx, client, turnTimeout, settleGrace, ct)
	if err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("supersession_check_failed:%s", SanitizeReceiptText(err.Error())))
	} else if staleSuperseded {
		res.DeepToolLostOrDupOrStaleSummaries++
		res.Failures = append(res.Failures, "supersession_emitted_stale_summary")
	} else {
		res.SupersessionVerified = true
	}

	res.Passed = res.SmallTalkTurns > 0 &&
		res.SmallTalkBrainCalls == 0 &&
		res.SmallTalkWorkspaceTools == 0 &&
		res.SmallTalkWarmP95TTFAMs > 0 &&
		res.SmallTalkWarmP95TTFAMs <= MaxMouthTTFAMs &&
		res.DeepToolTurns > 0 &&
		res.DeepToolBrainAdmittedCount == res.DeepToolTurns &&
		res.DeepToolAckMaxTTFAMs > 0 &&
		res.DeepToolAckMaxTTFAMs <= MaxMouthTTFAMs &&
		res.DeepToolSummariesExactOne == res.DeepToolTurns &&
		res.DeepToolLostOrDupOrStaleSummaries == 0 &&
		res.DuplicateUtteranceRejected &&
		res.SupersessionVerified &&
		len(res.Failures) == 0
	return res, allTTFA, brainAdmittedMs, nil
}

func verifyDuplicateUtteranceRejected(
	ctx context.Context,
	client *StudioClient,
	dupUttID string,
	dupText string,
	settleGrace time.Duration,
	ct *continuityTracker,
) error {
	if dupUttID == "" {
		return fmt.Errorf("no_previous_utterance_id")
	}
	baseEpoch := client.Epoch()
	if err := client.SendUtterance(dupUttID, dupText); err != nil {
		return fmt.Errorf("send_duplicate_failed")
	}
	w := settleGrace
	if w < 50*time.Millisecond {
		w = 50 * time.Millisecond
	}
	waitCtx, cancel := context.WithTimeout(ctx, w)
	defer cancel()
	for {
		ev, err := client.ReadEvent(waitCtx)
		if err != nil {
			if isGraceTimeout(waitCtx, ctx, err) {
				return nil
			}
			return fmt.Errorf("dup_read_error:%s", classifyReadErr(err))
		}
		ct.recordEvent(ev)
		if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep > baseEpoch {
			return fmt.Errorf("duplicate_utterance_advanced_epoch:%s", sanitizeErrorCode(ev.Type))
		}
		switch ev.Type {
		case "output_audio.cleared", "voice.mouth.silence", "voice.mouth.reply", "voice.mouth.ack",
			"voice.tap.tts_dispatch", "voice.tap.turn_metrics", "turn.start", "turn.done", "brain.started":
			return fmt.Errorf("duplicate_utterance_accepted:%s", sanitizeErrorCode(ev.Type))
		}
	}
}

func verifyBrainSupersession(
	ctx context.Context,
	client *StudioClient,
	timeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
) (staleSummaryEmitted bool, err error) {
	prevEpoch := client.Epoch()
	if err := client.SendUtterance("gv3-supersede-old", "Inspect every file in the workspace and prepare a deep architecture audit."); err != nil {
		return false, fmt.Errorf("send_supersede_old_failed")
	}
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var oldJobID string
	for oldJobID == "" {
		ev, rErr := client.ReadEvent(tCtx)
		if rErr != nil {
			return false, fmt.Errorf("wait_supersede_brain_started:%s", classifyReadErr(rErr))
		}
		if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep < prevEpoch+1 {
			return false, fmt.Errorf("stale_epoch_in_supersession")
		}
		ct.recordEvent(ev)
		if ev.Type == "error" {
			return false, fmt.Errorf("supersession_server_error:%s", sanitizeErrorCode(ev.StringField("code")))
		}
		if ev.Type == "brain.started" {
			oldJobID = strings.TrimSpace(ev.StringField("job_id"))
			if oldJobID == "" {
				return false, fmt.Errorf("supersession_empty_job_id")
			}
		}
	}

	// Immediately supersede with a newer user small-talk turn BEFORE oldJobID completes!
	newerEpochBase := client.Epoch()
	ct.markCancelled(newerEpochBase, 0)
	if err := client.SendUtterance("gv3-supersede-new", "Never mind that, what is two plus two?"); err != nil {
		return false, fmt.Errorf("send_supersede_new_failed")
	}
	expectedNewEpoch := newerEpochBase + 1

	var (
		sawNewReply     bool
		newReplyText    string
		sawNewMetrics   bool
		sawNewCueDone   bool
		sawOldBrainDone bool
		newCues         = newOrderedCueTracker()
		lastDoneAt      time.Time
	)

	finishSupersession := func() (bool, error) {
		if newCues.orderViolation || !textCoverageComplete(newReplyText, newCues.completedText("reply")) {
			return staleSummaryEmitted, fmt.Errorf("supersession_reply_text_mismatch")
		}
		return staleSummaryEmitted, nil
	}

	for {
		readCtx := tCtx
		var readCancel context.CancelFunc
		ready := sawNewReply && sawNewMetrics && sawNewCueDone && newCues.openCount() == 0 && sawOldBrainDone
		if ready {
			grace := settleGrace
			if !textCoverageComplete(newReplyText, newCues.completedText("reply")) {
				if mg := settleGrace * 8; mg > grace {
					grace = mg
				}
			}
			if !lastDoneAt.IsZero() {
				if rem := grace - time.Since(lastDoneAt); rem <= 0 {
					return finishSupersession()
				} else {
					grace = rem
				}
			}
			readCtx, readCancel = context.WithTimeout(tCtx, grace)
		}

		ev, rErr := client.ReadEvent(readCtx)
		if readCancel != nil {
			readCancel()
		}
		if rErr != nil {
			if ready && isGraceTimeout(readCtx, tCtx, rErr) {
				return finishSupersession()
			}
			return staleSummaryEmitted, fmt.Errorf("supersession_read_error:%s", classifyReadErr(rErr))
		}

		// During supersession, in-flight ack from the old epoch may emit tts_complete(truncated=true)
		// right as output_audio.cleared advances epoch; pass to continuityTracker for per-cue tracking.
		ct.recordEvent(ev)

		switch ev.Type {
		case "error":
			code := sanitizeErrorCode(ev.StringField("code"))
			if code == "tts_failed" || code == "mouth_failed" {
				return staleSummaryEmitted, fmt.Errorf("supersession_error:%s", code)
			}
		case "brain.done":
			if strings.TrimSpace(ev.StringField("job_id")) == oldJobID {
				sawOldBrainDone = true
				lastDoneAt = time.Now()
			}
		case "voice.brain.summary":
			staleSummaryEmitted = true

		case "voice.mouth.reply":
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			if evJobID == oldJobID {
				// Stale summary for superseded job MUST NOT be spoken!
				staleSummaryEmitted = true
			} else if ep, ok := ev.Uint64Field("epoch"); ok && ep >= expectedNewEpoch && evJobID == "" {
				sawNewReply = true
				newReplyText = ev.StringField("text")
			}
		case "voice.tap.turn_metrics":
			if ep, ok := ev.Uint64Field("epoch"); ok && ep >= expectedNewEpoch && strings.TrimSpace(ev.StringField("job_id")) == "" {
				sawNewMetrics = true
			}
		case "voice.tap.tts_dispatch":
			if ep, ok := ev.Uint64Field("epoch"); ok && ep >= expectedNewEpoch {
				tid, _ := ev.Uint64Field("turn_id")
				newCues.dispatch(turnKey{epoch: ep, turnID: tid}, "reply", ev.StringField("spoken_text"))
			}
		case "output_audio.delta":
			if ep, ok := ev.Uint64Field("epoch"); ok && ep >= expectedNewEpoch {
				tid, _ := ev.Uint64Field("turn_id")
				newCues.markAudio(turnKey{epoch: ep, turnID: tid})
			}
		case "voice.tap.tts_complete":
			if ep, ok := ev.Uint64Field("epoch"); ok && ep >= expectedNewEpoch {
				tid, _ := ev.Uint64Field("turn_id")
				k := turnKey{epoch: ep, turnID: tid}
				trunc, okTr := ev.BoolField("tts_truncated")
				newCues.markComplete(k, !okTr || trunc)
				if okTr && trunc {
					lastDoneAt = time.Now()
				}
			}
		case "turn.done":
			if ep, ok := ev.Uint64Field("epoch"); ok && ep >= expectedNewEpoch {
				tid, _ := ev.Uint64Field("turn_id")
				if _, ok := newCues.markTurnDone(turnKey{epoch: ep, turnID: tid}); ok {
					sawNewCueDone = true
				}
				lastDoneAt = time.Now()
			}
		}
	}
}

func runGV4MuteCycles(
	ctx context.Context,
	client *StudioClient,
	cfg RunnerConfig,
	ct *continuityTracker,
	log io.Writer,
) error {
	var lastSentTs int64
	var lastTapTs int64
	nextMonotonicTs := func() int64 {
		now := time.Now().UnixMilli()
		if now <= lastSentTs {
			now = lastSentTs + 1
		}
		lastSentTs = now
		return now
	}

	for i := 0; i < cfg.MuteToggleCycles; i++ {
		ct.muteCycles++
		// Exercise R5's full mute cancellation/reset sequence (liveVoice.ts:720-742):
		// mute(true) -> response.cancel(reset_input=true, cancel_brain=false) + voice.mute_state(true)
		// mute(false) -> input_audio.resync + voice.mute_state(false).
		prevEp := client.Epoch()
		ct.markCancelled(prevEp, 0)
		if err := client.SendMuteCancel(); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute_cycle_%d_cancel_failed", i+1)
		}
		tsMute := nextMonotonicTs()
		if err := client.SendMuteState(true, tsMute); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute_cycle_%d_send_true_failed", i+1)
		}
		gotTs, err := waitForMuteTap(ctx, client, true, tsMute, lastTapTs, prevEp, true, 5*time.Second, ct)
		if err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute_cycle_%d_true_tap:%s", i+1, SanitizeReceiptText(err.Error()))
		}
		lastTapTs = gotTs

		if err := client.SendResync(); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute_cycle_%d_resync_failed", i+1)
		}

		tsUnmute := nextMonotonicTs()
		if err := client.SendMuteState(false, tsUnmute); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute_cycle_%d_send_false_failed", i+1)
		}
		gotTs, err = waitForMuteTap(ctx, client, false, tsUnmute, lastTapTs, 0, false, 5*time.Second, ct)
		if err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute_cycle_%d_false_tap:%s", i+1, SanitizeReceiptText(err.Error()))
		}
		lastTapTs = gotTs
	}

	// Real post-unmute mic -> VAD word-boundary continuity -> candidate_id -> spoken audio recovery!
	// Uses a 2-word speech probe with a 130 ms inter-word pause to verify both post-mute mic recovery
	// AND word-boundary VAD continuity (no mid-word fragmentation, no silent text-only fallback).
	probePCM := SynthesizeWordBoundaryProbePCM(4242, "pt-BR", SampleRateHz)
	if err := runPositiveMicCandidateFlow(ctx, client, probePCM, cfg.HopInterval, cfg.TurnTimeout, cfg.TurnSettleGrace, ct, true); err != nil {
		ct.muteDeadlocks++
		return fmt.Errorf("post_mute_mic_recovery_failed:%s", SanitizeReceiptText(err.Error()))
	}
	ct.postMuteMicRecoveryVerified = true
	ct.wordBoundaryVADVerified = true

	// Multi-pause enumeration & incomplete-clause probe (20:02 BRT mid-list premature endpointing guard).
	if err := runMultiPauseEnumerationProbe(ctx, client, cfg, ct, log); err != nil {
		return fmt.Errorf("multi_pause_enumeration_failed:%s", SanitizeReceiptText(err.Error()))
	}

	fmt.Fprintf(log, "[G-V4] mute_cycles=%d deadlocks=%d rate_mismatches=%d trunc_done=%d midword_clips=%d mid_list_interrupts=%d frames=%d\n",
		ct.muteCycles, ct.muteDeadlocks, ct.sampleRateMismatches, ct.truncatedMarkedCompleted, ct.midWordClips, ct.midListPrematureInterruptions, ct.totalFrames)
	return nil
}

var gv4EnumerationSpeakClauses = []string{
	"Eu tenho",
	"quarenta e três anos e",
	"minha esposa tem trinta e cinco",
	"e dois filhos em Recife, pode confirmar as idades da minha família e a cidade?",
}

var gv4EnumerationTextClauses = []string{
	"Eu tenho...",
	"quarenta e três anos e",
	"minha esposa tem trinta e cinco...",
	"e dois filhos em Recife, pode confirmar as idades da minha família e a cidade?",
}

type enumSegmentSpan struct {
	startHop    int
	endHop      int // exclusive
	voicedHops  int
	startSample uint64
	endSample   uint64
}

// analyzeEnumerationClipSegments verifies that a single prerecorded multi-pause WAV clip actually
// contains 4 distinct voiced segments (each >= 4 voiced hops) separated by 3 measured silence gaps
// >= minGapMs (rejecting continuous WAVs with no pauses).
func analyzeEnumerationClipSegments(pcm []int16, hopSamples int, voicedMinRMS float64, minGapMs int) ([]enumSegmentSpan, []int, error) {
	if hopSamples <= 0 {
		hopSamples = HopSamples
	}
	nHops := len(pcm) / hopSamples
	if nHops < 16 {
		return nil, nil, fmt.Errorf("enumeration_wav_too_short")
	}
	voiced := make([]bool, nHops)
	firstVoiced, lastVoiced := -1, -1
	for h := 0; h < nHops; h++ {
		if ComputeRMS(pcm[h*hopSamples:(h+1)*hopSamples]) >= voicedMinRMS {
			voiced[h] = true
			if firstVoiced < 0 {
				firstVoiced = h
			}
			lastVoiced = h
		}
	}
	if firstVoiced < 0 {
		return nil, nil, fmt.Errorf("enumeration_wav_unvoiced")
	}

	minGapHops := int(math.Ceil(float64(minGapMs) * float64(SampleRateHz) / float64(1000*hopSamples)))
	var (
		segs      []enumSegmentSpan
		gapsMs    []int
		segStart  = firstVoiced
		segVoiced = 0
		silentRun = 0
	)
	for h := firstVoiced; h <= lastVoiced; h++ {
		if voiced[h] {
			if silentRun >= minGapHops {
				segEnd := h - silentRun
				segs = append(segs, enumSegmentSpan{
					startHop:    segStart,
					endHop:      segEnd,
					voicedHops:  segVoiced,
					startSample: uint64(segStart * hopSamples),
					endSample:   uint64(segEnd * hopSamples),
				})
				gapMs := (silentRun * hopSamples * 1000) / SampleRateHz
				gapsMs = append(gapsMs, gapMs)
				segStart = h
				segVoiced = 0
			}
			silentRun = 0
			segVoiced++
		} else {
			silentRun++
		}
	}
	segs = append(segs, enumSegmentSpan{
		startHop:    segStart,
		endHop:      lastVoiced + 1,
		voicedHops:  segVoiced,
		startSample: uint64(segStart * hopSamples),
		endSample:   uint64((lastVoiced + 1) * hopSamples),
	})

	if len(segs) != 4 || len(gapsMs) != 3 {
		return nil, nil, fmt.Errorf("enumeration_wav_invalid_segments:segs=%d:gaps=%d", len(segs), len(gapsMs))
	}
	for i, s := range segs {
		if s.voicedHops < 4 {
			return nil, nil, fmt.Errorf("enumeration_wav_segment_%d_unvoiced", i+1)
		}
	}
	for i, g := range gapsMs {
		if g < minGapMs {
			return nil, nil, fmt.Errorf("enumeration_wav_gap_%d_too_short:%dms", i+1, g)
		}
	}
	return segs, gapsMs, nil
}

func countVoicedHops(pcm []int16, hopSamples int, minRMS float64) int {
	nHops := len(pcm) / hopSamples
	n := 0
	for h := 0; h < nHops; h++ {
		if ComputeRMS(pcm[h*hopSamples:(h+1)*hopSamples]) >= minRMS {
			n++
		}
	}
	return n
}

func loadEnumerationSegments(
	ctx context.Context,
	client *StudioClient,
	cfg RunnerConfig,
	ct *continuityTracker,
) ([][]int16, error) {
	if clipArg := strings.TrimSpace(cfg.EnumerationClip); clipArg != "" {
		var paths []string
		if info, err := os.Stat(clipArg); err == nil && info.IsDir() {
			entries, rErr := os.ReadDir(clipArg)
			if rErr != nil {
				return nil, fmt.Errorf("read_enumeration_dir_failed")
			}
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".wav") {
					paths = append(paths, filepath.Join(clipArg, e.Name()))
				}
			}
			sort.Strings(paths)
		} else {
			for _, part := range strings.Split(clipArg, ",") {
				if p := strings.TrimSpace(part); p != "" {
					paths = append(paths, p)
				}
			}
		}
		if len(paths) == 0 {
			return nil, fmt.Errorf("empty_enumeration_clip_paths")
		}
		if len(paths) != 1 && len(paths) != 4 {
			return nil, fmt.Errorf("enumeration_clip_requires_1_or_4_wavs:got=%d", len(paths))
		}
		segs := make([][]int16, 0, len(paths))
		for _, p := range paths {
			pcm, err := LoadMonoWAV24k(p)
			if err != nil {
				return nil, fmt.Errorf("load_enumeration_wav_failed")
			}
			if len(paths) == 1 {
				if _, _, aErr := analyzeEnumerationClipSegments(pcm, HopSamples, 150.0, 600); aErr != nil {
					return nil, aErr
				}
			} else {
				if trimmed := TrimSilenceEdges(pcm, HopSamples, 150.0); len(trimmed) >= HopSamples*4 {
					pcm = trimmed
				}
				if len(pcm) < HopSamples*4 || countVoicedHops(pcm, HopSamples, 150.0) < 4 {
					return nil, fmt.Errorf("enumeration_wav_too_short")
				}
			}
			segs = append(segs, pcm)
		}
		return segs, nil
	}

	// Default: synthesize all 4 distinct PT-BR enumeration clauses via live TTS (trimmed so
	// inter-clause silence gaps are exact). NEVER silently fall back to synthetic waveforms!
	segs := make([][]int16, 0, len(gv4EnumerationSpeakClauses))
	for i, clause := range gv4EnumerationSpeakClauses {
		pcm, err := captureLiveTTSPlayback(ctx, client, clause, cfg.TurnTimeout, ct)
		if err != nil {
			return nil, fmt.Errorf("enumeration_tts_clause_%d_failed:%s", i+1, SanitizeReceiptText(err.Error()))
		}
		trimmed := TrimSilenceEdges(pcm, HopSamples, 150.0)
		if len(trimmed) < HopSamples*4 || countVoicedHops(trimmed, HopSamples, 150.0) < 4 {
			return nil, fmt.Errorf("enumeration_tts_clause_%d_unvoiced", i+1)
		}
		segs = append(segs, trimmed)
	}
	return segs, nil
}

func validateEnumerationCandidateEvent(
	ev *WireEvent,
	expectedEpoch uint64,
	maxOffset uint64,
	voicedMask []bool,
	segSpans []enumSegmentSpan,
) (string, string, uint64, error) {
	ep, okEp := ev.Uint64Field("epoch")
	if !okEp || ep != expectedEpoch {
		return "", "", 0, fmt.Errorf("enumeration_mismatched_transcript_epoch")
	}
	sStart, okS := ev.Uint64Field("s_start")
	sEnd, okE := ev.Uint64Field("s_end")
	cid := strings.TrimSpace(ev.StringField("candidate_id"))
	txt := strings.TrimSpace(ev.StringField("text"))
	if cid == "" || txt == "" || !okS || !okE || sEnd <= sStart || sEnd > maxOffset || len(segSpans) != 4 {
		return "", "", 0, fmt.Errorf("enumeration_invalid_transcript_candidate")
	}
	// Strictly require the single candidate to span from the FIRST voiced segment through the LAST
	// (fourth) voiced segment, covering >= 75% of the voiced samples in EVERY segment.
	if sStart >= segSpans[0].endSample || sEnd <= segSpans[3].startSample {
		return "", "", 0, fmt.Errorf("enumeration_candidate_incomplete_span")
	}
	for si, sp := range segSpans {
		var segTotal, segCovered uint64
		for h := sp.startHop; h < sp.endHop && h < len(voicedMask); h++ {
			if !voicedMask[h] {
				continue
			}
			hStart, hEnd := uint64(h*HopSamples), uint64((h+1)*HopSamples)
			segTotal += hEnd - hStart
			if lo, hi := max(sStart, hStart), min(sEnd, hEnd); hi > lo {
				segCovered += hi - lo
			}
		}
		if segTotal == 0 || segCovered*4 < segTotal*3 {
			return "", "", 0, fmt.Errorf("enumeration_candidate_missing_segment_%d", si+1)
		}
	}
	return cid, txt, ep, nil
}

const (
	familyWordL = `(?:^|[^\p{L}\p{N}])`
	familyWordR = `(?:$|[^\p{L}\p{N}])`
)

var (
	reFamilyWeatherNoise = regexp.MustCompile(familyWordL + `(?:temperatura|graus?|celsius|previs[aã]o\s+do\s+tempo|clima)` + familyWordR)
	reFamilyAge43        = regexp.MustCompile(familyWordL + `(43|quarenta\s+e\s+tr[eê]s)` + familyWordR)
	reFamilyAge35        = regexp.MustCompile(familyWordL + `(35|trinta\s+e\s+cinco)` + familyWordR)
	reFamilyRole         = regexp.MustCompile(familyWordL + `(?:(esposa|c[oô]njuge|companheira|mulher)|(voc[eê]|titular|sua\s+idade|o\s+senhor|a\s+senhora))` + familyWordR)
	reFamilyCoordSep     = regexp.MustCompile(`(?:^|\s)e\s+`)
	reFamilySuffixCut    = regexp.MustCompile(`[,;.!?]|\s+e\s+`)
	reFamilyProDropTem   = regexp.MustCompile(familyWordL + `tem\s+$`)
	reFamilyChildren     = regexp.MustCompile(familyWordL + `(?:filhos?|crian[cç]as?|dependentes?)` + familyWordR)
	reFamilyCityRecife   = regexp.MustCompile(familyWordL + `recife` + familyWordR)
)

func familyAgeRole(low string, start, end int, otherAge *regexp.Regexp) int {
	const (
		maxGap          = 36
		maxEllipTailGap = 12
	)
	roleMatch := func(m []int) int {
		if m[2] >= 0 {
			return -1
		}
		return 1
	}
	punctIdx := strings.LastIndexAny(low[:start], ",;.!?")
	clausePre := low[punctIdx+1 : start]
	prefix := clausePre
	if m := otherAge.FindAllStringSubmatchIndex(prefix, -1); len(m) > 0 {
		prefix = prefix[m[len(m)-1][3]:]
		if c := reFamilyCoordSep.FindStringIndex(prefix); c != nil {
			prefix = prefix[c[1]:]
		}
	}
	suffix := low[end:]
	if i := reFamilySuffixCut.FindStringIndex(suffix); i != nil {
		suffix = suffix[:i[0]]
	}
	if m := otherAge.FindStringSubmatchIndex(suffix); m != nil {
		suffix = suffix[:m[2]]
	}
	suffixRole := 0
	if m := reFamilyRole.FindStringSubmatchIndex(suffix); m != nil && max(m[2], m[4]) <= maxGap {
		suffixRole = roleMatch(m)
	}
	if m := reFamilyCoordSep.FindAllStringIndex(prefix, -1); len(m) > 0 {
		after := prefix[m[len(m)-1][1]:]
		if reFamilyRole.MatchString(after) || suffixRole != 0 {
			prefix = after
		}
	}
	if m := reFamilyRole.FindAllStringSubmatchIndex(prefix, -1); len(m) > 0 && len(prefix)-max(m[len(m)-1][3], m[len(m)-1][5]) <= maxGap {
		return roleMatch(m[len(m)-1])
	}
	if suffixRole != 0 {
		return suffixRole
	}
	if punctIdx >= 0 && low[punctIdx] == ',' && strings.TrimSpace(clausePre) == "" {
		ellip := low[:punctIdx]
		if prev := strings.LastIndexAny(ellip, ",;.!?"); prev >= 0 {
			ellip = ellip[prev+1:]
		}
		hasOther := false
		if m := otherAge.FindAllStringSubmatchIndex(ellip, -1); len(m) > 0 {
			hasOther = true
			ellip = ellip[m[len(m)-1][3]:]
		}
		if m := reFamilyCoordSep.FindAllStringIndex(ellip, -1); len(m) > 0 {
			hasOther = false
			ellip = ellip[m[len(m)-1][1]:]
		}
		if !hasOther {
			if m := reFamilyRole.FindAllStringSubmatchIndex(ellip, -1); len(m) > 0 && len(ellip)-max(m[len(m)-1][3], m[len(m)-1][5]) <= maxEllipTailGap {
				return roleMatch(m[len(m)-1])
			}
		}
	}
	if m := reFamilyRole.FindAllStringSubmatchIndex(clausePre, -1); (len(m) == 0 || m[len(m)-1][2] < 0) && reFamilyProDropTem.MatchString(prefix) {
		return 1
	}
	return 0
}

func familyContextGroups(reply string) int {
	low := strings.ToLower(strings.TrimSpace(reply))
	if low == "" || reFamilyWeatherNoise.MatchString(low) {
		return 0
	}
	bound := func(ageRe, otherRe *regexp.Regexp, want int) int {
		ok := 0
		for _, m := range ageRe.FindAllStringSubmatchIndex(low, -1) {
			if r := familyAgeRole(low, m[2], m[3], otherRe); r == want {
				ok = 1
			} else if r != 0 {
				return 0
			}
		}
		return ok
	}
	groups := bound(reFamilyAge43, reFamilyAge35, 1) + bound(reFamilyAge35, reFamilyAge43, -1)
	if reFamilyChildren.MatchString(low) && reFamilyCityRecife.MatchString(low) {
		groups++
	}
	return groups
}

func validateEnumerationReply(obs *turnObservation, minFamilyGroups int) error {
	if obs == nil || obs.silentReply || len(obs.dispatches) == 0 {
		return fmt.Errorf("missing_spoken_reply")
	}
	if obs.brainStarted || obs.sawMouthAck || obs.brainEventCount > 0 || obs.summaryEvents > 0 ||
		obs.staleOrMismatchedSummaries > 0 || obs.mismatchedBrainEvents > 0 ||
		obs.sawAckDispatch || obs.sawSummaryDispatch || obs.ackAudioFrames > 0 || obs.summaryAudioFrames > 0 {
		return fmt.Errorf("unexpected_delegation_in_enumeration_reply")
	}
	if obs.replyEvents != 1 || obs.duplicatePhaseEvents > 0 || obs.cueOrderViolations > 0 {
		return fmt.Errorf("duplicate_or_misordered_enumeration_reply:replies=%d:dup=%d", obs.replyEvents, obs.duplicatePhaseEvents)
	}
	if !obs.sawMouthReply || !obs.sawReplyDispatch || obs.replyCompletedCues == 0 || obs.replyAudioFrames == 0 ||
		!textCoverageComplete(obs.replyText, obs.replyDispatched) {
		return fmt.Errorf("incomplete_enumeration_spoken_reply")
	}
	if minFamilyGroups > 0 && familyContextGroups(obs.replyText) < minFamilyGroups {
		return fmt.Errorf("enumeration_reply_missing_family_context:groups=%d:want=%d", familyContextGroups(obs.replyText), minFamilyGroups)
	}
	return nil
}

// runMultiPauseEnumerationProbe verifies that the live server does NOT prematurely endpoint or
// interrupt during natural 650-850 ms mid-list thinking pauses (4-person family age enumeration)
// nor reply prematurely to incomplete spoken clauses, requires R9/R11 epoch advances and
// incomplete_clause_hold events for all 3 incomplete clauses, and emits strictly ONE completed
// non-delegated spoken response reflecting the family enumeration context ONLY after completion.
func runMultiPauseEnumerationProbe(
	ctx context.Context,
	client *StudioClient,
	cfg RunnerConfig,
	ct *continuityTracker,
	log io.Writer,
) error {
	_ = client.SetInstructions("You are Alex, a warm, concise PT-BR voice assistant. In one brief spoken sentence without delegating, confirm all details of the caller's family: their age, their spouse's age, their children, and Recife.", nil)

	segs, err := loadEnumerationSegments(ctx, client, cfg, ct)
	if err != nil {
		return err
	}

	// Build hop-aligned audio sequence with exact 750ms, 800ms, 750ms mid-list silence pauses
	// and record the exact bounds of all 4 voiced segments.
	pauseMsList := []int{750, 800, 750}
	var (
		streamPCM  []int16
		voicedMask []bool
		segSpans   []enumSegmentSpan
		voicedHops int
	)
	if len(segs) == 1 {
		aligned := (len(segs[0]) / HopSamples) * HopSamples
		streamPCM = segs[0][:aligned]
	} else {
		if len(segs) != 4 {
			return fmt.Errorf("enumeration_requires_4_segments:got=%d", len(segs))
		}
		for idx, seg := range segs {
			aligned := (len(seg) / HopSamples) * HopSamples
			if aligned < HopSamples*4 || countVoicedHops(seg[:aligned], HopSamples, 150.0) < 4 {
				return fmt.Errorf("enumeration_segment_%d_too_short", idx+1)
			}
			streamPCM = append(streamPCM, seg[:aligned]...)
			if idx < len(segs)-1 {
				gapMs := pauseMsList[idx%len(pauseMsList)]
				gapHops := (gapMs * SampleRateHz) / (1000 * HopSamples) // 45, 48, 45 hops (750, 800, 750 ms)
				streamPCM = append(streamPCM, make([]int16, gapHops*HopSamples)...)
			}
		}
	}
	// Reanalyze the assembled stream using the exact single-WAV 4-voiced-segment + 3-gap rule
	// so 4-WAV inputs with internal >=600ms pauses (yielding 5+ segments) are strictly rejected.
	spans, _, aErr := analyzeEnumerationClipSegments(streamPCM, HopSamples, 150.0, 600)
	if aErr != nil {
		return aErr
	}
	segSpans = spans
	nHops := len(streamPCM) / HopSamples
	voicedMask = make([]bool, nHops)
	for h := 0; h < nHops; h++ {
		if ComputeRMS(streamPCM[h*HopSamples:(h+1)*HopSamples]) >= 150.0 {
			voicedMask[h] = true
			voicedHops++
		}
	}
	if voicedHops < 16 || len(segSpans) != 4 {
		return fmt.Errorf("enumeration_probe_unvoiced")
	}

	// Part 1: Stream full multi-pause enumeration audio over input_audio.append.
	if err := client.SendResync(); err != nil {
		return fmt.Errorf("enumeration_resync_failed")
	}
	expectedEpoch := client.Epoch()
	ticker := time.NewTicker(cfg.HopInterval)
	defer ticker.Stop()

	var offset uint64
	totalHops := len(streamPCM) / HopSamples
	for h := 0; h < totalHops; h++ {
		<-ticker.C
		if err := client.SendAudioFrame(offset, streamPCM[h*HopSamples:(h+1)*HopSamples], false, false); err != nil {
			return fmt.Errorf("enumeration_send_audio_failed")
		}
		offset += HopSamples
		for {
			ev, rErr, ok := client.TryReadEvent()
			if !ok {
				break
			}
			if rErr != nil {
				return fmt.Errorf("enumeration_read_error:%s", classifyReadErr(rErr))
			}
			ct.recordEvent(ev)
			switch ev.Type {
			case "error":
				if code := sanitizeErrorCode(ev.StringField("code")); code == "asr_failed" || code == "audio_unconfigured" {
					return fmt.Errorf("enumeration_server_error:%s", code)
				}
			case "input_transcript.added", "turn.start", "voice.tap.tts_dispatch", "voice.mouth.reply", "voice.mouth.ack", "voice.brain.summary", "brain.started", "output_audio.delta":
				ct.midListPrematureInterruptions++
				return fmt.Errorf("mid_list_premature_interruption:%s:hop=%d", sanitizeErrorCode(ev.Type), h)
			}
		}
	}

	// Send 84 trailing silent hops (~1400 ms > PR #148 hang_frames=55 / 1100 ms) so server VAD endpoints ONCE at the end.
	// Drain events concurrently to capture the single final candidate and reject unprompted speech or extra fragments.
	var (
		candID    string
		candText  string
		candEpoch uint64
	)
	handlePostAudioEvent := func(ev *WireEvent) error {
		ct.recordEvent(ev)
		switch ev.Type {
		case "error":
			if code := sanitizeErrorCode(ev.StringField("code")); code == "asr_failed" || code == "audio_unconfigured" {
				return fmt.Errorf("enumeration_server_error:%s", code)
			}
		case "turn.start", "voice.tap.tts_dispatch", "voice.mouth.reply", "voice.mouth.ack", "voice.brain.summary", "brain.started", "output_audio.delta":
			ct.midListPrematureInterruptions++
			return fmt.Errorf("enumeration_unprompted_speech:%s", sanitizeErrorCode(ev.Type))
		case "input_transcript.added":
			if candID != "" {
				ct.midListPrematureInterruptions++
				return fmt.Errorf("enumeration_extra_transcript_fragment")
			}
			cid, txt, ep, vErr := validateEnumerationCandidateEvent(ev, expectedEpoch, offset, voicedMask, segSpans)
			if vErr != nil {
				ct.midListPrematureInterruptions++
				return vErr
			}
			candID, candText, candEpoch = cid, txt, ep
		}
		return nil
	}

	zeros := make([]int16, HopSamples)
	for h := 0; h < 84; h++ {
		<-ticker.C
		if err := client.SendAudioFrame(offset, zeros, false, false); err != nil {
			return fmt.Errorf("enumeration_send_silence_failed")
		}
		offset += HopSamples
		for {
			ev, rErr, ok := client.TryReadEvent()
			if !ok {
				break
			}
			if rErr != nil {
				return fmt.Errorf("enumeration_read_error:%s", classifyReadErr(rErr))
			}
			if hErr := handlePostAudioEvent(ev); hErr != nil {
				return hErr
			}
		}
	}

	// Wait for the single post-completion input_transcript.added spanning segments 1..4.
	tCtx, cancel := context.WithTimeout(ctx, cfg.TurnTimeout)
	defer cancel()
	for candID == "" {
		ev, rErr := client.ReadEvent(tCtx)
		if rErr != nil {
			return fmt.Errorf("enumeration_missing_transcript:%s", classifyReadErr(rErr))
		}
		if hErr := handlePostAudioEvent(ev); hErr != nil {
			return hErr
		}
	}

	// Brief settle window after the first candidate to catch and reject extra split fragments.
	fragGrace := cfg.TurnSettleGrace * 2
	if fragGrace < 40*time.Millisecond {
		fragGrace = 40 * time.Millisecond
	}
	fragCtx, fragCancel := context.WithTimeout(tCtx, fragGrace)
	for {
		ev, rErr := client.ReadEvent(fragCtx)
		if rErr != nil {
			if isGraceTimeout(fragCtx, tCtx, rErr) {
				break
			}
			fragCancel()
			return fmt.Errorf("enumeration_frag_settle_read:%s", classifyReadErr(rErr))
		}
		if hErr := handlePostAudioEvent(ev); hErr != nil {
			fragCancel()
			return hErr
		}
	}
	fragCancel()

	// Submit the completed enumeration candidate and require strictly ONE completed, non-delegated spoken response.
	obs, err := runCandidateUtteranceTurn(ctx, client, candID, candText, candEpoch, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
	if err != nil {
		return fmt.Errorf("enumeration_reply_failed:%s", SanitizeReceiptText(err.Error()))
	}
	if obs.transcriptCandidates > 0 {
		ct.midListPrematureInterruptions++
		return fmt.Errorf("enumeration_extra_transcript_fragment_during_reply")
	}
	// Enforce whole-family context validation on BOTH prerecorded and synthesized paths.
	if rErr := validateEnumerationReply(obs, 3); rErr != nil {
		return fmt.Errorf("enumeration_audio_reply:%s", SanitizeReceiptText(rErr.Error()))
	}

	// Part 2: Semantic incomplete-clause hold check across the 4-person family age clauses.
	// Clauses 1..3 are incomplete and MUST each advance epoch (output_audio.cleared) and emit
	// voice.mouth.silence(reason="incomplete_clause_hold") with ZERO speech or delegation.
	holdGrace := cfg.TurnSettleGrace * 2
	if holdGrace < 40*time.Millisecond {
		holdGrace = 40 * time.Millisecond
	}
	if holdGrace > 400*time.Millisecond {
		holdGrace = 400 * time.Millisecond
	}
	holdEventTimeout := min(cfg.TurnTimeout, 5*time.Second)
	for i := 0; i < len(gv4EnumerationTextClauses)-1; i++ {
		uttID := fmt.Sprintf("gv4-enum-clause-%d", i+1)
		prevEp := client.Epoch()
		if err := client.SendUtterance(uttID, gv4EnumerationTextClauses[i]); err != nil {
			return fmt.Errorf("enumeration_send_clause_%d_failed", i+1)
		}
		var (
			sawClear bool
			sawHold  bool
			holdEp   uint64
		)
		evCtx, evCancel := context.WithTimeout(ctx, holdEventTimeout)
		for !(sawClear && sawHold) {
			ev, rErr := client.ReadEvent(evCtx)
			if rErr != nil {
				evCancel()
				if isGraceTimeout(evCtx, ctx, rErr) {
					return fmt.Errorf("enumeration_clause_%d_missing_hold_event:clear=%v:hold=%v", i+1, sawClear, sawHold)
				}
				return fmt.Errorf("enumeration_clause_%d_read:%s", i+1, classifyReadErr(rErr))
			}
			ct.recordEvent(ev)
			switch ev.Type {
			case "error":
				evCancel()
				return fmt.Errorf("enumeration_clause_%d_error:%s", i+1, sanitizeErrorCode(ev.StringField("code")))
			case "output_audio.cleared":
				ep, okEp := ev.Uint64Field("epoch")
				if !okEp || ep != prevEp+1 || sawClear {
					evCancel()
					return fmt.Errorf("enumeration_clause_%d_clear_epoch_not_next", i+1)
				}
				sawClear = true
				holdEp = ep
			case "voice.mouth.silence":
				ep, okEp := ev.Uint64Field("epoch")
				reason := strings.TrimSpace(ev.StringField("reason"))
				// Match R13 studio.rs:1531-1538: require output_audio.cleared (epoch N+1) FIRST,
				// then matching voice.mouth.silence(reason="incomplete_clause_hold") at the SAME epoch N+1.
				if !sawClear || !okEp || ep != holdEp || reason != "incomplete_clause_hold" {
					evCancel()
					return fmt.Errorf("enumeration_clause_%d_invalid_hold_silence:reason=%s", i+1, sanitizeErrorCode(reason))
				}
				sawHold = true
			case "input_transcript.added":
				evCancel()
				ct.midListPrematureInterruptions++
				return fmt.Errorf("enumeration_extra_transcript_fragment_during_hold:%d", i+1)
			case "turn.start", "voice.tap.tts_dispatch", "voice.mouth.reply", "voice.mouth.ack", "voice.brain.summary", "output_audio.delta", "brain.started":
				evCancel()
				ct.midListPrematureInterruptions++
				return fmt.Errorf("mid_list_incomplete_clause_interrupted:%d:%s", i+1, sanitizeErrorCode(ev.Type))
			}
		}
		evCancel()

		// Confirm quiet hold window after incomplete_clause_hold with zero premature speech, delegation, or extra fragments.
		quietCtx, quietCancel := context.WithTimeout(ctx, holdGrace)
		for {
			ev, rErr := client.ReadEvent(quietCtx)
			if rErr != nil {
				if isGraceTimeout(quietCtx, ctx, rErr) {
					break
				}
				quietCancel()
				return fmt.Errorf("enumeration_clause_%d_quiet_read:%s", i+1, classifyReadErr(rErr))
			}
			ct.recordEvent(ev)
			switch ev.Type {
			case "error":
				quietCancel()
				return fmt.Errorf("enumeration_clause_%d_error:%s", i+1, sanitizeErrorCode(ev.StringField("code")))
			case "input_transcript.added":
				quietCancel()
				ct.midListPrematureInterruptions++
				return fmt.Errorf("enumeration_extra_transcript_fragment_during_hold:%d", i+1)
			case "turn.start", "voice.tap.tts_dispatch", "voice.mouth.reply", "voice.mouth.ack", "voice.brain.summary", "output_audio.delta", "brain.started":
				quietCancel()
				ct.midListPrematureInterruptions++
				return fmt.Errorf("mid_list_incomplete_clause_interrupted:%d:%s", i+1, sanitizeErrorCode(ev.Type))
			}
		}
		quietCancel()
	}

	// Final completing clause MUST now produce strictly ONE completed, non-delegated spoken reply
	// reflecting the entire 4-person family enumeration context with zero stray transcript fragments.
	finalObs, err := runSingleUtteranceTurn(ctx, client, "gv4-enum-clause-final", gv4EnumerationTextClauses[len(gv4EnumerationTextClauses)-1], cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
	if err != nil {
		return fmt.Errorf("enumeration_final_clause_failed:%s", SanitizeReceiptText(err.Error()))
	}
	if finalObs.transcriptCandidates > 0 {
		ct.midListPrematureInterruptions++
		return fmt.Errorf("enumeration_extra_transcript_fragment_during_final_reply")
	}
	if rErr := validateEnumerationReply(finalObs, 3); rErr != nil {
		return fmt.Errorf("enumeration_final_reply:%s", SanitizeReceiptText(rErr.Error()))
	}

	ct.multiPauseEnumerationVerified = ct.midListPrematureInterruptions == 0
	fmt.Fprintf(log, "[G-V4 enumeration] mid_list_interruptions=%d verified=%v\n", ct.midListPrematureInterruptions, ct.multiPauseEnumerationVerified)
	return nil
}

func captureLiveTTSPlayback(ctx context.Context, client *StudioClient, text string, timeout time.Duration, ct *continuityTracker) ([]int16, error) {
	expectedEpoch := client.Epoch()
	if err := client.SendSpeak(text); err != nil {
		return nil, fmt.Errorf("capture_tts_send_failed")
	}
	st, err := collectCurrentCuePlayback(ctx, client, expectedEpoch, text, 0, 0, 0, timeout, ct)
	return st.pcm, err
}

func drainUntilSpeakDone(
	ctx context.Context,
	client *StudioClient,
	expectedEpoch uint64,
	st *speakPlaybackState,
	timeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
) (bool, error) {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	spurious := st.spurious
	for {
		readCtx := tCtx
		var readCancel context.CancelFunc
		if st.allDone {
			readCtx, readCancel = context.WithTimeout(tCtx, settleGrace)
		}
		ev, err := client.ReadEvent(readCtx)
		if readCancel != nil {
			readCancel()
		}
		if err != nil {
			if st.allDone && isGraceTimeout(readCtx, tCtx, err) {
				if st.cues.orderViolation {
					return spurious, fmt.Errorf("drain_cue_order_violation")
				}
				return spurious, nil
			}
			return spurious, fmt.Errorf("drain_read_error:%s", classifyReadErr(err))
		}
		if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep < expectedEpoch {
			return spurious, fmt.Errorf("drain_stale_epoch")
		}
		ct.recordEvent(ev)
		if ev.Type == "error" {
			code := sanitizeErrorCode(ev.StringField("code"))
			if code == "tts_failed" || code == "asr_failed" {
				return spurious, fmt.Errorf("drain_server_error:%s", code)
			}
			continue
		}
		if _, obsErr := st.observeEvent(ev, nil); obsErr != nil {
			return spurious, obsErr
		}
		if st.spurious {
			spurious = true
		}
	}
}

type bargeInClearResult struct {
	tap                  *WireEvent
	clearEpoch           uint64
	clearObservedAt      time.Time
	staleAudioAfterClear bool
}

func waitForBargeInClearAndTap(
	ctx context.Context,
	client *StudioClient,
	prevEpoch uint64,
	minCueID uint64,
	maxCueID uint64,
	speakState *speakPlaybackState,
	timeout time.Duration,
	postClearGrace time.Duration,
	ct *continuityTracker,
) (*bargeInClearResult, error) {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res := &bargeInClearResult{}
	var (
		sawClear bool
		sawTap   bool
	)

	for !(sawClear && sawTap) {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return nil, fmt.Errorf("wait_barge_in_tap:%s", classifyReadErr(err))
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "error":
			code := sanitizeErrorCode(ev.StringField("code"))
			if code == "asr_failed" || code == "tts_failed" {
				return nil, fmt.Errorf("barge_in_server_error:%s", code)
			}
		case "voice.tap.tts_dispatch":
			if speakState != nil && !sawClear {
				if ep, ok := ev.Uint64Field("epoch"); ok && ep == prevEpoch {
					if _, obsErr := speakState.observeEvent(ev, nil); obsErr != nil {
						return nil, obsErr
					}
				}
			}
		case "output_audio.cleared":
			ep, ok := ev.Uint64Field("epoch")
			if !ok || ep <= prevEpoch {
				return nil, fmt.Errorf("barge_in_clear_epoch_not_advanced")
			}
			tid, okTid := ev.Uint64Field("turn_id")
			if minCueID > 0 && (!okTid || tid < minCueID || tid > maxCueID) {
				return nil, fmt.Errorf("barge_in_clear_cue_mismatch:got=%d:want=%d..%d", tid, minCueID, maxCueID)
			}
			sawClear = true
			res.clearEpoch = ep
			res.clearObservedAt = ev.At
		case "voice.tap.barge_in":
			ep, ok := ev.Uint64Field("epoch")
			if !ok || ep <= prevEpoch {
				return nil, fmt.Errorf("barge_in_tap_epoch_not_advanced")
			}
			if sawClear && ep != res.clearEpoch {
				return nil, fmt.Errorf("barge_in_tap_epoch_mismatch")
			}
			sawTap = true
			res.tap = ev
			if !sawClear {
				res.clearEpoch = ep
			}
		case "output_audio.delta":
			if sawClear {
				if ep, ok := ev.Uint64Field("epoch"); !ok || ep < res.clearEpoch {
					res.staleAudioAfterClear = true
				}
			}
		}
	}

	if tapEp, ok := res.tap.Uint64Field("epoch"); !ok || tapEp != res.clearEpoch {
		return nil, fmt.Errorf("barge_in_epoch_correlation_mismatch")
	}

	// Brief post-clear window to detect and reject stale audio arriving after barge-in clear.
	if postClearGrace > 0 {
		settleCtx, settleCancel := context.WithTimeout(tCtx, postClearGrace)
		defer settleCancel()
		for {
			ev, err := client.ReadEvent(settleCtx)
			if err != nil {
				if isGraceTimeout(settleCtx, tCtx, err) {
					break
				}
				return nil, fmt.Errorf("post_barge_in_settle_error:%s", classifyReadErr(err))
			}
			ct.recordEvent(ev)
			if ev.Type == "output_audio.delta" {
				if ep, ok := ev.Uint64Field("epoch"); !ok || ep <= prevEpoch {
					res.staleAudioAfterClear = true
				}
			}
		}
	}

	return res, nil
}

func waitForMuteTap(
	ctx context.Context,
	client *StudioClient,
	wantMuted bool,
	wantTsMs int64,
	prevTapTs int64,
	prevClearEpoch uint64,
	requireClear bool,
	timeout time.Duration,
	ct *continuityTracker,
) (int64, error) {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var (
		sawClear = !requireClear
		sawTap   bool
		gotTsOut int64
	)
	for !(sawClear && sawTap) {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return 0, fmt.Errorf("wait_mute_tap:%s", classifyReadErr(err))
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "voice.tap.barge_in":
			return 0, fmt.Errorf("mute_emitted_spurious_barge_in_tap")
		case "output_audio.cleared":
			if requireClear {
				ep, ok := ev.Uint64Field("epoch")
				if !ok || ep <= prevClearEpoch {
					return 0, fmt.Errorf("mute_clear_epoch_not_advanced")
				}
				sawClear = true
			}
		case "voice.tap.mute_state":
			gotMuted, okM := ev.BoolField("muted")
			gotTs, okT := ev.Int64Field("ts_ms")
			if !okM || !okT {
				return 0, fmt.Errorf("mute_tap_missing_fields")
			}
			if gotMuted != wantMuted {
				return 0, fmt.Errorf("mute_tap_state_mismatch")
			}
			if gotTs <= 0 || gotTs <= prevTapTs {
				return 0, fmt.Errorf("mute_tap_non_monotonic_ts")
			}
			if gotTs != wantTsMs {
				return 0, fmt.Errorf("mute_tap_uncorrelated_ts")
			}
			gotTsOut = gotTs
			sawTap = true
		}
	}
	return gotTsOut, nil
}

func testDelegatedBrainBargeInSurvival(
	ctx context.Context,
	client *StudioClient,
	hopInterval time.Duration,
	timeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
) (bool, error) {
	prevEpoch := client.Epoch()
	if err := client.SendUtterance("gv2-brain-survive", "Inspect the workspace repository directory and files right now using your workspace tools, then summarize what project this is in one short sentence."); err != nil {
		return false, fmt.Errorf("send_brain_survive_failed")
	}
	expectedTurnEpoch := prevEpoch + 1
	tCtx, cancel := context.WithTimeout(ctx, timeout*2)
	defer cancel()

	var (
		jobID                 string
		sawAck                bool
		ackCueID              uint64
		ackEpoch              uint64
		ackVoicedRun          int
		ackMaxVoicedRun       int
		ackStreamDone         bool
		sentBargeIn           bool
		sentDetMs             int64
		sentStopMs            int64
		preCancelEpoch        uint64
		postCancelEpoch       uint64
		sawClearAfterCancel   bool
		survived              bool
		brainDone             bool
		summaryReplySeen      bool
		summaryReplyText      string
		summaryCueCompleted   bool
		summaryHasAudio       bool
		sawDirectReplyNoBrain bool
		summaryCues           = newOrderedCueTracker()
		lastDoneAt            time.Time
		sink                  = NewLocalPlaybackSink(hopInterval)
	)
	defer sink.Stop()

	triggerAckBargeIn := func() error {
		sentBargeIn = true
		preCancelEpoch = max(client.Epoch(), ackEpoch)
		sentDetMs = time.Now().UnixMilli()
		sentStopMs = sink.Stop().UnixMilli()
		if !sink.WasActiveOnStop() || !sink.PlayedVoiced() {
			return fmt.Errorf("brain_survive_sink_not_playing")
		}
		ct.markCancelled(preCancelEpoch, ackCueID)
		if err := client.SendBargeInCancel(sentDetMs, sentStopMs, "near_end"); err != nil {
			return fmt.Errorf("brain_survive_send_cancel_failed")
		}
		return nil
	}

	timeoutStage := func() string {
		switch {
		case jobID == "":
			return "waiting_brain_started"
		case !sentBargeIn:
			return "waiting_ack_playback_for_barge_in"
		case !sawClearAfterCancel || !survived:
			return "waiting_barge_in_tap"
		case !brainDone:
			return "waiting_brain_done"
		case !summaryReplySeen:
			return "waiting_summary_reply"
		default:
			return "waiting_summary_audio"
		}
	}

	for {
		if !sentBargeIn && sawAck && jobID != "" && ackCueID > 0 && ackMaxVoicedRun >= 3 && sink.PlayedVoiced() {
			if err := triggerAckBargeIn(); err != nil {
				return false, err
			}
			continue
		}
		if !sentBargeIn && ackStreamDone {
			if ackMaxVoicedRun < 3 {
				return false, fmt.Errorf("brain_survive_ack_finished_without_voiced_playout")
			}
			// All ack frames arrived faster than real time; wait bounded by remaining buffered
			// audio playout for 3 consecutive full voiced hops with zero underruns.
			drainWait := time.Duration(sink.BufferedSamples()/HopSamples+4)*hopInterval + 50*time.Millisecond
			drainTimer := time.NewTimer(drainWait)
			select {
			case <-sink.VoicedPlayedCh():
				drainTimer.Stop()
				if err := triggerAckBargeIn(); err != nil {
					return false, err
				}
				continue
			case <-drainTimer.C:
				return false, fmt.Errorf("brain_survive_ack_finished_without_voiced_playout")
			case <-tCtx.Done():
				drainTimer.Stop()
				return false, fmt.Errorf("brain_survive_ack_no_voiced_playout")
			}
		}

		readCtx := tCtx
		var readCancel context.CancelFunc
		ready := survived && sawClearAfterCancel && brainDone && summaryReplySeen && summaryCueCompleted &&
			summaryHasAudio && summaryCues.openCount() == 0 && !summaryCues.orderViolation &&
			textCoverageComplete(summaryReplyText, summaryCues.completedText("summary"))
		if ready {
			grace := settleGrace
			if !lastDoneAt.IsZero() {
				if rem := grace - time.Since(lastDoneAt); rem <= 0 {
					return true, nil
				} else {
					grace = rem
				}
			}
			readCtx, readCancel = context.WithTimeout(tCtx, grace)
		} else if !sentBargeIn && ackMaxVoicedRun >= 3 {
			// Wake promptly once sustained voiced playout finishes even if no more server events arrive.
			playCtx, playCancel := context.WithCancel(tCtx)
			readCtx, readCancel = playCtx, playCancel
			go func() {
				select {
				case <-sink.VoicedPlayedCh():
					playCancel()
				case <-playCtx.Done():
				}
			}()
		}

		ev, err := client.ReadEvent(readCtx)
		if readCancel != nil {
			readCancel()
		}
		if err != nil {
			if !sentBargeIn && ackMaxVoicedRun >= 3 && sink.PlayedVoiced() && tCtx.Err() == nil {
				if bErr := triggerAckBargeIn(); bErr != nil {
					return false, bErr
				}
				continue
			}
			if ready && isGraceTimeout(readCtx, tCtx, err) {
				return true, nil
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return false, fmt.Errorf("brain_survive_timeout:%s", timeoutStage())
			}
			return false, fmt.Errorf("brain_survive_read:%s", classifyReadErr(err))
		}
		if ep, hasEp := ev.Uint64Field("epoch"); hasEp {
			if ep < expectedTurnEpoch {
				return false, fmt.Errorf("brain_survive_stale_epoch")
			}
			if sawClearAfterCancel && ep < postCancelEpoch {
				// Allow ONLY correlated truncated cleanup for cancelled ack cue (studio.rs:442-453).
				tid, okTid := ev.Uint64Field("turn_id")
				trunc, okTr := ev.BoolField("tts_truncated")
				if !(ev.Type == "voice.tap.tts_complete" && okTid && okTr && trunc && ct.isCancelledCue(ep, tid)) {
					return false, fmt.Errorf("brain_survive_stale_post_clear_epoch:%s", sanitizeErrorCode(ev.Type))
				}
			}
		}
		ct.recordEvent(ev)

		switch ev.Type {
		case "error":
			return false, fmt.Errorf("brain_survive_server_error:%s", sanitizeErrorCode(ev.StringField("code")))

		case "brain.started":
			jid := strings.TrimSpace(ev.StringField("job_id"))
			if jid == "" {
				return false, fmt.Errorf("brain_survive_empty_job_id")
			}
			if jobID != "" {
				return false, fmt.Errorf("brain_survive_unexpected_second_job")
			}
			jobID = jid

		case "output_audio.cleared":
			if sentBargeIn {
				ep, ok := ev.Uint64Field("epoch")
				if !ok || ep <= preCancelEpoch {
					return false, fmt.Errorf("brain_survive_clear_epoch_not_advanced")
				}
				tid, okTid := ev.Uint64Field("turn_id")
				if ackCueID > 0 && (!okTid || tid != ackCueID) {
					return false, fmt.Errorf("brain_survive_clear_cue_mismatch")
				}
				sawClearAfterCancel = true
				postCancelEpoch = ep
			}

		case "voice.tap.barge_in":
			if !sentBargeIn {
				return false, fmt.Errorf("brain_survive_unexpected_pre_cancel_barge_in")
			}
			ep, okEp := ev.Uint64Field("epoch")
			if !okEp || ep <= preCancelEpoch || (sawClearAfterCancel && ep != postCancelEpoch) {
				return false, fmt.Errorf("brain_survive_barge_in_epoch_mismatch")
			}
			dMs, okD := ev.Int64Field("barge_in_detected_ms")
			sMs, okS := ev.Int64Field("local_audio_stopped_ms")
			if !okD || !okS || dMs != sentDetMs || sMs != sentStopMs {
				return false, fmt.Errorf("brain_survive_barge_in_timestamp_mismatch")
			}
			if s, ok := ev.BoolField("delegated_brain_survived"); ok && s {
				survived = true
			} else {
				return false, fmt.Errorf("brain_survive_flag_false")
			}

		case "voice.mouth.ack":
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			if jobID == "" || evJobID != jobID {
				return false, fmt.Errorf("brain_survive_ack_job_mismatch")
			}
			if sawAck {
				return false, fmt.Errorf("brain_survive_duplicate_ack")
			}
			sawAck = true

		case "brain.done":
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			if jobID == "" || evJobID != jobID {
				return false, fmt.Errorf("brain_survive_mismatched_job_done")
			}
			if !sawAck {
				return false, fmt.Errorf("brain_survive_missing_mouth_ack")
			}
			if !sentBargeIn {
				return false, fmt.Errorf("brain_survive_done_before_barge_in")
			}
			if ev.StringField("status") != "completed" {
				return false, fmt.Errorf("brain_survive_not_completed:%s", sanitizeErrorCode(ev.StringField("status")))
			}
			brainDone = true

		case "voice.mouth.silence":
			if brainDone {
				// NEVER accept silent reply as valid spoken summary after survived Brain completion!
				return false, fmt.Errorf("brain_survive_silent_summary_rejected")
			}
			if jobID == "" {
				return false, fmt.Errorf("brain_survive_not_delegated_silent")
			}

		case "voice.mouth.reply":
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			if brainDone {
				if evJobID != jobID {
					return false, fmt.Errorf("brain_survive_wrong_summary_job_id")
				}
				if summaryReplySeen {
					return false, fmt.Errorf("brain_survive_duplicate_summary")
				}
				summaryReplyText = strings.TrimSpace(ev.StringField("text"))
				if summaryReplyText == "" {
					return false, fmt.Errorf("brain_survive_empty_summary_reply")
				}
				summaryReplySeen = true
			} else if jobID == "" && evJobID == "" {
				// Mouth answered directly without delegating to Brain; wait for turn.done then fail fast.
				sawDirectReplyNoBrain = true
			}

		case "voice.tap.tts_dispatch":
			ep, _ := ev.Uint64Field("epoch")
			tid, _ := ev.Uint64Field("turn_id")
			if !sentBargeIn && jobID != "" && ackCueID == 0 {
				if !sawAck {
					return false, fmt.Errorf("brain_survive_missing_mouth_ack")
				}
				ackCueID = tid
				ackEpoch = ep
			}
			if summaryReplySeen {
				if !sawClearAfterCancel || ep < postCancelEpoch {
					return false, fmt.Errorf("brain_survive_stale_summary_dispatch")
				}
				spoken := strings.TrimSpace(ev.StringField("spoken_text"))
				if spoken == "" {
					return false, fmt.Errorf("brain_survive_empty_summary_spoken_text")
				}
				summaryCues.dispatch(turnKey{epoch: ep, turnID: tid}, "summary", spoken)
			}

		case "voice.tap.tts_complete":
			if summaryReplySeen {
				ep, _ := ev.Uint64Field("epoch")
				tid, _ := ev.Uint64Field("turn_id")
				trunc, okTr := ev.BoolField("tts_truncated")
				if tr := summaryCues.markComplete(turnKey{epoch: ep, turnID: tid}, !okTr || trunc); tr != nil && okTr && trunc {
					return false, fmt.Errorf("brain_survive_summary_truncated")
				}
			}

		case "output_audio.delta":
			ep, _ := ev.Uint64Field("epoch")
			tid, _ := ev.Uint64Field("turn_id")
			if !sentBargeIn && sawAck && jobID != "" && ackCueID > 0 && tid == ackCueID {
				raw, dErr := base64.StdEncoding.DecodeString(ev.StringField("audio"))
				if dErr != nil {
					return false, fmt.Errorf("brain_survive_ack_bad_base64")
				}
				samples, pErr := DecodePCM16LEStrict(raw)
				if pErr != nil {
					return false, fmt.Errorf("brain_survive_ack_unaligned_pcm16")
				}
				ackEpoch = max(ackEpoch, ep)
				sink.Enqueue(samples)
				sink.Start()
				for off := 0; off+HopSamples <= len(samples); off += HopSamples {
					if IsSustainedVoicedHop(samples[off : off+HopSamples]) {
						ackVoicedRun++
						if ackVoicedRun > ackMaxVoicedRun {
							ackMaxVoicedRun = ackVoicedRun
						}
					} else {
						ackVoicedRun = 0
					}
				}
				if len(samples)%HopSamples != 0 {
					ackVoicedRun = 0
				}
			} else if summaryReplySeen {
				if !sawClearAfterCancel || ep < postCancelEpoch {
					return false, fmt.Errorf("brain_survive_stale_summary_pcm")
				}
				if tr := summaryCues.markAudio(turnKey{epoch: ep, turnID: tid}); tr != nil {
					summaryHasAudio = true
				}
			}

		case "turn.done":
			if sawDirectReplyNoBrain && jobID == "" {
				return false, fmt.Errorf("brain_survive_not_delegated")
			}
			ep, _ := ev.Uint64Field("epoch")
			tid, _ := ev.Uint64Field("turn_id")
			if !sentBargeIn && ackCueID > 0 && tid == ackCueID {
				ackStreamDone = true
			}
			if summaryReplySeen {
				k := turnKey{epoch: ep, turnID: tid}
				if _, ok := summaryCues.open[k]; ok {
					if _, doneOK := summaryCues.markTurnDone(k); doneOK {
						summaryCueCompleted = true
					}
					lastDoneAt = time.Now()
				}
			}
		}
	}
}

func testDelegatedBrainExplicitStopWork(
	ctx context.Context,
	client *StudioClient,
	timeout time.Duration,
	ct *continuityTracker,
) (bool, error) {
	prevEpoch := client.Epoch()
	if err := client.SendUtterance("gv2-brain-stop", "Perform a comprehensive multi-file audit of every Go file in this repository using your workspace tools."); err != nil {
		return false, fmt.Errorf("send_brain_stop_failed")
	}
	expectedTurnEpoch := prevEpoch + 1
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		jobID                 string
		stopSent              bool
		preStopEpoch          uint64
		sawClear              bool
		sawCancelled          bool
		sawDirectReplyNoBrain bool
	)
	for !(sawClear && sawCancelled) {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				stage := "waiting_brain_started"
				if stopSent {
					if !sawClear {
						stage = "waiting_clear"
					} else {
						stage = "waiting_cancelled"
					}
				}
				return false, fmt.Errorf("brain_stop_timeout:%s", stage)
			}
			return false, fmt.Errorf("brain_stop_read:%s", classifyReadErr(err))
		}
		if ep, hasEp := ev.Uint64Field("epoch"); hasEp && ep < expectedTurnEpoch {
			return false, fmt.Errorf("brain_stop_stale_epoch")
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "error":
			return false, fmt.Errorf("brain_stop_server_error:%s", sanitizeErrorCode(ev.StringField("code")))

		case "voice.mouth.silence":
			if jobID == "" {
				return false, fmt.Errorf("brain_stop_not_delegated_silent")
			}

		case "voice.mouth.reply":
			if jobID == "" && strings.TrimSpace(ev.StringField("job_id")) == "" {
				sawDirectReplyNoBrain = true
			}

		case "turn.done":
			if sawDirectReplyNoBrain && jobID == "" {
				return false, fmt.Errorf("brain_stop_not_delegated")
			}

		case "brain.started":
			jid := strings.TrimSpace(ev.StringField("job_id"))
			if jid == "" {
				return false, fmt.Errorf("brain_stop_empty_job_id")
			}
			// NEVER let a second brain.started overwrite the original admitted targetJobID!
			if jobID != "" {
				return false, fmt.Errorf("brain_stop_unexpected_second_job")
			}
			jobID = jid
			if !stopSent {
				preStopEpoch = client.Epoch()
				if ep, ok := ev.Uint64Field("epoch"); ok && ep > preStopEpoch {
					preStopEpoch = ep
				}
				ct.markCancelled(preStopEpoch, 0)
				if err := client.SendStopWorkCancel(jobID); err != nil {
					return false, fmt.Errorf("brain_stop_send_cancel_failed")
				}
				stopSent = true
			}

		case "output_audio.cleared":
			if stopSent {
				if ep, ok := ev.Uint64Field("epoch"); ok && ep > preStopEpoch {
					sawClear = true
				}
			}

		case "brain.done":
			evJobID := strings.TrimSpace(ev.StringField("job_id"))
			status := ev.StringField("status")
			// NEVER accept empty-ID or pre-request cancelled events!
			if !stopSent || jobID == "" {
				return false, fmt.Errorf("brain_stop_premature_done_before_request")
			}
			if evJobID == "" || evJobID != jobID {
				return false, fmt.Errorf("brain_stop_mismatched_job_id")
			}
			if status != "cancelled" {
				return false, fmt.Errorf("brain_stop_expected_cancelled_got:%s", sanitizeErrorCode(status))
			}
			sawCancelled = true
		}
	}
	return true, nil
}
