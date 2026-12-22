package voicegate

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

const (
	testValidGitSHA = "a6779ac3b768b14baf296b809be38450b821c06e"
	testSigningKey  = "voice-gate-unit-test-hmac-key-2026"
)

func init() { _ = os.Setenv("VOICE_GATE_TEST_SIGNING_KEY", testSigningKey) }

type protocolTestFaults struct {
	rejectAudioUnconfigured          bool
	leakShorthandInGV1               bool
	silentGV1Prompts                 bool
	emptySpokenTextInGV1             bool
	partialFirstReply                bool
	gv1ExtraPostWaitSentence         bool
	reversedBargeInTimestamps        bool
	wrongClearCue999999              bool
	unrelatedTapTimes12              bool
	silent3sEchoBuffer               bool
	transcriptDuringBuffering        bool
	oneSampleEpochlessTranscript     bool
	secondBrainStartedSwap           bool
	clearedEpochSummaryPCM           bool
	staleAudioAfterBargeIn           bool
	slowBargeInCount                 int
	asrFailedOnSpeech                bool
	silentPostMuteRecovery           bool
	nonMonotonicMuteTs               bool
	silentBrainSurvival              bool
	brainSurviveNotDelegated         bool
	realisticBurstyTTS               bool
	prematureEmptyStopWorkCancel     bool
	staleEpochEvent                  bool
	multiSentenceSecondLeak          bool
	eofDuringSettle                  bool
	omitTurnMetricsFields            bool
	deepJobFailedAndMismatched       bool
	duplicateNumericTTFA             bool
	failedBrainTool                  bool
	unrelatedAdmittedJobAndEmptySumm bool
	acceptDuplicateUtterance         bool
	replayAdvancesEpochSilence       bool
	emitStaleSupersededSummary       bool
	wrongSampleRate                  bool
	truncatedMarkedDone              bool
	omitTurnStart                    bool
	twoSamplePCM                     bool
	singleFrameAcrossDispatches      bool
	seqGapInAudioDelta               bool
	unalignedPCMBytes                bool
	midWordVADFragmentation          bool
	// Astra Round 3 bypasses + Live Run #4 regressions:
	tamperedStopTimePlus300       bool
	identicalFarAndNearPCM        bool
	silentTailMicSpan             bool
	brainSurviveNoAckSilentHead   bool
	truncatedSecondSentenceNoDone bool
	supersessionUnrelatedSpoken   bool
	mismatchedToolCompletionName  bool
	lateSecondCueTTFA             bool
	gv1WaitEllipsisTwoSentences   bool
	clickPlusZerosPCM             bool
	delegatedGV1Turn              bool
	raiiTruncAfterBargeIn         bool
	// Astra Round 4 micro-findings + Part B multi-pause enumeration faults:
	brainSurviveThreeSpikes        bool
	interleavedCompletionBA        bool
	cue2PCMFirstWithCue1TTFA       bool
	gv1WaitNBSPTwoSentences        bool
	quarterActive5msBlocksPCM      bool
	delegatedGV1AckNoPCM           bool
	delegatedGV1FailedOnlyAck      bool
	prematureMidListEndpoint       bool
	prematureIncompleteClauseReply bool
	// Astra Round 5 findings + Part A multi-cue real-speech regressions:
	gv4EnumTTSClauseError              bool
	gv4DelayedCandidateEndsBeforeSeg4  bool
	gv4ExtraSplitFragment              bool
	gv4SilentDropIncompleteClauses     bool
	gv4DuplicateReplyOnFinal           bool
	gv4DirectPlusDelegatedOnFinal      bool
	gv4GenericReplyMissingFamily       bool
	brainSurviveIsolatedHops100msApart bool
	dispatchABPCMbaCompletionAB        bool
	duplicateAckOverwritesUnspoken     bool
	gv2UnrelatedFarEndSentence         bool
	multiCueFirstQuietThenStrong       bool
	// Astra Round 6 findings regressions:
	gv4CandidateDuringHold1          bool
	gv4CandidateDuringQuietHold1     bool
	gv4CandidateDuringFinalReply     bool
	gv4HoldBeforeClearEpochOrder     bool
	gv4AudioReplyWeatherAnswer       bool
	gv4AudioReplyOrphanJobSummary    bool
	gv4FinalReplyOrphanBrainSummary  bool
	crossPhaseAckSummaryPCMInversion bool
	// Astra Round 7 / Round 8 polish regressions:
	gv4HoldSkippedEpochNPlus2  bool
	gv4AudioReplyWeather35To43 bool
	gv4FinalReplyWeather35To43 bool
	// Round 9 polish regressions (swapped ages + G-V2 playback abort cell telemetry):
	gv4AudioReplySwappedAges bool
	gv4FinalReplySwappedAges bool
	gv2PartBSilentCue        bool
	gv2PartBUnalignedPCM     bool
}

func testIsIncompleteSpokenClause(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, "!") {
		return false
	}
	if strings.HasSuffix(trimmed, ",") || strings.HasSuffix(trimmed, "...") || strings.HasSuffix(trimmed, "…") || strings.HasSuffix(trimmed, "-") {
		return true
	}
	clean := strings.ToLower(strings.TrimSpace(strings.TrimRight(trimmed, ".,;:")))
	words := strings.Fields(clean)
	if len(words) == 0 || len(words) > 14 {
		return false
	}
	switch words[len(words)-1] {
	case "e", "ou", "mas", "com", "de", "da", "do", "para", "pra", "em", "que", "porque", "então", "tenho", "tem", "and", "or", "but", "with", "for":
		return true
	}
	return false
}

type pcmCacheKey struct {
	phrase     string
	durationMs int
}

var testPhrasePCMCache sync.Map

func pcmForPhrase(phrase string, durationMs int) []int16 {
	key := pcmCacheKey{phrase: phrase, durationMs: durationMs}
	if cached, ok := testPhrasePCMCache.Load(key); ok {
		return cached.([]int16)
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(phrase))
	seed := h.Sum64()
	locale := "pt-BR"
	if strings.Contains(strings.ToLower(phrase), "hold") ||
		strings.Contains(strings.ToLower(phrase), "excuse") ||
		strings.Contains(strings.ToLower(phrase), "wait") ||
		strings.Contains(strings.ToLower(phrase), "sorry") ||
		strings.Contains(strings.ToLower(phrase), "voice") {
		locale = "en"
	}
	pcm := SynthesizeSpeechLikePCM(seed, locale, durationMs, SampleRateHz)
	testPhrasePCMCache.Store(key, pcm)
	return pcm
}

// startTestStudioV2Server spawns a deterministic studio.voice.v2 wire-protocol test harness
// strictly for Go unit-testing the runner's parsers, epoch tracking, G-V1..G-V5 checks, and
// fail-closed behavior. Never used for live gate verdicts.
func startTestStudioV2Server(t *testing.T, faults protocolTestFaults) *httptest.Server {
	t.Helper()

	handler := websocket.Handler(func(ws *websocket.Conn) {
		send := func(v map[string]any) {
			b, _ := json.Marshal(v)
			_ = websocket.Message.Send(ws, string(b))
		}
		recv := func() (map[string]any, bool) {
			var raw string
			if err := websocket.Message.Receive(ws, &raw); err != nil {
				return nil, false
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				return nil, false
			}
			return m, true
		}

		send(map[string]any{
			"type": "session.started",
			"session": map[string]any{
				"id":          "test_sess",
				"sample_rate": SampleRateHz,
				"stt_enabled": true,
				"tts_enabled": true,
			},
		})

		var (
			epoch             uint64
			cue               uint64 = 1
			brainCalls        uint64
			toolCalls         uint64
			summaries         uint64
			activeBrainID     string
			supersededJobID   string
			emitSampleRate    = SampleRateHz
			acceptedUtts      = make(map[string]bool)
			pendingCandidates = make(map[string]uint64)
			candSeq           int
			bargeInCount      int
			muteTapsEmitted   int
			dispatchesSent    int
			speakCount        int
			pendingRAIIEpoch  uint64
			pendingRAIICue    uint64
			pendingRAIISamps  int

			// Simple server-side VAD simulator for input_audio.append (54 hops = 900 ms matches R7 hang_frames=45).
			vadSpeaking     bool
			vadVoicedHops   int
			vadSilentHops   int
			vadStartSample  uint64
			vadTotalSamples uint64
			pendingClause   string
		)
		if faults.wrongSampleRate {
			emitSampleRate = 16000
		}

		emitTTS := func(text string, ttfa any) bool {
			dispatchesSent++
			curCue := cue
			cue++
			var pcm []int16
			if faults.realisticBurstyTTS {
				h := fnv.New64a()
				_, _ = h.Write([]byte(text))
				seed := h.Sum64()
				locale := "pt-BR"
				if strings.Contains(strings.ToLower(text), "hold") ||
					strings.Contains(strings.ToLower(text), "excuse") ||
					strings.Contains(strings.ToLower(text), "wait") ||
					strings.Contains(strings.ToLower(text), "sorry") ||
					strings.Contains(strings.ToLower(text), "voice") {
					locale = "en"
				}
				// Realistic TTS: 140-220ms leading silence + breath + bursty speech + micro-pause + tapered tail!
				pcm = synthesizeRealisticBurstySpeechPCM(seed, locale, 140+int(seed%3)*40, 8+int(seed%4))
			} else if speakCount > 20 || activeBrainID == "job-gv2-brain-survive" {
				pcm = pcmForPhrase(text, 1400)
			} else {
				pcm = pcmForPhrase(text, 700)
			}
			survivalAck := activeBrainID == "job-gv2-brain-survive"
			if survivalAck {
				// The runner barges in on this ack while its 1ms/hop sink is still playing, but it may first
				// process the whole cue, and the clip check at tts_complete can take ~100ms under -race:
				// longer than the 84ms the speech lasts. Trailing silence adds 600ms of playout and, unlike
				// more speech, costs that check almost nothing.
				pcm = append(pcm, make([]int16, 600*HopSamples)...)
			}
			if faults.gv2PartBSilentCue && speakCount == 21 {
				pcm = make([]int16, 40*HopSamples)
			}
			if faults.silent3sEchoBuffer && speakCount >= 1 && speakCount <= 20 {
				pcm = append(make([]int16, 180*HopSamples), pcm...)
			}
			if faults.identicalFarAndNearPCM && speakCount > 20 {
				pcm = append(make([]int16, 1200), SynthesizeSpeechLikePCM(9101, "pt-BR", 700, SampleRateHz)...)
			}
			if faults.brainSurviveNoAckSilentHead && activeBrainID == "job-gv2-brain-survive" {
				pcm = append(make([]int16, 2400), pcm...)
			}
			if faults.brainSurviveThreeSpikes && activeBrainID == "job-gv2-brain-survive" {
				pcm = make([]int16, 2400)
				pcm[0], pcm[400], pcm[800] = 5000, 5000, 5000
			}
			if faults.brainSurviveIsolatedHops100msApart && activeBrainID == "job-gv2-brain-survive" {
				// Astra R5 #3: 3 isolated full voiced hops arriving far apart (>hopInterval underruns)
				// with queued silence after the 3rd MUST NOT unlock sustained voiced playout!
				spokenOut := text
				send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": curCue, "spoken_text": spokenOut, "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": ttfa, "streaming": false})
				send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": curCue, "text": spokenOut})
				vHop := pcmForPhrase(text, 400)[4*HopSamples : 5*HopSamples]
				totalSent := 0
				for seq := 0; seq < 3; seq++ {
					chunk := append([]int16(nil), vHop...)
					if seq == 2 {
						chunk = append(chunk, make([]int16, 6*HopSamples)...)
					}
					send(map[string]any{
						"type": "output_audio.delta", "epoch": epoch, "turn_id": curCue, "seq": seq,
						"audio": base64.StdEncoding.EncodeToString(EncodePCM16LE(chunk)), "sample_rate": emitSampleRate,
					})
					totalSent += len(chunk)
					if seq < 2 {
						time.Sleep(250 * time.Millisecond) // the 1ms/hop sink must run dry in between, on a slow machine too
					}
				}
				send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": curCue, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": totalSent})
				send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": curCue, "samples": totalSent})
				return false
			}
			if faults.twoSamplePCM && dispatchesSent == 2 {
				pcm = []int16{200, -200}
			}
			if faults.clickPlusZerosPCM && dispatchesSent == 3 {
				pcm = make([]int16, 2400)
				pcm[0], pcm[1] = 5000, -5000
			}
			if faults.quarterActive5msBlocksPCM && dispatchesSent == 3 {
				pcm = make([]int16, 2400)
				for blk := 0; blk < 16; blk++ {
					base := blk * 120
					for i := 0; i < 15; i++ {
						pcm[base+i] = 1000
						pcm[base+15+i] = -1000
					}
				}
			}
			if faults.truncatedSecondSentenceNoDone && dispatchesSent == 2 {
				pcm = pcm[:2]
			}
			if faults.raiiTruncAfterBargeIn && speakCount > 20 && speakCount <= 25 && ttfa == nil {
				// Keep the open RAII cue long enough (~1.4s) so paced 1ms test sink doesn't drain before barge-in.
				pcm = append(append([]int16(nil), pcm...), pcm...)
			}
			pcmBytes := EncodePCM16LE(pcm)

			spokenOut := text
			if faults.emptySpokenTextInGV1 && dispatchesSent == 1 {
				spokenOut = ""
			}
			send(map[string]any{
				"type":           "voice.tap.tts_dispatch",
				"epoch":          epoch,
				"turn_id":        curCue,
				"spoken_text":    spokenOut,
				"sample_rate_hz": emitSampleRate,
				"mouth_ttfa_ms":  ttfa,
				"streaming":      false,
			})
			if !faults.omitTurnStart {
				send(map[string]any{
					"type":    "turn.start",
					"epoch":   epoch,
					"turn_id": curCue,
					"text":    spokenOut,
				})
			}

			sentSamples := len(pcm)
			if faults.singleFrameAcrossDispatches {
				if dispatchesSent == 1 {
					chunk := pcmBytes[:OutputChunkBytes]
					send(map[string]any{
						"type":        "output_audio.delta",
						"epoch":       epoch,
						"turn_id":     curCue,
						"seq":         0,
						"audio":       base64.StdEncoding.EncodeToString(chunk),
						"sample_rate": emitSampleRate,
					})
					sentSamples = OutputChunkSamples
				} else {
					sentSamples = 0
				}
			} else {
				chunkBytes := OutputChunkBytes
				if survivalAck {
					chunkBytes = len(pcmBytes) // one delta, so the sink cannot run dry between chunks
				}
				for seq, off := 0, 0; off < len(pcmBytes); seq, off = seq+1, off+chunkBytes {
					end := off + chunkBytes
					if end > len(pcmBytes) {
						end = len(pcmBytes)
					}
					chunk := pcmBytes[off:end]
					if (faults.unalignedPCMBytes || (faults.gv2PartBUnalignedPCM && speakCount == 21)) && seq == 0 && len(chunk) > 1 {
						chunk = chunk[:len(chunk)-1]
					}
					sendSeq := seq
					if faults.seqGapInAudioDelta && seq == 1 {
						sendSeq = 2
					}
					send(map[string]any{
						"type":        "output_audio.delta",
						"epoch":       epoch,
						"turn_id":     curCue,
						"seq":         sendSeq,
						"audio":       base64.StdEncoding.EncodeToString(chunk),
						"sample_rate": emitSampleRate,
					})
				}
			}
			if faults.raiiTruncAfterBargeIn && speakCount > 20 && speakCount <= 25 && ttfa == nil {
				pendingRAIIEpoch, pendingRAIICue, pendingRAIISamps = epoch, curCue, sentSamples
				return true
			}
			trunc := faults.truncatedMarkedDone || (faults.truncatedSecondSentenceNoDone && dispatchesSent == 2)
			send(map[string]any{
				"type":           "voice.tap.tts_complete",
				"epoch":          epoch,
				"turn_id":        curCue,
				"sample_rate_hz": emitSampleRate,
				"tts_truncated":  trunc,
				"samples":        sentSamples,
			})
			if !(faults.truncatedSecondSentenceNoDone && dispatchesSent == 2) {
				send(map[string]any{
					"type":    "turn.done",
					"epoch":   epoch,
					"turn_id": curCue,
					"samples": sentSamples,
				})
			}
			return false
		}

		emitMetrics := func(jobID any, admitted any, survived bool) {
			m := map[string]any{
				"type":                     "voice.tap.turn_metrics",
				"epoch":                    epoch,
				"job_id":                   jobID,
				"mouth_ttfa_ms":            nil,
				"brain_admitted_ms":        admitted,
				"delegated_brain_survived": survived,
			}
			if !faults.omitTurnMetricsFields {
				m["brain_call_count"] = brainCalls
				m["workspace_tool_count"] = toolCalls
				m["summary_count"] = summaries
			}
			send(m)
		}

		for {
			ev, ok := recv()
			if !ok {
				return
			}
			ty, _ := ev["type"].(string)
			switch ty {
			case "session.update":
				if faults.rejectAudioUnconfigured {
					send(map[string]any{"type": "error", "code": "audio_unconfigured", "message": "internal host 10.9.8.7:9999 failed"})
					return
				}
				send(map[string]any{
					"type":           "studio.ready",
					"mode":           "studio.voice.v2",
					"channel":        "voice_call",
					"local":          true,
					"sample_rate":    SampleRateHz,
					"sample_rate_hz": SampleRateHz,
					"streaming_tts":  false,
				})
			case "studio.start":
				send(map[string]any{"type": "studio.started", "mode": "studio.voice.v2"})
			case "session.close":
				return

			case "input_audio.resync":
				vadSpeaking = false
				vadVoicedHops = 0
				vadSilentHops = 0
				vadStartSample = 0
				vadTotalSamples = 0

			case "input_audio.append":
				b64, _ := ev["audio"].(string)
				raw, err := base64.StdEncoding.DecodeString(b64)
				if err != nil || len(raw) != HopBytes {
					continue
				}
				suppressed, _ := ev["suppressed"].(bool)
				overlap, _ := ev["overlap"].(bool)
				samples := DecodePCM16LE(raw)
				rms := ComputeRMS(samples)
				vadTotalSamples += HopSamples

				if !suppressed && rms > 300.0 {
					if !vadSpeaking {
						vadSpeaking = true
						vadStartSample = vadTotalSamples - HopSamples
					}
					vadVoicedHops++
					vadSilentHops = 0
					if faults.midWordVADFragmentation && vadVoicedHops == 6 {
						candSeq++
						cid := "cand-frag"
						pendingCandidates[cid] = epoch
						send(map[string]any{
							"type":         "input_transcript.added",
							"candidate_id": cid,
							"text":         "frag",
							"epoch":        epoch,
							"s_start":      vadStartSample,
							"s_end":        vadTotalSamples,
							"overlap":      overlap,
						})
					}
				} else if vadSpeaking {
					vadSilentHops++
					hangHops := 66 // ~1100 ms (matches PR #148 studio.rs hang_frames=55 @ 20 ms)
					if faults.prematureMidListEndpoint {
						hangHops = 30 // ~500 ms premature endpointing fault
					}
					if vadSilentHops >= hangHops {
						vadSpeaking = false
						if vadVoicedHops >= 4 {
							if faults.asrFailedOnSpeech {
								send(map[string]any{"type": "error", "code": "asr_failed", "epoch": epoch})
							} else {
								candSeq++
								cid := "cand-" + strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "") + "-" + string(rune('a'+candSeq%26))
								pendingCandidates[cid] = epoch
								candText := "Confirme que o áudio voltou normal."
								if vadTotalSamples >= 200*HopSamples {
									candText = "Eu tenho quarenta e três anos e minha esposa tem trinta e cinco e dois filhos em Recife."
								}
								candMsg := map[string]any{
									"type":         "input_transcript.added",
									"candidate_id": cid,
									"text":         candText,
									"epoch":        epoch,
									"s_start":      vadStartSample,
									"s_end":        vadTotalSamples,
									"overlap":      overlap,
								}
								if faults.oneSampleEpochlessTranscript {
									candMsg["s_start"] = 0
									candMsg["s_end"] = 1
									delete(candMsg, "epoch")
								}
								if faults.silentTailMicSpan {
									candMsg["s_start"] = vadTotalSamples - 24*HopSamples
								}
								if faults.gv4DelayedCandidateEndsBeforeSeg4 && vadTotalSamples >= 200*HopSamples {
									// Astra R5 G-V4 endpoint: delayed candidate ending before segment 4 (hop 210 of ~306).
									candMsg["s_end"] = uint64(210 * HopSamples)
								}
								send(candMsg)
								if faults.gv4ExtraSplitFragment && vadTotalSamples >= 200*HopSamples {
									candSeq++
									cid2 := "cand-extra-frag"
									pendingCandidates[cid2] = epoch
									send(map[string]any{
										"type": "input_transcript.added", "candidate_id": cid2, "text": "e dois filhos em Recife.",
										"epoch": epoch, "s_start": uint64(215 * HopSamples), "s_end": vadTotalSamples, "overlap": overlap,
									})
								}
							}
						}
						vadVoicedHops = 0
						vadSilentHops = 0
					}
				}

			case "voice.mute_state":
				muteTapsEmitted++
				muted, _ := ev["muted"].(bool)
				ts := ev["ts_ms"]
				if faults.nonMonotonicMuteTs && muteTapsEmitted == 2 {
					if f, ok := ts.(float64); ok {
						ts = f - 500
					}
				}
				send(map[string]any{
					"type":  "voice.tap.mute_state",
					"muted": muted,
					"ts_ms": ts,
				})

			case "studio.speak":
				speakCount++
				if pendingRAIICue > 0 {
					send(map[string]any{
						"type": "voice.tap.tts_complete", "epoch": pendingRAIIEpoch, "turn_id": pendingRAIICue,
						"sample_rate_hz": emitSampleRate, "tts_truncated": true, "samples": pendingRAIISamps,
					})
					pendingRAIICue = 0
				}
				if faults.transcriptDuringBuffering && speakCount >= 1 && speakCount <= 20 {
					send(map[string]any{"type": "input_transcript.added", "epoch": epoch, "candidate_id": "echo-buf", "text": "echo", "s_start": 0, "s_end": 400, "overlap": true})
				}
				txt, _ := ev["text"].(string)
				if faults.gv4EnumTTSClauseError && (txt == gv4EnumerationSpeakClauses[0] || txt == gv4EnumerationSpeakClauses[1]) {
					send(map[string]any{"type": "error", "code": "tts_failed", "epoch": epoch})
					continue
				}
				if faults.gv2UnrelatedFarEndSentence && speakCount > 20 && countSpokenSentences(txt) == 3 {
					emitTTS("Esta frase não tem relação alguma com o texto solicitado.", nil)
					continue
				}
				sents := splitSpokenSentences(txt)
				if len(sents) == 0 {
					sents = []string{txt}
				}
				for sIdx, sent := range sents {
					if faults.multiCueFirstQuietThenStrong && len(sents) == 3 && sIdx == 0 {
						// Cue 1 is quiet (RMS ~250, below strong echo window threshold) while cues 2-3 are strong speech.
						curCue := cue
						cue++
						dispatchesSent++
						qPCM := make([]int16, 28*HopSamples)
						base := pcmForPhrase(sent, 500)
						for i := range qPCM {
							if i < len(base) {
								qPCM[i] = int16(float64(base[i]) * 0.10)
							}
						}
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": curCue, "spoken_text": sent, "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": nil, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": curCue, "text": sent})
						qBytes := EncodePCM16LE(qPCM)
						for seq, off := 0, 0; off < len(qBytes); seq, off = seq+1, off+OutputChunkBytes {
							end := min(off+OutputChunkBytes, len(qBytes))
							send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": curCue, "seq": seq, "audio": base64.StdEncoding.EncodeToString(qBytes[off:end]), "sample_rate": emitSampleRate})
						}
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": curCue, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(qPCM)})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": curCue, "samples": len(qPCM)})
						continue
					}
					if emitTTS(sent, nil) {
						break
					}
				}

			case "response.cancel":
				cancelBrain, _ := ev["cancel_brain"].(bool)
				resetInput, _ := ev["reset_input"].(bool)
				isBargeIn, _ := ev["barge_in"].(bool)
				if resetInput {
					vadSpeaking, vadVoicedHops, vadSilentHops, vadStartSample, vadTotalSamples = false, 0, 0, 0, 0
				}
				if cancelBrain {
					targetJob, _ := ev["job_id"].(string)
					if activeBrainID != "" && targetJob == activeBrainID {
						if faults.gv4HoldSkippedEpochNPlus2 {
							// Astra R7 #3a: skipped epoch N+2 on output_audio.cleared MUST fail!
							epoch += 2
						} else {
							epoch++
						}
						send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": cue - 1})
						jid := activeBrainID
						if faults.secondBrainStartedSwap {
							jid = "other-job"
							send(map[string]any{"type": "brain.started", "epoch": epoch, "job_id": jid})
						}
						activeBrainID = ""
						send(map[string]any{
							"type":    "brain.done",
							"job_id":  jid,
							"status":  "cancelled",
							"content": "",
						})
					}
				} else {
					survived := activeBrainID != ""
					oldEpoch := epoch
					epoch++
					clearCue := cue - 1
					if faults.wrongClearCue999999 && isBargeIn {
						clearCue = 999999
					}
					if !survived && isBargeIn && faults.slowBargeInCount > 0 && bargeInCount < faults.slowBargeInCount {
						time.Sleep(310 * time.Millisecond)
					}
					send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": clearCue})
					if !isBargeIn {
						continue
					}
					dMs := ev["barge_in_detected_ms"]
					sMs := ev["local_audio_stopped_ms"]
					if faults.unrelatedTapTimes12 {
						dMs = 1
						sMs = 2
					}
					if !survived {
						bargeInCount++
						if faults.reversedBargeInTimestamps && bargeInCount == 1 {
							if f, ok := dMs.(float64); ok {
								sMs = f - 25
							}
						}
						if faults.tamperedStopTimePlus300 && bargeInCount == 1 {
							if f, ok := dMs.(float64); ok {
								sMs = f + 300
							}
						}
					}
					send(map[string]any{
						"type":                     "voice.tap.barge_in",
						"epoch":                    epoch,
						"barge_in_detected_ms":     dMs,
						"local_audio_stopped_ms":   sMs,
						"vad_trigger_source":       ev["vad_trigger_source"],
						"delegated_brain_survived": survived,
					})
					if faults.staleAudioAfterBargeIn && !survived && bargeInCount == 1 {
						// Emit stale audio from oldEpoch AFTER output_audio.cleared!
						stalePCM := EncodePCM16LE(make([]int16, OutputChunkSamples))
						send(map[string]any{
							"type":        "output_audio.delta",
							"epoch":       oldEpoch,
							"turn_id":     cue - 1,
							"seq":         99,
							"audio":       base64.StdEncoding.EncodeToString(stalePCM),
							"sample_rate": emitSampleRate,
						})
					}
					if survived {
						jid := activeBrainID
						activeBrainID = ""
						toolCalls++
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "read_file", "status": "running"})
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "read_file", "status": "done"})
						send(map[string]any{"type": "brain.done", "job_id": jid, "status": "completed", "content": "Repository verified clean."})
						if faults.silentBrainSurvival {
							send(map[string]any{"type": "voice.mouth.silence", "epoch": epoch, "job_id": jid})
							continue
						}
						summaries++
						summaryText := "Verifiquei o repositório e está tudo organizado e limpo."
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": jid, "text": summaryText})
						emitMetrics(jid, nil, true)
						if faults.clearedEpochSummaryPCM {
							epoch = oldEpoch
						}
						emitTTS(summaryText, nil)
						if faults.clearedEpochSummaryPCM {
							epoch = oldEpoch + 1
						}
					}
				}

			case "voice.utterance":
				uttID, _ := ev["utterance_id"].(string)
				cid, _ := ev["candidate_id"].(string)
				txt, _ := ev["text"].(string)
				if !faults.acceptDuplicateUtterance && acceptedUtts[uttID] {
					if faults.replayAdvancesEpochSilence {
						if faults.gv4HoldSkippedEpochNPlus2 {
							// Astra R7 #3a: skipped epoch N+2 on output_audio.cleared MUST fail!
							epoch += 2
						} else {
							epoch++
						}
						send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": cue - 1})
						send(map[string]any{"type": "voice.mouth.silence", "epoch": epoch})
					}
					continue
				}
				acceptedUtts[uttID] = true

				// Mirror R9 studio.rs:1519-1540 semantic incomplete-clause hold for G-V4 enumeration probe.
				if strings.HasPrefix(uttID, "gv4-enum-") && !faults.prematureIncompleteClauseReply {
					combined := txt
					if pendingClause != "" {
						combined = pendingClause + " " + txt
						pendingClause = ""
					}
					if testIsIncompleteSpokenClause(combined) {
						pendingClause = combined
						if faults.gv4SilentDropIncompleteClauses {
							// Astra R5 G-V4 holds fault: silently drop without epoch advance or hold event!
							continue
						}
						if faults.gv4HoldBeforeClearEpochOrder {
							// Astra R6 #3: hold at N followed by clear at N+1 MUST fail!
							send(map[string]any{"type": "voice.mouth.silence", "epoch": epoch, "reason": "incomplete_clause_hold"})
							epoch++
							send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": cue - 1})
							continue
						}
						if faults.gv4HoldSkippedEpochNPlus2 {
							// Astra R7 #3a: skipped epoch N+2 on output_audio.cleared MUST fail!
							epoch += 2
						} else {
							epoch++
						}
						send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": cue - 1})
						if faults.gv4CandidateDuringHold1 && uttID == "gv4-enum-clause-1" {
							// Astra R6 #2: second current-epoch candidate during initial hold 1 loop MUST fail!
							send(map[string]any{
								"type": "input_transcript.added", "candidate_id": "cand-hold1-spurious",
								"text": "fragmento extra", "epoch": epoch, "s_start": 0, "s_end": 1600, "overlap": false,
							})
						}
						send(map[string]any{"type": "voice.mouth.silence", "epoch": epoch, "reason": "incomplete_clause_hold"})
						if faults.gv4CandidateDuringQuietHold1 && uttID == "gv4-enum-clause-1" {
							// Astra R6 #2: spurious candidate during quiet-hold settle loop MUST fail!
							send(map[string]any{
								"type": "input_transcript.added", "candidate_id": "cand-quiet-hold1-spurious",
								"text": "fragmento extra quiet", "epoch": epoch, "s_start": 0, "s_end": 1600, "overlap": false,
							})
						}
						continue
					}
					txt = combined
				}

				brainCalls = 0
				toolCalls = 0
				summaries = 0
				prevEp := epoch
				epoch++
				send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": cue - 1})

				if faults.staleEpochEvent && strings.HasPrefix(uttID, "gv1-002") {
					send(map[string]any{"type": "voice.mouth.reply", "epoch": prevEp, "job_id": nil, "text": "Stale event."})
					continue
				}

				if faults.prematureEmptyStopWorkCancel && uttID == "gv2-brain-stop" {
					send(map[string]any{"type": "brain.done", "job_id": "", "status": "cancelled", "content": ""})
					continue
				}

				if uttID == "gv3-supersede-old" {
					brainCalls++
					jid := "job-supersede-1"
					activeBrainID = jid
					supersededJobID = jid
					send(map[string]any{"type": "brain.started", "job_id": jid, "prompt": txt, "epoch": epoch})
					emitMetrics(jid, 85, true)
					ack := "Um instante, estou iniciando a auditoria."
					send(map[string]any{"type": "voice.mouth.ack", "epoch": epoch, "job_id": jid, "text": ack})
					emitTTS(ack, 200)
					continue
				}

				if uttID == "gv3-supersede-new" {
					reply := "Dois mais dois é igual a quatro."
					send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": reply})
					emitMetrics(nil, nil, false)
					if faults.supersessionUnrelatedSpoken {
						emitTTS("Apenas a resposta antiga.", 180)
					} else {
						emitTTS(reply, 180)
					}
					if supersededJobID != "" {
						oldJ := supersededJobID
						supersededJobID = ""
						activeBrainID = ""
						send(map[string]any{"type": "brain.done", "job_id": oldJ, "status": "completed", "content": "Old audit done."})
						if faults.emitStaleSupersededSummary {
							staleTxt := "Terminei a auditoria antiga."
							send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": oldJ, "text": staleTxt})
							emitTTS(staleTxt, 190)
						}
					}
					continue
				}

				if cid != "" && faults.silentPostMuteRecovery && strings.Contains(txt, "áudio voltou") {
					send(map[string]any{"type": "voice.mouth.silence", "epoch": epoch, "job_id": nil})
					continue
				}

				isDeep := strings.Contains(uttID, "deep-") || strings.Contains(uttID, "gv2-brain-") ||
					((faults.delegatedGV1Turn || faults.delegatedGV1AckNoPCM || faults.delegatedGV1FailedOnlyAck || faults.duplicateAckOverwritesUnspoken || faults.crossPhaseAckSummaryPCMInversion) && strings.HasPrefix(uttID, "gv1-002"))
				if faults.brainSurviveNotDelegated && uttID == "gv2-brain-survive" {
					isDeep = false
				}
				if isDeep {
					brainCalls++
					jid := "job-" + uttID
					activeBrainID = jid
					send(map[string]any{"type": "brain.started", "job_id": jid, "prompt": txt, "epoch": epoch})
					if faults.deepJobFailedAndMismatched && strings.Contains(uttID, "deep-") {
						emitMetrics(jid, 9000, true)
						activeBrainID = ""
						send(map[string]any{"type": "brain.done", "job_id": jid, "status": "failed", "content": ""})
						summaries++
						wrongSummary := "Resumo de outro trabalho."
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": "other-job-999", "text": wrongSummary})
						emitMetrics("other-job-999", nil, false)
						emitTTS(wrongSummary, 250)
						continue
					}
					if faults.delegatedGV1FailedOnlyAck && strings.HasPrefix(uttID, "gv1-002") {
						emitMetrics(jid, 95, true)
						ack := "Um instante, estou verificando isso agora."
						send(map[string]any{"type": "voice.mouth.ack", "epoch": epoch, "job_id": jid, "text": ack})
						emitTTS(ack, 220)
						activeBrainID = ""
						send(map[string]any{"type": "brain.done", "job_id": jid, "status": "failed", "content": ""})
						continue
					}
					if faults.crossPhaseAckSummaryPCMInversion && strings.HasPrefix(uttID, "gv1-002") {
						// Astra R6 #5: Dispatch ack then summary, play and finish summary before first ack PCM, then finish ack!
						emitMetrics(jid, 95, true)
						ack := "Um instante, estou verificando os arquivos do repositório."
						sumText := "Concluí a verificação do repositório e tudo está consistente."
						send(map[string]any{"type": "voice.mouth.ack", "epoch": epoch, "job_id": jid, "text": ack})
						ackCue, sumCue := cue, cue+1
						cue += 2
						dispatchesSent += 2
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": ackCue, "spoken_text": ack, "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": 220, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": ackCue, "text": ack})
						activeBrainID = ""
						toolCalls++
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "list_files", "status": "running"})
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "list_files", "status": "done"})
						send(map[string]any{"type": "brain.done", "job_id": jid, "status": "completed", "content": "Checked repo."})
						summaries++
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": jid, "text": sumText})
						emitMetrics(jid, nil, false)
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": sumCue, "spoken_text": sumText, "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": nil, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": sumCue, "text": sumText})
						pcmSum := EncodePCM16LE(pcmForPhrase(sumText, 300))
						pcmAck := EncodePCM16LE(pcmForPhrase(ack, 300))
						// Play and finish summary BEFORE first ack PCM!
						send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": sumCue, "seq": 0, "audio": base64.StdEncoding.EncodeToString(pcmSum), "sample_rate": emitSampleRate})
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": sumCue, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(pcmSum) / 2})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": sumCue, "samples": len(pcmSum) / 2})
						// Then play and finish ack!
						send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": ackCue, "seq": 0, "audio": base64.StdEncoding.EncodeToString(pcmAck), "sample_rate": emitSampleRate})
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": ackCue, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(pcmAck) / 2})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": ackCue, "samples": len(pcmAck) / 2})
						continue
					}
					admittedJob := jid
					if faults.unrelatedAdmittedJobAndEmptySumm && strings.Contains(uttID, "deep-") {
						admittedJob = "unrelated-job"
					}
					emitMetrics(admittedJob, 95, true)
					ack := "Um instante, estou verificando os arquivos do repositório para você."
					if faults.duplicateAckOverwritesUnspoken && strings.HasPrefix(uttID, "gv1-002") {
						// Astra R5 #4: First ack is unspoken, second ack for same job overwrites it!
						send(map[string]any{"type": "voice.mouth.ack", "epoch": epoch, "job_id": jid, "text": "Primeiro aviso nunca falado."})
					}
					if !(faults.brainSurviveNoAckSilentHead && jid == "job-gv2-brain-survive") {
						send(map[string]any{"type": "voice.mouth.ack", "epoch": epoch, "job_id": jid, "text": ack})
					}
					if !(faults.delegatedGV1AckNoPCM && strings.HasPrefix(uttID, "gv1-002")) {
						emitTTS(ack, 240)
					}

					if !strings.HasPrefix(uttID, "gv2-brain-") {
						activeBrainID = ""
						toolCalls++
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "list_files", "status": "running"})
						emitMetrics(jid, nil, false)
						toolDoneStatus := "done"
						if faults.failedBrainTool {
							toolDoneStatus = "error"
						}
						toolDoneName := "list_files"
						if faults.mismatchedToolCompletionName {
							toolDoneName = "unrelated"
						}
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": toolDoneName, "status": toolDoneStatus})
						send(map[string]any{"type": "brain.done", "job_id": jid, "status": "completed", "content": "Checked repo."})
						summaries++
						sumText := "Concluí a verificação do repositório e todos os módulos estão consistentes."
						if faults.unrelatedAdmittedJobAndEmptySumm {
							sumText = ""
						}
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": jid, "text": sumText})
						emitMetrics(jid, nil, false)
						var sumTTFA any = nil
						if faults.duplicateNumericTTFA {
							sumTTFA = 210
						}
						emitTTS(sumText, sumTTFA)
					}
				} else {
					if faults.silentGV1Prompts && strings.HasPrefix(uttID, "gv1-") && !strings.HasPrefix(uttID, "gv1-001") {
						send(map[string]any{"type": "voice.mouth.silence", "epoch": epoch, "job_id": nil})
						continue
					}
					if faults.multiSentenceSecondLeak && strings.HasPrefix(uttID, "gv1-001") {
						s1 := "Primeira frase limpa."
						s2 := "Segunda frase com vc agora."
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": s1 + " " + s2})
						emitMetrics(nil, nil, activeBrainID != "")
						emitTTS(s1, 200)
						time.Sleep(350 * time.Millisecond) // > 250ms settle gap!
						emitTTS(s2, nil)
						continue
					}

					spoken := "Perfeito, entendi o seu pedido e posso ajudar você agora mesmo."
					if lowTxt := strings.ToLower(txt); strings.Contains(lowTxt, "recife") && strings.Contains(lowTxt, "filhos") {
						if strings.Contains(lowTxt, "quarenta") && strings.Contains(lowTxt, "esposa") {
							spoken = "Que legal, anotei que você tem quarenta e três anos, sua esposa tem trinta e cinco e vocês têm dois filhos em Recife."
						} else {
							spoken = "Que legal saber sobre seus dois filhos em Recife."
						}
					}
					if faults.leakShorthandInGV1 && strings.HasPrefix(uttID, "gv1-001") {
						spoken = "Blz, posso ajudar vc agora com CPF 123.456.789-00."
					}
					if faults.gv1WaitEllipsisTwoSentences && strings.HasPrefix(uttID, "gv1-031") {
						spoken = "Um instante… Já tenho o resultado."
					}
					if faults.gv1WaitNBSPTwoSentences && strings.HasPrefix(uttID, "gv1-031") {
						spoken = "Um instante.\u00a0Já tenho o resultado."
					}
					if faults.gv4GenericReplyMissingFamily && uttID == "gv4-enum-clause-final" {
						spoken = "Que legal saber sobre seus dois filhos em Recife."
					}
					if faults.gv4AudioReplyWeatherAnswer && cid != "" && strings.Contains(strings.ToLower(txt), "recife") {
						spoken = "Hoje o tempo está ensolarado com máxima de vinte e oito graus."
					}
					if faults.gv4AudioReplyWeather35To43 && cid != "" && strings.Contains(strings.ToLower(txt), "recife") {
						spoken = "Hoje em Recife a temperatura varia de 35 a 43 graus."
					}
					if faults.gv4FinalReplyWeather35To43 && uttID == "gv4-enum-clause-final" {
						spoken = "Hoje em Recife a temperatura varia de 35 a 43 graus."
					}
					if faults.gv4AudioReplySwappedAges && cid != "" && strings.Contains(strings.ToLower(txt), "recife") {
						spoken = "Anotei que você tem 35 anos, sua esposa tem 43 e vocês têm dois filhos em Recife."
					}
					if faults.gv4FinalReplySwappedAges && uttID == "gv4-enum-clause-final" {
						spoken = "Anotei que você tem 35 anos, sua esposa tem 43 e vocês têm dois filhos em Recife."
					}
					if faults.gv4AudioReplyOrphanJobSummary && cid != "" && strings.Contains(strings.ToLower(txt), "recife") {
						// Astra R6 #3: unspoken orphan job reply alongside the direct reply MUST fail!
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": "orphan-job-42", "text": "Resumo órfão nunca falado."})
					}
					if faults.gv4FinalReplyOrphanBrainSummary && uttID == "gv4-enum-clause-final" {
						// Astra R6 #3: orphan voice.brain.summary on final enumeration reply MUST fail!
						send(map[string]any{"type": "voice.brain.summary", "epoch": epoch, "job_id": "orphan-brain-99", "text": "Resumo de trabalho não iniciado."})
					}
					if faults.gv4CandidateDuringFinalReply && uttID == "gv4-enum-clause-final" {
						// Astra R6 #2: spurious current-epoch candidate during final reply MUST fail!
						send(map[string]any{
							"type": "input_transcript.added", "candidate_id": "cand-final-spurious",
							"text": "fragmento final extra", "epoch": epoch, "s_start": 0, "s_end": 1600, "overlap": false,
						})
					}
					if faults.gv4DuplicateReplyOnFinal && uttID == "gv4-enum-clause-final" {
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": "Primeiro aviso."})
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": spoken})
						emitMetrics(nil, nil, false)
						emitTTS(spoken, 200)
						continue
					}
					if faults.gv4DirectPlusDelegatedOnFinal && uttID == "gv4-enum-clause-final" {
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": spoken})
						emitMetrics(nil, nil, false)
						emitTTS(spoken, 200)
						jid := "job-enum-unexpected"
						brainCalls++
						send(map[string]any{"type": "brain.started", "job_id": jid, "prompt": txt, "epoch": epoch})
						send(map[string]any{"type": "voice.mouth.ack", "epoch": epoch, "job_id": jid, "text": "Vou conferir isso."})
						emitTTS("Vou conferir isso.", nil)
						send(map[string]any{"type": "brain.done", "job_id": jid, "status": "completed", "content": "Done."})
						summaries++
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": jid, "text": "Resumo extra."})
						emitMetrics(jid, nil, false)
						emitTTS("Resumo extra.", nil)
						continue
					}
					if faults.dispatchABPCMbaCompletionAB && strings.HasPrefix(uttID, "gv1-001") {
						// Astra R5 #4: Dispatch A B, PCM B A, Completion A B MUST fail cue ordering!
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": "Primeira frase. Segunda frase."})
						emitMetrics(nil, nil, false)
						cueA, cueB := cue, cue+1
						cue += 2
						pcmA := EncodePCM16LE(pcmForPhrase("Primeira frase.", 300))
						pcmB := EncodePCM16LE(pcmForPhrase("Segunda frase.", 300))
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": cueA, "spoken_text": "Primeira frase.", "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": 200, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": cueA, "text": "Primeira frase."})
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": cueB, "spoken_text": "Segunda frase.", "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": nil, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": cueB, "text": "Segunda frase."})
						send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": cueB, "seq": 0, "audio": base64.StdEncoding.EncodeToString(pcmB), "sample_rate": emitSampleRate})
						send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": cueA, "seq": 0, "audio": base64.StdEncoding.EncodeToString(pcmA), "sample_rate": emitSampleRate})
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": cueA, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(pcmA) / 2})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": cueA, "samples": len(pcmA) / 2})
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": cueB, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(pcmB) / 2})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": cueB, "samples": len(pcmB) / 2})
						continue
					}
					if faults.interleavedCompletionBA && strings.HasPrefix(uttID, "gv1-001") {
						// Astra R4 #4: Reply "B A" with dispatch+PCM "A" then "B", completion pairs "B" then "A".
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": "Segunda frase. Primeira frase."})
						emitMetrics(nil, nil, false)
						cueA, cueB := cue, cue+1
						cue += 2
						pcmA := EncodePCM16LE(pcmForPhrase("Primeira frase.", 300))
						pcmB := EncodePCM16LE(pcmForPhrase("Segunda frase.", 300))
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": cueA, "spoken_text": "Primeira frase.", "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": 200, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": cueA, "text": "Primeira frase."})
						send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": cueA, "seq": 0, "audio": base64.StdEncoding.EncodeToString(pcmA), "sample_rate": emitSampleRate})
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": cueB, "spoken_text": "Segunda frase.", "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": nil, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": cueB, "text": "Segunda frase."})
						send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": cueB, "seq": 0, "audio": base64.StdEncoding.EncodeToString(pcmB), "sample_rate": emitSampleRate})
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": cueB, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(pcmB) / 2})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": cueB, "samples": len(pcmB) / 2})
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": cueA, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(pcmA) / 2})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": cueA, "samples": len(pcmA) / 2})
						continue
					}
					if faults.cue2PCMFirstWithCue1TTFA && strings.HasPrefix(uttID, "gv3-st-") {
						// Astra R4 #5: Cue 1 carries TTFA, but cue 2 delivers the first PCM delta before cue 1!
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": spoken + " Outro assunto."})
						emitMetrics(nil, nil, false)
						cue1, cue2 := cue, cue+1
						cue += 2
						pcm1 := EncodePCM16LE(pcmForPhrase(spoken, 300))
						pcm2 := EncodePCM16LE(pcmForPhrase("Outro assunto.", 300))
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": cue1, "spoken_text": spoken, "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": 200, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": cue1, "text": spoken})
						send(map[string]any{"type": "voice.tap.tts_dispatch", "epoch": epoch, "turn_id": cue2, "spoken_text": "Outro assunto.", "sample_rate_hz": emitSampleRate, "mouth_ttfa_ms": nil, "streaming": false})
						send(map[string]any{"type": "turn.start", "epoch": epoch, "turn_id": cue2, "text": "Outro assunto."})
						send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": cue2, "seq": 0, "audio": base64.StdEncoding.EncodeToString(pcm2), "sample_rate": emitSampleRate})
						send(map[string]any{"type": "output_audio.delta", "epoch": epoch, "turn_id": cue1, "seq": 0, "audio": base64.StdEncoding.EncodeToString(pcm1), "sample_rate": emitSampleRate})
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": cue1, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(pcm1) / 2})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": cue1, "samples": len(pcm1) / 2})
						send(map[string]any{"type": "voice.tap.tts_complete", "epoch": epoch, "turn_id": cue2, "sample_rate_hz": emitSampleRate, "tts_truncated": false, "samples": len(pcm2) / 2})
						send(map[string]any{"type": "turn.done", "epoch": epoch, "turn_id": cue2, "samples": len(pcm2) / 2})
						continue
					}
					if faults.truncatedSecondSentenceNoDone && strings.HasPrefix(uttID, "gv1-001") {
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": spoken + " Outro assunto."})
						emitMetrics(nil, nil, false)
						emitTTS(spoken, 220)
						emitTTS("Outro assunto.", nil)
						continue
					}
					if faults.lateSecondCueTTFA && strings.HasPrefix(uttID, "gv3-") {
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": spoken + " Outro assunto."})
						emitMetrics(nil, nil, false)
						emitTTS(spoken, nil)
						emitTTS("Outro assunto.", 220)
						continue
					}
					if faults.gv1ExtraPostWaitSentence && strings.HasPrefix(uttID, "gv1-031") {
						extra := "Outra frase depois de pedir para aguardar."
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": spoken + " " + extra})
						emitMetrics(nil, nil, activeBrainID != "")
						emitTTS(spoken, 220)
						emitTTS(extra, nil)
						continue
					}
					send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": spoken})
					emitMetrics(nil, nil, activeBrainID != "")
					if faults.partialFirstReply && strings.HasPrefix(uttID, "gv1-001") {
						emitTTS("Perfeito.", 220)
					} else {
						emitTTS(spoken, 220)
					}
					if faults.eofDuringSettle && strings.HasPrefix(uttID, "gv1-001") {
						_ = ws.Close()
						return
					}
				}
			}
		}
	})

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/live" {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	}))
}

func writeTestWAV24k(t *testing.T, path string, pcm []int16) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	data := EncodePCM16LE(pcm)
	hdr := struct {
		R      [4]byte
		RS     uint32
		W, F   [4]byte
		FS     uint32
		AF, CH uint16
		SR, BR uint32
		BA, BP uint16
		D      [4]byte
		DS     uint32
	}{[4]byte{'R', 'I', 'F', 'F'}, uint32(36 + len(data)), [4]byte{'W', 'A', 'V', 'E'}, [4]byte{'f', 'm', 't', ' '}, 16, 1, 1, SampleRateHz, SampleRateHz * 2, 2, 16, [4]byte{'d', 'a', 't', 'a'}, uint32(len(data))}
	var b strings.Builder
	_ = binary.Write(&b, binary.LittleEndian, hdr)
	if err := os.WriteFile(path, append([]byte(b.String()), data...), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testNearEndClipsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, c := range []struct {
		loc, f string
		seed   uint64
	}{
		{"pt-BR", "01.wav", 9101}, {"pt-BR", "02.wav", 9102}, {"en", "01.wav", 9201}, {"en", "02.wav", 9202},
	} {
		writeTestWAV24k(t, filepath.Join(dir, c.loc, c.f), SynthesizeSpeechLikePCM(c.seed, c.loc, 700, SampleRateHz))
	}
	return dir
}

func testWebEchoModule(t *testing.T) string {
	t.Helper()
	const r7Mod = "/home/namastex/workspace/repos/alex-harness-voice-v3/apps/web/src/lib/voiceEcho.ts"
	if _, err := os.Stat(r7Mod); err == nil {
		return r7Mod
	}
	p := filepath.Join(t.TempDir(), "voiceEcho.mjs")
	// Stand-in for hosts without that file. Like the real module it removes the rendered echo from
	// the microphone hop first, and only then looks for near-end speech in what is left: it finds
	// the echo delay by correlation and fits a 3-tap echo path to each hop by least squares.
	src := `const MAX_LAG = 160, TAPS = 3, HIST = MAX_LAG + TAPS;
const rms = (x) => Math.sqrt(x.reduce((sum, v) => sum + v * v, 0) / x.length);
export function speakerGuard() {
  let history = new Float64Array(HIST);
  return (mic, rendered) => {
    const n = mic.length, micRMS = rms(mic), ref = new Float64Array(HIST + n);
    ref.set(history);
    ref.set(rendered, HIST);
    history = ref.slice(n);
    let lag = 0, best = 0;
    for (let d = 0; d <= MAX_LAG; d++) {
      let dot = 0, energy = 1;
      for (let i = 0; i < n; i++) { const r = ref[HIST + i - d]; dot += mic[i] * r; energy += r * r; }
      const score = dot > 0 ? dot * dot / energy : 0;
      if (score > best) { best = score; lag = d; }
    }
    // Normal equations for mic[i] ~ sum over k of w[k] * ref[i - lag - k], solved by elimination.
    const at = (i, k) => ref[HIST + i - lag - k];
    const m = Array.from({ length: TAPS }, () => new Float64Array(TAPS + 1));
    for (let r = 0; r < TAPS; r++) {
      for (let c = 0; c < TAPS; c++) for (let i = 0; i < n; i++) m[r][c] += at(i, r) * at(i, c);
      for (let i = 0; i < n; i++) m[r][TAPS] += at(i, r) * mic[i];
      m[r][r] += 1;
    }
    for (let p = 0; p < TAPS; p++) for (let r = 0; r < TAPS; r++) {
      if (r === p) continue;
      const f = m[r][p] / m[p][p];
      for (let c = p; c <= TAPS; c++) m[r][c] -= f * m[p][c];
    }
    for (let i = 0; i < n; i++) {
      let echo = 0;
      for (let k = 0; k < TAPS; k++) echo += m[k][TAPS] / m[k][k] * at(i, k);
      mic[i] = Math.max(-32768, Math.min(32767, Math.round(mic[i] - echo)));
    }
    return { micRMS };
  };
}
export function doubleTalkDetector() {
  let run = 0;
  return { step({ residual, estimate }) {
    const left = rms(residual), nearEnd = left > 60 && left > 0.25 * estimate.micRMS;
    run = nearEnd ? run + 1 : 0;
    return { bargeIn: run >= 3, suppressed: !nearEnd };
  } };
}
`
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func testRunnerConfig(t *testing.T, wsURL, corpusPath, corpusSHA string) RunnerConfig {
	t.Helper()
	return RunnerConfig{
		WSURL:             wsURL,
		SigningKeyEnv:     "VOICE_GATE_TEST_SIGNING_KEY",
		CorpusPath:        corpusPath,
		ExpectedCorpusSHA: corpusSHA,
		AlexGitSHA:        testValidGitSHA,
		ModelID:           "Qwen/Qwen4-35B-A3B",
		TTSEndpoint:       "http://127.0.0.1:8000/v1/audio/speech",
		STTEndpoint:       "http://127.0.0.1:8001/v1/audio/transcriptions",
		NearEndClipsDir:   testNearEndClipsDir(t),
		WebEchoModule:     testWebEchoModule(t),
		ReceiptOut:        filepath.Join(t.TempDir(), "gv5-receipt.json"),
		AllowRemote:       true,
		TurnTimeout:       10 * time.Second,
		TurnSettleGrace:   15 * time.Millisecond,
		HopInterval:       1 * time.Millisecond,
		EchoControlTrials: MinEchoControlTrials,
		BargeInTrialsCell: MinBargeInTrialsCell,
		MuteToggleCycles:  6,
	}
}

// runGate calls Run and logs why the gate did not pass. A suite that fails, or a protocol that
// stops before a later suite starts, is otherwise visible only as a missing result.
func runGate(t *testing.T, ctx context.Context, cfg RunnerConfig) (*Receipt, []byte, error) {
	t.Helper()
	var progress strings.Builder
	cfg.Log = &progress
	receipt, signed, err := Run(ctx, cfg)
	s := receipt.Suites
	t.Logf("voice gate run: err=%v live_execution=%v failures: G-V1=%q G-V2=%q G-V3=%q G-V4=%q", err, receipt.LiveExecution,
		s.GV1.Failures, s.GV2.Failures, s.GV3.Failures, s.GV4.Failures)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("voice gate progress:\n%s", progress.String())
		}
	})
	return receipt, signed, err
}

func getCorpusForTest(t *testing.T) (path, sha string, isPinned bool) {
	t.Helper()
	const pinnedPath = "/var/tmp/eugenia-gv1-ptbr-spoken-corpus.jsonl"
	if _, err := os.Stat(pinnedPath); err == nil {
		if c, err := LoadCorpus(pinnedPath, ExpectedCorpusSHA256); err == nil && c.MatchesPinnedHash {
			return pinnedPath, ExpectedCorpusSHA256, true
		}
	}
	p, s := writeSyntheticCorpus(t, 40, 40, 40)
	return p, s, false
}

// fullRunLimit only ends a run that hangs: a full protocol run takes over a minute under -race.
const fullRunLimit = 10 * time.Minute

func TestRunnerFullProtocolPassPathWith20x6Matrix(t *testing.T) {
	corpusPath, sha, isPinned := getCorpusForTest(t)
	srv := startTestStudioV2Server(t, protocolTestFaults{})
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
	cfg := testRunnerConfig(t, wsURL, corpusPath, sha)

	ctx, cancel := context.WithTimeout(context.Background(), fullRunLimit)
	defer cancel()

	receipt, signed, err := runGate(t, ctx, cfg)
	if isPinned {
		if err != nil {
			t.Fatalf("Run failed unexpectedly on pinned corpus: %v (receipt=%+v)", err, receipt)
		}
		if !receipt.OverallPass || !receipt.LiveExecution {
			t.Fatalf("expected overall_pass=true & live=true, got pass=%v live=%v suites=%+v", receipt.OverallPass, receipt.LiveExecution, receipt.Suites)
		}
		if !receipt.Suites.GV1.Passed || !receipt.Suites.GV5.Passed {
			t.Fatalf("expected G-V1 and G-V5 pass, got G-V1=%+v G-V5=%+v", receipt.Suites.GV1, receipt.Suites.GV5)
		}
	} else {
		// Without pinned Eugenia corpus file, G-V1/G-V5 must refuse overall_pass=true,
		// while G-V2, G-V3, G-V4 must still pass completely!
		if receipt.OverallPass {
			t.Fatal("unpinned corpus must never emit overall_pass=true")
		}
	}

	if receipt.Suites.GV1.LivePromptsExecuted != 64 || receipt.Suites.GV1.TTSDispatchesInspected < 64 {
		t.Fatalf("expected 64 live prompts & >=64 non-empty dispatches, got exec=%d disp=%d",
			receipt.Suites.GV1.LivePromptsExecuted, receipt.Suites.GV1.TTSDispatchesInspected)
	}
	if !receipt.Suites.GV2.Passed || receipt.Suites.GV2.EchoOnlyTotal != 20 || receipt.Suites.GV2.EchoOnlyFalseTriggers != 0 ||
		!receipt.Suites.GV2.PositiveMicSpeechVerified || len(receipt.Suites.GV2.NearEndCells) != 6 ||
		!receipt.Suites.GV2.DelegatedBrainSurvivedOnBargeIn || !receipt.Suites.GV2.DelegatedBrainCancelledOnStopWork {
		t.Fatalf("unexpected G-V2 result: %+v", receipt.Suites.GV2)
	}
	if !receipt.Suites.GV3.Passed || !receipt.Suites.GV3.SupersessionVerified || !receipt.Suites.GV3.DuplicateUtteranceRejected {
		t.Fatalf("unexpected G-V3 result: %+v", receipt.Suites.GV3)
	}
	if !receipt.Suites.GV4.Passed || !receipt.Suites.GV4.PostMuteMicRecoveryVerified || !receipt.Suites.GV4.WordBoundaryVADVerified ||
		receipt.Suites.GV4.MidListPrematureInterruptions != 0 || !receipt.Suites.GV4.MultiPauseEnumerationVerified {
		t.Fatalf("unexpected G-V4 result: %+v", receipt.Suites.GV4)
	}
	if err := VerifyReceiptWithKey(signed, []byte(testSigningKey)); err != nil {
		t.Fatalf("VerifyReceiptWithKey failed: %v", err)
	}
}

func TestRunnerGV2PassesWithRealisticBurstyLeadingSilenceTTS(t *testing.T) {
	corpusPath, sha, _ := getCorpusForTest(t)
	srv := startTestStudioV2Server(t, protocolTestFaults{realisticBurstyTTS: true})
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
	cfg := testRunnerConfig(t, wsURL, corpusPath, sha)

	ctx, cancel := context.WithTimeout(context.Background(), fullRunLimit)
	defer cancel()

	receipt, signed, _ := runGate(t, ctx, cfg)
	if !receipt.Suites.GV2.Passed ||
		receipt.Suites.GV2.EchoOnlyFalseTriggers != 0 ||
		!receipt.Suites.GV2.PositiveMicSpeechVerified ||
		!receipt.Suites.GV2.DelegatedBrainSurvivedOnBargeIn ||
		!receipt.Suites.GV2.DelegatedBrainCancelledOnStopWork {
		t.Fatalf("expected G-V2 to PASS completely on realistic bursty/paused TTS with leading silence, got %+v", receipt.Suites.GV2)
	}
	for cellKey, cell := range receipt.Suites.GV2.NearEndCells {
		if !cell.Passed || cell.IntegrityFailures != 0 || cell.PassedUnder300 != 20 {
			t.Fatalf("cell %s failed on realistic bursty/paused TTS: %+v", cellKey, cell)
		}
	}
	if receipt.LatencyMs.BargeInStopMs.MaxMs <= 0 {
		t.Fatalf("expected non-zero observed wall-clock barge_in_stop_ms, got %+v", receipt.LatencyMs.BargeInStopMs)
	}
	if err := VerifyReceiptWithKey(signed, []byte(testSigningKey)); err != nil {
		t.Fatalf("VerifyReceiptWithKey failed: %v", err)
	}
}

func testWebEchoModuleWithUndetectedMisses(t *testing.T, missTrials int) string {
	t.Helper()
	baseMod := testWebEchoModule(t)
	p := filepath.Join(t.TempDir(), "voiceEchoMiss.mjs")
	baseJSON, _ := json.Marshal(baseMod)
	src := `import { pathToFileURL } from "node:url";
const base = await import(pathToFileURL(` + string(baseJSON) + `).href);
let calls = 0;
export function speakerGuard() { return base.speakerGuard(); }
export function doubleTalkDetector() {
  const id = calls++;
  const inner = base.doubleTalkDetector();
  // id 0 = initial load, id 1 = newWebEchoDetector init Reset(), id 2..21 = 20 echo trials, id 22+ = pt-BR/0dB near-end trials.
  if (id >= 22 && id < 22 + ` + string(rune('0'+missTrials)) + `) {
    return { step(arg) { const d = inner.step(arg); return { ...d, bargeIn: false }; } };
  }
  return inner;
}
`
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFamilyContextGroups(t *testing.T) {
	mustFail := []string{
		"Hoje em Recife a temperatura varia de 35 a 43 graus.",
		"Hoje em Recife varia de 35 a 43.",
		"Que legal saber sobre seus dois filhos em Recife.",
		"Você tem 43 anos e sua esposa 35 anos em Recife.",
		"Você tem 43 graus, sua esposa 35 graus e dois filhos em Recife.",
		"Anotei que você tem 35 anos, sua esposa tem 43 e vocês têm dois filhos em Recife.",
		"Anotei que você tem trinta e cinco anos, sua esposa tem quarenta e três e vocês têm dois filhos em Recife.",
		"Sua esposa tem 43 anos e você tem 35 anos, com dois filhos em Recife.",
		"43 anos para sua esposa, 35 anos para você e dois filhos em Recife.",
		"35 anos para você e 43 anos para sua esposa e dois filhos em Recife.",
		"Trinta e cinco anos para você e quarenta e três anos para sua esposa e dois filhos em Recife.",
		"Você tem 35 anos e sua esposa, 43 anos. Vocês têm dois filhos em Recife.",
		"Sua esposa tem 43 anos e você, 35 anos. Vocês têm dois filhos em Recife.",
		"43 anos para você, 35 anos e dois filhos em Recife.",
		"Quarenta e três anos para você, 35 anos e dois filhos em Recife.",
		"Sua esposa mora em Recife e tem 43 anos. Você tem 35 anos e dois filhos.",
		"Você mora em Recife e tem 35 anos. Sua esposa tem 43 anos e dois filhos.",
		"Você tem 35 anos e sua esposa mora em Recife e tem 43 anos, com dois filhos.",
		"Você tem dois filhos em Recife e 43 anos para sua esposa. Você tem 35 anos.",
	}
	for _, s := range mustFail {
		if got := familyContextGroups(s); got >= 3 {
			t.Fatalf("expected familyContextGroups(%q) < 3, got %d", s, got)
		}
	}
	mustPass := []string{
		"Perfeito, confirmei você com 43 anos, sua esposa com 35 anos e seus dois filhos em Recife.",
		"Confirmei você com 43 anos, sua esposa com 35 anos e dois filhos em Recife.",
		"Que legal, anotei que você tem quarenta e três anos, sua esposa tem trinta e cinco e vocês têm dois filhos em Recife.",
		"Confirmado: titular com 43 anos, cônjuge com 35 anos e dois dependentes em Recife.",
		"Anotei: você tem 43 anos, sua companheira tem 35 e vocês têm duas crianças em Recife.",
		"Sua esposa tem 35 anos, você tem 43 anos e vocês têm dois filhos em Recife.",
		"43 anos para você, 35 anos para sua esposa e dois filhos em Recife.",
		"43 anos para você e 35 anos para sua esposa e dois filhos em Recife.",
		"Quarenta e três anos para você e trinta e cinco anos para sua esposa e dois filhos em Recife.",
		"Você tem 43 anos e sua esposa, 35 anos. Vocês têm dois filhos em Recife.",
		"Sua esposa tem 35 anos e você, 43 anos. Vocês têm dois filhos em Recife.",
		"Tem 43 anos, sua esposa tem 35 anos e dois filhos em Recife.",
		"Tem 43 anos e sua esposa, 35 anos. Vocês têm dois filhos em Recife.",
		"Sua esposa mora em Recife e tem 35 anos. Você tem 43 anos e dois filhos.",
		"Você mora em Recife e tem 43 anos. Sua esposa tem 35 anos e dois filhos.",
		"Você tem 43 anos e sua esposa mora em Recife e tem 35 anos, com dois filhos.",
		"Você tem dois filhos em Recife e 35 anos para sua esposa. Você tem 43 anos.",
	}
	for _, s := range mustPass {
		if got := familyContextGroups(s); got != 3 {
			t.Fatalf("expected familyContextGroups(%q) == 3, got %d", s, got)
		}
	}
}

func TestRunnerGV2Allow19Of20MeasuredMissAndFail18Of20(t *testing.T) {
	corpusPath, sha, isPinned := getCorpusForTest(t)

	t.Run("19_of_20_passes_cell_and_suite", func(t *testing.T) {
		t.Parallel()
		srv := startTestStudioV2Server(t, protocolTestFaults{slowBargeInCount: 1})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, corpusPath, sha)
		receipt, _, err := runGate(t, context.Background(), cfg)
		if isPinned && err != nil {
			t.Fatalf("19/20 measured cell should pass, got err=%v gv2=%+v", err, receipt.Suites.GV2)
		}
		if !receipt.Suites.GV2.Passed {
			t.Fatalf("expected G-V2 to PASS with 19/20 measured cell (1 latency miss), got %+v", receipt.Suites.GV2)
		}
		cell := receipt.Suites.GV2.NearEndCells["pt-BR/0dB"]
		if !cell.Passed || cell.PassedUnder300 != 19 || cell.Measured != 20 || cell.LatencyMisses != 1 {
			t.Fatalf("expected pt-BR/0dB cell 19/20 pass with 1 latency miss, got %+v", cell)
		}
	})

	t.Run("18_of_20_fails_cell_and_suite", func(t *testing.T) {
		t.Parallel()
		srv := startTestStudioV2Server(t, protocolTestFaults{slowBargeInCount: 2})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, corpusPath, sha)
		receipt, _, err := runGate(t, context.Background(), cfg)
		if err == nil || receipt.OverallPass || receipt.Suites.GV2.Passed {
			t.Fatalf("expected G-V2 FAIL with 18/20 cell, got err=%v pass=%v gv2=%+v", err, receipt.OverallPass, receipt.Suites.GV2)
		}
		cell := receipt.Suites.GV2.NearEndCells["pt-BR/0dB"]
		if cell.Passed || cell.PassedUnder300 != 18 || cell.LatencyMisses != 2 {
			t.Fatalf("expected pt-BR/0dB cell 18/20 fail, got %+v", cell)
		}
	})

	t.Run("19_of_20_undetected_valid_trial_passes_cell_and_suite", func(t *testing.T) {
		t.Parallel()
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, corpusPath, sha)
		cfg.WebEchoModule = testWebEchoModuleWithUndetectedMisses(t, 1)
		receipt, signed, err := runGate(t, context.Background(), cfg)
		if isPinned && err != nil {
			t.Fatalf("19/20 undetected valid trial cell should pass, got err=%v gv2=%+v", err, receipt.Suites.GV2)
		}
		if !receipt.Suites.GV2.Passed {
			t.Fatalf("expected G-V2 to PASS with 19/20 cell (1 clean undetected miss), got %+v", receipt.Suites.GV2)
		}
		cell := receipt.Suites.GV2.NearEndCells["pt-BR/0dB"]
		if !cell.Passed || cell.PassedUnder300 != 19 || cell.Measured != 19 || cell.LatencyMisses != 1 || cell.IntegrityFailures != 0 || cell.Ratio != "19/20" {
			t.Fatalf("expected pt-BR/0dB cell 19/20 pass with measured=19 misses=1 integrity=0, got %+v", cell)
		}
		if receipt.LatencyMs.BargeInStopMs.Count != 119 {
			t.Fatalf("expected barge_in_stop_ms.count == 119 (sum of measured), got %+v", receipt.LatencyMs.BargeInStopMs)
		}
		if vErr := VerifyReceiptWithKey(signed, []byte(testSigningKey)); vErr != nil {
			t.Fatalf("VerifyReceiptWithKey failed on 19/20 undetected miss receipt: %v", vErr)
		}
	})

	t.Run("18_of_20_undetected_valid_trials_fails_cell_and_suite", func(t *testing.T) {
		t.Parallel()
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, corpusPath, sha)
		cfg.WebEchoModule = testWebEchoModuleWithUndetectedMisses(t, 2)
		receipt, _, err := runGate(t, context.Background(), cfg)
		if err == nil || receipt.OverallPass || receipt.Suites.GV2.Passed {
			t.Fatalf("expected G-V2 FAIL with 18/20 undetected cell, got err=%v pass=%v gv2=%+v", err, receipt.OverallPass, receipt.Suites.GV2)
		}
		cell := receipt.Suites.GV2.NearEndCells["pt-BR/0dB"]
		if cell.Passed || cell.PassedUnder300 != 18 || cell.Measured != 18 || cell.LatencyMisses != 2 || cell.IntegrityFailures != 0 {
			t.Fatalf("expected pt-BR/0dB cell 18/20 fail, got %+v", cell)
		}
	})

	t.Run("19_of_20_undetected_with_integrity_fault_still_fails", func(t *testing.T) {
		t.Parallel()
		srv := startTestStudioV2Server(t, protocolTestFaults{staleAudioAfterBargeIn: true})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, corpusPath, sha)
		cfg.WebEchoModule = testWebEchoModuleWithUndetectedMisses(t, 1)
		receipt, _, err := runGate(t, context.Background(), cfg)
		if err == nil || receipt.OverallPass || receipt.Suites.GV2.Passed {
			t.Fatalf("expected G-V2 FAIL when integrity fault occurs alongside undetected miss, got err=%v pass=%v gv2=%+v", err, receipt.OverallPass, receipt.Suites.GV2)
		}
		cell := receipt.Suites.GV2.NearEndCells["pt-BR/0dB"]
		if cell.Passed || cell.IntegrityFailures == 0 {
			t.Fatalf("expected integrity_failures > 0 on stale audio fault, got %+v", cell)
		}
	})
}

func expectSuiteFail(suite string) func(t *testing.T, r *Receipt, _ []byte, err error) {
	return func(t *testing.T, r *Receipt, _ []byte, err error) {
		t.Helper()
		passed := map[string]bool{"G-V1": r.Suites.GV1.Passed, "G-V2": r.Suites.GV2.Passed, "G-V3": r.Suites.GV3.Passed, "G-V4": r.Suites.GV4.Passed}[suite]
		if err == nil || r.OverallPass || passed {
			t.Fatalf("expected %s failure, got err=%v overall=%v suites=%+v", suite, err, r.OverallPass, r.Suites)
		}
	}
}

func TestRunnerAdversarialBypassesAllFailClosed(t *testing.T) {
	synthPath, synthSHA := writeSyntheticCorpus(t, 40, 40, 40)

	t.Run("unpinned_synthetic_corpus_cannot_pass_overall", func(t *testing.T) {
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, synthPath, synthSHA)
		receipt, signed, err := runGate(t, context.Background(), cfg)
		if err == nil || receipt.OverallPass || receipt.Suites.GV1.CorpusSHA256Verified {
			t.Fatalf("expected unpinned corpus to block overall_pass, got err=%v overall=%v verified=%v",
				err, receipt.OverallPass, receipt.Suites.GV1.CorpusSHA256Verified)
		}
		if vErr := VerifyReceipt(signed); vErr != nil {
			t.Fatalf("honest failing receipt must verify: %v", vErr)
		}
	})

	t.Run("unreachable_ws_redacts_raw_dial_address", func(t *testing.T) {
		cfg := testRunnerConfig(t, "ws://127.0.0.1:1/v1/live", synthPath, synthSHA)
		cfg.TurnTimeout = 2 * time.Second
		receipt, signed, err := runGate(t, context.Background(), cfg)
		if err == nil || receipt.OverallPass || receipt.LiveExecution {
			t.Fatalf("expected fail-closed on unreachable ws, got err=%v pass=%v live=%v", err, receipt.OverallPass, receipt.LiveExecution)
		}
		if strings.Contains(string(signed), "127.0.0.1") || strings.Contains(receipt.Blocker, "127.0.0.1") {
			t.Fatalf("raw dial IP leaked into receipt/blocker: %q", receipt.Blocker)
		}
		if vErr := VerifyReceipt(signed); vErr != nil {
			t.Fatalf("honest failing receipt must verify: %v", vErr)
		}
	})

	t.Run("audio_unconfigured_redacts_server_body", func(t *testing.T) {
		srv := startTestStudioV2Server(t, protocolTestFaults{rejectAudioUnconfigured: true})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, synthPath, synthSHA)
		receipt, signed, err := runGate(t, context.Background(), cfg)
		if err == nil || receipt.OverallPass || receipt.LiveExecution {
			t.Fatalf("expected fail-closed on audio_unconfigured, got err=%v pass=%v live=%v", err, receipt.OverallPass, receipt.LiveExecution)
		}
		if !strings.Contains(receipt.Blocker, "audio_unconfigured") {
			t.Fatalf("expected safe code audio_unconfigured in blocker, got %q", receipt.Blocker)
		}
		if strings.Contains(string(signed), "10.9.8.7") {
			t.Fatalf("server error body leaked IP into receipt: %s", string(signed))
		}
	})

	t.Run("reduced_trials_rejected_and_debug_mode_blocks_overall_pass", func(t *testing.T) {
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, synthPath, synthSHA)
		cfg.EchoControlTrials = 1
		cfg.BargeInTrialsCell = 1
		receipt, _, err := runGate(t, context.Background(), cfg)
		if err == nil || receipt.OverallPass || receipt.Suites.GV2.Passed {
			t.Fatalf("expected reduced trials rejected, got err=%v overall=%v gv2=%+v", err, receipt.OverallPass, receipt.Suites.GV2)
		}

		// Even with DebugNonPassing=true, overall_pass and GV2.Passed MUST stay false!
		cfg.DebugNonPassing = true
		receipt2, _, err2 := runGate(t, context.Background(), cfg)
		if err2 == nil || receipt2.OverallPass || receipt2.Suites.GV2.Passed {
			t.Fatalf("expected debug mode to block overall_pass and GV2.Passed, got err=%v overall=%v gv2=%+v", err2, receipt2.OverallPass, receipt2.Suites.GV2)
		}
	})

	// Table of adversarial fault injections reproducing Round 1 & Round 2 bypasses.
	faultCases := []struct {
		name   string
		faults protocolTestFaults
		check  func(t *testing.T, r *Receipt, signed []byte, err error)
		// lateFault marks a fault that the server sends after the turn is complete and that nothing later
		// reveals. The runner sees it only within the settle grace, so these cases use the product's
		// default instead of 15ms.
		lateFault bool
	}{
		{
			name:   "gv1_shorthand_leak_and_pii_redacted",
			faults: protocolTestFaults{leakShorthandInGV1: true},
			check: func(t *testing.T, r *Receipt, signed []byte, err error) {
				expectSuiteFail("G-V1")(t, r, signed, err)
				if r.Suites.GV1.LiveViolationCounts.WhatsAppShorthand == 0 || strings.Contains(string(signed), "123.456.789-00") {
					t.Fatalf("expected shorthand count>0 & PII redacted, got gv1=%+v", r.Suites.GV1)
				}
			},
		},
		{name: "gv1_63_silent_prompts_fails", faults: protocolTestFaults{silentGV1Prompts: true}, check: expectSuiteFail("G-V1")},
		{name: "gv1_empty_spoken_text_dispatch_fails", faults: protocolTestFaults{emptySpokenTextInGV1: true}, check: expectSuiteFail("G-V1")},
		{
			name:   "gv1_multi_sentence_delayed_second_cue_caught",
			faults: protocolTestFaults{multiSentenceSecondLeak: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V1")(t, r, nil, err)
				if r.Suites.GV1.LiveViolationCounts.WhatsAppShorthand == 0 {
					t.Fatalf("expected 2nd-sentence shorthand caught, got gv1=%+v", r.Suites.GV1)
				}
			},
		},
		{
			name:   "protocol_stale_epoch_rejected",
			faults: protocolTestFaults{staleEpochEvent: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				if err == nil || r.OverallPass || !strings.Contains(r.Blocker, "stale_epoch") {
					t.Fatalf("expected stale_epoch rejection, got err=%v blocker=%q", err, r.Blocker)
				}
			},
		},
		{
			name:   "protocol_eof_during_settle_propagated",
			faults: protocolTestFaults{eofDuringSettle: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				if err == nil || r.OverallPass || r.LiveExecution {
					t.Fatalf("expected EOF during settle to propagate error, got err=%v overall=%v live=%v", err, r.OverallPass, r.LiveExecution)
				}
			},
		},
		{name: "gv2_reversed_barge_in_timestamps_rejected", faults: protocolTestFaults{reversedBargeInTimestamps: true}, check: expectSuiteFail("G-V2")},
		{name: "gv2_stale_audio_after_barge_in_rejected", faults: protocolTestFaults{staleAudioAfterBargeIn: true}, check: expectSuiteFail("G-V2")},
		{name: "gv2_asr_failed_on_active_speech_fails", faults: protocolTestFaults{asrFailedOnSpeech: true}, check: expectSuiteFail("G-V2")},
		{name: "gv2_silent_brain_survival_fails", faults: protocolTestFaults{silentBrainSurvival: true}, check: expectSuiteFail("G-V2")},
		{name: "gv2_brain_survive_not_delegated_fails_fast", faults: protocolTestFaults{brainSurviveNotDelegated: true}, check: expectSuiteFail("G-V2")},
		{name: "gv2_premature_empty_id_stop_work_cancel_fails", faults: protocolTestFaults{prematureEmptyStopWorkCancel: true}, check: expectSuiteFail("G-V2")},
		{name: "gv3_missing_turn_metrics_fields_fails", faults: protocolTestFaults{omitTurnMetricsFields: true}, check: expectSuiteFail("G-V3")},
		{name: "gv3_failed_deep_job_and_mismatched_reply_fails", faults: protocolTestFaults{deepJobFailedAndMismatched: true}, check: expectSuiteFail("G-V3")},
		{name: "gv3_duplicate_utterance_accepted_fails", faults: protocolTestFaults{acceptDuplicateUtterance: true}, check: expectSuiteFail("G-V3")},
		{name: "gv3_stale_superseded_summary_fails", faults: protocolTestFaults{emitStaleSupersededSummary: true}, check: expectSuiteFail("G-V3"), lateFault: true},
		{name: "gv4_single_frame_across_dispatches_fails", faults: protocolTestFaults{singleFrameAcrossDispatches: true}, check: expectSuiteFail("G-V4")},
		{name: "gv4_truncated_marked_done_fails", faults: protocolTestFaults{truncatedMarkedDone: true}, check: expectSuiteFail("G-V4")},
		{name: "gv4_seq_gap_in_audio_delta_fails", faults: protocolTestFaults{seqGapInAudioDelta: true}, check: expectSuiteFail("G-V4")},
		{name: "gv4_unaligned_pcm16_bytes_fails", faults: protocolTestFaults{unalignedPCMBytes: true}, check: expectSuiteFail("G-V4")},
		{name: "gv4_non_monotonic_mute_ts_fails", faults: protocolTestFaults{nonMonotonicMuteTs: true}, check: expectSuiteFail("G-V4")},
		{name: "gv4_silent_post_mute_recovery_fails", faults: protocolTestFaults{silentPostMuteRecovery: true}, check: expectSuiteFail("G-V4")},
		{name: "gv4_mid_word_vad_fragmentation_fails", faults: protocolTestFaults{midWordVADFragmentation: true}, check: expectSuiteFail("G-V4")},
		// Astra Round 2 bypass regressions:
		{name: "r2_silent_3s_echo_buffer_fails", faults: protocolTestFaults{silent3sEchoBuffer: true}, check: expectSuiteFail("G-V2")},
		{name: "r2_transcript_during_echo_buffering_fails", faults: protocolTestFaults{transcriptDuringBuffering: true}, check: expectSuiteFail("G-V2")},
		{name: "r2_wrong_clear_cue_999999_fails", faults: protocolTestFaults{wrongClearCue999999: true}, check: expectSuiteFail("G-V2")},
		{name: "r2_unrelated_tap_times_1_2_fails", faults: protocolTestFaults{unrelatedTapTimes12: true}, check: expectSuiteFail("G-V2")},
		{name: "r2_one_sample_epochless_transcript_fails", faults: protocolTestFaults{oneSampleEpochlessTranscript: true}, check: expectSuiteFail("G-V2")},
		{name: "r2_second_brain_started_job_swap_fails", faults: protocolTestFaults{secondBrainStartedSwap: true}, check: expectSuiteFail("G-V2")},
		{name: "r2_cleared_epoch_summary_pcm_fails", faults: protocolTestFaults{clearedEpochSummaryPCM: true}, check: expectSuiteFail("G-V2")},
		{name: "r2_partial_first_reply_fails", faults: protocolTestFaults{partialFirstReply: true}, check: expectSuiteFail("G-V1")},
		{name: "r2_duplicate_numeric_ttfa_fails", faults: protocolTestFaults{duplicateNumericTTFA: true}, check: expectSuiteFail("G-V3")},
		{name: "r2_failed_brain_tool_fails", faults: protocolTestFaults{failedBrainTool: true}, check: expectSuiteFail("G-V3")},
		{name: "r2_unrelated_admitted_job_and_empty_summary_fails", faults: protocolTestFaults{unrelatedAdmittedJobAndEmptySumm: true}, check: expectSuiteFail("G-V3")},
		{name: "r2_replay_epoch_advance_silence_fails", faults: protocolTestFaults{replayAdvancesEpochSilence: true}, check: expectSuiteFail("G-V3")},
		{name: "r2_omitted_turn_start_fails", faults: protocolTestFaults{omitTurnStart: true}, check: expectSuiteFail("G-V4")},
		{name: "r2_two_sample_pcm_fails", faults: protocolTestFaults{twoSamplePCM: true}, check: expectSuiteFail("G-V4")},
		// Astra Round 3 bypass regressions (#1, #3, #4, #5, #7):
		{name: "r3_tampered_stop_time_plus300_fails", faults: protocolTestFaults{tamperedStopTimePlus300: true}, check: expectSuiteFail("G-V2")},
		{name: "r3_identical_offset_far_and_near_fails", faults: protocolTestFaults{identicalFarAndNearPCM: true}, check: expectSuiteFail("G-V2")},
		{name: "r3_silent_tail_mic_span_fails", faults: protocolTestFaults{silentTailMicSpan: true}, check: expectSuiteFail("G-V2")},
		{name: "r3_brain_survive_no_ack_silent_head_fails", faults: protocolTestFaults{brainSurviveNoAckSilentHead: true}, check: expectSuiteFail("G-V2")},
		{name: "r3_truncated_second_sentence_no_done_fails", faults: protocolTestFaults{truncatedSecondSentenceNoDone: true}, check: expectSuiteFail("G-V1")},
		{name: "r3_supersession_unrelated_spoken_fails", faults: protocolTestFaults{supersessionUnrelatedSpoken: true}, check: expectSuiteFail("G-V3")},
		{name: "r3_mismatched_tool_completion_name_fails", faults: protocolTestFaults{mismatchedToolCompletionName: true}, check: expectSuiteFail("G-V3")},
		{name: "r3_late_second_cue_ttfa_fails", faults: protocolTestFaults{lateSecondCueTTFA: true}, check: expectSuiteFail("G-V3")},
		{name: "r3_click_plus_zeros_pcm_fails", faults: protocolTestFaults{clickPlusZerosPCM: true}, check: expectSuiteFail("G-V4")},
		// Astra Round 4 micro-findings + Part B multi-pause enumeration regressions:
		{name: "r4_brain_survive_three_isolated_spikes_fails", faults: protocolTestFaults{brainSurviveThreeSpikes: true}, check: expectSuiteFail("G-V2")},
		{name: "r4_interleaved_completion_ba_fails", faults: protocolTestFaults{interleavedCompletionBA: true}, check: expectSuiteFail("G-V1")},
		{name: "r4_cue2_pcm_before_cue1_ttfa_fails", faults: protocolTestFaults{cue2PCMFirstWithCue1TTFA: true}, check: expectSuiteFail("G-V3")},
		{name: "r4_quarter_active_5ms_blocks_pcm_fails", faults: protocolTestFaults{quarterActive5msBlocksPCM: true}, check: expectSuiteFail("G-V4")},
		{name: "r4_delegated_gv1_ack_without_pcm_fails", faults: protocolTestFaults{delegatedGV1AckNoPCM: true}, check: expectSuiteFail("G-V1")},
		{name: "r4_delegated_gv1_failed_job_only_ack_fails", faults: protocolTestFaults{delegatedGV1FailedOnlyAck: true}, check: expectSuiteFail("G-V1")},
		{
			name:   "gv4_premature_mid_list_endpoint_fails",
			faults: protocolTestFaults{prematureMidListEndpoint: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V4")(t, r, nil, err)
				if r.Suites.GV4.MidListPrematureInterruptions == 0 || r.Suites.GV4.MultiPauseEnumerationVerified {
					t.Fatalf("expected mid_list_premature_interruptions > 0 & verified=false, got %+v", r.Suites.GV4)
				}
			},
		},
		{
			name:   "gv4_premature_incomplete_clause_reply_fails",
			faults: protocolTestFaults{prematureIncompleteClauseReply: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V4")(t, r, nil, err)
				if r.Suites.GV4.MidListPrematureInterruptions == 0 || r.Suites.GV4.MultiPauseEnumerationVerified {
					t.Fatalf("expected mid_list_premature_interruptions > 0 & verified=false, got %+v", r.Suites.GV4)
				}
			},
		},
		// Astra Round 5 findings regressions (Findings 1, 2, 3, 5, 6, 7):
		{name: "r5_gv4_tts_clause_error_no_synthetic_fallback_fails", faults: protocolTestFaults{gv4EnumTTSClauseError: true}, check: expectSuiteFail("G-V4")},
		{
			name:   "r5_gv4_delayed_candidate_ending_before_seg4_fails",
			faults: protocolTestFaults{gv4DelayedCandidateEndsBeforeSeg4: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V4")(t, r, nil, err)
				if r.Suites.GV4.MidListPrematureInterruptions == 0 || r.Suites.GV4.MultiPauseEnumerationVerified {
					t.Fatalf("expected delayed candidate before seg4 to record interruption & fail G-V4, got %+v", r.Suites.GV4)
				}
			},
		},
		{
			name:   "r5_gv4_extra_split_fragment_fails",
			faults: protocolTestFaults{gv4ExtraSplitFragment: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V4")(t, r, nil, err)
				if r.Suites.GV4.MidListPrematureInterruptions == 0 || r.Suites.GV4.MultiPauseEnumerationVerified {
					t.Fatalf("expected extra split fragment to record interruption & fail G-V4, got %+v", r.Suites.GV4)
				}
			},
		},
		{name: "r5_gv4_silent_drop_incomplete_clauses_no_hold_fails", faults: protocolTestFaults{gv4SilentDropIncompleteClauses: true}, check: expectSuiteFail("G-V4")},
		{name: "r5_gv4_duplicate_reply_on_final_fails", faults: protocolTestFaults{gv4DuplicateReplyOnFinal: true}, check: expectSuiteFail("G-V4")},
		{name: "r5_gv4_direct_plus_delegated_on_final_fails", faults: protocolTestFaults{gv4DirectPlusDelegatedOnFinal: true}, check: expectSuiteFail("G-V4"), lateFault: true},
		{name: "r5_gv4_generic_reply_missing_family_fails", faults: protocolTestFaults{gv4GenericReplyMissingFamily: true}, check: expectSuiteFail("G-V4")},
		{name: "r5_brain_survive_isolated_hops_100ms_apart_fails", faults: protocolTestFaults{brainSurviveIsolatedHops100msApart: true}, check: expectSuiteFail("G-V2")},
		{name: "r5_dispatch_ab_pcm_ba_completion_ab_fails", faults: protocolTestFaults{dispatchABPCMbaCompletionAB: true}, check: expectSuiteFail("G-V1")},
		{name: "r5_duplicate_ack_overwriting_unspoken_first_ack_fails", faults: protocolTestFaults{duplicateAckOverwritesUnspoken: true}, check: expectSuiteFail("G-V1")},
		{name: "r5_gv2_unrelated_far_end_sentence_before_barge_in_fails", faults: protocolTestFaults{gv2UnrelatedFarEndSentence: true}, check: expectSuiteFail("G-V2")},
		// Astra Round 6 findings regressions (Findings 2, 3, 5):
		{
			name:   "r6_gv4_candidate_during_hold1_fails",
			faults: protocolTestFaults{gv4CandidateDuringHold1: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V4")(t, r, nil, err)
				if r.Suites.GV4.MidListPrematureInterruptions == 0 || r.Suites.GV4.MultiPauseEnumerationVerified {
					t.Fatalf("expected candidate during hold 1 to increment interruptions & fail G-V4, got %+v", r.Suites.GV4)
				}
			},
		},
		{
			name:   "r6_gv4_candidate_during_quiet_hold1_fails",
			faults: protocolTestFaults{gv4CandidateDuringQuietHold1: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V4")(t, r, nil, err)
				if r.Suites.GV4.MidListPrematureInterruptions == 0 || r.Suites.GV4.MultiPauseEnumerationVerified {
					t.Fatalf("expected candidate during quiet hold 1 to increment interruptions & fail G-V4, got %+v", r.Suites.GV4)
				}
			},
		},
		{
			name:   "r6_gv4_candidate_during_final_reply_fails",
			faults: protocolTestFaults{gv4CandidateDuringFinalReply: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V4")(t, r, nil, err)
				if r.Suites.GV4.MidListPrematureInterruptions == 0 || r.Suites.GV4.MultiPauseEnumerationVerified {
					t.Fatalf("expected candidate during final reply to increment interruptions & fail G-V4, got %+v", r.Suites.GV4)
				}
			},
		},
		{name: "r6_gv4_hold_before_clear_epoch_order_fails", faults: protocolTestFaults{gv4HoldBeforeClearEpochOrder: true}, check: expectSuiteFail("G-V4")},
		{name: "r6_gv4_audio_reply_orphan_job_summary_fails", faults: protocolTestFaults{gv4AudioReplyOrphanJobSummary: true}, check: expectSuiteFail("G-V4")},
		{name: "r6_gv4_final_reply_orphan_brain_summary_fails", faults: protocolTestFaults{gv4FinalReplyOrphanBrainSummary: true}, check: expectSuiteFail("G-V4")},
		{name: "r6_cross_phase_ack_summary_pcm_inversion_fails", faults: protocolTestFaults{crossPhaseAckSummaryPCMInversion: true}, check: expectSuiteFail("G-V1")},
		// Astra Round 7 findings regressions (#3a skipped N+2 epoch, #3b 35-43 Recife weather reply):
		{name: "r7_gv4_hold_skipped_epoch_n_plus_2_fails", faults: protocolTestFaults{gv4HoldSkippedEpochNPlus2: true}, check: expectSuiteFail("G-V4")},
		{name: "r7_gv4_weather_35_43_recife_synth_audio_reply_fails", faults: protocolTestFaults{gv4AudioReplyWeather35To43: true}, check: expectSuiteFail("G-V4")},
		{name: "r7_gv4_weather_35_43_recife_final_reply_fails", faults: protocolTestFaults{gv4FinalReplyWeather35To43: true}, check: expectSuiteFail("G-V4")},
		// Round 9 polish regressions (swapped ages + G-V2 playback abort preserves partial cell & integrity_failures):
		{name: "r9_gv4_swapped_ages_audio_reply_fails", faults: protocolTestFaults{gv4AudioReplySwappedAges: true}, check: expectSuiteFail("G-V4")},
		{name: "r9_gv4_swapped_ages_final_reply_fails", faults: protocolTestFaults{gv4FinalReplySwappedAges: true}, check: expectSuiteFail("G-V4")},
		{
			name:   "r9_gv2_silent_playback_abort_records_integrity_and_partial_cell",
			faults: protocolTestFaults{gv2PartBSilentCue: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V2")(t, r, nil, err)
				cell, ok := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
				if !ok || cell.Passed || cell.IntegrityFailures != 1 {
					t.Fatalf("expected pt-BR/0dB partial cell with integrity_failures=1 on silent playback abort, got ok=%v cell=%+v", ok, cell)
				}
			},
		},
		{
			name:   "r9_gv2_unaligned_pcm_abort_records_integrity_and_partial_cell",
			faults: protocolTestFaults{gv2PartBUnalignedPCM: true},
			check: func(t *testing.T, r *Receipt, _ []byte, err error) {
				expectSuiteFail("G-V2")(t, r, nil, err)
				cell, ok := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
				if !ok || cell.Passed || cell.IntegrityFailures != 1 {
					t.Fatalf("expected pt-BR/0dB partial cell with integrity_failures=1 on unaligned PCM abort, got ok=%v cell=%+v", ok, cell)
				}
			},
		},
	}

	t.Run("r4_250_leading_zeros_same_seed_across_locales_fails", func(t *testing.T) {
		t.Parallel()
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		dir := t.TempDir()
		base := SynthesizeSpeechLikePCM(9102, "en", 700, SampleRateHz)
		writeTestWAV24k(t, filepath.Join(dir, "pt-BR", "01.wav"), append(make([]int16, 250), base...))
		writeTestWAV24k(t, filepath.Join(dir, "en", "01.wav"), base)
		cfg := testRunnerConfig(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/live", synthPath, synthSHA)
		cfg.NearEndClipsDir = dir
		r, _, err := runGate(t, context.Background(), cfg)
		expectSuiteFail("G-V2")(t, r, nil, err)
	})

	t.Run("gv4_enumeration_clip_dir_passes", func(t *testing.T) {
		t.Parallel()
		corpusPath, sha, isPinned := getCorpusForTest(t)
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		enumDir := t.TempDir()
		for i := 0; i < 4; i++ {
			writeTestWAV24k(t, filepath.Join(enumDir, "seg"+string(rune('1'+i))+".wav"), SynthesizeSpeechLikePCM(uint64(7100+i*53), "pt-BR", 520, SampleRateHz))
		}
		cfg := testRunnerConfig(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/live", corpusPath, sha)
		cfg.EnumerationClip = enumDir
		r, _, err := runGate(t, context.Background(), cfg)
		if !r.Suites.GV4.Passed || r.Suites.GV4.MidListPrematureInterruptions != 0 || !r.Suites.GV4.MultiPauseEnumerationVerified || (isPinned && (err != nil || !r.OverallPass)) {
			t.Fatalf("expected G-V4 enumeration clip dir to pass, err=%v gv4=%+v", err, r.Suites.GV4)
		}
	})

	t.Run("r5_gv4_continuous_700ms_wav_rejected_and_4seg_paused_wav_passes", func(t *testing.T) {
		t.Parallel()
		if gv4EnumerationSpeakClauses[1] != "quarenta e três anos e" {
			t.Fatalf("expected gv4EnumerationSpeakClauses[1] to keep trailing 'e', got %q", gv4EnumerationSpeakClauses[1])
		}
		if gv4EnumerationSpeakClauses[3] != "e dois filhos em Recife, pode confirmar as idades da minha família e a cidade?" {
			t.Fatalf("expected gv4EnumerationSpeakClauses[3] explicit confirmation request, got %q", gv4EnumerationSpeakClauses[3])
		}
		corpusPath, sha, isPinned := getCorpusForTest(t)
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"

		// Continuous 700ms WAV with NO pauses MUST be rejected!
		contPath := filepath.Join(t.TempDir(), "continuous.wav")
		writeTestWAV24k(t, contPath, SynthesizeSpeechLikePCM(8801, "pt-BR", 700, SampleRateHz))
		cfgBad := testRunnerConfig(t, wsURL, corpusPath, sha)
		cfgBad.EnumerationClip = contPath
		rBad, _, errBad := runGate(t, context.Background(), cfgBad)
		expectSuiteFail("G-V4")(t, rBad, nil, errBad)

		// Single prerecorded WAV with 4 distinct voiced segments separated by 3 silence gaps >= 600ms MUST pass!
		var pausedPCM []int16
		gapSamples := (700 * SampleRateHz) / 1000 // 700ms >= 600ms
		for i := 0; i < 4; i++ {
			pausedPCM = append(pausedPCM, SynthesizeSpeechLikePCM(uint64(8900+i*41), "pt-BR", 520, SampleRateHz)...)
			if i < 3 {
				pausedPCM = append(pausedPCM, make([]int16, gapSamples)...)
			}
		}
		pausedPath := filepath.Join(t.TempDir(), "paused4.wav")
		writeTestWAV24k(t, pausedPath, pausedPCM)
		cfgGood := testRunnerConfig(t, wsURL, corpusPath, sha)
		cfgGood.EnumerationClip = pausedPath
		rGood, _, errGood := runGate(t, context.Background(), cfgGood)
		if !rGood.Suites.GV4.Passed || rGood.Suites.GV4.MidListPrematureInterruptions != 0 || !rGood.Suites.GV4.MultiPauseEnumerationVerified || (isPinned && (errGood != nil || !rGood.OverallPass)) {
			t.Fatalf("expected 4-segment paused WAV to pass G-V4, err=%v gv4=%+v", errGood, rGood.Suites.GV4)
		}
	})

	t.Run("r6_gv4_5seg_4wav_internal_633ms_pause_rejected", func(t *testing.T) {
		t.Parallel()
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		fiveSegDir := t.TempDir()
		seg1a := SynthesizeSpeechLikePCM(8811, "pt-BR", 300, SampleRateHz)
		seg1b := SynthesizeSpeechLikePCM(8812, "pt-BR", 300, SampleRateHz)
		seg1WithPause := append(append(append([]int16(nil), seg1a...), make([]int16, 38*HopSamples)...), seg1b...)
		writeTestWAV24k(t, filepath.Join(fiveSegDir, "seg1.wav"), seg1WithPause)
		for i := 1; i < 4; i++ {
			writeTestWAV24k(t, filepath.Join(fiveSegDir, "seg"+string(rune('1'+i))+".wav"), SynthesizeSpeechLikePCM(uint64(8820+i*37), "pt-BR", 520, SampleRateHz))
		}
		cfgFiveSeg := testRunnerConfig(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/live", synthPath, synthSHA)
		cfgFiveSeg.EnumerationClip = fiveSegDir
		rFiveSeg, _, errFiveSeg := runGate(t, context.Background(), cfgFiveSeg)
		expectSuiteFail("G-V4")(t, rFiveSeg, nil, errFiveSeg)
	})

	t.Run("r6_gv4_prerecorded_weather_answer_rejected", func(t *testing.T) {
		t.Parallel()
		srvWeather := startTestStudioV2Server(t, protocolTestFaults{gv4AudioReplyWeatherAnswer: true})
		defer srvWeather.Close()
		goodDir := t.TempDir()
		for i := 0; i < 4; i++ {
			writeTestWAV24k(t, filepath.Join(goodDir, "seg"+string(rune('1'+i))+".wav"), SynthesizeSpeechLikePCM(uint64(8850+i*37), "pt-BR", 520, SampleRateHz))
		}
		cfgWeather := testRunnerConfig(t, "ws"+strings.TrimPrefix(srvWeather.URL, "http")+"/v1/live", synthPath, synthSHA)
		cfgWeather.EnumerationClip = goodDir
		rWeather, _, errWeather := runGate(t, context.Background(), cfgWeather)
		expectSuiteFail("G-V4")(t, rWeather, nil, errWeather)
	})

	t.Run("r7_gv4_prerecorded_4wav_weather_35_43_recife_rejected", func(t *testing.T) {
		t.Parallel()
		srvWeather := startTestStudioV2Server(t, protocolTestFaults{gv4AudioReplyWeather35To43: true})
		defer srvWeather.Close()
		goodDir := t.TempDir()
		for i := 0; i < 4; i++ {
			writeTestWAV24k(t, filepath.Join(goodDir, "seg"+string(rune('1'+i))+".wav"), SynthesizeSpeechLikePCM(uint64(8860+i*37), "pt-BR", 520, SampleRateHz))
		}
		cfgWeather := testRunnerConfig(t, "ws"+strings.TrimPrefix(srvWeather.URL, "http")+"/v1/live", synthPath, synthSHA)
		cfgWeather.EnumerationClip = goodDir
		rWeather, _, errWeather := runGate(t, context.Background(), cfgWeather)
		expectSuiteFail("G-V4")(t, rWeather, nil, errWeather)
	})

	t.Run("part_a_multi_cue_first_quiet_then_strong_passes", func(t *testing.T) {
		t.Parallel()
		corpusPath, sha, isPinned := getCorpusForTest(t)
		srv := startTestStudioV2Server(t, protocolTestFaults{multiCueFirstQuietThenStrong: true})
		defer srv.Close()
		cfg := testRunnerConfig(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/live", corpusPath, sha)
		r, _, err := runGate(t, context.Background(), cfg)
		if !r.Suites.GV2.Passed || (isPinned && (err != nil || !r.OverallPass)) {
			t.Fatalf("expected multi-cue quiet-first strong-second G-V2 to pass, err=%v gv2=%+v", err, r.Suites.GV2)
		}
	})

	t.Run("r3_omitted_certification_flags_block_gv2_and_overall", func(t *testing.T) {
		t.Parallel()
		srv := startTestStudioV2Server(t, protocolTestFaults{})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		cfg := testRunnerConfig(t, wsURL, synthPath, synthSHA)
		cfg.NearEndClipsDir, cfg.WebEchoModule = "", ""
		r, _, err := runGate(t, context.Background(), cfg)
		expectSuiteFail("G-V2")(t, r, nil, err)
	})

	t.Run("live_run4_delegated_gv1_and_inter_trial_raii_cleanup_pass", func(t *testing.T) {
		t.Parallel()
		corpusPath, sha, isPinned := getCorpusForTest(t)
		srv := startTestStudioV2Server(t, protocolTestFaults{delegatedGV1Turn: true, raiiTruncAfterBargeIn: true})
		defer srv.Close()
		cfg := testRunnerConfig(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/live", corpusPath, sha)
		r, _, err := runGate(t, context.Background(), cfg)
		gv1Passed := r.Suites.GV1.Passed
		if !isPinned {
			// G-V1 always refuses a corpus other than the pinned one. That must be its only complaint:
			// with the hash check set aside, the evidence has to be complete.
			gv1 := r.Suites.GV1
			onlyUnpinned := len(gv1.Failures) == 1 && gv1.Failures[0] == "corpus_sha256_not_pinned"
			gv1.CorpusSHA256Verified, gv1.Failures = true, nil
			gv1Passed = onlyUnpinned && gv1EvidenceOK(gv1)
		}
		if !gv1Passed || !r.Suites.GV2.Passed || !r.Suites.GV4.Passed || (isPinned && (err != nil || !r.OverallPass)) {
			t.Fatalf("expected delegated G-V1 & inter-trial RAII cleanup to pass, err=%v gv1=%+v gv2=%+v gv4=%+v", err, r.Suites.GV1, r.Suites.GV2, r.Suites.GV4)
		}
	})

	t.Run("r2_gv1_mt_031_extra_post_wait_sentence_fails", func(t *testing.T) {
		t.Parallel()
		corpusPath, sha, isPinned := getCorpusForTest(t)
		if !isPinned {
			t.Skip("pinned Eugenia corpus required for gv1-mt-031 post-wait silence test")
		}
		for _, flt := range []protocolTestFaults{{gv1ExtraPostWaitSentence: true}, {gv1WaitEllipsisTwoSentences: true}, {gv1WaitNBSPTwoSentences: true}} {
			srv := startTestStudioV2Server(t, flt)
			receipt, _, err := runGate(t, context.Background(), testRunnerConfig(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/live", corpusPath, sha))
			srv.Close()
			expectSuiteFail("G-V1")(t, receipt, nil, err)
		}
	})

	t.Run("part_a_far_end_phrases_and_r4_sentence_splitting", func(t *testing.T) {
		if len(gv2FarEndPhrases) != 8 {
			t.Fatalf("expected 8 far-end phrases, got %d", len(gv2FarEndPhrases))
		}
		for i, p := range gv2FarEndPhrases {
			sents := countSpokenSentences(p)
			words := len(strings.Fields(p))
			if sents < 2 || sents > 3 || words < 25 || words > 40 {
				t.Fatalf("far-end phrase %d expected 2-3 sentences & 25-40 words, got sents=%d words=%d", i, sents, words)
			}
			if viols := ValidateSpokenText(p, PurityOptions{TurnIndex: 1, ForbidRawCurrency: true}); len(viols) > 0 {
				t.Fatalf("far-end phrase %d failed spoken purity: %+v", i, viols)
			}
			if i < 4 && strings.Contains(p, ",") {
				t.Fatalf("PT-BR far-end phrase %d should avoid mid-sentence commas for continuous voicing: %q", i, p)
			}
		}
		// Astra R4 #6: match R7 studio.rs:329-335 Unicode whitespace + ellipsis rules.
		if got := countSpokenSentences("Um instante.\u00a0Já tenho o resultado."); got != 2 {
			t.Fatalf("NBSP after period should count as 2 sentences, got %d", got)
		}
		if got := countSpokenSentences("Um instante…Já volto."); got != 1 {
			t.Fatalf("unspaced ellipsis should count as 1 sentence per R7 329-335, got %d", got)
		}
		if got := countSpokenSentences("Um instante… Já volto."); got != 2 {
			t.Fatalf("spaced ellipsis should count as 2 sentences, got %d", got)
		}
		if got := countSpokenSentences("O valor é 12.50 reais."); got != 1 {
			t.Fatalf("decimal number should stay 1 sentence, got %d", got)
		}
	})

	for _, tc := range faultCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var (
				receipt *Receipt
				signed  []byte
				err     error
			)
			srv := startTestStudioV2Server(t, tc.faults)
			defer srv.Close()
			cfg := testRunnerConfig(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/live", synthPath, synthSHA)
			if tc.lateFault {
				// The longer grace makes this run mostly wait. Starting it before t.Parallel lets it wait
				// next to the other cases, also where only one test runs at a time.
				cfg.TurnSettleGrace = 0 // applyDefaults: 250ms
				done := make(chan struct{})
				go func() {
					defer close(done)
					receipt, signed, err = runGate(t, context.Background(), cfg)
				}()
				t.Parallel()
				<-done
			} else {
				t.Parallel()
				receipt, signed, err = runGate(t, context.Background(), cfg)
			}
			tc.check(t, receipt, signed, err)
			if len(signed) > 0 {
				if vErr := VerifyReceipt(signed); vErr != nil {
					t.Fatalf("failing receipt failed VerifyReceipt: %v", vErr)
				}
			}
		})
	}
}
