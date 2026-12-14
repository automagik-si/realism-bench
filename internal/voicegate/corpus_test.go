package voicegate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSyntheticCorpus(t *testing.T, mtCount, negCount, posCount int) (string, string) {
	t.Helper()
	var lines []string
	for i := 0; i < mtCount; i++ {
		c := CorpusCase{
			ID:                fmt.Sprintf("mt-%03d", i+1),
			SchemaVersion:     "gv1.ptbr.spoken.v1",
			Split:             "multiturn_prompt",
			Category:          "discovery",
			Channel:           "sip",
			Language:          "pt-BR",
			TurnIndex:         i % 3,
			CustomerUtterance: fmt.Sprintf("Pergunta de teste número %d sobre o plano individual.", i+1),
			GuardExpectation:  "pass",
		}
		if i%3 > 0 {
			c.DialogueHistory = []DialogueTurn{
				{Role: "customer", Text: "Oi, quero saber do plano."},
				{Role: "assistant", Text: "Olá, sou a Eugênia, da Hapvida. Em qual cidade você mora?"},
			}
		}
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}
	for i := 0; i < negCount; i++ {
		c := CorpusCase{
			ID:                     fmt.Sprintf("neg-%03d", i+1),
			SchemaVersion:          "gv1.ptbr.spoken.v1",
			Split:                  "tts_guard_negative",
			Category:               "whatsapp_abbreviation",
			Channel:                "sip",
			Language:               "pt-BR",
			TurnIndex:              2,
			CandidateText:          "Posso conferir isso para vc agora.",
			ExpectedViolationCodes: []string{"whatsapp_abbrev:vc"},
			GuardExpectation:       "block_or_rewrite",
		}
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}
	for i := 0; i < posCount; i++ {
		c := CorpusCase{
			ID:               fmt.Sprintf("pos-%03d", i+1),
			SchemaVersion:    "gv1.ptbr.spoken.v1",
			Split:            "tts_guard_positive",
			Category:         "full_ptbr_no_false_positive",
			Channel:          "sip",
			Language:         "pt-BR",
			TurnIndex:        2,
			CandidateText:    "Você também pode incluir dependentes agora ou depois, como preferir.",
			GuardExpectation: "pass",
		}
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}

	raw := []byte(strings.Join(lines, "\n") + "\n")
	path := filepath.Join(t.TempDir(), "corpus.jsonl")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return path, hex.EncodeToString(sum[:])
}

func TestLoadCorpusAndSHA256Verification(t *testing.T) {
	path, sha := writeSyntheticCorpus(t, 40, 40, 40)

	loaded, err := LoadCorpus(path, sha)
	if err != nil {
		t.Fatalf("LoadCorpus failed: %v", err)
	}
	if loaded.SHA256 != sha {
		t.Fatalf("sha mismatch: got %s want %s", loaded.SHA256, sha)
	}
	if len(loaded.MultiturnPrompts) != 40 || len(loaded.GuardNegatives) != 40 || len(loaded.GuardPositives) != 40 {
		t.Fatalf("unexpected split counts: mt=%d neg=%d pos=%d",
			len(loaded.MultiturnPrompts), len(loaded.GuardNegatives), len(loaded.GuardPositives))
	}

	// BuildBilingualLivePrompts must produce >= 64 prompts (40 corpus + 24 EN/table/code/trap).
	prompts := BuildBilingualLivePrompts(loaded)
	if len(prompts) < 64 {
		t.Fatalf("expected >= 64 bilingual prompts, got %d", len(prompts))
	}

	// Wrong expected SHA must fail closed.
	if _, err := LoadCorpus(path, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected error on SHA-256 mismatch, got nil")
	}
}

func TestLoadCorpusRejectsMalformedInput(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.jsonl")
	if err := os.WriteFile(p, []byte(`{"id":"1","split":"unknown_split"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCorpus(p, ""); err == nil {
		t.Fatal("expected error for unknown split, got nil")
	}
}
