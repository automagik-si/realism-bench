package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/voicegate"
)

func main() {
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) int {
	fs := flag.NewFlagSet("voice-gate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var cfg voicegate.RunnerConfig
	var timeoutSec int

	fs.StringVar(&cfg.WSURL, "ws-url", "", "Live /v1/live WebSocket URL (required, e.g. ws://127.0.0.1:7700/v1/live)")
	fs.StringVar(&cfg.TokenEnv, "token-env", "", "Optional environment variable name holding Bearer token for /v1/live")
	fs.StringVar(&cfg.SigningKeyEnv, "signing-key-env", "", "Environment variable name holding HMAC-SHA256 signing key (required for overall_pass=true G-V5 receipts)")
	fs.StringVar(&cfg.CorpusPath, "corpus", "/var/tmp/eugenia-gv1-ptbr-spoken-corpus.jsonl", "Path to PT-BR spoken-register JSONL corpus")
	fs.StringVar(&cfg.ExpectedCorpusSHA, "expected-corpus-sha", voicegate.ExpectedCorpusSHA256, "Expected SHA-256 hex digest for --corpus (overall_pass requires the pinned Eugenia corpus SHA)")
	fs.StringVar(&cfg.AlexGitSHA, "alex-sha", "", "Exact 40-hex alex-harness git SHA under test")
	fs.StringVar(&cfg.ModelID, "model-id", "", "Voice/LLM model ID under test")
	fs.StringVar(&cfg.TTSEndpoint, "tts-endpoint", "", "Live TTS endpoint URL (redacted in signed receipt)")
	fs.StringVar(&cfg.STTEndpoint, "stt-endpoint", "", "Live STT endpoint URL (redacted in signed receipt)")
	fs.StringVar(&cfg.NearEndClipsDir, "near-end-clips-dir", "", "Directory containing recorded pt-BR/ and en/ near-end interrupt WAV clips (required for certification)")
	fs.StringVar(&cfg.WebEchoModule, "web-echo-module", "", "Path to alex-harness apps/web/src/lib/voiceEcho.ts for R7 speakerGuard + doubleTalkDetector (required for certification)")
	fs.StringVar(&cfg.EnumerationClip, "enumeration-clip", "", "Optional 24 kHz WAV file, comma-separated 4 WAV paths, or directory of WAV clips for the G-V4 multi-pause enumeration probe")
	fs.StringVar(&cfg.ReceiptOut, "receipt-out", "", "Output path for canonical signed G-V5 JSON receipt")
	fs.BoolVar(&cfg.AllowRemote, "allow-remote", true, "Send allow_remote=true on studio.start")
	fs.BoolVar(&cfg.DebugNonPassing, "debug-non-passing", false, "Explicit non-passing debug mode allowing <20 G-V2 trials (blocks overall_pass=true)")
	fs.IntVar(&timeoutSec, "turn-timeout-s", 45, "Per-turn timeout in seconds")
	fs.IntVar(&cfg.EchoControlTrials, "echo-trials", voicegate.MinEchoControlTrials, "Number of G-V2 echo-only control clips (minimum 20)")
	fs.IntVar(&cfg.BargeInTrialsCell, "barge-in-trials", voicegate.MinBargeInTrialsCell, "Number of G-V2 near-end interrupt trials per (locale, SNR) cell (minimum 20)")
	fs.IntVar(&cfg.MuteToggleCycles, "mute-cycles", 6, "Number of G-V4 repeated mute/unmute toggle cycles")

	if err := fs.Parse(args); err != nil {
		return 1
	}

	if (cfg.EchoControlTrials < voicegate.MinEchoControlTrials || cfg.BargeInTrialsCell < voicegate.MinBargeInTrialsCell) && !cfg.DebugNonPassing {
		fmt.Fprintf(os.Stderr, "voice-gate FAILED: --echo-trials (%d) and --barge-in-trials (%d) must be >= %d (or pass --debug-non-passing)\n",
			cfg.EchoControlTrials, cfg.BargeInTrialsCell, voicegate.MinBargeInTrialsCell)
		return 1
	}

	cfg.TurnTimeout = time.Duration(timeoutSec) * time.Second
	cfg.Log = os.Stderr

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	receipt, signed, err := voicegate.Run(ctx, cfg)
	if receipt != nil {
		fmt.Fprintf(os.Stderr,
			"voice-gate summary: overall_pass=%v live=%v G-V1=%v G-V2=%v G-V3=%v G-V4=%v G-V5=%v receipt_sha256=%s\n",
			receipt.OverallPass,
			receipt.LiveExecution,
			receipt.Suites.GV1.Passed,
			receipt.Suites.GV2.Passed,
			receipt.Suites.GV3.Passed,
			receipt.Suites.GV4.Passed,
			receipt.Suites.GV5.Passed,
			receipt.ReceiptSHA256,
		)
	}
	if cfg.ReceiptOut == "" && len(signed) > 0 {
		_, _ = os.Stdout.Write(signed)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "voice-gate FAILED: %v\n", err)
		return 1
	}
	if receipt == nil || !receipt.OverallPass {
		fmt.Fprintln(os.Stderr, "voice-gate FAILED: overall_pass is false")
		return 1
	}
	return 0
}
