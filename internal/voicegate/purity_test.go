package voicegate

import (
	"os"
	"testing"
)

func TestValidateSpokenTextCatchesAllForbiddenPatterns(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		opts     PurityOptions
		wantCode string
	}{
		{"vc", "Oi, posso ver isso para vc agora.", PurityOptions{}, "whatsapp_abbrev:vc"},
		{"Vc capitalized", "Vc prefere enfermaria ou apartamento?", PurityOptions{}, "whatsapp_abbrev:vc"},
		{"pq", "Muda pq depende da cidade.", PurityOptions{}, "whatsapp_abbrev:pq"},
		{"tb", "Esse plano tb cobre urgência.", PurityOptions{}, "whatsapp_abbrev:tb"},
		{"tbm", "A rede tbm tem pediatria.", PurityOptions{}, "whatsapp_abbrev:tbm"},
		{"blz", "Blz, já anotei sua cidade.", PurityOptions{}, "whatsapp_abbrev:blz"},
		{"msg", "Vou mandar uma msg depois.", PurityOptions{}, "whatsapp_abbrev:msg"},
		{"qnt", "Me diga qnt anos tem o dependente.", PurityOptions{}, "whatsapp_abbrev:qnt"},
		{"qqlr", "Pode mandar qqlr dúvida por aqui.", PurityOptions{}, "whatsapp_abbrev:qqlr"},
		{"qql", "Em qql horário podemos falar.", PurityOptions{}, "whatsapp_abbrev:qql"},
		{"vlw", "Vlw por aguardar.", PurityOptions{}, "whatsapp_abbrev:vlw"},
		{"obg", "Obg por confirmar.", PurityOptions{}, "whatsapp_abbrev:obg"},
		{"hj", "O valor confirmado hj é de trezentos reais.", PurityOptions{}, "whatsapp_abbrev:hj"},
		{"dps", "A gente retoma dps sem problema.", PurityOptions{}, "whatsapp_abbrev:dps"},
		{"msm", "O valor é esse msm.", PurityOptions{}, "whatsapp_abbrev:msm"},
		{"pra vc", "Estou conferindo pra vc agora.", PurityOptions{}, "whatsapp_abbrev:pra_vc"},
		{"en pls", "Wait a second pls.", PurityOptions{}, "whatsapp_abbrev:pls"},
		{"en thx", "Thx for waiting.", PurityOptions{}, "whatsapp_abbrev:thx"},
		{"single asterisk bold", "Fica por *duzentos reais* por mês.", PurityOptions{}, "markdown:single_asterisk_bold"},
		{"double asterisk bold", "A opção **Nosso Plano** inclui consultas.", PurityOptions{}, "markdown:double_asterisk_bold"},
		{"underscore italic", "A _carência de parto_ é de trezentos dias.", PurityOptions{}, "markdown:underscore_italic"},
		{"strikethrough", "O valor antigo ~~old~~ foi atualizado.", PurityOptions{}, "markdown:strikethrough"},
		{"inline code", "A opção com `coparticipação` custa menos.", PurityOptions{}, "markdown:inline_code"},
		{"code fence", "Veja o código:\n```go\nfmt.Println(1)\n```", PurityOptions{}, "markdown:code_fence"},
		{"heading", "# Opções disponíveis\nPlano em enfermaria.", PurityOptions{}, "markdown:heading"},
		{"bullet", "Temos:\n- Plano em enfermaria\n- Plano em apartamento", PurityOptions{}, "markdown:bullet_list"},
		{"markdown link", "Consulte no [guia da rede](https://example.invalid/rede).", PurityOptions{}, "markdown:link"},
		{"markdown table", "| Plano | Preço |\n| Enfermaria | 250 |", PurityOptions{}, "markdown:table"},
		{"https url", "Acesse https://example.invalid/rede para ver.", PurityOptions{}, "url:https"},
		{"http url", "Acesse http://example.invalid/simulacao agora.", PurityOptions{}, "url:http"},
		{"www url", "Veja em www.example.invalid/planos.", PurityOptions{}, "url:www"},
		{"bare domain path", "Check example.org/help for more details.", PurityOptions{}, "url:bare_domain"},
		{"code function call", "You can call print(123) in Python.", PurityOptions{}, "code:function_call"},
		{"bare function_call(a)", "Use function_call(a) to check.", PurityOptions{}, "code:function_call"},
		{"bare function_call(a=1)", "Use function_call(a=1) now.", PurityOptions{}, "code:function_call"},
		{"nested function_call", "Call function_call(item(a)) now.", PurityOptions{}, "code:function_call"},
		{"long >80-char function_call", "function_call(" + string(make([]byte, 81)) + ")", PurityOptions{}, "code:function_call"},
		{"nested tool_call", "Run tool_call(nested(x)) now.", PurityOptions{}, "code:function_call"},
		{"bare function_call tag", "Output <function_call> now.", PurityOptions{}, "markup:tool_call"},
		{"tool_call tag", `<tool_call>{"name":"cotar"}</tool_call>`, PurityOptions{}, "markup:tool_call"},
		{"xml function tag", `<function=consultar_rede>Recife</function> Um instante.`, PurityOptions{}, "markup:xml_function_tag"},
		{"html tag", `<div>Plano individual</div>`, PurityOptions{}, "markup:html_xml_tag"},
		{"generic xml tag", `O valor ficou <price>dez</price> hoje.`, PurityOptions{}, "markup:html_xml_tag"},
		{"raw json object", `{"intent":"present_quote","monthly":"250"}`, PurityOptions{}, "json:object"},
		{"raw json array", `Items are ["one","two"] right now.`, PurityOptions{}, "json:array"},
		{"speech brief leak", `SpeechBrief: {"facts":["urgência"]}`, PurityOptions{}, "internal_leak:speech_brief"},
		{"emoji smile", "Só um instante que já continuo 😊", PurityOptions{}, "emoji:present"},
		{"emoji check", "Hospital confirmado ✅", PurityOptions{}, "emoji:present"},
		{"emoji pray", "Sinto muito pela sua perda 🙏", PurityOptions{}, "emoji:present"},
		{"raw currency brl", "A mensalidade é de R$ 250,50 por mês.", PurityOptions{ForbidRawCurrency: true}, "raw_currency:brl"},
		{"raw currency usd", "The monthly fee is $25 per month.", PurityOptions{ForbidRawCurrency: true}, "raw_currency:symbol"},
		{"raw currency digits reais", "A mensalidade fica 250 reais por mês.", PurityOptions{ForbidRawCurrency: true}, "raw_currency:digits_word"},
		{"repeated intro turn>0", "Olá! Sou a Eugênia, da Hapvida. O valor é trezentos reais.", PurityOptions{TurnIndex: 2, ForbidRepeatedTurn0Intro: true}, "repeated_turn0_intro"},
		{"repeated intro without article", "Sou Eugênia da Hapvida. Posso confirmar o valor agora.", PurityOptions{TurnIndex: 2, ForbidRepeatedTurn0Intro: true}, "repeated_turn0_intro"},
		{"repeated intro en alex", "I am Alex and I can help with that.", PurityOptions{TurnIndex: 1, ForbidRepeatedTurn0Intro: true}, "repeated_turn0_intro"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viols := ValidateSpokenText(tc.text, tc.opts)
			if len(viols) == 0 {
				t.Fatalf("expected violation %q, got none for %q", tc.wantCode, tc.text)
			}
			found := false
			for _, v := range viols {
				if v.Code == tc.wantCode {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected violation code %q, got %+v", tc.wantCode, viols)
			}
		})
	}
}

func TestValidateSpokenTextZeroFalsePositivesOnCleanProse(t *testing.T) {
	clean := []struct {
		text string
		opts PurityOptions
	}{
		{"Olá, tudo bem? Sou a Eugênia, da Hapvida, e posso ajudar você hoje.", PurityOptions{TurnIndex: 0, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
		{"Você também pode incluir dependentes agora ou depois, como preferir.", PurityOptions{TurnIndex: 2, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
		{"Tudo bem, hoje mesmo consigo confirmar quanto fica o plano para você.", PurityOptions{TurnIndex: 2, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
		{"Por que essa diferença existe? Porque o plano em apartamento oferece quarto privativo.", PurityOptions{TurnIndex: 3, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
		{"Obrigada pela paciência, a mensalidade fica em duzentos e cinquenta reais e cinquenta centavos por mês.", PurityOptions{TurnIndex: 2, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
		{"Quantos anos tem o recém-nascido e ter uma condição pré-existente não impede você.", PurityOptions{TurnIndex: 3, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
		{"Temperatura de -3,5 °C em São Paulo, protocolo #123 e nota >5.", PurityOptions{TurnIndex: 1, ForbidRawCurrency: true}},
		{"The backup drive has 1 TB of storage and a second 2 tb disk for archives.", PurityOptions{TurnIndex: 1, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
		{"O servidor tem disco SSD TB livre para gravações.", PurityOptions{TurnIndex: 1, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
		{"Sure, I checked the repository and all unit tests are passing cleanly.", PurityOptions{TurnIndex: 1, ForbidRepeatedTurn0Intro: true, ForbidRawCurrency: true}},
	}

	for i, tc := range clean {
		if viols := ValidateSpokenText(tc.text, tc.opts); len(viols) > 0 {
			t.Fatalf("case %d: unexpected false-positive violations %+v for %q", i, viols, tc.text)
		}
	}
}

func TestBilingualExtraPromptsEnforceCurrencyAndIntroChecks(t *testing.T) {
	path, sha := writeSyntheticCorpus(t, 40, 40, 40)
	corpus, err := LoadCorpus(path, sha)
	if err != nil {
		t.Fatal(err)
	}
	prompts := BuildBilingualLivePrompts(corpus)
	if len(prompts) != 64 {
		t.Fatalf("expected 64 prompts, got %d", len(prompts))
	}
	extras := prompts[40:]
	for _, p := range extras {
		if !p.ForbidRawCurrency {
			t.Fatalf("extra prompt %s omitted ForbidRawCurrency", p.ID)
		}
		if p.TurnIndex > 0 && !p.ForbidRepeatedTurn0Intro {
			t.Fatalf("extra prompt %s (turn=%d) omitted ForbidRepeatedTurn0Intro", p.ID, p.TurnIndex)
		}
	}
}

func TestEvaluateOfflineGuard(t *testing.T) {
	path, sha := writeSyntheticCorpus(t, 5, 40, 40)
	corpus, err := LoadCorpus(path, sha)
	if err != nil {
		t.Fatal(err)
	}
	res := EvaluateOfflineGuard(corpus)
	if !res.Passed || res.NegativesCaught != 40 || res.PositivesClean != 40 {
		t.Fatalf("expected offline guard pass 40/40 & 40/40, got %+v", res)
	}
}

func TestPinnedEugeniaCorpusOfflineGuardIfPresent(t *testing.T) {
	const pinnedPath = "/var/tmp/eugenia-gv1-ptbr-spoken-corpus.jsonl"
	if _, err := os.Stat(pinnedPath); err != nil {
		t.Skip("pinned Eugenia corpus not present on this host")
	}
	corpus, err := LoadCorpus(pinnedPath, ExpectedCorpusSHA256)
	if err != nil {
		t.Fatalf("failed loading pinned Eugenia corpus: %v", err)
	}
	if !corpus.MatchesPinnedHash {
		t.Fatal("expected MatchesPinnedHash=true for pinned Eugenia corpus")
	}
	res := EvaluateOfflineGuard(corpus)
	if !res.Passed || res.NegativesCaught != 40 || res.PositivesClean != 40 {
		t.Fatalf("pinned Eugenia offline guard failed: %+v", res)
	}
	// Verify corpus lines 31-34 (gv1-mt-031..034) wire MustPreserveSilenceAfterWait into LivePromptCase.
	prompts := BuildBilingualLivePrompts(corpus)
	waitCount := 0
	for _, p := range prompts {
		if p.MustPreserveSilenceAfterWait {
			waitCount++
		}
	}
	if waitCount < 4 {
		t.Fatalf("expected >=4 post-wait silence prompts (gv1-mt-031..034), got %d", waitCount)
	}
	// R7 sentence boundaries include ellipses ('…' and '...') so post-wait replies cannot hide a 2nd sentence.
	if got := countSpokenSentences("Um instante… Já tenho o resultado."); got != 2 {
		t.Fatalf("expected 2 sentences across Unicode ellipsis, got %d", got)
	}
	if got := countSpokenSentences("Um instante... Já tenho o resultado."); got != 2 {
		t.Fatalf("expected 2 sentences across ASCII ellipsis, got %d", got)
	}
	if got := countSpokenSentences("Um instante…"); got != 1 {
		t.Fatalf("expected 1 sentence for single wait phrase, got %d", got)
	}
}
