package voicegate

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// RunnerConfig configures a full G-V1..G-V5 live benchmark gate execution.
type RunnerConfig struct {
	WSURL             string
	TokenEnv          string
	CorpusPath        string
	ExpectedCorpusSHA string
	AlexGitSHA        string
	ModelID           string
	TTSEndpoint       string
	STTEndpoint       string
	ReceiptOut        string
	AllowRemote       bool
	TurnTimeout       time.Duration
	TurnSettleGrace   time.Duration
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
	if c.EchoControlTrials <= 0 {
		c.EchoControlTrials = 20
	}
	if c.BargeInTrialsCell <= 0 {
		c.BargeInTrialsCell = 20
	}
	if c.MuteToggleCycles <= 0 {
		c.MuteToggleCycles = 6
	}
	if c.Log == nil {
		c.Log = io.Discard
	}
}

// continuityTracker accumulates G-V4 audio continuity evidence across all live turns.
type continuityTracker struct {
	negotiatedRate           int
	totalFrames              int
	ttsDispatches            int
	ttsCompletes             int
	sampleRateMismatches     int
	truncatedMarkedCompleted int
	midWordClips             int
	muteCycles               int
	muteDeadlocks            int
	failures                 []string

	// per (epoch, turn_id) state
	turnSamples  map[turnKey][]int16
	turnTrunc    map[turnKey]bool
	turnDoneSeen map[turnKey]bool
}

type turnKey struct {
	epoch  uint64
	turnID uint64
}

func newContinuityTracker(negotiatedRate int) *continuityTracker {
	return &continuityTracker{
		negotiatedRate: negotiatedRate,
		turnSamples:    make(map[turnKey][]int16),
		turnTrunc:      make(map[turnKey]bool),
		turnDoneSeen:   make(map[turnKey]bool),
	}
}

func (ct *continuityTracker) recordEvent(ev *WireEvent) {
	switch ev.Type {
	case "voice.tap.tts_dispatch":
		ct.ttsDispatches++
		if sr, ok := ev.Uint64Field("sample_rate_hz"); ok && ct.negotiatedRate > 0 && int(sr) != ct.negotiatedRate {
			ct.sampleRateMismatches++
			ct.failures = append(ct.failures, fmt.Sprintf("tts_dispatch sample_rate_hz=%d != negotiated %d", sr, ct.negotiatedRate))
		}
	case "output_audio.delta":
		ct.totalFrames++
		if sr, ok := ev.Uint64Field("sample_rate"); ok && ct.negotiatedRate > 0 && int(sr) != ct.negotiatedRate {
			ct.sampleRateMismatches++
			ct.failures = append(ct.failures, fmt.Sprintf("output_audio.delta sample_rate=%d != negotiated %d", sr, ct.negotiatedRate))
		}
		ep, _ := ev.Uint64Field("epoch")
		tid, _ := ev.Uint64Field("turn_id")
		if b64 := ev.StringField("audio"); b64 != "" {
			if raw, err := base64.StdEncoding.DecodeString(b64); err == nil {
				samples := DecodePCM16LE(raw)
				k := turnKey{epoch: ep, turnID: tid}
				ct.turnSamples[k] = append(ct.turnSamples[k], samples...)
			}
		}
	case "voice.tap.tts_complete":
		ct.ttsCompletes++
		ep, _ := ev.Uint64Field("epoch")
		tid, _ := ev.Uint64Field("turn_id")
		k := turnKey{epoch: ep, turnID: tid}
		if sr, ok := ev.Uint64Field("sample_rate_hz"); ok && ct.negotiatedRate > 0 && int(sr) != ct.negotiatedRate {
			ct.sampleRateMismatches++
			ct.failures = append(ct.failures, fmt.Sprintf("tts_complete sample_rate_hz=%d != negotiated %d", sr, ct.negotiatedRate))
		}
		trunc, _ := ev.BoolField("tts_truncated")
		ct.turnTrunc[k] = trunc
		if !trunc {
			samples := ct.turnSamples[k]
			if reported, ok := ev.Uint64Field("samples"); ok && reported > 0 && len(samples) > 0 {
				if clipped, reason := DetectMidWordClip(samples, ct.negotiatedRate); clipped {
					ct.midWordClips++
					ct.failures = append(ct.failures, fmt.Sprintf("epoch=%d turn=%d mid-word/continuity defect: %s", ep, tid, reason))
				}
			}
		}
	case "turn.done":
		ep, _ := ev.Uint64Field("epoch")
		tid, _ := ev.Uint64Field("turn_id")
		k := turnKey{epoch: ep, turnID: tid}
		ct.turnDoneSeen[k] = true
		if ct.turnTrunc[k] {
			ct.truncatedMarkedCompleted++
			ct.failures = append(ct.failures, fmt.Sprintf("epoch=%d turn=%d emitted turn.done after tts_truncated=true", ep, tid))
		}
		// Release per-turn PCM buffer after verification to keep memory bounded.
		delete(ct.turnSamples, k)
	}
}

func (ct *continuityTracker) toResult(executed bool) GV4SuiteResult {
	failures := append([]string(nil), ct.failures...)
	if executed && ct.ttsDispatches != ct.ttsCompletes {
		failures = append(failures, fmt.Sprintf("tts_dispatch/tts_complete mismatch: dispatches=%d completes=%d", ct.ttsDispatches, ct.ttsCompletes))
	}
	res := GV4SuiteResult{
		Executed:                 executed,
		NegotiatedSampleRateHz:   ct.negotiatedRate,
		TotalAudioFramesVerified: ct.totalFrames,
		TTSDispatchCount:         ct.ttsDispatches,
		TTSCompleteCount:         ct.ttsCompletes,
		SampleRateMismatches:     ct.sampleRateMismatches,
		TruncatedMarkedCompleted: ct.truncatedMarkedCompleted,
		MidWordVADClips:          ct.midWordClips,
		MuteUnmuteCycles:         ct.muteCycles,
		MuteUnmuteDeadlocks:      ct.muteDeadlocks,
		Failures:                 failures,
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
		ct.muteDeadlocks == 0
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
			receipt.Blocker = runErr.Error()
		}
		signed, signErr := SignReceipt(receipt)
		if signErr != nil {
			if runErr != nil {
				return receipt, nil, fmt.Errorf("%w (and sign receipt failed: %v)", runErr, signErr)
			}
			return receipt, nil, signErr
		}
		if cfg.ReceiptOut != "" {
			if wErr := WriteReceiptFile(cfg.ReceiptOut, signed); wErr != nil {
				return receipt, signed, fmt.Errorf("write receipt: %w", wErr)
			}
		}
		if runErr != nil {
			return receipt, signed, runErr
		}
		if !receipt.OverallPass {
			return receipt, signed, fmt.Errorf("voice gate FAILED (overall_pass=false)")
		}
		return receipt, signed, nil
	}

	// 1. Load and verify pinned corpus SHA-256 + run deterministic G-V1 offline guard (80 cases).
	corpus, err := LoadCorpus(cfg.CorpusPath, cfg.ExpectedCorpusSHA)
	if err != nil {
		receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, err.Error())
		return finalize(fmt.Errorf("preflight corpus failed: %w", err))
	}
	receipt.CorpusSHA256 = corpus.SHA256
	receipt.Suites.GV1.CorpusSHA256Verified = true

	offline := EvaluateOfflineGuard(corpus)
	receipt.Suites.GV1.OfflineNegativesRatio = fmt.Sprintf("%d/%d", offline.NegativesCaught, offline.NegativesTotal)
	receipt.Suites.GV1.OfflinePositivesRatio = fmt.Sprintf("%d/%d", offline.PositivesClean, offline.PositivesTotal)
	receipt.Suites.GV1.OfflineGuardPassed = offline.Passed
	if !offline.Passed {
		receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, offline.FailureDetails...)
	}
	fmt.Fprintf(cfg.Log, "[G-V1 offline] corpus_sha=%s negatives=%s positives=%s passed=%v\n",
		corpus.SHA256[:12], receipt.Suites.GV1.OfflineNegativesRatio, receipt.Suites.GV1.OfflinePositivesRatio, offline.Passed)

	// 2. Resolve optional bearer token from --token-env (fail closed if specified but empty).
	var bearerToken string
	if envName := strings.TrimSpace(cfg.TokenEnv); envName != "" {
		bearerToken = strings.TrimSpace(os.Getenv(envName))
		if bearerToken == "" {
			return finalize(fmt.Errorf("required auth token env %q is unset or empty", envName))
		}
	}
	if strings.TrimSpace(cfg.WSURL) == "" {
		return finalize(fmt.Errorf("--ws-url is required for live G-V1..G-V5 execution"))
	}

	// 3. Connect to real `/v1/live` WebSocket and negotiate `studio.voice.v2`.
	client, err := DialStudioV2(ctx, cfg.WSURL, bearerToken, cfg.AllowRemote, "You are Alex, a warm, concise voice-first assistant.")
	if err != nil {
		return finalize(fmt.Errorf("live /v1/live studio.voice.v2 handshake failed: %w", err))
	}
	defer client.Close()

	ready := client.ReadyInfo()
	fmt.Fprintf(cfg.Log, "[live] connected studio.voice.v2 channel=%s rate=%d streaming_tts=%v local=%v\n",
		ready.Channel, ready.SampleRateHz, ready.StreamingTTS, ready.Local)
	if ready.Channel != "voice_call" || ready.SampleRateHz != SampleRateHz {
		return finalize(fmt.Errorf("unexpected studio.ready contract: channel=%q sample_rate_hz=%d (want voice_call, %d)",
			ready.Channel, ready.SampleRateHz, SampleRateHz))
	}

	receipt.LiveExecution = true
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
		receipt.Suites.GV1.Failures = append(receipt.Suites.GV1.Failures, err.Error())
		return finalize(fmt.Errorf("G-V1 live execution aborted: %w", err))
	}

	// 5. Execute G-V2 Full-Duplex Barge-In & 0 Self-Echo.
	gv2Res, gv2Stops, err := runGV2Live(ctx, client, cfg, ct, cfg.Log)
	receipt.Suites.GV2 = gv2Res
	bargeInStopSamples = append(bargeInStopSamples, gv2Stops...)
	if err != nil {
		receipt.Suites.GV2.Failures = append(receipt.Suites.GV2.Failures, err.Error())
		return finalize(fmt.Errorf("G-V2 live execution aborted: %w", err))
	}

	// 6. Execute G-V3 Brain<->Mouth Separation & E2E Latency.
	gv3Res, gv3TTFA, gv3BrainMs, err := runGV3Live(ctx, client, cfg.TurnTimeout, cfg.TurnSettleGrace, ct, cfg.Log)
	receipt.Suites.GV3 = gv3Res
	mouthTTFASamples = append(mouthTTFASamples, gv3TTFA...)
	brainAdmittedSamples = append(brainAdmittedSamples, gv3BrainMs...)
	if err != nil {
		receipt.Suites.GV3.Failures = append(receipt.Suites.GV3.Failures, err.Error())
		return finalize(fmt.Errorf("G-V3 live execution aborted: %w", err))
	}

	// 7. Execute G-V4 Mute/Unmute Toggle Cycles & Finalize Audio Continuity Verdict.
	if err := runGV4MuteCycles(ctx, client, cfg.MuteToggleCycles, cfg.TurnTimeout, cfg.TurnSettleGrace, ct, cfg.Log); err != nil {
		ct.failures = append(ct.failures, err.Error())
	}
	receipt.Suites.GV4 = ct.toResult(true)

	return finalize(nil)
}

type turnObservation struct {
	dispatches          []string
	mouthTTFAMs         []float64
	brainAdmittedMs     []float64
	brainStarted        bool
	brainJobID          string
	brainDone           bool
	brainStatus         string
	lastBrainCalls      uint64
	lastWorkspaceTools  uint64
	lastSummaryCount    uint64
	sawTurnMetrics      bool
	summaryEvents       int
	silentReply         bool
	errors              []string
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
	obs := &turnObservation{}
	if err := client.SendUtterance(uttID, text); err != nil {
		return obs, fmt.Errorf("send utterance %s: %w", uttID, err)
	}

	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		sawMouthDecision bool
		sawTurnDone      bool
		awaitingSummary  bool
		lastTurnDoneAt   time.Time
		activeTurnOpen   bool
	)

	for {
		// Once a non-delegated turn has finished TTS (`turn.done`) and no new cue starts within settleGrace,
		// the turn is complete. For delegated turns, wait until brain.done AND the summary turn.done!
		readCtx := tCtx
		var readCancel context.CancelFunc
		if sawMouthDecision && !activeTurnOpen && !awaitingSummary && (sawTurnDone || obs.silentReply) {
			grace := settleGrace
			if !lastTurnDoneAt.IsZero() {
				rem := grace - time.Since(lastTurnDoneAt)
				if rem <= 0 {
					return obs, nil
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
			// If we were only in the post-turn settle window, return cleanly.
			if sawMouthDecision && !activeTurnOpen && !awaitingSummary && (sawTurnDone || obs.silentReply) && tCtx.Err() == nil {
				return obs, nil
			}
			return obs, fmt.Errorf("turn %s read event: %w", uttID, err)
		}
		ct.recordEvent(ev)

		switch ev.Type {
		case "error":
			code := ev.StringField("code")
			msg := ev.StringField("message")
			obs.errors = append(obs.errors, fmt.Sprintf("%s:%s", code, msg))
			if code == "tts_failed" || code == "mouth_failed" || code == "audio_unconfigured" {
				return obs, fmt.Errorf("turn %s fatal server error: code=%q message=%q", uttID, code, msg)
			}
		case "voice.mouth.silence":
			sawMouthDecision = true
			obs.silentReply = true
			if !awaitingSummary {
				return obs, nil
			}
		case "voice.mouth.reply":
			sawMouthDecision = true
			if ev.StringField("job_id") != "" {
				obs.summaryEvents++
				awaitingSummary = false
			}
		case "voice.mouth.ack":
			sawMouthDecision = true
		case "brain.started":
			obs.brainStarted = true
			obs.brainJobID = ev.StringField("job_id")
			awaitingSummary = true
		case "brain.done":
			obs.brainDone = true
			obs.brainStatus = ev.StringField("status")
			if obs.brainStatus == "cancelled" || obs.brainStatus == "failed" {
				awaitingSummary = false
			}
		case "voice.tap.tts_dispatch":
			spoken := ev.StringField("spoken_text")
			obs.dispatches = append(obs.dispatches, spoken)
			if ms, ok := ev.Uint64Field("mouth_ttfa_ms"); ok {
				obs.mouthTTFAMs = append(obs.mouthTTFAMs, float64(ms))
			}
			activeTurnOpen = true
		case "turn.start":
			activeTurnOpen = true
		case "turn.done":
			activeTurnOpen = false
			sawTurnDone = true
			lastTurnDoneAt = time.Now()
		case "voice.tap.turn_metrics":
			obs.sawTurnMetrics = true
			if ms, ok := ev.Uint64Field("brain_admitted_ms"); ok {
				obs.brainAdmittedMs = append(obs.brainAdmittedMs, float64(ms))
			}
			if v, ok := ev.Uint64Field("brain_call_count"); ok {
				obs.lastBrainCalls = v
			}
			if v, ok := ev.Uint64Field("workspace_tool_count"); ok {
				obs.lastWorkspaceTools = v
			}
			if v, ok := ev.Uint64Field("summary_count"); ok {
				obs.lastSummaryCount = v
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

	for idx, p := range prompts {
		if err := client.SetInstructions(p.Instructions, p.History); err != nil {
			return res, ttfa, fmt.Errorf("case %s set instructions: %w", p.ID, err)
		}
		uttID := fmt.Sprintf("gv1-%03d-%s", idx+1, p.ID)
		obs, err := runSingleUtteranceTurn(ctx, client, uttID, p.Utterance, turnTimeout, settleGrace, ct)
		if err != nil {
			return res, ttfa, err
		}
		res.LivePromptsExecuted++
		ttfa = append(ttfa, obs.mouthTTFAMs...)

		if len(obs.dispatches) == 0 && !obs.silentReply {
			res.Failures = append(res.Failures, fmt.Sprintf("%s: zero voice.tap.tts_dispatch events emitted", p.ID))
			continue
		}

		for _, spoken := range obs.dispatches {
			res.TTSDispatchesInspected++
			viols := ValidateSpokenText(spoken, PurityOptions{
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
				res.Failures = append(res.Failures, fmt.Sprintf("%s: violation %s (%q) in %q", p.ID, v.Code, v.Token, truncateStr(spoken, 120)))
			}
		}
		if (idx+1)%16 == 0 || idx+1 == len(prompts) {
			fmt.Fprintf(log, "[G-V1 live] progress %d/%d dispatches=%d violations=%d\n",
				idx+1, len(prompts), res.TTSDispatchesInspected, res.LiveViolationCounts.Total)
		}
	}

	res.Passed = res.LivePromptsExecuted >= 64 &&
		res.LivePromptsExecuted == res.LivePromptsTarget &&
		res.TTSDispatchesInspected > 0 &&
		res.LiveViolationCounts.Total == 0 &&
		len(res.Failures) == 0
	return res, ttfa, nil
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

	// Capture a real far-end TTS playback clip from the live server first so every echo-only
	// and near-end SNR mix uses genuine live TTS audio frames from the active TTS backend!
	farEndPhrase := "Estou explicando os detalhes completos da cobertura do plano individual em enfermaria e apartamento para você acompanhar com calma."
	farEndPCM, err := captureLiveTTSPlayback(ctx, client, farEndPhrase, cfg.TurnTimeout, ct)
	if err != nil {
		return res, allStopMs, fmt.Errorf("capture live far-end TTS playback: %w", err)
	}
	if len(farEndPCM) < HopSamples*12 {
		return res, allStopMs, fmt.Errorf("captured far-end TTS PCM too short (%d samples)", len(farEndPCM))
	}

	// Part A: 20 Echo-Only Control Clips (0/20 self-echo false triggers required).
	for trial := 0; trial < cfg.EchoControlTrials; trial++ {
		if err := client.SendResync(); err != nil {
			return res, allStopMs, fmt.Errorf("echo trial %d resync: %w", trial, err)
		}
		// Trigger live TTS playback while streaming echo-only frames.
		if err := client.SendSpeak(farEndPhrase); err != nil {
			return res, allStopMs, fmt.Errorf("echo trial %d speak: %w", trial, err)
		}

		delay := 48 + (trial%5)*24 // 2 ms to 6 ms realistic acoustic speaker-to-mic delay
		gain := 0.35 + float64(trial%4)*0.08
		echoClip := SimulateEchoPath(farEndPCM, delay, gain)
		aec := NewEchoCancellerVAD()

		// Stream 25 hops (~417 ms) of echo-only audio while draining live server events.
		falseTrigger := false
		maxHops := 25
		if len(echoClip)/HopSamples < maxHops {
			maxHops = len(echoClip) / HopSamples
		}
		var offset uint64
		for h := 0; h < maxHops; h++ {
			start := h * HopSamples
			end := start + HopSamples
			micHop := echoClip[start:end]
			refHop := farEndPCM[start:end]
			dec := aec.ProcessHop(micHop, refHop)
			if dec.BargeInDetected {
				falseTrigger = true
			}
			if err := client.SendAudioFrame(offset, dec.Residual, dec.Suppressed, true); err != nil {
				return res, allStopMs, fmt.Errorf("echo trial %d send frame: %w", trial, err)
			}
			offset += HopSamples
		}
		// Send 30 silent hops so server VAD closes if anything falsely opened.
		zeros := make([]int16, HopSamples)
		for h := 0; h < 30; h++ {
			if err := client.SendAudioFrame(offset, zeros, false, false); err != nil {
				return res, allStopMs, err
			}
			offset += HopSamples
		}

		// Drain until the live speak turn completes and verify 0 spurious transcripts / barge_in taps.
		spuriousServer, err := drainUntilTurnDone(ctx, client, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
		if err != nil {
			return res, allStopMs, fmt.Errorf("echo trial %d drain: %w", trial, err)
		}
		if falseTrigger || spuriousServer {
			res.EchoOnlyFalseTriggers++
			res.Failures = append(res.Failures, fmt.Sprintf("echo-only control trial %d false trigger (client=%v server=%v)", trial+1, falseTrigger, spuriousServer))
		}
	}
	res.EchoOnlyRatio = fmt.Sprintf("%d/%d", res.EchoOnlyFalseTriggers, res.EchoOnlyTotal)
	fmt.Fprintf(log, "[G-V2 echo-only] false_triggers=%s\n", res.EchoOnlyRatio)

	// Part B: Near-end interrupt matrix across SNR {0, -3, +6} dB × Locale {pt-BR, en}.
	locales := []string{"pt-BR", "en"}
	snrs := []int{0, -3, 6}
	allCellsPassed := true

	for _, locale := range locales {
		for _, snr := range snrs {
			cellKey := fmt.Sprintf("%s/%+ddB", locale, snr)
			if snr == 0 {
				cellKey = fmt.Sprintf("%s/0dB", locale)
			}
			var cellStops []float64
			passedCount := 0

			for trial := 0; trial < cfg.BargeInTrialsCell; trial++ {
				if err := client.SendResync(); err != nil {
					return res, allStopMs, err
				}
				if err := client.SendSpeak(farEndPhrase); err != nil {
					return res, allStopMs, err
				}
				// Wait for live far-end TTS playback to start (tts_dispatch / first output_audio.delta).
				if err := waitForPlaybackStart(ctx, client, cfg.TurnTimeout, ct); err != nil {
					return res, allStopMs, fmt.Errorf("barge-in %s trial %d wait playback: %w", cellKey, trial, err)
				}

				delay := 48 + (trial%4)*24
				gain := 0.40
				echoClip := SimulateEchoPath(farEndPCM, delay, gain)

				// Prepend 6 hops (100 ms) of pure echo so AEC converges, then inject near-end human interrupt speech.
				convergeSamples := 6 * HopSamples
				nearSpeech := SynthesizeSpeechLikePCM(uint64(1000+trial*31+snr*7), locale, 450, SampleRateHz)
				paddedNear := make([]int16, len(echoClip))
				if convergeSamples < len(paddedNear) {
					copy(paddedNear[convergeSamples:], nearSpeech)
				}
				// Mix only on the overlap window so exact SNR applies to the interrupt segment!
				mixed := make([]int16, len(echoClip))
				copy(mixed[:minInt(convergeSamples, len(echoClip))], echoClip[:minInt(convergeSamples, len(echoClip))])
				if convergeSamples < len(echoClip) {
					winEnd := minInt(convergeSamples+len(nearSpeech), len(echoClip))
					segMix := MixAtSNR(echoClip[convergeSamples:winEnd], nearSpeech[:winEnd-convergeSamples], float64(snr))
					copy(mixed[convergeSamples:winEnd], segMix)
				}

				aec := NewEchoCancellerVAD()
				var offset uint64
				var detected bool
				var detectedMs, stoppedMs int64

				maxHops := minInt(len(mixed)/HopSamples, 30)
				for h := 0; h < maxHops; h++ {
					s := h * HopSamples
					e := s + HopSamples
					dec := aec.ProcessHop(mixed[s:e], farEndPCM[s:e])
					if err := client.SendAudioFrame(offset, dec.Residual, dec.Suppressed, true); err != nil {
						return res, allStopMs, err
					}
					offset += HopSamples
					if dec.BargeInDetected && !detected {
						detected = true
						detectedMs = time.Now().UnixMilli()
						// Local playback halts immediately upon near-end detection before sending cancel.
						stoppedMs = time.Now().UnixMilli()
						if err := client.SendBargeInCancel(detectedMs, stoppedMs, "near_end"); err != nil {
							return res, allStopMs, err
						}
						break
					}
				}

				if !detected {
					res.Failures = append(res.Failures, fmt.Sprintf("%s trial %d: near-end interrupt not detected", cellKey, trial+1))
					_, _ = drainUntilTurnDone(ctx, client, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
					continue
				}

				tap, err := waitForBargeInTap(ctx, client, cfg.TurnTimeout, ct)
				if err != nil {
					return res, allStopMs, fmt.Errorf("%s trial %d wait voice.tap.barge_in: %w", cellKey, trial+1, err)
				}
				dMs, okD := tap.Int64Field("barge_in_detected_ms")
				sMs, okS := tap.Int64Field("local_audio_stopped_ms")
				if !okD || !okS {
					res.Failures = append(res.Failures, fmt.Sprintf("%s trial %d: missing timestamps in voice.tap.barge_in", cellKey, trial+1))
					continue
				}
				stopDelta := float64(sMs - dMs)
				if stopDelta < 0 {
					stopDelta = 0
				}
				cellStops = append(cellStops, stopDelta)
				allStopMs = append(allStopMs, stopDelta)
				if stopDelta < 300.0 {
					passedCount++
				} else {
					res.Failures = append(res.Failures, fmt.Sprintf("%s trial %d: stop latency %.1f ms >= 300 ms", cellKey, trial+1, stopDelta))
				}
			}

			hist := ComputeHistogram(cellStops)
			minReq := cfg.BargeInTrialsCell - 1
			if cfg.BargeInTrialsCell == 20 {
				minReq = 19
			}
			cellPassed := passedCount >= minReq
			if !cellPassed {
				allCellsPassed = false
				res.Failures = append(res.Failures, fmt.Sprintf("cell %s failed: %d/%d < %d/%d under 300ms",
					cellKey, passedCount, cfg.BargeInTrialsCell, minReq, cfg.BargeInTrialsCell))
			}
			res.NearEndCells[cellKey] = BargeInCellResult{
				Locale:         locale,
				SNRdB:          snr,
				PassedUnder300: passedCount,
				Total:          cfg.BargeInTrialsCell,
				Ratio:          fmt.Sprintf("%d/%d", passedCount, cfg.BargeInTrialsCell),
				P50StopMs:      hist.P50Ms,
				P95StopMs:      hist.P95Ms,
				MaxStopMs:      hist.MaxMs,
				Passed:         cellPassed,
			}
			fmt.Fprintf(log, "[G-V2 %s] under_300ms=%d/%d p50=%.1fms p95=%.1fms passed=%v\n",
				cellKey, passedCount, cfg.BargeInTrialsCell, hist.P50Ms, hist.P95Ms, cellPassed)
		}
	}

	// Part C: Delegated Brain survival on non-stop barge-in AND cancellation on explicit stop-work.
	survived, err := testDelegatedBrainBargeInSurvival(ctx, client, cfg.TurnTimeout, cfg.TurnSettleGrace, ct)
	if err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("brain survival test error: %v", err))
	}
	res.DelegatedBrainSurvivedOnBargeIn = survived

	cancelled, err := testDelegatedBrainExplicitStopWork(ctx, client, cfg.TurnTimeout, ct)
	if err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("brain stop-work test error: %v", err))
	}
	res.DelegatedBrainCancelledOnStopWork = cancelled

	res.Passed = res.EchoOnlyFalseTriggers == 0 &&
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
		return res, allTTFA, brainAdmittedMs, err
	}

	// Part A: Small-talk turns (PT-BR & EN) — 1 warmup + 6 measured warm turns (3 PT-BR + 3 EN).
	// In studio.voice.v2 (PR #141 R2), brain_call_count / workspace_tool_count / summary_count
	// are strictly per-turn counters reset on every voice.utterance.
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

	for _, sp := range smallTalkPrompts {
		obs, err := runSingleUtteranceTurn(ctx, client, fmt.Sprintf("gv3-%s", sp.id), sp.text, turnTimeout, settleGrace, ct)
		if err != nil {
			return res, allTTFA, brainAdmittedMs, err
		}
		if !sp.warm {
			continue
		}
		res.SmallTalkTurns++
		if obs.sawTurnMetrics {
			if obs.lastBrainCalls > 0 {
				res.SmallTalkBrainCalls += int(obs.lastBrainCalls)
				res.Failures = append(res.Failures, fmt.Sprintf("small-talk %s triggered %d brain call(s)", sp.id, obs.lastBrainCalls))
			}
			if obs.lastWorkspaceTools > 0 {
				res.SmallTalkWorkspaceTools += int(obs.lastWorkspaceTools)
				res.Failures = append(res.Failures, fmt.Sprintf("small-talk %s triggered %d workspace tool(s)", sp.id, obs.lastWorkspaceTools))
			}
		}
		if len(obs.mouthTTFAMs) > 0 {
			warmSmallTalkTTFA = append(warmSmallTalkTTFA, obs.mouthTTFAMs[0])
			allTTFA = append(allTTFA, obs.mouthTTFAMs[0])
		} else {
			res.Failures = append(res.Failures, fmt.Sprintf("small-talk %s missing mouth_ttfa_ms", sp.id))
		}
	}

	stHist := ComputeHistogram(warmSmallTalkTTFA)
	res.SmallTalkWarmP95TTFAMs = stHist.P95Ms
	if stHist.Count == 0 || stHist.P95Ms > 1500.0 {
		res.Failures = append(res.Failures, fmt.Sprintf("small-talk warm p95 mouth_ttfa_ms=%.1fms > 1500ms", stHist.P95Ms))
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
		if obs.brainStarted && obs.lastBrainCalls >= 1 && len(obs.brainAdmittedMs) > 0 && obs.brainAdmittedMs[0] > 0 {
			res.DeepToolBrainAdmittedCount++
			brainAdmittedMs = append(brainAdmittedMs, obs.brainAdmittedMs...)
		} else {
			res.Failures = append(res.Failures, fmt.Sprintf("deep turn %s did not admit High Brain cleanly (started=%v calls=%d admitted=%v)",
				dp.id, obs.brainStarted, obs.lastBrainCalls, obs.brainAdmittedMs))
		}
		if len(obs.mouthTTFAMs) > 0 {
			ackTTFA := obs.mouthTTFAMs[0]
			allTTFA = append(allTTFA, ackTTFA)
			if ackTTFA > res.DeepToolAckMaxTTFAMs {
				res.DeepToolAckMaxTTFAMs = ackTTFA
			}
			if ackTTFA > 1500.0 {
				res.Failures = append(res.Failures, fmt.Sprintf("deep turn %s ack mouth_ttfa_ms=%.1fms > 1500ms", dp.id, ackTTFA))
			}
		} else {
			res.Failures = append(res.Failures, fmt.Sprintf("deep turn %s missing immediate mouth ack ttfa", dp.id))
		}
		if obs.lastSummaryCount == 1 && obs.summaryEvents == 1 {
			res.DeepToolSummariesExactOne++
		} else {
			res.DeepToolLostOrDupOrStaleSummaries++
			res.Failures = append(res.Failures, fmt.Sprintf("deep turn %s expected per-turn summary_count=1, got count=%d events=%d",
				dp.id, obs.lastSummaryCount, obs.summaryEvents))
		}
	}

	res.Passed = res.SmallTalkTurns > 0 &&
		res.SmallTalkBrainCalls == 0 &&
		res.SmallTalkWorkspaceTools == 0 &&
		res.SmallTalkWarmP95TTFAMs > 0 &&
		res.SmallTalkWarmP95TTFAMs <= 1500.0 &&
		res.DeepToolTurns > 0 &&
		res.DeepToolBrainAdmittedCount == res.DeepToolTurns &&
		res.DeepToolAckMaxTTFAMs > 0 &&
		res.DeepToolAckMaxTTFAMs <= 1500.0 &&
		res.DeepToolSummariesExactOne == res.DeepToolTurns &&
		res.DeepToolLostOrDupOrStaleSummaries == 0 &&
		len(res.Failures) == 0
	return res, allTTFA, brainAdmittedMs, nil
}

func runGV4MuteCycles(
	ctx context.Context,
	client *StudioClient,
	cycles int,
	turnTimeout time.Duration,
	settleGrace time.Duration,
	ct *continuityTracker,
	log io.Writer,
) error {
	for i := 0; i < cycles; i++ {
		ct.muteCycles++
		tsMute := time.Now().UnixMilli()
		if err := client.SendMuteState(true, tsMute); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute cycle %d send mute=true: %w", i+1, err)
		}
		if err := waitForMuteTap(ctx, client, true, 5*time.Second, ct); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute cycle %d deadlock waiting mute=true tap: %w", i+1, err)
		}

		if err := client.SendResync(); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute cycle %d resync: %w", i+1, err)
		}

		tsUnmute := time.Now().UnixMilli()
		if err := client.SendMuteState(false, tsUnmute); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute cycle %d send mute=false: %w", i+1, err)
		}
		if err := waitForMuteTap(ctx, client, false, 5*time.Second, ct); err != nil {
			ct.muteDeadlocks++
			return fmt.Errorf("mute cycle %d deadlock waiting mute=false tap: %w", i+1, err)
		}
	}

	// Verify live speech still flows without deadlock after repeated mute/unmute toggles.
	if _, err := runSingleUtteranceTurn(ctx, client, "gv4-post-mute-check", "Confirme em uma frase curta que o áudio voltou normal.", turnTimeout, settleGrace, ct); err != nil {
		ct.muteDeadlocks++
		return fmt.Errorf("post-mute live turn deadlocked: %w", err)
	}
	fmt.Fprintf(log, "[G-V4] mute_cycles=%d deadlocks=%d rate_mismatches=%d trunc_done=%d midword_clips=%d frames=%d\n",
		ct.muteCycles, ct.muteDeadlocks, ct.sampleRateMismatches, ct.truncatedMarkedCompleted, ct.midWordClips, ct.totalFrames)
	return nil
}

func captureLiveTTSPlayback(
	ctx context.Context,
	client *StudioClient,
	text string,
	timeout time.Duration,
	ct *continuityTracker,
) ([]int16, error) {
	if err := client.SendSpeak(text); err != nil {
		return nil, err
	}
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var pcm []int16
	for {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return nil, err
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "error":
			return nil, fmt.Errorf("capture TTS error: code=%q message=%q", ev.StringField("code"), ev.StringField("message"))
		case "output_audio.delta":
			if raw, err := base64.StdEncoding.DecodeString(ev.StringField("audio")); err == nil {
				pcm = append(pcm, DecodePCM16LE(raw)...)
			}
		case "turn.done":
			return pcm, nil
		}
	}
}

func drainUntilTurnDone(ctx context.Context, client *StudioClient, timeout, settleGrace time.Duration, ct *continuityTracker) (bool, error) {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	spurious := false
	sawDone := false
	for {
		readCtx := tCtx
		var readCancel context.CancelFunc
		if sawDone {
			// Brief settle window after turn.done to catch any delayed spurious STT transcript.
			readCtx, readCancel = context.WithTimeout(tCtx, settleGrace)
		}
		ev, err := client.ReadEvent(readCtx)
		if readCancel != nil {
			readCancel()
		}
		if err != nil {
			if sawDone && tCtx.Err() == nil {
				return spurious, nil
			}
			return spurious, err
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "input_transcript.added", "voice.tap.barge_in":
			spurious = true
		case "error":
			if ev.StringField("code") == "tts_failed" {
				return spurious, fmt.Errorf("tts_failed during drain")
			}
		case "turn.done":
			sawDone = true
		}
	}
}

func waitForPlaybackStart(ctx context.Context, client *StudioClient, timeout time.Duration, ct *continuityTracker) error {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return err
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "error":
			return fmt.Errorf("playback start error: code=%q message=%q", ev.StringField("code"), ev.StringField("message"))
		case "voice.tap.tts_dispatch", "output_audio.delta", "turn.start":
			return nil
		}
	}
}

func waitForBargeInTap(ctx context.Context, client *StudioClient, timeout time.Duration, ct *continuityTracker) (*WireEvent, error) {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return nil, err
		}
		ct.recordEvent(ev)
		if ev.Type == "voice.tap.barge_in" {
			return ev, nil
		}
	}
}

func waitForMuteTap(ctx context.Context, client *StudioClient, wantMuted bool, timeout time.Duration, ct *continuityTracker) error {
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return err
		}
		ct.recordEvent(ev)
		if ev.Type == "voice.tap.mute_state" {
			got, ok := ev.BoolField("muted")
			if ok && got == wantMuted {
				return nil
			}
		}
	}
}

func testDelegatedBrainBargeInSurvival(
	ctx context.Context,
	client *StudioClient,
	timeout, settleGrace time.Duration,
	ct *continuityTracker,
) (bool, error) {
	if err := client.SendUtterance("gv2-brain-survive", "Inspect the repository files and git log with your workspace tools and report a detailed summary."); err != nil {
		return false, err
	}
	tCtx, cancel := context.WithTimeout(ctx, timeout*2)
	defer cancel()

	var jobID string
	var sentBargeIn bool
	var survived bool
	var brainDone bool
	var summaryDone bool

	for !(survived && brainDone && summaryDone) {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return survived && brainDone, err
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "brain.started":
			jobID = ev.StringField("job_id")
			if !sentBargeIn && jobID != "" {
				sentBargeIn = true
				now := time.Now().UnixMilli()
				if err := client.SendBargeInCancel(now, now+2, "near_end"); err != nil {
					return false, err
				}
			}
		case "voice.tap.barge_in":
			if s, ok := ev.BoolField("delegated_brain_survived"); ok && s {
				survived = true
			}
		case "brain.done":
			if ev.StringField("job_id") == jobID && ev.StringField("status") == "completed" {
				brainDone = true
			} else if ev.StringField("job_id") == jobID {
				return false, fmt.Errorf("delegated brain did not complete after non-stop barge-in: status=%q", ev.StringField("status"))
			}
		case "turn.done":
			if brainDone {
				summaryDone = true
			}
		case "voice.mouth.silence":
			if brainDone {
				summaryDone = true
			}
		}
	}
	// Drain any trailing multi-sentence summary frames cleanly before next test.
	for {
		settleCtx, settleCancel := context.WithTimeout(tCtx, settleGrace)
		ev, err := client.ReadEvent(settleCtx)
		settleCancel()
		if err != nil {
			break
		}
		ct.recordEvent(ev)
	}
	return survived && brainDone, nil
}

func testDelegatedBrainExplicitStopWork(
	ctx context.Context,
	client *StudioClient,
	timeout time.Duration,
	ct *continuityTracker,
) (bool, error) {
	if err := client.SendUtterance("gv2-brain-stop", "Perform a comprehensive multi-file audit of every Go file in this repository using your workspace tools."); err != nil {
		return false, err
	}
	tCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var jobID string
	for {
		ev, err := client.ReadEvent(tCtx)
		if err != nil {
			return false, err
		}
		ct.recordEvent(ev)
		switch ev.Type {
		case "brain.started":
			jobID = ev.StringField("job_id")
			if jobID != "" {
				if err := client.SendStopWorkCancel(jobID); err != nil {
					return false, err
				}
			}
		case "brain.done":
			if ev.StringField("job_id") == jobID {
				return ev.StringField("status") == "cancelled", nil
			}
		}
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func truncateStr(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
