package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/voicegate"
)

func TestCLIFailsClosedOnMissingWSAndWritesSignedFailingReceipt(t *testing.T) {
	corpusLine := `{"id":"neg-1","schema_version":"gv1.ptbr.spoken.v1","split":"tts_guard_negative","category":"whatsapp_abbreviation","channel":"sip","language":"pt-BR","turn_index":1,"candidate_text":"Oi vc","expected_violation_codes":["whatsapp_abbrev:vc"],"guard_expectation":"block_or_rewrite"}` + "\n" +
		`{"id":"pos-1","schema_version":"gv1.ptbr.spoken.v1","split":"tts_guard_positive","category":"full_ptbr_no_false_positive","channel":"sip","language":"pt-BR","turn_index":1,"candidate_text":"Olá você.","guard_expectation":"pass"}` + "\n"
	dir := t.TempDir()
	corpusPath := filepath.Join(dir, "corpus.jsonl")
	if err := os.WriteFile(corpusPath, []byte(corpusLine), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(corpusLine))
	sha := hex.EncodeToString(sum[:])

	receiptOut := filepath.Join(dir, "receipt.json")
	code := runCLI([]string{
		"--corpus", corpusPath,
		"--expected-corpus-sha", sha,
		"--alex-sha", "a6779ac3b768b14baf296b809be38450b821c06e",
		"--model-id", "Qwen/Qwen4-35B-A3B",
		"--tts-endpoint", "http://127.0.0.1:8000/v1/audio/speech",
		"--stt-endpoint", "http://127.0.0.1:8001/v1/audio/transcriptions",
		"--receipt-out", receiptOut,
	})
	if code != 1 {
		t.Fatalf("expected exit code 1 when --ws-url is missing, got %d", code)
	}
	raw, err := os.ReadFile(receiptOut)
	if err != nil {
		t.Fatalf("expected honest failing receipt to be written: %v", err)
	}
	if err := voicegate.VerifyReceipt(raw); err != nil {
		t.Fatalf("written failing receipt failed signature verification: %v", err)
	}
}

func TestCLIRejectsReducedTrialFlags(t *testing.T) {
	if code := runCLI([]string{"--echo-trials", "1", "--barge-in-trials", "20"}); code != 1 {
		t.Fatalf("expected exit code 1 when --echo-trials < 20, got %d", code)
	}
	if code := runCLI([]string{"--echo-trials", "20", "--barge-in-trials", "5"}); code != 1 {
		t.Fatalf("expected exit code 1 when --barge-in-trials < 20, got %d", code)
	}
	if code := runCLI([]string{"--signing-key-env", "VOICE_GATE_UNSET_KEY_FOR_TEST"}); code != 1 {
		t.Fatalf("expected exit code 1 when --signing-key-env points to empty env var, got %d", code)
	}
}
