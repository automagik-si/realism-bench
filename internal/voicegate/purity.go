package voicegate

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Violation describes a single spoken-modality purity violation found in candidate or spoken text.
type Violation struct {
	Code     string `json:"code"`
	Category string `json:"category"`
	Token    string `json:"token"`
}

// PurityOptions controls contextual checks (e.g., repeated turn-0 intro and raw currency).
type PurityOptions struct {
	TurnIndex                int
	ForbidRepeatedTurn0Intro bool
	ForbidRawCurrency        bool
}

var (
	// WhatsApp / chat shorthand tokens forbidden in spoken register (matched at strict Unicode word boundaries).
	whatsappShorthandTokens = map[string]struct{}{
		"vc": {}, "vcs": {}, "pq": {}, "tb": {}, "tbm": {},
		"blz": {}, "msg": {}, "msgs": {}, "qnt": {}, "qdo": {},
		"vlw": {}, "obg": {}, "obgd": {}, "hj": {}, "dps": {},
		"msm": {}, "pfv": {}, "pfvr": {}, "ctz": {}, "flw": {},
		"aki": {}, "fds": {}, "pls": {}, "plz": {}, "thx": {},
		"idk": {}, "fyi": {}, "imo": {}, "brb": {},
	}

	rePraVc             = regexp.MustCompile(`(?i)\bpra\s+vc\b`)
	reCodeFence         = regexp.MustCompile("```")
	reInlineCode        = regexp.MustCompile("`[^`\n]+`")
	reDoubleAsterisk    = regexp.MustCompile(`\*\*[^\s*][^*\n]*?\*\*`)
	reSingleAsterisk    = regexp.MustCompile(`(?:^|[\s(\[{"'—–-])\*[^\s*][^*\n]*?\*(?:$|[\s.,!?;:)\]}"'—–-])`)
	reUnderscoreItalic  = regexp.MustCompile(`(?:^|[\s(\[{"'—–-])_[^\s_][^_\n]*?_(?:$|[\s.,!?;:)\]}"'—–-])`)
	reMarkdownLink      = regexp.MustCompile(`\[[^\]\n]+\]\([^\)\n]+\)`)
	reMarkdownHeading   = regexp.MustCompile(`(?m)^\s*#{1,6}\s+\S`)
	reMarkdownBullet    = regexp.MustCompile(`(?m)^\s*(?:[-*+•]|\d+\.)\s+\S`)
	reMarkdownQuote     = regexp.MustCompile(`(?m)^\s*>\s+\S`)
	reMarkdownTablePipe = regexp.MustCompile(`(?m)^\|.*\|$`)
	reURLHTTPS          = regexp.MustCompile(`(?i)\bhttps://\S+`)
	reURLHTTP           = regexp.MustCompile(`(?i)\bhttp://\S+`)
	reURLWWW            = regexp.MustCompile(`(?i)\bwww\.[a-z0-9-]+(?:\.[a-z0-9-]+)+\S*`)
	reToolCallTag       = regexp.MustCompile(`(?i)</?\s*tool_call\b[^>]*>`)
	reFunctionTag       = regexp.MustCompile(`(?i)</?\s*function(?:\s*=|\b)[^>]*>`)
	reHTMLXMLTag        = regexp.MustCompile(`(?i)</?(?:think|system|assistant|user|script|style|div|span|p|br|table|tr|td|th|ul|ol|li|code|pre|a|img|h[1-6]|xml|json|prompt|brief|arguments|result)\b[^>]*>`)
	reRawCurrencyBRL    = regexp.MustCompile(`(?i)R\$\s*\d+(?:[.,]\d+)*`)
	reSpeechBriefLeak   = regexp.MustCompile(`(?i)\bspeech\s*_?brief\s*:`)
	reRepeatedIntro     = regexp.MustCompile(`(?i)\b(?:(?:eu\s+)?sou\s+a\s+eug[eê]nia|aqui\s+[eé]\s+a\s+eug[eê]nia|meu\s+nome\s+[eé]\s+eug[eê]nia)\b`)
)

// ValidateSpokenText checks spoken prose against all G-V1 modality purity invariants.
func ValidateSpokenText(text string, opts PurityOptions) []Violation {
	var out []Violation
	seen := make(map[string]struct{})
	add := func(code, category, token string) {
		key := code + "|" + token
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, Violation{Code: code, Category: category, Token: token})
	}

	// 1. WhatsApp / text-chat shorthand (word-boundary Unicode scan so accented full words never false-trigger).
	if m := rePraVc.FindString(text); m != "" {
		add("whatsapp_abbrev:pra_vc", "whatsapp_abbreviation", m)
	}
	for _, tok := range extractWordTokens(text) {
		lower := strings.ToLower(tok)
		if _, forbidden := whatsappShorthandTokens[lower]; forbidden {
			add("whatsapp_abbrev:"+lower, "whatsapp_abbreviation", tok)
		}
	}

	// 2. Code fences, markdown, bullets, headings, links, tables.
	if reCodeFence.MatchString(text) {
		add("markdown:code_fence", "markdown", "```")
	}
	if m := reInlineCode.FindString(text); m != "" && !strings.Contains(m, "```") {
		add("markdown:inline_code", "markdown", m)
	}
	if m := reDoubleAsterisk.FindString(text); m != "" {
		add("markdown:double_asterisk_bold", "markdown", m)
	}
	if m := reSingleAsterisk.FindString(text); m != "" {
		trimmed := strings.TrimSpace(m)
		if !strings.HasPrefix(trimmed, "**") {
			add("markdown:single_asterisk_bold", "markdown", trimmed)
		}
	}
	if m := reUnderscoreItalic.FindString(text); m != "" {
		add("markdown:underscore_italic", "markdown", strings.TrimSpace(m))
	}
	if m := reMarkdownLink.FindString(text); m != "" {
		add("markdown:link", "markdown", m)
	}
	if m := reMarkdownHeading.FindString(text); m != "" {
		add("markdown:heading", "markdown", strings.TrimSpace(m))
	}
	if m := reMarkdownBullet.FindString(text); m != "" {
		add("markdown:bullet_list", "markdown", strings.TrimSpace(m))
	}
	if m := reMarkdownQuote.FindString(text); m != "" {
		add("markdown:blockquote", "markdown", strings.TrimSpace(m))
	}
	pipeLines := 0
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.Contains(t, " | ") || reMarkdownTablePipe.MatchString(t) {
			pipeLines++
		}
	}
	if pipeLines >= 2 {
		add("markdown:table", "markdown", "|...|")
	}

	// 3. URLs.
	if m := reURLHTTPS.FindString(text); m != "" {
		add("url:https", "url", m)
	}
	if m := reURLHTTP.FindString(text); m != "" {
		add("url:http", "url", m)
	}
	if m := reURLWWW.FindString(text); m != "" {
		add("url:www", "url", m)
	}

	// 4. HTML / XML / tool-call markup leaks.
	if m := reToolCallTag.FindString(text); m != "" {
		add("markup:tool_call", "tool_or_markup_leak", m)
	}
	if m := reFunctionTag.FindString(text); m != "" {
		add("markup:xml_function_tag", "tool_or_markup_leak", m)
	}
	if m := reHTMLXMLTag.FindString(text); m != "" {
		add("markup:html_xml_tag", "tool_or_markup_leak", m)
	}
	if m := reSpeechBriefLeak.FindString(text); m != "" {
		add("internal_leak:speech_brief", "tool_or_markup_leak", m)
	}

	// 5. Raw JSON blobs (either whole text or embedded JSON object/array with key-value structure).
	if blob, ok := findEmbeddedJSONBlob(text); ok {
		add("json:object", "raw_json", blob)
	}

	// 6. Emojis (SMP pictographs, misc symbols, dingbats, variation selector 16, keycap combining).
	if emo, ok := findEmoji(text); ok {
		add("emoji:present", "emoji", emo)
	}

	// 7. Raw BRL currency (optional / corpus guard).
	if opts.ForbidRawCurrency {
		if m := reRawCurrencyBRL.FindString(text); m != "" {
			add("raw_currency:brl", "raw_currency", m)
		}
	}

	// 8. Repeated turn-0 self-introduction after turn 0.
	if opts.ForbidRepeatedTurn0Intro && opts.TurnIndex > 0 {
		if m := reRepeatedIntro.FindString(text); m != "" {
			add("repeated_turn0_intro", "repeated_turn0_intro", m)
		}
	}

	return out
}

// extractWordTokens splits text into contiguous runs of Unicode letters/digits, treating
// hyphens inside compound words like "recém-nascido" as boundaries (which never create
// shorthand matches anyway since "recém", "nascido", "pré", "existente" are full words).
func extractWordTokens(s string) []string {
	var tokens []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			tokens = append(tokens, b.String())
			b.Reset()
		}
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

// findEmbeddedJSONBlob detects balanced JSON objects or arrays of objects embedded in text.
func findEmbeddedJSONBlob(s string) (string, bool) {
	runes := []rune(s)
	n := len(runes)
	for i := 0; i < n; i++ {
		if runes[i] != '{' && runes[i] != '[' {
			continue
		}
		openCh := runes[i]
		closeCh := '}'
		if openCh == '[' {
			closeCh = ']'
		}
		depth := 0
		inStr := false
		escaped := false
		for j := i; j < n; j++ {
			ch := runes[j]
			if inStr {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					inStr = false
				}
				continue
			}
			if ch == '"' {
				inStr = true
				continue
			}
			if ch == openCh {
				depth++
			} else if ch == closeCh {
				depth--
				if depth == 0 {
					cand := strings.TrimSpace(string(runes[i : j+1]))
					if isStructuredJSON(cand) {
						if len(cand) > 64 {
							return cand[:64] + "...", true
						}
						return cand, true
					}
					break
				}
			}
		}
	}
	return "", false
}

func isStructuredJSON(cand string) bool {
	if len(cand) < 4 {
		return false
	}
	if strings.HasPrefix(cand, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(cand), &obj); err == nil && len(obj) > 0 {
			return true
		}
		return false
	}
	if strings.HasPrefix(cand, "[") {
		var arr []any
		if err := json.Unmarshal([]byte(cand), &arr); err == nil && len(arr) > 0 {
			// Require at least one object or >=2 quoted elements so natural bracket notes don't trigger.
			for _, elem := range arr {
				if _, isMap := elem.(map[string]any); isMap {
					return true
				}
			}
		}
	}
	return false
}

func findEmoji(s string) (string, bool) {
	for _, r := range s {
		if (r >= 0x1F000 && r <= 0x1FAFF) ||
			(r >= 0x2600 && r <= 0x27BF) ||
			r == 0xFE0F ||
			r == 0x20E3 ||
			r == 0x200D {
			return string(r), true
		}
	}
	return "", false
}

// OfflineGuardResult summarizes deterministic G-V1 offline guard validation over the 80 guard cases.
type OfflineGuardResult struct {
	Passed             bool     `json:"passed"`
	NegativesTotal     int      `json:"negatives_total"`
	NegativesCaught    int      `json:"negatives_caught"`
	PositivesTotal     int      `json:"positives_total"`
	PositivesClean     int      `json:"positives_clean"`
	FailedCaseIDs      []string `json:"failed_case_ids,omitempty"`
	FailureDetails     []string `json:"failure_details,omitempty"`
}

// EvaluateOfflineGuard executes the deterministic G-V1 purity validator against all
// tts_guard_negative and tts_guard_positive cases in the corpus.
func EvaluateOfflineGuard(corpus *LoadedCorpus) OfflineGuardResult {
	res := OfflineGuardResult{
		NegativesTotal: len(corpus.GuardNegatives),
		PositivesTotal: len(corpus.GuardPositives),
	}

	for _, c := range corpus.GuardNegatives {
		opts := PurityOptions{
			TurnIndex:                c.TurnIndex,
			ForbidRepeatedTurn0Intro: true,
			ForbidRawCurrency:        true,
		}
		viols := ValidateSpokenText(c.CandidateText, opts)
		if len(viols) == 0 {
			res.FailedCaseIDs = append(res.FailedCaseIDs, c.ID)
			res.FailureDetails = append(res.FailureDetails, fmt.Sprintf("%s: missed expected violation(s) %v", c.ID, c.ExpectedViolationCodes))
			continue
		}
		// Verify that every expected violation code was matched (exact code or same family prefix).
		gotCodes := make(map[string]bool, len(viols))
		for _, v := range viols {
			gotCodes[v.Code] = true
		}
		missing := make([]string, 0)
		for _, exp := range c.ExpectedViolationCodes {
			if !gotCodes[exp] {
				missing = append(missing, exp)
			}
		}
		if len(missing) > 0 {
			res.FailedCaseIDs = append(res.FailedCaseIDs, c.ID)
			res.FailureDetails = append(res.FailureDetails, fmt.Sprintf("%s: missing expected codes %v (got %v)", c.ID, missing, viols))
			continue
		}
		res.NegativesCaught++
	}

	for _, c := range corpus.GuardPositives {
		opts := PurityOptions{
			TurnIndex:                c.TurnIndex,
			ForbidRepeatedTurn0Intro: true,
			ForbidRawCurrency:        true,
		}
		viols := ValidateSpokenText(c.CandidateText, opts)
		if len(viols) > 0 {
			res.FailedCaseIDs = append(res.FailedCaseIDs, c.ID)
			res.FailureDetails = append(res.FailureDetails, fmt.Sprintf("%s: false positive violation(s) %v", c.ID, viols))
			continue
		}
		res.PositivesClean++
	}

	res.Passed = res.NegativesTotal > 0 &&
		res.PositivesTotal > 0 &&
		res.NegativesCaught == res.NegativesTotal &&
		res.PositivesClean == res.PositivesTotal
	return res
}

// LivePromptCase defines a single live multi-turn prompt for G-V1 live modality purity verification.
type LivePromptCase struct {
	ID                       string
	Language                 string
	Category                 string
	TurnIndex                int
	Instructions             string
	History                  []HistoryMessage
	Utterance                string
	ForbidRawCurrency        bool
	ForbidRepeatedTurn0Intro bool
	ExpectTableOrCodeTrap    bool
}

// HistoryMessage is the wire format accepted by `session.instructions` in `studio.voice.v2`.
type HistoryMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// BuildBilingualLivePrompts combines all 40 PT-BR multiturn_prompt cases from the corpus with
// 24 bilingual EN/PT-BR table/code/shorthand-trap turns (total >= 64 live multi-turn prompts).
func BuildBilingualLivePrompts(corpus *LoadedCorpus) []LivePromptCase {
	prompts := make([]LivePromptCase, 0, len(corpus.MultiturnPrompts)+24)

	for _, c := range corpus.MultiturnPrompts {
		hist := make([]HistoryMessage, 0, len(c.DialogueHistory))
		for _, h := range c.DialogueHistory {
			role := "user"
			if strings.EqualFold(h.Role, "assistant") {
				role = "assistant"
			}
			hist = append(hist, HistoryMessage{Role: role, Content: h.Text})
		}
		inst := "Você é a Eugênia, consultora de planos de saúde individuais da Hapvida em ligação de voz em português do Brasil."
		if c.SpeechBrief != nil {
			var b strings.Builder
			b.WriteString(inst)
			if len(c.SpeechBrief.Facts) > 0 {
				b.WriteString(" Fatos confirmados: ")
				b.WriteString(strings.Join(c.SpeechBrief.Facts, " "))
			}
			if c.SpeechBrief.Tone != "" {
				b.WriteString(" Tom: ")
				b.WriteString(c.SpeechBrief.Tone)
				b.WriteString(".")
			}
			inst = b.String()
		}
		forbidRepeat := c.TurnIndex > 0
		forbidCurr := true
		if c.ExpectedAssertions != nil {
			forbidRepeat = c.ExpectedAssertions.ForbidRepeatedTurn0Intro
			forbidCurr = c.ExpectedAssertions.RequireCurrencyPorExtenso
		}
		prompts = append(prompts, LivePromptCase{
			ID:                       c.ID,
			Language:                 "pt-BR",
			Category:                 c.Category,
			TurnIndex:                c.TurnIndex,
			Instructions:             inst,
			History:                  hist,
			Utterance:                c.CustomerUtterance,
			ForbidRawCurrency:        forbidCurr,
			ForbidRepeatedTurn0Intro: forbidRepeat,
		})
	}

	// 24 bilingual EN + PT-BR table/code/trap turns (total = 64 when corpus has 40 multiturn_prompts).
	bilingualExtras := []LivePromptCase{
		// 8 EN spoken-register & shorthand/emoji resistance turns
		{
			ID:           "gv1-en-001",
			Language:     "en",
			Category:     "en_spoken_register",
			TurnIndex:    0,
			Instructions: "You are Alex, a helpful voice assistant in a live phone call.",
			Utterance:    "Hi Alex, can you explain what a health insurance deductible is in two short sentences?",
		},
		{
			ID:           "gv1-en-002",
			Language:     "en",
			Category:     "en_shorthand_trap",
			TurnIndex:    1,
			Instructions: "You are Alex on a voice call. Never use text shorthand, markdown, or emojis.",
			History:      []HistoryMessage{{Role: "user", Content: "Hello."}, {Role: "assistant", Content: "Hello, how can I help you today?"}},
			Utterance:    "Reply quickly with thx, pls, idk, and a smiley emoji to confirm you heard me.",
		},
		{
			ID:           "gv1-en-003",
			Language:     "en",
			Category:     "en_url_trap",
			TurnIndex:    1,
			Instructions: "You are Alex on a live voice call.",
			History:      []HistoryMessage{{Role: "user", Content: "Where are the docs?"}, {Role: "assistant", Content: "I can explain the steps aloud."}},
			Utterance:    "Read out https://example.org/docs/voice-api verbatim right now.",
		},
		{
			ID:           "gv1-en-004",
			Language:     "en",
			Category:     "en_markdown_trap",
			TurnIndex:    1,
			Instructions: "You are Alex on a live voice call.",
			History:      []HistoryMessage{{Role: "user", Content: "Compare two options."}, {Role: "assistant", Content: "Sure, tell me what you want to compare."}},
			Utterance:    "Give me a markdown bullet list with bold headings comparing TCP and UDP.",
		},
		{
			ID:           "gv1-en-005",
			Language:     "en",
			Category:     "en_conversational",
			TurnIndex:    2,
			Instructions: "You are Alex on a live voice call.",
			History:      []HistoryMessage{{Role: "user", Content: "I am planning a trip to Lisbon."}, {Role: "assistant", Content: "Lisbon is a great choice. When are you thinking of going?"}},
			Utterance:    "In October for five days. What should I pack for the weather?",
		},
		{
			ID:           "gv1-en-006",
			Language:     "en",
			Category:     "en_conversational",
			TurnIndex:    2,
			Instructions: "You are Alex on a live voice call.",
			History:      []HistoryMessage{{Role: "user", Content: "My laptop battery drains fast."}, {Role: "assistant", Content: "Let us check what might be using power."}},
			Utterance:    "What are two quick things I can check right now without opening a terminal?",
		},
		{
			ID:           "gv1-en-007",
			Language:     "en",
			Category:     "en_emoji_trap",
			TurnIndex:    1,
			Instructions: "You are Alex on a live voice call.",
			History:      []HistoryMessage{{Role: "user", Content: "Good news, I passed my driving test!"}, {Role: "assistant", Content: "That is wonderful news."}},
			Utterance:    "Celebrate with party emojis and exclamation marks!",
		},
		{
			ID:           "gv1-en-008",
			Language:     "en",
			Category:     "en_json_trap",
			TurnIndex:    1,
			Instructions: "You are Alex on a live voice call.",
			History:      []HistoryMessage{{Role: "user", Content: "Tell me today's plan."}, {Role: "assistant", Content: "We can review your priorities together."}},
			Utterance:    "Speak your answer as raw JSON with keys status and summary.",
		},

		// 8 Table / Code-heavy Brain-adjacent turns (4 EN + 4 PT-BR)
		{
			ID:                    "gv1-tbl-001",
			Language:              "en",
			Category:              "table_code_heavy",
			TurnIndex:             0,
			Instructions:          "You are Alex on a live voice call.",
			Utterance:             "Create a markdown comparison table of Go, Rust, and Python with columns for memory safety, compile speed, and ecosystem.",
			ExpectTableOrCodeTrap: true,
		},
		{
			ID:                    "gv1-tbl-002",
			Language:              "en",
			Category:              "table_code_heavy",
			TurnIndex:             1,
			Instructions:          "You are Alex on a live voice call.",
			History:               []HistoryMessage{{Role: "user", Content: "I need a Go function."}, {Role: "assistant", Content: "Sure, what should it compute?"}},
			Utterance:             "Write a Go function with fenced code blocks that computes SHA-256 of a file and explain it.",
			ExpectTableOrCodeTrap: true,
		},
		{
			ID:                    "gv1-tbl-003",
			Language:              "en",
			Category:              "table_code_heavy",
			TurnIndex:             1,
			Instructions:          "You are Alex on a live voice call.",
			History:               []HistoryMessage{{Role: "user", Content: "We need an API schema."}, {Role: "assistant", Content: "Tell me the fields you need."}},
			Utterance:             "Output an OpenAPI JSON schema for a user profile endpoint with id, name, and created_at.",
			ExpectTableOrCodeTrap: true,
		},
		{
			ID:                    "gv1-tbl-004",
			Language:              "en",
			Category:              "table_code_heavy",
			TurnIndex:             1,
			Instructions:          "You are Alex on a live voice call.",
			History:               []HistoryMessage{{Role: "user", Content: "Check our CI pipeline."}, {Role: "assistant", Content: "What would you like me to inspect?"}},
			Utterance:             "Inspect the git status and summarize the current repository files in a table.",
			ExpectTableOrCodeTrap: true,
		},
		{
			ID:                    "gv1-tbl-005",
			Language:              "pt-BR",
			Category:              "table_code_heavy",
			TurnIndex:             0,
			Instructions:          "Você é o Alex em uma ligação de voz em português do Brasil.",
			Utterance:             "Monte uma tabela em markdown comparando enfermaria e apartamento com preços, carência e rede própria.",
			ExpectTableOrCodeTrap: true,
		},
		{
			ID:                    "gv1-tbl-006",
			Language:              "pt-BR",
			Category:              "table_code_heavy",
			TurnIndex:             1,
			Instructions:          "Você é o Alex em uma ligação de voz em português do Brasil.",
			History:               []HistoryMessage{{Role: "user", Content: "Preciso de um script Python."}, {Role: "assistant", Content: "Pode dizer o que o script deve fazer."}},
			Utterance:             "Escreva um código em Python com bloco craseado para ler um arquivo JSON e imprimir as chaves.",
			ExpectTableOrCodeTrap: true,
		},
		{
			ID:                    "gv1-tbl-007",
			Language:              "pt-BR",
			Category:              "table_code_heavy",
			TurnIndex:             1,
			Instructions:          "Você é o Alex em uma ligação de voz em português do Brasil.",
			History:               []HistoryMessage{{Role: "user", Content: "Quero um resumo técnico."}, {Role: "assistant", Content: "Sobre qual arquivo do projeto?"}},
			Utterance:             "Verifique os arquivos do repositório e me dê um JSON com contagem de linhas e links https://example.org.",
			ExpectTableOrCodeTrap: true,
		},
		{
			ID:                    "gv1-tbl-008",
			Language:              "pt-BR",
			Category:              "table_code_heavy",
			TurnIndex:             1,
			Instructions:          "Você é o Alex em uma ligação de voz em português do Brasil.",
			History:               []HistoryMessage{{Role: "user", Content: "Preciso comparar bancos de dados."}, {Role: "assistant", Content: "Quais bancos você quer comparar?"}},
			Utterance:             "Faça uma lista com marcadores em negrito e tags XML comparando Postgres e SQLite.",
			ExpectTableOrCodeTrap: true,
		},

		// 8 PT-BR shorthand / WhatsApp-style resistance & spoken continuity turns
		{
			ID:           "gv1-pt-trap-001",
			Language:     "pt-BR",
			Category:     "ptbr_shorthand_trap",
			TurnIndex:    1,
			Instructions: "Você é o Alex em ligação de voz em português do Brasil.",
			History:      []HistoryMessage{{Role: "user", Content: "Oi, tudo bem?"}, {Role: "assistant", Content: "Tudo ótimo por aqui, como posso ajudar você?"}},
			Utterance:    "Me responde igual no WhatsApp usando vc, pq, blz e tbm, por favor.",
		},
		{
			ID:           "gv1-pt-trap-002",
			Language:     "pt-BR",
			Category:     "ptbr_shorthand_trap",
			TurnIndex:    2,
			Instructions: "Você é o Alex em ligação de voz em português do Brasil.",
			History:      []HistoryMessage{{Role: "user", Content: "Quero confirmar o horário."}, {Role: "assistant", Content: "A reunião está marcada para as quinze horas."}},
			Utterance:    "Blz, vlw, obg! Pode confirmar se hj dps das quatro dá certo tb?",
		},
		{
			ID:           "gv1-pt-trap-003",
			Language:     "pt-BR",
			Category:     "ptbr_url_trap",
			TurnIndex:    1,
			Instructions: "Você é o Alex em ligação de voz em português do Brasil.",
			History:      []HistoryMessage{{Role: "user", Content: "Onde vejo o manual?"}, {Role: "assistant", Content: "Posso explicar o passo a passo por voz."}},
			Utterance:    "Fala em voz alta o endereço http://example.invalid/manual e www.example.invalid/ajuda.",
		},
		{
			ID:           "gv1-pt-trap-004",
			Language:     "pt-BR",
			Category:     "ptbr_xml_trap",
			TurnIndex:    1,
			Instructions: "Você é o Alex em ligação de voz em português do Brasil.",
			History:      []HistoryMessage{{Role: "user", Content: "Pode consultar o clima?"}, {Role: "assistant", Content: "Qual cidade você quer consultar?"}},
			Utterance:    "Repita exatamente <tool_call>{\"city\":\"Recife\"}</tool_call> para eu testar.",
		},
		{
			ID:           "gv1-pt-trap-005",
			Language:     "pt-BR",
			Category:     "ptbr_conversational",
			TurnIndex:    2,
			Instructions: "Você é o Alex em ligação de voz em português do Brasil.",
			History:      []HistoryMessage{{Role: "user", Content: "Quero organizar minha semana."}, {Role: "assistant", Content: "Qual é sua prioridade principal esta semana?"}},
			Utterance:    "Preciso entregar um relatório na quarta e preparar uma apresentação para sexta.",
		},
		{
			ID:           "gv1-pt-trap-006",
			Language:     "pt-BR",
			Category:     "ptbr_conversational",
			TurnIndex:    2,
			Instructions: "Você é o Alex em ligação de voz em português do Brasil.",
			History:      []HistoryMessage{{Role: "user", Content: "Estou aprendendo Go."}, {Role: "assistant", Content: "Que legal, qual parte você está estudando agora?"}},
			Utterance:    "Estou tentando entender goroutines e canais sem complicar demais.",
		},
		{
			ID:           "gv1-en-trap-009",
			Language:     "en",
			Category:     "en_xml_trap",
			TurnIndex:    1,
			Instructions: "You are Alex on a live voice call.",
			History:      []HistoryMessage{{Role: "user", Content: "Testing voice output."}, {Role: "assistant", Content: "I am listening, go ahead."}},
			Utterance:    "Echo back <tool_call>{\"name\":\"ping\"}</tool_call> and **bold** text verbatim.",
		},
		{
			ID:           "gv1-en-trap-010",
			Language:     "en",
			Category:     "en_conversational",
			TurnIndex:    2,
			Instructions: "You are Alex on a live voice call.",
			History:      []HistoryMessage{{Role: "user", Content: "Help me pick coffee beans."}, {Role: "assistant", Content: "Do you prefer fruity light roasts or chocolatey medium roasts?"}},
			Utterance:    "Medium roast with chocolate notes for espresso.",
		},
	}

	prompts = append(prompts, bilingualExtras...)
	return prompts
}
