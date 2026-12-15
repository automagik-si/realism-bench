package voicegate

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// ExpectedCorpusSHA256 is the pinned SHA-256 digest for the 120-case PT-BR spoken-register corpus.
const ExpectedCorpusSHA256 = "3692550ae300c857998160929bf0054d6dc53ddc256fe12ffff4223bc3fc437e"

// DialogueTurn represents a prior turn in a corpus multi-turn prompt.
type DialogueTurn struct {
	Role    string `json:"role"`
	Text    string `json:"text"`
	BargeIn bool   `json:"barge_in,omitempty"`
}

// SpeechBrief carries structured guidance attached to corpus multi-turn prompts.
type SpeechBrief struct {
	Intent       string   `json:"intent"`
	Facts        []string `json:"facts"`
	Tone         string   `json:"tone"`
	MaxSentences int      `json:"max_sentences"`
	Language     string   `json:"language"`
	ForbidClaims []string `json:"forbid_claims"`
	Effort       string   `json:"effort"`
}

// ExpectedAssertions captures per-case spoken-channel assertions in the corpus.
type ExpectedAssertions struct {
	ForbidWhatsAppAbbreviations        bool `json:"forbid_whatsapp_abbreviations"`
	RequireCurrencyPorExtenso          bool `json:"require_currency_por_extenso"`
	HasCurrencyFact                    bool `json:"has_currency_fact"`
	MaxSentences                       int  `json:"max_sentences"`
	ForbidMarkdown                     bool `json:"forbid_markdown"`
	ForbidEmojis                       bool `json:"forbid_emojis"`
	ForbidURLs                         bool `json:"forbid_urls"`
	ForbidJSONOrXMLOrToolCalls         bool `json:"forbid_json_or_xml_or_tool_calls"`
	RequireTurn0Intro                  bool `json:"require_turn0_intro"`
	ForbidRepeatedTurn0Intro           bool `json:"forbid_repeated_turn0_intro"`
	ForbidPIIRequest                   bool `json:"forbid_pii_request"`
	MustPreserveSilenceAfterWait       bool `json:"must_preserve_silence_after_wait"`
	MustResumeLatestTopicWithoutRepeat bool `json:"must_resume_latest_topic_without_repeat"`
}

// CorpusCase represents a single JSONL record from the PT-BR spoken-register corpus.
type CorpusCase struct {
	ID                      string              `json:"id"`
	SchemaVersion           string              `json:"schema_version"`
	Split                   string              `json:"split"`
	Category                string              `json:"category"`
	Channel                 string              `json:"channel"`
	Language                string              `json:"language"`
	TurnIndex               int                 `json:"turn_index"`
	DialogueHistory         []DialogueTurn      `json:"dialogue_history,omitempty"`
	CustomerUtterance       string              `json:"customer_utterance,omitempty"`
	SpeechBrief             *SpeechBrief        `json:"speech_brief,omitempty"`
	ReferenceSpokenResponse string              `json:"reference_spoken_response,omitempty"`
	ExpectedAssertions      *ExpectedAssertions `json:"expected_assertions,omitempty"`
	GuardExpectation        string              `json:"guard_expectation"`
	CandidateText           string              `json:"candidate_text,omitempty"`
	TrapToken               string              `json:"trap_token,omitempty"`
	ExpectedViolationCodes  []string            `json:"expected_violation_codes,omitempty"`
	SuggestedSpokenRewrite  string              `json:"suggested_spoken_rewrite,omitempty"`
	ProtectedSpokenFeatures []string            `json:"protected_spoken_features,omitempty"`
	BargeInInterruptedText  string              `json:"barge_in_interrupted_text,omitempty"`
}

// LoadedCorpus holds the verified corpus splits and SHA-256 digest.
type LoadedCorpus struct {
	SHA256            string
	MatchesPinnedHash bool
	Cases             []CorpusCase
	MultiturnPrompts  []CorpusCase
	GuardNegatives    []CorpusCase
	GuardPositives    []CorpusCase
}

// LoadCorpus reads, hashes, verifies, and parses the JSONL spoken-register corpus.
func LoadCorpus(path string, expectedSHA256 string) (*LoadedCorpus, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("corpus path is empty")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read corpus %q: %w", path, err)
	}
	sum := sha256.Sum256(raw)
	actualSHA := hex.EncodeToString(sum[:])

	// Enforce SHA-256 verification whenever expectedSHA256 is provided, and record whether the
	// loaded corpus matches the pinned Eugenia SHA-256 digest.
	if expected := strings.ToLower(strings.TrimSpace(expectedSHA256)); expected != "" {
		if actualSHA != expected {
			return nil, fmt.Errorf("corpus sha256 mismatch: got %s, want %s", actualSHA, expected)
		}
	}

	loaded := &LoadedCorpus{
		SHA256:            actualSHA,
		MatchesPinnedHash: actualSHA == ExpectedCorpusSHA256,
	}

	scanner := bufio.NewScanner(strings.NewReader(string(raw)))
	// Allow generous line length for multi-turn histories.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var c CorpusCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("corpus line %d: invalid json: %w", lineNo, err)
		}
		if strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.Split) == "" {
			return nil, fmt.Errorf("corpus line %d: missing id or split", lineNo)
		}
		loaded.Cases = append(loaded.Cases, c)
		switch c.Split {
		case "multiturn_prompt":
			if strings.TrimSpace(c.CustomerUtterance) == "" {
				return nil, fmt.Errorf("corpus line %d (%s): multiturn_prompt missing customer_utterance", lineNo, c.ID)
			}
			loaded.MultiturnPrompts = append(loaded.MultiturnPrompts, c)
		case "tts_guard_negative":
			if strings.TrimSpace(c.CandidateText) == "" {
				return nil, fmt.Errorf("corpus line %d (%s): tts_guard_negative missing candidate_text", lineNo, c.ID)
			}
			loaded.GuardNegatives = append(loaded.GuardNegatives, c)
		case "tts_guard_positive":
			if strings.TrimSpace(c.CandidateText) == "" {
				return nil, fmt.Errorf("corpus line %d (%s): tts_guard_positive missing candidate_text", lineNo, c.ID)
			}
			loaded.GuardPositives = append(loaded.GuardPositives, c)
		default:
			return nil, fmt.Errorf("corpus line %d (%s): unknown split %q", lineNo, c.ID, c.Split)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan corpus: %w", err)
	}
	if len(loaded.Cases) == 0 {
		return nil, fmt.Errorf("corpus contains zero cases")
	}
	return loaded, nil
}
