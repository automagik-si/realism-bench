package runner

import (
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// tokenPrice is in USD per 1M tokens.
type tokenPrice struct{ in, cacheRead, cacheWrite, out float64 }

// modelPrice is a model's standard list price. Models with tierAbove > 0 charge a whole request at
// tier once its prompt, cached tokens included, is larger than that.
type modelPrice struct {
	tokenPrice
	tierAbove int64
	tier      tokenPrice
	source    string
	checked   string // the date the numbers were compared with source
}

const (
	anthropicPrices = "https://platform.claude.com/docs/en/about-claude/pricing"
	openAIPrices    = "https://developers.openai.com/api/docs/pricing.md"
	googlePrices    = "https://ai.google.dev/gemini-api/docs/pricing"
	alexPrices      = "https://github.com/automagik-si/alexandria#readme" // table "Core Public Tiers", version alex-price-2026-12-06-c92c144a5c

	openAILongContext = 272_000
)

// modelPrices is keyed by the exact API model name. A model that is not here has no price: add it
// from its provider's page, never from a similar name.
//
// Cache writes are the default lifetime: 5 minutes at Anthropic, 30 minutes at OpenAI. Google
// charges them as ordinary input until 2027-01-12, then 1.25x input on Gemini 4 models. Alex has no
// price for them, so they count as ordinary input.
var modelPrices = map[string]modelPrice{
	"claude-fable-5-2":          {tokenPrice{8, 0.20, 10, 40}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-fable-5-1":          {tokenPrice{10, 0.25, 12.50, 50}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-fable-5":            {tokenPrice{10, 1, 12.50, 50}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-opus-5-6":           {tokenPrice{4, 0.20, 5, 20}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-opus-5-5":           {tokenPrice{4, 0.20, 5, 20}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-opus-5":             {tokenPrice{5, 0.50, 6.25, 25}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-opus-4-8":           {tokenPrice{5, 0.50, 6.25, 25}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-opus-4-7":           {tokenPrice{5, 0.50, 6.25, 25}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-sonnet-5-6":         {tokenPrice{2, 0.10, 2.50, 10}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-sonnet-5-5":         {tokenPrice{2, 0.10, 2.50, 10}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-sonnet-5":           {tokenPrice{2, 0.20, 2.50, 10}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-haiku-5-5":          {tokenPrice{0.10, 0.01, 0.125, 0.50}, 100_000, tokenPrice{0.50, 0.05, 0.625, 2.50}, anthropicPrices, "2026-12-22"},
	"claude-haiku-4-5":          {tokenPrice{1, 0.10, 1.25, 5}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},
	"claude-haiku-4-5-20251001": {tokenPrice{1, 0.10, 1.25, 5}, 0, tokenPrice{}, anthropicPrices, "2026-12-22"},

	"gpt-6.3-astra": {tokenPrice{8, 0.40, 10, 40}, openAILongContext, tokenPrice{16, 0.80, 20, 60}, openAIPrices, "2026-12-22"},
	"gpt-6.2-astra": {tokenPrice{8, 0.40, 10, 40}, openAILongContext, tokenPrice{16, 0.80, 20, 60}, openAIPrices, "2026-12-22"},
	"gpt-6-astra":   {tokenPrice{10, 1, 12.50, 50}, openAILongContext, tokenPrice{20, 2, 25, 75}, openAIPrices, "2026-12-22"},
	"gpt-6.2-sol":   {tokenPrice{2, 0.10, 2.50, 10}, openAILongContext, tokenPrice{4, 0.20, 5, 15}, openAIPrices, "2026-12-22"},
	"gpt-6.1-sol":   {tokenPrice{2, 0.10, 2.50, 10}, openAILongContext, tokenPrice{4, 0.20, 5, 15}, openAIPrices, "2026-12-22"},
	"gpt-6-sol":     {tokenPrice{2, 0.20, 2.50, 10}, openAILongContext, tokenPrice{4, 0.40, 5, 15}, openAIPrices, "2026-12-22"},
	"gpt-6.1-terra": {tokenPrice{1, 0.05, 1.25, 5}, openAILongContext, tokenPrice{2, 0.10, 2.50, 7.50}, openAIPrices, "2026-12-22"},
	"gpt-6-luna":    {tokenPrice{0.10, 0.01, 0.125, 0.50}, openAILongContext, tokenPrice{0.20, 0.02, 0.25, 0.75}, openAIPrices, "2026-12-22"},

	"gemini-4-carbon":   {tokenPrice{4, 0.20, 4, 20}, 0, tokenPrice{}, googlePrices, "2026-12-22"},
	"gemini-4-neon":     {tokenPrice{3, 0.15, 3, 15}, 0, tokenPrice{}, googlePrices, "2026-12-22"},
	"gemini-4-hydrogen": {tokenPrice{1.50, 0.075, 1.50, 7.50}, 0, tokenPrice{}, googlePrices, "2026-12-22"},
	"gemini-helium":     {tokenPrice{1.50, 0.075, 1.50, 7.50}, 0, tokenPrice{}, googlePrices, "2026-12-22"},

	"alex-swarm": {tokenPrice{0.0188, 0.0019, 0.0188, 0.1952}, 0, tokenPrice{}, alexPrices, "2026-12-23"},
}

// findModelPrice looks up a model as harnesses name it: with or without a provider path in front
// and a reasoning effort behind. A route to a local runtime ("ollama/...") never has a price.
func findModelPrice(model string) (modelPrice, bool) {
	if runstore.ModelHintsLocal(model) {
		return modelPrice{}, false
	}
	m := strings.ToLower(strings.TrimSpace(model))
	m = m[strings.LastIndex(m, "/")+1:]
	if p, ok := modelPrices[m]; ok {
		return p, true
	}
	for _, effort := range runstore.ModelEffortSuffixes {
		if base, found := strings.CutSuffix(m, effort); found {
			p, ok := modelPrices[base]
			return p, ok
		}
	}
	return modelPrice{}, false
}

// requestTokens are the tokens of one request; each token is in exactly one field.
type requestTokens struct {
	in, cacheRead, cacheWrite, out int64
	cacheWrite1h                   int64 // Anthropic's one-hour cache writes, 2x input on every model
}

func (t requestTokens) prompt() int64 { return t.in + t.cacheRead + t.cacheWrite + t.cacheWrite1h }

func (p tokenPrice) cost(t requestTokens) float64 {
	return (float64(t.in)*p.in + float64(t.cacheRead)*p.cacheRead + float64(t.cacheWrite)*p.cacheWrite +
		float64(t.cacheWrite1h)*2*p.in + float64(t.out)*p.out) / 1e6
}

// requestCostUSD is the list price of one request, or false when the model has none. prompt is
// the size of the request's prompt, which selects the tier.
func requestCostUSD(model string, prompt int64, t requestTokens) (float64, bool) {
	p, ok := findModelPrice(model)
	if !ok {
		return 0, false
	}
	if p.tierAbove > 0 && prompt > p.tierAbove {
		return p.tier.cost(t), true
	}
	return p.cost(t), true
}

// EstimateCloudCostUSD prices the token totals of a whole run at list price, for harnesses that
// report neither a cost nor the size of each request. Without request sizes the higher tier cannot
// be applied, so a total that is large enough to have reached it gives a minimum: a warning, and
// coverage "partial".
func EstimateCloudCostUSD(model string, inputTok, cachedTok, outputTok int64) (usd float64, coverage string, ok bool) {
	p, ok := findModelPrice(model)
	if !ok {
		warnUnpriced(map[string]bool{model: true})
		return 0, "", false
	}
	t := requestTokens{in: inputTok, cacheRead: cachedTok, out: outputTok}
	if p.tierAbove > 0 && t.prompt() > p.tierAbove {
		warnUsage("%s costs more for requests above %d prompt tokens, and this harness does not report request sizes; cost is a minimum", model, p.tierAbove)
		coverage = "partial"
	}
	return p.cost(t), coverage, true
}
