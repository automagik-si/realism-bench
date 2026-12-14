package voicegate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

type protocolTestFaults struct {
	rejectAudioUnconfigured bool
	leakShorthandInGV1      bool
	wrongSampleRate         bool
	truncatedMarkedDone     bool
}

// startTestStudioV2Server spawns a deterministic studio.voice.v2 wire-protocol test harness
// strictly for Go unit-testing the runner's parsers, epoch tracking, G-V1..G-V5 checks, and
// fail-closed behavior. Never used for live gate verdicts.
func startTestStudioV2Server(t *testing.T, faults protocolTestFaults) *httptest.Server {
	t.Helper()
	taperedPCM := SynthesizeSpeechLikePCM(1234, "pt-BR", 500, SampleRateHz)
	pcmBytes := EncodePCM16LE(taperedPCM)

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
			epoch          uint64
			cue            uint64 = 1
			brainCalls     uint64
			toolCalls      uint64
			summaries      uint64
			activeBrainID  string
			brainCancelCh  chan struct{}
			emitSampleRate = SampleRateHz
		)
		if faults.wrongSampleRate {
			emitSampleRate = 16000
		}

		emitTTS := func(text string, ttfa uint64, jobID any) {
			curCue := cue
			cue++
			send(map[string]any{
				"type":           "voice.tap.tts_dispatch",
				"epoch":          epoch,
				"turn_id":        curCue,
				"spoken_text":    text,
				"sample_rate_hz": emitSampleRate,
				"mouth_ttfa_ms":  ttfa,
				"streaming":      false,
			})
			send(map[string]any{
				"type":    "turn.start",
				"epoch":   epoch,
				"turn_id": curCue,
				"text":    text,
			})
			for seq, off := 0, 0; off < len(pcmBytes); seq, off = seq+1, off+OutputChunkBytes {
				end := off + OutputChunkBytes
				if end > len(pcmBytes) {
					end = len(pcmBytes)
				}
				send(map[string]any{
					"type":        "output_audio.delta",
					"epoch":       epoch,
					"turn_id":     curCue,
					"seq":         seq,
					"audio":       base64.StdEncoding.EncodeToString(pcmBytes[off:end]),
					"sample_rate": emitSampleRate,
				})
			}
			send(map[string]any{
				"type":           "voice.tap.tts_complete",
				"epoch":          epoch,
				"turn_id":        curCue,
				"sample_rate_hz": emitSampleRate,
				"tts_truncated":  faults.truncatedMarkedDone,
				"samples":        len(taperedPCM),
			})
			send(map[string]any{
				"type":    "turn.done",
				"epoch":   epoch,
				"turn_id": curCue,
				"samples": len(taperedPCM),
			})
			_ = jobID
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
					send(map[string]any{"type": "error", "code": "audio_unconfigured"})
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
			case "voice.mute_state":
				muted, _ := ev["muted"].(bool)
				send(map[string]any{
					"type":  "voice.tap.mute_state",
					"muted": muted,
					"ts_ms": ev["ts_ms"],
				})
			case "studio.speak":
				txt, _ := ev["text"].(string)
				emitTTS(txt, 120, nil)
			case "response.cancel":
				cancelBrain, _ := ev["cancel_brain"].(bool)
				if cancelBrain {
					targetJob, _ := ev["job_id"].(string)
					if activeBrainID != "" && targetJob == activeBrainID {
						epoch++
						send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": cue - 1})
						if brainCancelCh != nil {
							close(brainCancelCh)
							brainCancelCh = nil
						}
						jid := activeBrainID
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
					epoch++
					send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": cue - 1})
					send(map[string]any{
						"type":                     "voice.tap.barge_in",
						"epoch":                    epoch,
						"barge_in_detected_ms":     ev["barge_in_detected_ms"],
						"local_audio_stopped_ms":   ev["local_audio_stopped_ms"],
						"vad_trigger_source":       ev["vad_trigger_source"],
						"delegated_brain_survived": survived,
					})
					if survived {
						// Complete the survived brain job right after barge-in tap.
						jid := activeBrainID
						activeBrainID = ""
						toolCalls++
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "read_file", "status": "running"})
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "read_file", "status": "done"})
						send(map[string]any{"type": "brain.done", "job_id": jid, "status": "completed", "content": "Repository verified clean."})
						summaries++
						summaryText := "Verifiquei o repositório e está tudo organizado e limpo."
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": jid, "text": summaryText})
						send(map[string]any{
							"type":                     "voice.tap.turn_metrics",
							"epoch":                    epoch,
							"job_id":                   jid,
							"mouth_ttfa_ms":            180,
							"brain_admitted_ms":        nil,
							"brain_call_count":         brainCalls,
							"workspace_tool_count":     toolCalls,
							"summary_count":            summaries,
							"delegated_brain_survived": false,
						})
						emitTTS(summaryText, 180, jid)
					}
				}
			case "voice.utterance":
				uttID, _ := ev["utterance_id"].(string)
				txt, _ := ev["text"].(string)
				// Match PR #141 R2 per-turn counter reset on every new voice.utterance.
				brainCalls = 0
				toolCalls = 0
				summaries = 0
				epoch++
				send(map[string]any{"type": "output_audio.cleared", "epoch": epoch, "turn_id": cue - 1})

				isDeep := strings.Contains(uttID, "deep-") || strings.Contains(uttID, "gv2-brain-")
				if isDeep {
					brainCalls++
					jid := "job-" + uttID
					activeBrainID = jid
					brainCancelCh = make(chan struct{})
					send(map[string]any{"type": "brain.started", "job_id": jid, "prompt": txt, "epoch": epoch})
					send(map[string]any{
						"type":                     "voice.tap.turn_metrics",
						"epoch":                    epoch,
						"job_id":                   jid,
						"mouth_ttfa_ms":            nil,
						"brain_admitted_ms":        95,
						"brain_call_count":         brainCalls,
						"workspace_tool_count":     toolCalls,
						"summary_count":            summaries,
						"delegated_brain_survived": true,
					})
					ack := "Um instante, estou verificando os arquivos do repositório para você."
					send(map[string]any{"type": "voice.mouth.ack", "epoch": epoch, "job_id": jid, "text": ack})
					emitTTS(ack, 240, jid)

					// For gv2-brain-*, wait for the client's barge-in or stop-work cancel before finishing.
					if !strings.HasPrefix(uttID, "gv2-brain-") {
						activeBrainID = ""
						toolCalls++
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "list_files", "status": "running"})
						send(map[string]any{"type": "brain.tool", "job_id": jid, "name": "list_files", "status": "done"})
						send(map[string]any{"type": "brain.done", "job_id": jid, "status": "completed", "content": "Checked repo."})
						summaries++
						sumText := "Concluí a verificação do repositório e todos os módulos estão consistentes."
						send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": jid, "text": sumText})
						send(map[string]any{
							"type":                     "voice.tap.turn_metrics",
							"epoch":                    epoch,
							"job_id":                   jid,
							"mouth_ttfa_ms":            nil,
							"brain_admitted_ms":        nil,
							"brain_call_count":         brainCalls,
							"workspace_tool_count":     toolCalls,
							"summary_count":            summaries,
							"delegated_brain_survived": false,
						})
						emitTTS(sumText, 210, jid)
					}
				} else {
					spoken := "Perfeito, entendi o seu pedido e posso ajudar você agora mesmo."
					if faults.leakShorthandInGV1 && strings.HasPrefix(uttID, "gv1-001") {
						spoken = "Blz, posso ajudar vc agora."
					}
					send(map[string]any{"type": "voice.mouth.reply", "epoch": epoch, "job_id": nil, "text": spoken})
					send(map[string]any{
						"type":                     "voice.tap.turn_metrics",
						"epoch":                    epoch,
						"job_id":                   nil,
						"mouth_ttfa_ms":            nil,
						"brain_admitted_ms":        nil,
						"brain_call_count":         brainCalls,
						"workspace_tool_count":     toolCalls,
						"summary_count":            summaries,
						"delegated_brain_survived": activeBrainID != "",
					})
					emitTTS(spoken, 220, nil)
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

func TestRunnerFullProtocolPassPath(t *testing.T) {
	corpusPath, sha := writeSyntheticCorpus(t, 40, 40, 40)
	srv := startTestStudioV2Server(t, protocolTestFaults{})
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
	receiptPath := filepath.Join(t.TempDir(), "gv5-receipt.json")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	receipt, signed, err := Run(ctx, RunnerConfig{
		WSURL:             wsURL,
		CorpusPath:        corpusPath,
		ExpectedCorpusSHA: sha,
		AlexGitSHA:        "0dadb0c29d29f4dd79e5d1829072bc864eafbf4e",
		ModelID:           "test-model",
		TTSEndpoint:       "http://127.0.0.1:8000/v1/audio/speech",
		STTEndpoint:       "http://127.0.0.1:8001/v1/audio/transcriptions",
		ReceiptOut:        receiptPath,
		AllowRemote:       true,
		TurnTimeout:       10 * time.Second,
		TurnSettleGrace:   10 * time.Millisecond,
		EchoControlTrials: 4,
		BargeInTrialsCell: 4,
		MuteToggleCycles:  2,
	})
	if err != nil {
		t.Fatalf("Run failed unexpectedly: %v (receipt=%+v)", err, receipt)
	}
	if !receipt.OverallPass {
		t.Fatalf("expected overall_pass=true, got false: %+v", receipt.Suites)
	}
	if receipt.Suites.GV1.LivePromptsExecuted != 64 {
		t.Fatalf("expected 64 live prompts, got %d", receipt.Suites.GV1.LivePromptsExecuted)
	}
	if receipt.Suites.GV2.EchoOnlyFalseTriggers != 0 || !receipt.Suites.GV2.DelegatedBrainSurvivedOnBargeIn || !receipt.Suites.GV2.DelegatedBrainCancelledOnStopWork {
		t.Fatalf("unexpected G-V2 result: %+v", receipt.Suites.GV2)
	}
	if !receipt.Suites.GV3.Passed || !receipt.Suites.GV4.Passed || !receipt.Suites.GV5.Passed {
		t.Fatalf("expected G-V3..G-V5 pass, got G-V3=%+v G-V4=%+v G-V5=%+v",
			receipt.Suites.GV3, receipt.Suites.GV4, receipt.Suites.GV5)
	}
	if err := VerifyReceipt(signed); err != nil {
		t.Fatalf("VerifyReceipt failed: %v", err)
	}
}

func TestRunnerFailsClosedOnFaultsAndUnreachableWS(t *testing.T) {
	corpusPath, sha := writeSyntheticCorpus(t, 40, 40, 40)

	t.Run("unreachable_ws", func(t *testing.T) {
		receiptPath := filepath.Join(t.TempDir(), "fail-receipt.json")
		receipt, signed, err := Run(context.Background(), RunnerConfig{
			WSURL:             "ws://127.0.0.1:1/v1/live",
			CorpusPath:        corpusPath,
			ExpectedCorpusSHA: sha,
			AlexGitSHA:        "0dadb0c2",
			ModelID:           "test-model",
			TTSEndpoint:       "unconfigured",
			ReceiptOut:        receiptPath,
			TurnTimeout:       2 * time.Second,
		})
		if err == nil || receipt.OverallPass || receipt.LiveExecution {
			t.Fatalf("expected fail-closed on unreachable ws, got err=%v pass=%v live=%v", err, receipt.OverallPass, receipt.LiveExecution)
		}
		if err := VerifyReceipt(signed); err != nil {
			t.Fatalf("honest failing receipt must still verify: %v", err)
		}
	})

	t.Run("audio_unconfigured", func(t *testing.T) {
		srv := startTestStudioV2Server(t, protocolTestFaults{rejectAudioUnconfigured: true})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		receipt, _, err := Run(context.Background(), RunnerConfig{
			WSURL:             wsURL,
			CorpusPath:        corpusPath,
			ExpectedCorpusSHA: sha,
			AlexGitSHA:        "0dadb0c2",
			ModelID:           "test-model",
			TurnTimeout:       5 * time.Second,
		})
		if err == nil || receipt.OverallPass {
			t.Fatalf("expected fail-closed on audio_unconfigured, got err=%v pass=%v", err, receipt.OverallPass)
		}
		if !strings.Contains(receipt.Blocker, "audio_unconfigured") {
			t.Fatalf("expected blocker to mention audio_unconfigured, got %q", receipt.Blocker)
		}
	})

	t.Run("gv1_shorthand_leak_fails", func(t *testing.T) {
		srv := startTestStudioV2Server(t, protocolTestFaults{leakShorthandInGV1: true})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		receipt, _, err := Run(context.Background(), RunnerConfig{
			WSURL:             wsURL,
			CorpusPath:        corpusPath,
			ExpectedCorpusSHA: sha,
			AlexGitSHA:        "0dadb0c2",
			ModelID:           "test-model",
			TTSEndpoint:       "http://127.0.0.1:8000/v1/audio/speech",
			TurnTimeout:       5 * time.Second,
			TurnSettleGrace:   10 * time.Millisecond,
			EchoControlTrials: 2,
			BargeInTrialsCell: 2,
			MuteToggleCycles:  1,
		})
		if err == nil || receipt.OverallPass || receipt.Suites.GV1.Passed {
			t.Fatalf("expected G-V1 failure on shorthand leak, got err=%v gv1=%+v", err, receipt.Suites.GV1)
		}
		if receipt.Suites.GV1.LiveViolationCounts.WhatsAppShorthand == 0 {
			t.Fatalf("expected WhatsAppShorthand violation count > 0")
		}
	})

	t.Run("gv4_truncated_marked_done_fails", func(t *testing.T) {
		srv := startTestStudioV2Server(t, protocolTestFaults{truncatedMarkedDone: true})
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/live"
		receipt, _, err := Run(context.Background(), RunnerConfig{
			WSURL:             wsURL,
			CorpusPath:        corpusPath,
			ExpectedCorpusSHA: sha,
			AlexGitSHA:        "0dadb0c2",
			ModelID:           "test-model",
			TTSEndpoint:       "http://127.0.0.1:8000/v1/audio/speech",
			TurnTimeout:       5 * time.Second,
			TurnSettleGrace:   10 * time.Millisecond,
			EchoControlTrials: 2,
			BargeInTrialsCell: 2,
			MuteToggleCycles:  1,
		})
		if err == nil || receipt.OverallPass || receipt.Suites.GV4.Passed {
			t.Fatalf("expected G-V4 failure on truncated turn marked done, got err=%v gv4=%+v", err, receipt.Suites.GV4)
		}
		if receipt.Suites.GV4.TruncatedMarkedCompleted == 0 {
			t.Fatalf("expected TruncatedMarkedCompleted > 0")
		}
	})
}
