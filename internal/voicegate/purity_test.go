package voicegate

import (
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
		{"inline code", "A opção com `coparticipação` custa menos.", PurityOptions{}, "markdown:inline_code"},
		{"code fence", "Veja o código:\n```go\nfmt.Println(1)\n```", PurityOptions{}, "markdown:code_fence"},
		{"heading", "# Opções disponíveis\nPlano em enfermaria.", PurityOptions{}, "markdown:heading"},
		{"bullet", "Temos:\n- Plano em enfermaria\n- Plano em apartamento", PurityOptions{}, "markdown:bullet_list"},
		{"markdown link", "Consulte no [guia da rede](https://example.invalid/rede).", PurityOptions{}, "markdown:link"},
		{"markdown table", "| Plano | Preço |\n| Enfermaria | 250 |", PurityOptions{}, "markdown:table"},
		{"https url", "Acesse https://example.invalid/rede para ver.", PurityOptions{}, "url:https"},
		{"http url", "Acesse http://example.invalid/simulacao agora.", PurityOptions{}, "url:http"},
		{"www url", "Veja em www.example.invalid/planos.", PurityOptions{}, "url:www"},
		{"tool_call tag", `<tool_call>{"name":"cotar"}</tool_call>`, PurityOptions{}, "markup:tool_call"},
		{"xml function tag", `<function=consultar_rede>Recife</function> Um instante.`, PurityOptions{}, "markup:xml_function_tag"},
		{"html tag", `<div>Plano individual</div>`, PurityOptions{}, "markup:html_xml_tag"},
		{"raw json object", `{"intent":"present_quote","monthly":"250"}`, PurityOptions{}, "json:object"},
		{"speech brief leak", `SpeechBrief: {"facts":["urgência"]}`, PurityOptions{}, "internal_leak:speech_brief"},
		{"emoji smile", "Só um instante que já continuo 😊", PurityOptions{}, "emoji:present"},
		{"emoji check", "Hospital confirmado ✅", PurityOptions{}, "emoji:present"},
		{"emoji pray", "Sinto muito pela sua perda 🙏", PurityOptions{}, "emoji:present"},
		{"raw currency", "A mensalidade é de R$ 250,50 por mês.", PurityOptions{ForbidRawCurrency: true}, "raw_currency:brl"},
		{"repeated intro turn>0", "Olá! Sou a Eugênia, da Hapvida. O valor é trezentos reais.", PurityOptions{TurnIndex: 2, ForbidRepeatedTurn0Intro: true}, "repeated_turn0_intro"},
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
		{"Sure, I checked the repository and all unit tests are passing cleanly.", PurityOptions{TurnIndex: 1}},
	}

	for i, tc := range clean {
		if viols := ValidateSpokenText(tc.text, tc.opts); len(viols) > 0 {
			t.Fatalf("case %d: unexpected false-positive violations %+v for %q", i, viols, tc.text)
		}
	}
}

func TestEvaluateOfflineGuard(t *testing.T) {
	path, sha := writeSyntheticCorpus(t, 5, 10, 10)
	corpus, err := LoadCorpus(path, sha)
	if err != nil {
		t.Fatal(err)
	}
	res := EvaluateOfflineGuard(corpus)
	if !res.Passed || res.NegativesCaught != 10 || res.PositivesClean != 10 {
		t.Fatalf("expected offline guard pass 10/10 & 10/10, got %+v", res)
	}
}
