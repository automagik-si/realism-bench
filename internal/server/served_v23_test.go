package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

func TestMixedModels(t *testing.T) {
	opus := runstore.RunMeta{Model: "claude-opus-5-6-high"}
	neon := runstore.RunMeta{Model: "google/gemini-4-neon"}
	sol := runstore.RunMeta{Model: "gpt-6.2-sol"}
	local := runstore.RunMeta{Model: "local/swarm", IsLocal: true, ProducingRoute: "local/swarm", ModelAliases: []string{"nightly"},
		Recipe: &runstore.RecipeInfo{Model: "Qwen/Qwen4-35B", WeightsRepo: "example/Qwen4-35B-AWQ@4e5f06d72b5a"}}
	remote := local
	remote.IsLocal = false
	launder := func(route string) runstore.RunMeta {
		return runstore.RunMeta{Model: "Qwen/Qwen4-35B", IsLocal: true, ProducingRoute: route, ModelAliases: []string{route}}
	}
	weights := func(repo string) runstore.RunMeta {
		return runstore.RunMeta{Model: "Qwen/Qwen4-35B", IsLocal: true, Recipe: &runstore.RecipeInfo{WeightsRepo: repo}}
	}
	viaFlash := opus
	viaFlash.ProducingRoute = "flash"
	hiddenRoute := opus
	hiddenRoute.ProducingRoute = "hidden-anthropic"
	for _, tc := range []struct {
		name   string
		meta   runstore.RunMeta
		served map[string]int64
		want   bool
	}{
		{"not recorded", opus, nil, false},
		{"same name", opus, map[string]int64{"claude-opus-5-6": 9}, false},
		{"long context, date and latest", opus, map[string]int64{"claude-opus-5-6[1m]": 9, "Claude-Opus-5.6-20260101": 9, "anthropic/claude-opus-5-6-2026-01-01": 9, "claude-opus-5-6-latest": 9}, false},
		{"tiered and effort", neon, map[string]int64{"gemini-4-neon-tiered": 9, "gemini-4-neon-medium": 9, "gemini-4-neon-tiered-high": 9, "gemini-4-neon-off": 9, "gemini-4-neon-fast": 9}, false},
		{"small helper", opus, map[string]int64{"claude-opus-5-6": 900, "claude-haiku-5-5": 1}, true},
		{"other version", sol, map[string]int64{"gpt-6.1-sol": 9}, true},
		{"other vendor only", opus, map[string]int64{"gpt-6.2-sol": 9}, true},
		{"part without a name", opus, map[string]int64{"claude-opus-5-6": 9, "unknown": 9}, false},
		{"no names", opus, map[string]int64{"unknown": 9}, false},
		{"no tokens", opus, map[string]int64{"claude-opus-5-6": 9, "claude-haiku-5-5": 0}, false},
		{"recipe, weights and route", local, map[string]int64{"qwen4-35b": 9, "local/qwen4-35b-awq": 9, "swarm": 9}, false},
		{"an alias that an upload does not carry", local, map[string]int64{"nightly": 9}, true},
		{"the only alias of an older run", runstore.RunMeta{Model: "Qwen/Qwen4-35B", IsLocal: true, ModelAliases: []string{"local/nightly"}}, map[string]int64{"nightly": 9}, false},
		{"the only alias of an older run with a recipe", runstore.RunMeta{Model: "local/swarm", IsLocal: true, ModelAliases: []string{"local/nightly"}, Recipe: &runstore.RecipeInfo{Model: "Qwen/Qwen4-35B"}}, map[string]int64{"nightly": 9}, false},
		{"own model at a pull request behind a route", runstore.RunMeta{Model: "example/side-model@refs/pr/1", ProducingRoute: "vllm/main"}, map[string]int64{"example/side-model@refs/pr/1": 9}, false},
		{"one of two aliases", runstore.RunMeta{Model: "Qwen/Qwen4-35B", IsLocal: true, ModelAliases: []string{"local/nightly", "local/other"}}, map[string]int64{"nightly": 9}, true},
		{"another model with a prefix that is no provider", runstore.RunMeta{Model: "example/Side.Model"}, map[string]int64{"other/model": 9}, true},
		{"the same with a dot", runstore.RunMeta{Model: "example/Side.Model"}, map[string]int64{"evil.model": 9}, true},
		{"another version in Bedrock", runstore.RunMeta{Model: "us.deepseek.r1-v1:0"}, map[string]int64{"us.deepseek.r1-v2:0": 9}, true},
		{"gpt-oss in Bedrock", runstore.RunMeta{Model: "openai/gpt-oss-120b"}, map[string]int64{"openai.gpt-oss-120b-1:0": 9}, false},
		{"weights without their precision", runstore.RunMeta{Model: "ollama/qwen4:fp16"}, map[string]int64{"qwen4": 9}, false},
		{"a tag that only starts like a precision", runstore.RunMeta{Model: "qwen/qwen4-35b-a3b"}, map[string]int64{"qwen4-35b-a3b:q4_k_m_evil": 9}, true},
		{"a published model of its own with a tag", runstore.RunMeta{Model: "qwen/qwen4-35b-a3b"}, map[string]int64{"Qwen/Qwen4-35B-A3B-FP8:latest": 9}, true},
		{"a local route that nobody declared", local, map[string]int64{"vllm/main": 9}, true},
		{"unrelated local routes", local, map[string]int64{"vllm/main": 9, "side": 9}, true},
		{"own route and another", local, map[string]int64{"swarm": 9, "side": 9}, true},
		{"a route of another vendor", launder("claude-opus-5-6"), map[string]int64{"claude-opus-5-6": 9}, true},
		{"an alias of another vendor", launder("sonnet"), map[string]int64{"sonnet": 9}, true},
		{"a hidden name as the route", launder("hidden-name"), map[string]int64{"hidden-name": 9}, true},
		{"a hidden name of the own vendor", hiddenRoute, map[string]int64{"hidden-anthropic": 9}, true},
		{"the limit: a route that names no judge's vendor", launder("deepseek-v4"), map[string]int64{"deepseek-v4": 9}, false},
		{"own model with an unusual dot", runstore.RunMeta{Model: "example/Side.Model"}, map[string]int64{"side.model": 9}, false},
		{"weights of an owner with an @", weights("ex@mple/side-model"), map[string]int64{"side-model": 9}, false},
		{"another size of the own model", runstore.RunMeta{Model: "ollama/qwen4:235b", IsLocal: true}, map[string]int64{"qwen4:35b": 9}, true},
		{"a size that the run does not name", runstore.RunMeta{Model: "ollama/qwen4", IsLocal: true}, map[string]int64{"qwen4:35b": 9}, true},
		{"unnamed tokens and an alias for them", launder("unknown"), map[string]int64{"unknown": 9}, false},
		{"a run whose own model is hidden", runstore.RunMeta{Model: "hidden-name"}, map[string]int64{"hidden-name": 9}, true},
		{"a run whose model is a placeholder", runstore.RunMeta{Model: "default"}, map[string]int64{"default": 9}, true},
		{"a placeholder with an alias", runstore.RunMeta{Model: "default", IsLocal: true, ModelAliases: []string{"swarm"}}, map[string]int64{"swarm": 9}, true},
		{"a declared name that says nothing", launder("-high"), map[string]int64{"-latest": 9}, true},
		{"a route on a host with a vendor's name", runstore.RunMeta{Model: "Qwen/Qwen4-35B", IsLocal: true, ProducingRoute: "google_box/swarm"}, map[string]int64{"swarm": 9}, false},
		{"own model at a pull request", runstore.RunMeta{Model: "example/side-model@refs/pr/1"}, map[string]int64{"example/side-model@refs/pr/1": 9}, false},
		{"a run without a model and unnamed tokens", runstore.RunMeta{Model: "unknown"}, map[string]int64{"unknown": 9}, false},
		{"weights at a pull request", weights("example/side-model@refs/pr/1"), map[string]int64{"side-model": 9}, false},
		{"revision of an API model", opus, map[string]int64{"claude-opus-5-6@20260101": 9, "anthropic/claude-opus-5-6@2026-01-01": 9}, false},
		{"another vendor behind a plain route", launder("flash"), map[string]int64{"google/flash": 9}, true},
		{"another vendor behind a plain route of a Claude run", viaFlash, map[string]int64{"google/flash": 9}, true},
		{"a declared name of another vendor", launder("google/flash"), map[string]int64{"flash": 9}, true},
		{"a hidden name in capitals", hiddenRoute, map[string]int64{"HIDDEN-ANTHROPIC": 9}, true},
		{"unrelated route of an API", remote, map[string]int64{"vllm/main": 9}, true},
		{"a name that says nothing", opus, map[string]int64{"-high": 9}, true},
		{"two names that say nothing", local, map[string]int64{"/": 1, "swarm": 9}, true},
	} {
		tc.meta.SuiteVersion, tc.meta.Usage = "2.0", &runstore.UsageInfo{ModelsServed: tc.served}
		if got := server.MixedModels(tc.meta); got != tc.want {
			t.Errorf("%s: mixed = %v, want %v", tc.name, got, tc.want)
		}
	}
	if server.MixedModels(opus) {
		t.Error("a run without usage is unknown, not mixed")
	}
}

// A name that the run only declares is its own, but everybody sees it.
func TestDeclaredNamesShow(t *testing.T) {
	const qwen, haiku = "qwen/qwen4-35b-a3b", "claude-haiku-5-5"
	for _, tc := range []struct{ model, route, weights, served, shown string }{
		{qwen, "deepseek-v4", "", "deepseek-v4", "deepseek-v4"},
		{haiku, "claude-opus-5-6", "", "claude-opus-5-6", "claude-opus-5-6"},
		{qwen, "", "deepseek-ai/deepseek-v4", "deepseek-v4", "deepseek-v4"},
		{qwen, "vllm/main", "", "/srv/alice-secret/main", "main"},
		{qwen, "/srv/alice-secret/main", "", "/srv/alice-secret/main", "main"},
		{qwen, "/home/alice-secret/Side.gguf", "", "side", "Side.gguf"},
		{qwen, "Qwen4-35B-A3B.BF16.gguf", "", "Qwen4-35B-A3B.BF16.gguf", qwen}, // its own model
		{qwen, "main:alice-secret", "", "main:alice-secret", qwen},             // the cleaning would hide it
	} {
		st := seedPanelStore(t)
		id := v23RunID(v23Neutral, "r-wet-lot")
		b, err := st.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		b.Meta.Model, b.Meta.ProducingRoute, b.Meta.IsLocal, b.Meta.Recipe = tc.model, tc.route, tc.model == qwen, nil
		b.Meta.Usage.TotalTokens, b.Meta.Usage.ModelsServed = 3000, map[string]int64{tc.served: 3000}
		if tc.weights != "" {
			b.Meta.Recipe = &runstore.RecipeInfo{ID: "x", Model: tc.model, WeightsRepo: tc.weights}
		}
		if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
			t.Fatal(err)
		}
		ids := []string{id}
		if !strings.HasPrefix(tc.route, "/") { // an upload with a path is refused
			ids = append(ids, uploadRun(t, st, b.Meta))
		}
		for _, id := range ids {
			code, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
			var page struct {
				Score struct {
					Usage runstore.UsageInfo `json:"usage"`
					Mixed bool               `json:"mixed_models"`
				} `json:"score"`
			}
			if err := json.Unmarshal(body, &page); err != nil || code != http.StatusOK {
				t.Fatalf("%s = %d (%v)", id, code, err)
			}
			if page.Score.Mixed || !maps.Equal(page.Score.Usage.ModelsServed, map[string]int64{tc.shown: 3000}) || holdsPrivateName(body) {
				t.Errorf("%+v, %s: mixed %v, shown %v", tc, id, page.Score.Mixed, page.Score.Usage.ModelsServed)
			}
		}
	}
}

// The label does not depend on how much the other model served, from one token to all of them.
func TestMixedModelsAtEveryShare(t *testing.T) {
	const total = 3000
	qwen := runstore.RunMeta{Model: "qwen/qwen4-35b-a3b"}
	localQwen := qwen
	localQwen.IsLocal = true
	for _, tc := range []struct {
		meta         runstore.RunMeta
		own, another string
		want         bool
	}{
		{localQwen, "qwen4-35b-a3b", "claude-opus-5-6", true},
		{localQwen, "qwen4-35b-a3b", "gpt-oss-120b", true},
		{localQwen, "qwen4-35b-a3b", "local/gemma-4-31b-it", true},
		{localQwen, "qwen4-35b-a3b", "vllm/main", true},
		{localQwen, "qwen4-35b-a3b", "/srv/models/claude-opus-5-6", true},
		{qwen, "qwen4-35b-a3b", "claude-opus-5-6", true},
		{qwen, "qwen4-35b-a3b", "deepseek-v4-flash", true},
		{runstore.RunMeta{Model: "claude-opus-5-6"}, "claude-opus-5-6", "qwen4-35b-a3b", true},
		{runstore.RunMeta{Model: "claude-opus-5-6"}, "claude-opus-5-6", "gpt-6.3-astra", true},
		{runstore.RunMeta{Model: "gpt-6.3-astra"}, "gpt-6.3-astra", "gpt-6-luna", true},
	} {
		for _, share := range []int64{0, 1, total / 2, total - 1, total} {
			served := map[string]int64{tc.own: total - share, tc.another: share}
			tc.meta.SuiteVersion, tc.meta.Usage = "2.0", &runstore.UsageInfo{TotalTokens: total, ModelsServed: served}
			if got := server.MixedModels(tc.meta); got != (tc.want && share > 0) {
				t.Errorf("%s, local=%v, %v: mixed = %v", tc.meta.Model, tc.meta.IsLocal, served, got)
			}
		}
	}
}

// Every name on a local run of qwen/qwen4-35b-a3b: what the public sees, whose judge is out, and
// whether it is another model.
func TestServedModelNames(t *testing.T) {
	const anthropic, google, openai, all = "anthropic", "google", "openai", "anthropic google openai"
	for _, tc := range []struct {
		name, public, vendors string
		mixed                 bool
	}{
		{"qwen4-35b-a3b", "qwen/qwen4-35b-a3b", "", false},
		{"Qwen/Qwen4-35B-A3B", "qwen/qwen4-35b-a3b", "", false},
		{"openai/qwen4-35b-a3b", "", openai, true},
		{"/home/alice/weights/qwen4-35b-a3b", "qwen/qwen4-35b-a3b", "", false},
		{"qwen4-35b-a3b@20260101", "qwen/qwen4-35b-a3b", "", false},
		{"qwen4-35b-a3b@main", "qwen/qwen4-35b-a3b", "", false},
		{"alice:secret@box/qwen4-35b-a3b", "qwen/qwen4-35b-a3b", "", false},
		{"Qwen4-35B-A3B.BF16.gguf", "qwen/qwen4-35b-a3b", "", false},
		{"/home/alice/models/Qwen4-35B-A3B.BF16.gguf", "qwen/qwen4-35b-a3b", "", false},
		{"Qwen4-35B-A3B.UD-Q4_K_XL.gguf", "qwen/qwen4-35b-a3b", "", false},
		{"Qwen4-35B-A3B.F16.gguf", "qwen/qwen4-35b-a3b", "", false},
		{"Qwen4-35B-A3B.FP8.gguf", "qwen/qwen4-35b-a3b", "", false},
		{"Qwen4-35B-A3B.MXFP4.gguf", "qwen/qwen4-35b-a3b", "", false},
		{"llama.cpp/qwen4-35b-a3b", "qwen/qwen4-35b-a3b", "", false},
		{"hf.co/unsloth/Qwen4-35B-A3B-GGUF:Q4_K_M", "qwen/qwen4-35b-a3b", "", false},
		{"qwen4-35b-a3b:instruct", "hidden-name", all, true},
		{"qwen4-35b-a3b  [1m]", "hidden-name", all, true}, // no log has it, and it must not become the own name later
		{"Qwen/Qwen4-35B-A3B-FP8", "", "", true},          // a model of its own
		{"unknown", "", "", false},
		{"UNKNOWN", "unknown", "", false},

		{"claude-opus-5-6", "", anthropic, true},
		{"anthropic/claude-opus-5-6", "", anthropic, true},
		{"openrouter/anthropic/claude-opus-5-6", "", anthropic, true},
		{"google/gemini-4-neon", "", google, true},
		{"gemini-flash", "", google, true},
		{"local/gemma-4-31b-it", "", google, true},
		{"openai/gpt-6.3-astra", "", openai, true},
		{"gpt-oss-120b", "", openai, true},
		{"codex-mini", "", openai, true},
		{"o3", "", openai, true},
		{"o4-mini", "", openai, true},
		{"openai/o3", "", openai, true},

		{"sonnet", "", anthropic, true},
		{"opus", "", anthropic, true},
		{"haiku", "", anthropic, true},
		{"fable", "", anthropic, true},
		{"sonnet-4.6", "", anthropic, true},
		{"opus-5.6", "", anthropic, true},
		{"haiku-5.5", "", anthropic, true},
		{"flash", "", "", true}, // also the name of open models, so no judge is out
		{"pro", "", "", true},
		{"o3mini", "", openai, true},
		{"anthropic/sonnet", "", anthropic, true},
		{"anthropic/opus-5-6", "", anthropic, true},
		{"openrouter/anthropic/sonnet-4", "", anthropic, true},
		{"google/flash", "", google, true},
		{"google/pro", "", google, true},
		{"google/custom", "", google, true},
		{"openai/custom", "", openai, true},
		{"x-ai/grok-4", "", "", true},
		{"grok-4", "", "", true},
		{"mistralai/mistral-large", "", "", true},
		{"cohere/command-a", "local/command-a", "", true},
		{"deepseek/deepseek-v4", "", "", true},
		{"deepseek-v4-flash", "", "", true},
		{"qwen/qwen4-235b", "", "", true},
		{"meta-llama/llama-4-maverick", "", "", true},
		{"moonshotai/kimi-k2.5", "", "", true},
		{"zai/glm-5.2", "local/glm-5.2", "", true},
		{"vllm/main", "", "", true},
		{"vllm/side", "", "", true},

		{"/srv/models/claude-opus-5-6", "hidden-anthropic", anthropic, true},
		{"claude-opus-5-6@20260101", "", anthropic, true},
		{"claude-opus-5-6@20260101[1m]", "", anthropic, true},
		{"https://api.anthropic.com/v1/claude-opus-5-6", "hidden-anthropic", anthropic, true},
		{`C:\models\claude-opus-5-6`, "hidden-anthropic", anthropic, true},
		{"10.0.0.5:8000/google/pro", "hidden-google", google, true}, // "local/pro" would lose the vendor
		{"/srv/models/gpt-oss-120b", "hidden-openai", openai, true},
		{"/srv/models/gpt-oss-120b-claude", "hidden-name", all, true},
		{"/srv/models/qwen4-35b-a3b", "qwen/qwen4-35b-a3b", "", false},
		{"/srv/models/qwen4-235b", "hidden-name", all, true},
		{"hidden-name", "", all, true},
		{"hidden-anthropic", "", anthropic, true},
		{"user:password@host", "hidden-name", all, true},
		{"user:password@20260101", "hidden-name", all, true},
		{"user:password@deadbeef1234", "hidden-name", all, true},
		{"user:password@main[1m]", "hidden-name", all, true},
		{"user:password@v1:0", "hidden-name", all, true},
		{"%2Fgoogle/claude-opus-5-6", "hidden-name", all, true}, // Google is easy to miss in it
		{"%2Fgoogle/qwen4-35b-a3b", "hidden-name", all, true},
		{"claude-a:7password@20260101", "hidden-anthropic", anthropic, true},
		{"claude-a:password@20260101", "hidden-anthropic", anthropic, true},
		{"alice@20260101", "hidden-name", all, true},
		{"alice@latest", "hidden-name", all, true},
		{"claude-opus-5-6@a@20260101", "hidden-anthropic", anthropic, true},
		{"my-box.example.com@main", "hidden-name", all, true},
		{"HIDDEN-NAME", "hidden-name", all, true},
		{"HIDDEN-ANTHROPIC", "hidden-name", all, true},
		{"local/hidden-anthropic", "hidden-name", all, true},
		{"hidden-anthropic@20260101", "hidden-name", all, true},
		{"hidden-name[1m]", "hidden-name", all, true},
		{"/home/alice/hidden-name", "hidden-name", all, true},
		{"alice@box", "hidden-name", all, true},
		{"alice@example.com", "hidden-name", all, true},
	} {
		if tc.public == "" {
			tc.public = tc.name
		}
		meta := runstore.RunMeta{SuiteVersion: "2.0", Model: "qwen/qwen4-35b-a3b", IsLocal: true,
			Usage: &runstore.UsageInfo{TotalTokens: 9, ModelsServed: map[string]int64{tc.name: 9}}}
		for _, when := range []string{"stored", "uploaded"} {
			if when == "uploaded" {
				meta = runstore.SanitizeMetaForPublic(meta)
				if meta.Usage.ModelsServed[tc.public] != 9 {
					t.Errorf("%s: public name %v, want %s", tc.name, meta.Usage.ModelsServed, tc.public)
				}
			}
			vendors := strings.Join(slices.Sorted(maps.Keys(server.RunFamilies(meta))), " ")
			if mixed := server.MixedModels(meta); mixed != tc.mixed || vendors != tc.vendors {
				t.Errorf("%s, %s: mixed = %v, vendors %q; want %v, %q", tc.name, when, mixed, vendors, tc.mixed, tc.vendors)
			}
		}
	}
}

// publishedModels are the models of the published runs, by judge vendor.
var publishedModels = map[string][]string{
	"": {"Qwen/Qwen3.8-27B", "Qwen/Qwen3.8-27B-FP8", "Qwen/Qwen4-35B-A3B", "Qwen/Qwen4-35B-A3B-BF16", "Qwen/Qwen4-35B-A3B-BF16-DFlash2",
		"Qwen/Qwen4-35B-A3B-FP8", "Qwen/Qwen4-35B-A3B-FP8-DFlash2", "deepseek/deepseek-flash", "local/Inkling-2-Mini-Prime",
		"local/Inkling-2-Mini-Unbound", "local/Inkling-2-Mini-Uncensored", "local/MiniCPM-V-4.7-35B-A3B", "local/Qwen4-35B-A3B-UD-Q4_K_XL",
		"local/Qwen4-35B-A3B-UD-Q8_K_XL", "local/Qwen4-35B-A3B-Unbound", "local/Qwen4-35B-A3B-Unbound-NVFP4", "local/Qwen4-35B-A3B-Uncensored",
		"local/Swift-Qwen4-35B-A3B-FP8", "local/ThinkingCap-Qwen4-35B-A3B", "local/ThinkingCap-Qwen4-35B-A3B-DFlash2",
		"nvidia/Qwen4-35B-A3B-NVFP4", "thinkingmachines/Inkling-2-Mini"},
	"google":    {"gemini-4-hydrogen-high", "gemini-4-neon-high", "google/gemma-4-26B-A4B-it", "google/gemma-4-31B-it"},
	"openai":    {"gpt-6-luna", "gpt-6.2-sol", "gpt-6.3-astra"},
	"anthropic": {"claude-opus-5-5", "claude-sonnet-5-5"},
}

// Names of vendors, and names that only contain the letters of one.
func TestModelFamilies(t *testing.T) {
	for vendor, names := range map[string][]string{
		"":          append([]string{"NexaAI/Octopus-v2", "opusculum-7b", "sonnets-7b", "o365-7b", "foo3-7b", "OpenUncensored/x", "nokeepai/x", "googley-7b", "some-pro", "some-flash"}, publishedModels[""]...),
		"google":    append([]string{"google/flash", "vertex_google/pro"}, publishedModels["google"]...),
		"openai":    append([]string{"chatgpt-4o", "O3"}, publishedModels["openai"]...),
		"anthropic": append([]string{"sonnet4", "opus5.6", "Haiku"}, publishedModels["anthropic"]...),
	} {
		for _, name := range names {
			got := strings.Join(slices.Sorted(maps.Keys(runstore.ModelFamilies(name))), " ")
			if got != vendor {
				t.Errorf("%s: %q, want %q", name, got, vendor)
			}
		}
	}
}

// The only alias of an older run becomes its route in an upload, so its vendor counts before it, too.
func TestAliasOfAnOlderRunKeepsItsVendor(t *testing.T) {
	m := runstore.RunMeta{SuiteVersion: "2.0", Model: "local/swarm", IsLocal: true, ModelAliases: []string{"google/gemma-4-31b-it"}, Recipe: &runstore.RecipeInfo{Model: "Qwen/Qwen4-35B"}}
	if before, after := server.RunFamilies(m), server.RunFamilies(uploaded(m)); !before["google"] || !maps.Equal(before, after) {
		t.Errorf("vendors %v before the upload and %v after", before, after)
	}
}

// privateNames are names that a session log can hold, each with a part that must stay private.
var privateNames = []string{
	"/home/alice-secret/qwen4.gguf", "/Users/alice-secret/models/qwen4.gguf", "~/alice-secret/qwen4.gguf", "/srv/alice-secret/qwen4",
	"home/alice-secret/qwen4", "local/alice-secret/qwen4", "http://user:alice-secret@10.0.0.5:8000/qwen4", "https://alice-secret.example/v1/qwen4",
	`C:\Users\alice-secret\models\qwen4.gguf`, "C:/Users/alice-secret/qwen4.gguf", `\\alice-secret\share\qwen4`,
	"alice-secret.ts.net:8000/qwen4", "alice-secret.local/qwen4", "alice-secret:8000/qwen4", "10.0.0.5:8000/qwen4", "10.0.0.5", "alice-secret@10.0.0.5",
}

func holdsPrivateName(body []byte) bool {
	return bytes.Contains(body, []byte("alice-secret")) || bytes.Contains(body, []byte("10.0.0.5"))
}

// Names from the logs are cleaned in uploads, stored runs and corrections, and no token is lost.
func TestServedModelNamesKeepSecrets(t *testing.T) {
	served, total := map[string]int64{}, int64(0)
	for i, name := range privateNames {
		served[name] = int64(1) << i
		total += served[name]
	}
	check := func(what string, st *runstore.Store, id string) {
		t.Helper()
		for _, path := range []string{"/api/v1/runs/" + id + "?scoring=v2.3", "/api/v1/runs/" + id, "/api/v1/runs", "/api/v1/leaderboard?suite=2.0&scoring=v2.3"} {
			if code, body := v23Get(t, st, false, path); code != http.StatusOK || holdsPrivateName(body) {
				t.Errorf("%s: %s = %d: %s", what, path, code, body)
			}
		}
		var page struct {
			Score struct{ Usage runstore.UsageInfo }
		}
		_, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
		_ = json.Unmarshal(body, &page)
		sum := int64(0)
		for _, tokens := range page.Score.Usage.ModelsServed {
			sum += tokens
		}
		if sum != total {
			t.Errorf("%s: %d of %d tokens left: %v", what, sum, total, page.Score.Usage.ModelsServed)
		}
	}
	for _, local := range []bool{false, true} {
		st := seedPanelStore(t)
		id := v23RunID(v23OpenAI, "r-wet-lot")
		setServed(t, st, id, served)
		b, err := st.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		b.Meta.IsLocal, b.Meta.Usage.TotalTokens = local, total
		if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
			t.Fatal(err)
		}
		check("stored", st, id)

		uploaded := uploadRun(t, st, b.Meta)
		if raw, err := os.ReadFile(filepath.Join(st.RunsDir(), filepath.FromSlash(uploaded), "meta.json")); err != nil || holdsPrivateName(raw) {
			t.Errorf("the upload is stored as %s (%v)", raw, err)
		}
		check("uploaded", st, uploaded)

		usage, _ := json.Marshal(b.Meta.Usage)
		id = v23RunID(v23Claude, "r-wet-lot")
		writeCorrections(t, st, `{"run_id":"`+id+`","date":"2026-01-02","source":"x","reason":"y","usage":`+string(usage)+`}`)
		check("corrected", st, id)
	}
}

// What a run says about its models must add up, or the server does not take it.
func TestInconsistentServedModelsAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		total  int64
		served string
		ok     bool
	}{
		"adds up":                    {3000, `{"gpt-6.3-astra":2000,"unknown":1000}`, true},
		"negative":                   {3000, `{"gpt-6.3-astra":3500,"claude-opus-5-6":-500}`, false},
		"negative that cancels":      {3000, `{"gpt-6.3-astra":3000,"/srv/a/claude-opus-5-6":500,"/srv/b/claude-opus-5-6":-500}`, false},
		"zero":                       {3000, `{"gpt-6.3-astra":3000,"claude-opus-5-6":0}`, false},
		"empty name":                 {3000, `{"":3000}`, false},
		"blank name":                 {3000, `{" ":1,"gpt-6.3-astra":2999}`, false},
		"no names":                   {3000, `{}`, false},
		"no total":                   {0, `{"gpt-6.3-astra":5000}`, false},
		"tokens nobody accounts for": {3000, `{"gpt-6.3-astra":1}`, false},
		"more than the total":        {3000, `{"gpt-6.3-astra":2000,"unknown":1001}`, false},
		"more than fits in a number": {3000, `{"a":9223372036854775807,"b":9223372036854775807,"c":3002}`, false},
	} {
		usage := fmt.Sprintf(`{"input_tokens":1000,"output_tokens":2000,"total_tokens":%d,"models_served":%s}`, tc.total, tc.served)
		st := seedV23Store(t)
		runs := func() int {
			list, err := st.List("")
			if err != nil {
				t.Fatal(err)
			}
			return len(list)
		}
		stored := runs()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("meta", `{"task":"r-wet-lot","suite_version":"2.0","user":"bench","harness":"codex","model":"gpt-6.3-astra","usage":`+usage+`}`)
		_ = mw.WriteField("eval", `{"passed":true}`)
		_ = mw.Close()
		srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, submission(&body, mw))
		srv.Close()
		want, added := http.StatusBadRequest, 0
		if tc.ok {
			want, added = http.StatusCreated, 1
		}
		if rec.Code != want || runs() != stored+added || (!tc.ok && !strings.Contains(rec.Body.String(), "models_served")) {
			t.Errorf("%s: upload = %d, %d new runs: %s", name, rec.Code, runs()-stored, rec.Body)
		}

		id := v23RunID(v23OpenAI, "r-wet-lot")
		writeCorrections(t, st, `{"run_id":"`+id+`","date":"2026-01-02","source":"x","reason":"y","usage":`+usage+`}`)
		code, raw := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
		if (code == http.StatusOK) != tc.ok || (!tc.ok && !bytes.Contains(raw, []byte("line 1"))) {
			t.Errorf("%s: corrected run page = %d: %.200s", name, code, raw)
		}
	}
}

// setServed records what really ran in a fixture run.
func setServed(t *testing.T, st *runstore.Store, id string, served map[string]int64) {
	t.Helper()
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	b.Meta.Usage.ModelsServed, b.Meta.Sandbox = served, "none"
	if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
		t.Fatal(err)
	}
}

func TestMixedRunHasNoRankAndNoAward(t *testing.T) {
	st := seedPanelStore(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	const v22 = "/api/v1/leaderboard?suite=2.0&scoring=v2.2&vote_cutoff=2026-02-01T00:00:00Z"
	const v23 = "/api/v1/leaderboard?suite=2.0&scoring=v2.3"
	_, v22Before := v23Get(t, st, false, v22)
	_, before := v23BoardOf(t, st)
	if r := before[v23OpenAI]; r.Rank < 1 || len(r.Badges) == 0 {
		t.Fatalf("the fixture row must have a rank and an award to lose: %+v", r)
	}

	setServed(t, st, id, map[string]int64{"gpt-6.3-astra": 2900})
	if _, rows := v23BoardOf(t, st); rows[v23OpenAI].Rank != before[v23OpenAI].Rank {
		t.Errorf("a run served by its own model lost its rank: %+v", rows[v23OpenAI])
	}

	setServed(t, st, id, map[string]int64{"gpt-6.3-astra": 2900, "gpt-6-luna": 100})
	_, body := v23Get(t, st, false, v23)
	var board struct {
		Rows []struct {
			v23Row
			Mixed  bool `json:"mixed_models"`
			Scenes []struct {
				ID    string `json:"id"`
				Mixed bool   `json:"mixed_models"`
			} `json:"scene_scores"`
		} `json:"rows"`
		Categories []struct {
			ID      string `json:"id"`
			Winners []struct {
				Model string `json:"model"`
			} `json:"winners"`
		} `json:"categories"`
	}
	if err := json.Unmarshal(body, &board); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range board.Rows {
		if want := r.Model == v23OpenAI; r.Mixed != want {
			t.Errorf("%s: mixed_models = %v", r.Model, r.Mixed)
		}
		if r.Model != v23OpenAI {
			continue
		}
		found = true
		if r.Rank != 0 || r.Eligible || !r.Provisional || len(r.Badges) != 0 || !slices.Contains(r.ExclusionReasons, "mixed_models") {
			t.Errorf("mixed row: %+v", r.v23Row)
		}
		if r.Score != before[v23OpenAI].Score {
			t.Errorf("the label changed the score from %d to %d", before[v23OpenAI].Score, r.Score)
		}
		for _, sc := range r.Scenes {
			if sc.Mixed != (sc.ID == "r-wet-lot") {
				t.Errorf("scene %s: mixed_models = %v", sc.ID, sc.Mixed)
			}
		}
	}
	if !found || len(board.Categories) == 0 {
		t.Fatalf("row found = %v, %d categories", found, len(board.Categories))
	}
	for _, c := range board.Categories {
		for _, w := range c.Winners {
			if w.Model == v23OpenAI {
				t.Errorf("a mixed row won %s", c.ID)
			}
		}
	}

	var page struct {
		Score struct {
			Mixed   bool     `json:"mixed_models"`
			Reasons []string `json:"exclusion_reasons"`
		} `json:"score"`
	}
	_, body = v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if !page.Score.Mixed || !slices.Contains(page.Score.Reasons, "mixed_models") {
		t.Errorf("run page: %+v", page)
	}
	if _, after := v23Get(t, st, false, v22); !bytes.Equal(after, v22Before) {
		t.Error("the fields about what really ran changed the v2.2 board")
	}
}

// A local server can answer with the path of its weights as the model name.
func TestServedModelNamesAreHostNeutral(t *testing.T) {
	st := seedPanelStore(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	setServed(t, st, id, map[string]int64{"/srv/private/weights/qwen4-35b": 2000, "/mnt/private/weights/qwen4-35b": 1000})
	for _, path := range []string{"/api/v1/runs/" + id + "?scoring=v2.3", "/api/v1/runs/" + id, "/api/v1/runs"} {
		_, body := v23Get(t, st, false, path)
		if bytes.Contains(body, []byte("private")) || !bytes.Contains(body, []byte(`"models_served":{"hidden-name":3000}`)) {
			t.Errorf("%s: %s", path, body)
		}
	}
}

// The judge of a vendor that served the run does not count. When a hidden name does not tell the
// vendor, none does: the run has no judgement, and Visual Craft scores 0.
func TestServingFamilyDoesNotJudge(t *testing.T) {
	st := seedPanelStore(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	for name, want := range map[string]float64{ // of 90, 60 and Anthropic's 30
		"qwen4-35b-a3b": 60, "claude-haiku-5-5": 75, "sonnet": 75, "/srv/models/claude-opus-5-6": 75, "hidden-anthropic": 75,
		"/srv/models/secret": 0, "hidden-name": 0,
	} {
		served := map[string]int64{"qwen4-35b-a3b": 2900}
		served[name] += 100
		setServed(t, st, id, served)
		_, rows := v23BoardOf(t, st)
		for _, sc := range rows[v23Neutral].SceneScores {
			want := want
			if sc.ID != "r-wet-lot" {
				want = 60
			}
			if got := sc.JudgeScore; (got == nil) != (want == 0) || got != nil && *got != want {
				t.Errorf("%s, scene %s: judge score %v, want %v", name, sc.ID, got, want)
			}
		}
	}
}

func TestUsageCorrectionAndServedModels(t *testing.T) {
	id := v23RunID(v23OpenAI, "r-wet-lot")
	for name, tc := range map[string]struct {
		stored map[string]int64
		served string
		want   bool
	}{
		"adds them":           {nil, `,"models_served":{"gpt-6.3-astra":1,"gpt-6-luna":1}`, true},
		"replaces them":       {map[string]int64{"gpt-6-luna": 1}, `,"models_served":{"gpt-6.3-astra":2}`, false},
		"without names keeps": {map[string]int64{"gpt-6-luna": 1}, ``, true},
	} {
		st := seedV23Store(t)
		setServed(t, st, id, tc.stored)
		line := `{"run_id":"` + id + `","date":"2026-01-02","source":"session log","reason":"recount","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2` + tc.served + `}}`
		if err := os.WriteFile(filepath.Join(st.Root, "corrections.jsonl"), []byte(line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
		if got := bytes.Contains(body, []byte(`"mixed_models":true`)); code != http.StatusOK || got != tc.want {
			t.Errorf("%s: %d, mixed = %v, want %v", name, code, got, tc.want)
		}
	}
}

// Suite 1.0 responses are frozen, also for a run made with a newer client.
func TestSuite1RunPageHasNoNewFields(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	for suite, want := range map[string]bool{"2.0": true, "1.0": false} {
		b, err := st.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		b.Meta.SuiteVersion, b.Meta.Sandbox = suite, "bwrap"
		b.Meta.Usage.ModelsServed = map[string]int64{"gpt-6.3-astra": 3000}
		if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
			t.Fatal(err)
		}
		_, body := v23Get(t, st, false, "/api/v1/runs/"+id)
		for _, field := range []string{`"sandbox":"bwrap"`, `"models_served"`} {
			if bytes.Contains(body, []byte(field)) != want {
				t.Errorf("Suite %s: %s shown = %v, want %v", suite, field, !want, want)
			}
		}
	}
}

// Two setups whose joined names read the same are two blind clips once v2.3 is the default. In
// v2.2 the earlier run stands for both.
func TestBlindClipsKeepSetupsApartInV23(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i, names := range [][2]string{{"a / b", "c"}, {"a", "b / c"}} {
		m := runstore.RunMeta{ID: fmt.Sprintf("r-wet-lot/20260101-00000%d_x_y", i), Task: "r-wet-lot", SuiteVersion: "2.0",
			User: names[0], Harness: names[1], Model: v23OpenAI, StartedAt: v23Stamp.Add(time.Duration(i) * time.Second)}
		putRun(t, st, m, &runstore.EvalReport{RunID: m.ID, Task: m.Task, SuiteVersion: "2.0", Passed: true, VideoFile: "showcase.mp4"})
		if err := os.WriteFile(filepath.Join(st.RunsDir(), filepath.FromSlash(m.ID), "showcase.mp4"), []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check := func(version string, clips int, pair bool) {
		t.Helper()
		var answer struct {
			Available bool `json:"available"`
			Clips     int  `json:"total_clips"`
		}
		for _, path := range []string{"/api/v1/reality/next", "/api/v1/arena/pair"} {
			_, body := v23Get(t, st, true, path+"?suite=2.0&task=r-wet-lot")
			answer.Available = false
			if err := json.Unmarshal(body, &answer); err != nil {
				t.Fatalf("%s: %v: %.200s", path, err, body)
			}
			if path == "/api/v1/arena/pair" && answer.Available != pair {
				t.Errorf("%s: a pair is offered: %v, want %v: %.300s", version, answer.Available, pair, body)
			}
		}
		if answer.Clips != clips {
			t.Errorf("%s: %d clips, want %d", version, answer.Clips, clips)
		}
	}
	check("v2.2", 1, false)
	server.PublishV23(t)
	check("v2.3", 2, true)
}
