package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"maps"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/runner"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// namePart is a piece of a served name. The generator knows what each piece means, so the test does
// not ask the code under test.
type namePart struct {
	text    string
	vendors []string // judge vendors that the piece names
	hidden  bool     // the piece is a placeholder, or looks like one
}

func parts(vendor string, texts ...string) []namePart {
	var out []namePart
	for _, text := range texts {
		p := namePart{text: text}
		if vendor != "" {
			p.vendors = []string{vendor}
		}
		out = append(out, p)
	}
	return out
}

func hiddenParts(texts ...string) []namePart {
	out := parts("", texts...)
	for i := range out {
		out[i].hidden = true
	}
	return out
}

var (
	// A login, a password and private hosts: no part of them may show.
	secretWords = []string{"alice-secret", "hunter-secret", "box-secret", "10.0.0.5", "fd00::5", "users", "/srv", "/home", "c:"}

	nameModels = slices.Concat(
		parts("", "qwen4-35b-a3b", "deepseek-v4-flash", "main", "swarm", "flash", "pro", "custom", "octopus-v2", "alice-secret"),
		parts("anthropic", "claude-opus-5-6", "claude-haiku-5-5", "sonnet", "opus-5.6", "haiku", "fable"),
		parts("google", "gemini-4-neon", "gemma-4-31b-it"),
		parts("openai", "gpt-6.3-astra", "gpt-oss:20b", "o3", "o4-mini", "o3mini", "codex-mini"),
		hiddenParts("hidden-name", "hidden-anthropic", "hidden-google", "hidden-openai", "hidden_name", "hidden.anthropic"))
	nameProviders = slices.Concat(
		parts("", "", "", "", "local/", "vllm/", "deepseek/", "x-ai/", "hf/Qwen/", "cohere/"),
		parts("anthropic", "anthropic/", "openrouter/anthropic/"), parts("google", "google/"), parts("openai", "openai/"))
	namePlaces = []string{"", "", "", "/home/alice-secret/", "/Users/alice-secret/w/", "~/alice-secret/", "/srv/alice-secret/", "../alice-secret/",
		"file:///srv/alice-secret/", `C:\Users\alice-secret\`, "C:/Users/alice-secret/", `\\alice-secret\share\`,
		"http://alice-secret:hunter-secret@10.0.0.5:8000/", "https://alice-secret.example.com/v1/", "alice-secret.ts.net:8000/", "alice-secret.local/",
		"alice-secret.box.example.com/", "alice-secret:8000/", "10.0.0.5:8000/", "10.0.0.5/", "[fd00::5]:8000/",
		"alice-secret:hunter-secret@", "alice-secret:hunter-secret@box-secret/", "alice-secret@box-secret/", "alice-secret@"}
	nameEndings = []string{"", "", "", "[1m]", ":0", "-high", "-latest", "-fast", "-20260101", ".gguf", "@20260101", "@2026-01-01", "@main", "@latest", "@v1.0",
		"@deadbeef1234", "@main[1m]", "@v1:0", "@20260101[1m]", "@20260101@20260101", "@box-secret", "@alice-secret.example.com", "@10.0.0.5", "@fd00::5",
		":hunter-secret", ":hunter-secret@20260101", ":7hunter-secret@20260101", ":hunter-secret@deadbeef1234", "?key=hunter-secret", "#alice-secret", ".box-secret.example.com", " "}
	nameCases = []func(string) string{
		func(s string) string { return s }, func(s string) string { return s }, strings.ToUpper,
		func(s string) string { return strings.ToUpper(s[:1]) + s[1:] },
	}
)

// uploaded is what the server stores of a submitted run. The client cleans the names while it still
// has the aliases, which it does not send.
func uploaded(m runstore.RunMeta) runstore.RunMeta {
	m.ProducingRoute = m.Route()
	m = runstore.SanitizeMetaForPublic(m)
	m.ModelAliases = nil
	if m.ProducingRoute == "" {
		m.ProducingRoute = m.Model
	}
	return runstore.SanitizeMetaForPublic(m)
}

func showsSecret(raw []byte) bool {
	text := strings.ToLower(string(raw))
	return slices.ContainsFunc(secretWords, func(word string) bool { return strings.Contains(text, word) })
}

// underRace returns n under the race detector and otherwise 1. The rules for names are plain text
// work, which the detector makes about 18 times slower without finding anything, so under -race only
// every nth case runs. CI runs all of them in a step of its own, without -race.
func underRace(n int) int {
	if info, ok := debug.ReadBuildInfo(); ok && slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"}) {
		return n
	}
	return 1
}

// forEachCase checks every nth case, on several goroutines.
func forEachCase[C any](t *testing.T, cases []C, nth int, check func(C)) {
	t.Helper()
	var next, ran atomic.Int64
	var workers sync.WaitGroup
	for range min(8, runtime.GOMAXPROCS(0)) {
		workers.Go(func() {
			for i := next.Add(int64(nth)) - int64(nth); i < int64(len(cases)); i = next.Add(int64(nth)) - int64(nth) {
				check(cases[i])
				ran.Add(1)
			}
		})
	}
	workers.Wait()
	t.Logf("checked %d of %d cases", ran.Load(), len(cases))
}

// What holds for every served name, whatever it is made of and whatever the run declares.
func TestServedNameRules(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	runs := []struct{ model, vendor string }{
		{"qwen/qwen4-35b-a3b", ""}, {"local/swarm", ""}, {"claude-opus-5-6", "anthropic"}, {"openai/gpt-6.3-astra", "openai"}, {"google/gemini-4-neon", "google"},
	}
	pick := func(from []namePart) namePart { return from[rng.Intn(len(from))] }
	type servedCase struct {
		name, declared, vendor string
		vendors                []string
		hidden                 bool
		run                    runstore.RunMeta
		model                  string
	}
	var cases []servedCase
	names := map[string]int64{}
	for i := range 10000 {
		model, provider := pick(nameModels), pick(nameProviders)
		place, ending := namePlaces[rng.Intn(len(namePlaces))], nameEndings[rng.Intn(len(nameEndings))]
		if model.text == "alice-secret" {
			// Alone, a login reads as a model name. It must not show once anything marks it.
			provider = namePart{}
			if !strings.ContainsAny(ending, "@?#") && !strings.HasPrefix(ending, ":h") {
				ending = "@main"
			}
		}
		name := nameCases[rng.Intn(len(nameCases))](place + provider.text + model.text + ending)
		vendors := append(slices.Clone(provider.vendors), model.vendors...)

		// The run declares nothing, the name itself, a part of it, or a hidden name.
		run := runs[rng.Intn(len(runs))]
		m := runstore.RunMeta{SuiteVersion: "2.0", Model: run.model, IsLocal: rng.Intn(2) == 0,
			Usage: &runstore.UsageInfo{TotalTokens: 9, ModelsServed: map[string]int64{name: 9}}}
		declared := []string{"", name, provider.text + model.text, model.text, strings.ToUpper(model.text), "flash", "hidden-anthropic", "HIDDEN-NAME"}[rng.Intn(8)]
		if model.text == "alice-secret" {
			declared = "" // a login as the route reads as a model name, too
		}
		switch rng.Intn(4) {
		case 0:
			if declared != "" {
				m.ProducingRoute, m.ModelAliases = declared, []string{declared}
			}
		case 1:
			m.Recipe = &runstore.RecipeInfo{Model: run.model, WeightsRepo: declared}
		case 3:
			m.ProducingRoute, m.ModelAliases = "google_box/swarm", []string{"google_box/swarm"} // a private host, and no vendor
		case 2:
			if declared != "" {
				m.Model, m.Recipe = declared, &runstore.RecipeInfo{Model: run.model}
			}
		}
		cases = append(cases, servedCase{name, declared, run.vendor, vendors, model.hidden, m, run.model})
		if i%(10*underRace(20)) == 0 {
			names[name]++
		}
	}
	var failed, ranked, ran atomic.Int64
	forEachCase(t, cases, underRace(41), func(c servedCase) {
		if failed.Load() >= 20 {
			return
		}
		ran.Add(1)
		name, declared, vendors, m := c.name, c.declared, c.vendors, c.run
		up := uploaded(m)
		bad := func(format string, args ...any) {
			failed.Add(1)
			t.Errorf("%q (run %s, local %v, declares %q): "+format, append([]any{name, c.model, m.IsLocal, declared}, args...)...)
		}

		// (a) Nothing private shows.
		if raw, _ := json.Marshal(up.Usage); showsSecret(raw) {
			bad("shows %s", raw)
		}
		// (b) A name of another judge's vendor, or a hidden one, is never the run's own, and its
		// vendor does not judge.
		mixed, families := server.MixedModels(m), server.RunFamilies(m)
		foreign := c.hidden || slices.ContainsFunc(vendors, func(v string) bool { return v != c.vendor })
		for public := range up.Usage.ModelsServed {
			foreign = foreign || strings.HasPrefix(public, "hidden-")
			if c.hidden && (!families["anthropic"] || !families["google"] || !families["openai"]) && public != strings.TrimSpace(name) {
				bad("a hidden name leaves judges in: %v", families)
			}
		}
		if foreign && !mixed {
			bad("is not mixed")
		}
		for _, vendor := range vendors {
			if !families[vendor] {
				bad("%s still judges", vendor)
			}
		}
		if !mixed {
			ranked.Add(1)
			// (g) A declared name that is not the run's model shows, unless the cleaning would hide it.
			_, own := up.Usage.ModelsServed[up.Model]
			leaf := c.model[strings.LastIndex(c.model, "/")+1:]
			if own && !strings.Contains(strings.ToLower(name), leaf) {
				for _, d := range []string{m.Route(), declared} {
					d = d[strings.LastIndex(d, "/")+1:]
					other := runstore.RunMeta{Model: "another-model", IsLocal: m.IsLocal, Usage: &runstore.UsageInfo{ModelsServed: map[string]int64{d: 9}}}
					for cleaned := range runstore.SanitizeMetaForPublic(other).Usage.ModelsServed {
						if d != "" && !runstore.IsHiddenModel(cleaned) && !strings.Contains(strings.ToLower(d), leaf) && strings.Contains(strings.ToLower(name), strings.ToLower(d)) {
							bad("is declared as %s and does not show", d)
						}
					}
				}
			}
		}
		// (c) The upload changes neither label nor judges.
		if after := server.MixedModels(up); after != mixed || !reflect.DeepEqual(server.RunFamilies(up), families) {
			bad("mixed %v, judges out %v; after the upload %v, %v", mixed, families, after, server.RunFamilies(up))
		}
		// (d) Cleaning twice is cleaning once.
		if again := runstore.SanitizeMetaForPublic(up); !reflect.DeepEqual(again.Usage, up.Usage) {
			bad("cleaned to %v, then to %v", up.Usage.ModelsServed, again.Usage.ModelsServed)
		}
	})
	if ranked.Load() < ran.Load()*15/1000 {
		t.Errorf("only %d of %d runs were not mixed, so the rules above prove little", ranked.Load(), ran.Load())
	}

	// Some of the names through the real ways in, all in one run.
	st := seedPanelStore(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	b.Meta.Usage.ModelsServed, b.Meta.Usage.TotalTokens = names, 0
	for _, tokens := range names {
		b.Meta.Usage.TotalTokens += tokens
	}
	if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
		t.Fatal(err)
	}
	up := uploadRun(t, st, b.Meta)
	if raw, err := os.ReadFile(filepath.Join(st.RunsDir(), filepath.FromSlash(up), "meta.json")); err != nil || showsSecret(raw) {
		t.Errorf("the stored upload shows a secret (%v)", err)
	}
	usage, _ := json.Marshal(b.Meta.Usage)
	corrected := v23RunID(v23Claude, "r-wet-lot")
	writeCorrections(t, st, `{"run_id":"`+corrected+`","date":"2026-01-02","source":"x","reason":"y","usage":`+string(usage)+`}`)
	for _, path := range []string{"/api/v1/runs/" + id, "/api/v1/runs/" + up, "/api/v1/runs/" + corrected, "/api/v1/runs"} {
		if code, body := v23Get(t, st, false, path+"?scoring=v2.3"); code != http.StatusOK || showsSecret(body) {
			t.Errorf("%s = %d, or it shows a secret", path, code)
		}
	}
}

// ownForms are the common ways to write a model, by the service or the server that does it.
func ownForms(vendor, model string) []string {
	leaf := model[strings.LastIndex(model, "/")+1:]
	provider := vendor
	if provider == "" {
		provider = "qwen"
	}
	bedrock := provider + "." + strings.ToLower(leaf)
	forms := []string{model, leaf, strings.ToUpper(leaf), leaf + "[1m]", leaf + "-high", leaf + "-latest", leaf + "-20260101", // APIs
		leaf + "@20260101", leaf + "@2026-01-01", leaf + "@20260101[1m]", "vertex_ai/" + leaf + "@20260101", "publishers/" + provider + "/models/" + leaf + "@20260101[1m]", // Vertex AI
		"openrouter/" + provider + "/" + leaf, provider + "/" + leaf + ":free", provider + "/" + leaf + ":nitro", provider + "/" + leaf + ":floor", provider + "/" + leaf + ":online",
		"hf/example/" + leaf, "https://huggingface.co/example/" + leaf, "example/" + leaf + "@main", "example/" + leaf + "@4e5f06d72b5a", "hf.co/example/" + leaf + "-GGUF:Q4_K_M", // Hugging Face
		"llama.cpp/" + leaf, "10.0.0.5:8000/" + leaf, "http://alice-secret:hunter-secret@box-secret.example.com:8000/v1/" + leaf}
	for _, region := range []string{"", "us.", "eu.", "apac.", "global.", "us-gov."} {
		forms = append(forms, region+bedrock, region+bedrock+"-v1", region+bedrock+"-v1:0", region+bedrock+"-v1:0[1m]", region+bedrock+"-20260101-v1:0")
	}
	for _, tag := range []string{"latest", "fp16", "bf16", "fp8", "q4_K_M", "iq4_xs", "nvfp4", "mxfp4"} {
		forms = append(forms, leaf+":"+tag, "ollama/"+leaf+":"+tag)
	}
	for _, file := range []string{".gguf", ".BF16.gguf", ".F16.gguf", ".FP8.gguf", ".MXFP4.gguf", ".UD-Q4_K_XL.gguf", "-Q4_K_M.gguf", ".IQ4_XS.gguf", "-Q4_K_M-00001-of-00002.gguf", ".safetensors"} {
		forms = append(forms, leaf+file, "/home/alice-secret/models/"+leaf+file, "/srv/alice-secret/"+leaf+file, `C:\Users\alice-secret\`+leaf+file)
	}
	return forms
}

// unusualModels are models whose own name has a form of Bedrock, Ollama or OpenRouter, with the vendor.
var unusualModels = map[string]string{
	"openai.gpt-oss-120b-1:0": "openai", "us.deepseek.r1-v1:0": "", "qwen.qwen3-coder-480b-a35b-v1:0": "", "us.meta.llama4-maverick-17b-instruct-v1:0": "",
	"mistral.mistral-large-2407-v1:0": "", "us.amazon.nova-pro-v1:0": "", "us.anthropic.claude-opus-5-5-v1:0": "anthropic",
	"ollama/qwen4:fp16": "", "ollama/qwen4:iq4_xs": "", "ollama/qwen4:bf16": "", "ollama/qwen4:fp8": "", "ollama/qwen4:nvfp4": "", "ollama/qwen4:mxfp4": "",
	"ollama/llama3:instruct": "", "ollama/qwen3:thinking": "", "ollama/qwen4:235b": "", "deepseek/deepseek-v4:nitro": "", "deepseek/deepseek-v4:floor": "", "deepseek/deepseek-v4:online": "",
}

// (f) However the log writes the run's own model, the run is not mixed, no judge of another vendor
// is out, and only the public name shows. That holds for a stored run and after an upload.
func TestOwnNameStaysOwn(t *testing.T) {
	type ownCase struct {
		m      runstore.RunMeta
		vendor string
	}
	var cases []ownCase
	for _, vendor := range slices.Sorted(maps.Keys(publishedModels)) { // in order, so that a sample is always the same
		for _, model := range publishedModels[vendor] {
			for _, name := range ownForms(vendor, model) {
				for _, local := range []bool{false, true} {
					m := runstore.RunMeta{Model: model, IsLocal: local, Usage: &runstore.UsageInfo{ModelsServed: map[string]int64{name: 5, model: 4}}}
					if name == model {
						m.Usage.ModelsServed = map[string]int64{name: 9}
					}
					cases = append(cases, ownCase{m, vendor})
				}
			}
		}
	}
	// A run whose model has the unusual name itself.
	for _, model := range slices.Sorted(maps.Keys(unusualModels)) {
		vendor := unusualModels[model]
		for _, name := range []string{model, model[strings.LastIndex(model, "/")+1:], model + "[1m]"} {
			for _, local := range []bool{false, true} {
				m := runstore.RunMeta{Model: model, IsLocal: local, Usage: &runstore.UsageInfo{ModelsServed: map[string]int64{name: 9}}}
				cases = append(cases, ownCase{m, vendor})
			}
		}
	}
	forEachCase(t, cases, underRace(47), func(c ownCase) {
		m := c.m
		m.SuiteVersion, m.Usage.TotalTokens = "2.0", 9
		public, once := runstore.SanitizeMetaForPublic(m).Model, uploaded(m)
		for i, m := range []runstore.RunMeta{m, once, uploaded(once)} {
			shown := runstore.SanitizeMetaForPublic(m).Usage.ModelsServed
			vendors := strings.Join(slices.Collect(maps.Keys(server.RunFamilies(m))), " ")
			if server.MixedModels(m) || vendors != c.vendor || !maps.Equal(shown, map[string]int64{public: 9}) {
				t.Errorf("%s served as %v, local %v, %d uploads: mixed %v, judges out %q, shown %v", m.Model, m.Usage.ModelsServed, m.IsLocal, i, server.MixedModels(m), vendors, shown)
			}
		}
	})
}

// An upload keeps the label, the judges and the score of a run.
func TestUploadKeepsTheScore(t *testing.T) {
	st := seedPanelStore(t)
	for _, votes := range []string{st.VotesPath(), st.RealityVotesPath()} { // an upload starts without votes
		if err := os.RemoveAll(votes); err != nil {
			t.Fatal(err)
		}
	}
	id := v23RunID(v23Neutral, "r-wet-lot")
	page := func(id string) map[string]any {
		var answer struct {
			Score  map[string]any
			Judges []struct {
				JudgeModel string `json:"judge_model"`
				Counted    bool   `json:"counted"`
				Reason     string `json:"reason"`
			}
		}
		code, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
		if err := json.Unmarshal(body, &answer); err != nil || code != http.StatusOK {
			t.Fatalf("%s = %d (%v)", id, code, err)
		}
		judges := map[string]any{}
		for _, j := range answer.Judges {
			judges[j.JudgeModel] = []any{j.Counted, j.Reason}
		}
		out := map[string]any{"judges": judges}
		for _, key := range []string{"total", "gate", "craft", "judge_valid", "score_low", "score_high", "judge_score", "judge_status", "mixed_models", "exclusion_reasons"} {
			out[key] = answer.Score[key]
		}
		return out
	}
	setServed(t, st, id, map[string]int64{"qwen4-35b-a3b": 3000})
	honest := page(id)
	ownNames := map[string]bool{"qwen4-35b-a3b@20260101[1m]": true, "us.qwen.qwen4-35b-a3b-v1:0[1m]": true, "qwen4-35b-a3b:fp16": true, "/home/alice-secret/models/Qwen4-35B-A3B.BF16.gguf": true,
		"hf.co/example/Qwen4-35B-A3B-GGUF:Q4_K_M": true}
	scores := map[string]bool{}
	for _, name := range append(slices.Collect(maps.Keys(ownNames)), "qwen4-35b-a3b", "vllm/main", "google/flash", "sonnet", "/srv/alice-secret/claude-opus-5-6", "/srv/alice-secret/qwen4", "HIDDEN-ANTHROPIC",
		"alice-secret:hunter-secret@deadbeef1234", "claude-opus-5-6@20260101", "10.0.0.5:8000/openai/custom") {
		setServed(t, st, id, map[string]int64{name: 3000})
		b, err := st.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		b.Meta.Usage.TotalTokens = 3000
		up := uploadRun(t, st, b.Meta)
		// What the upload does not carry comes from the stored run.
		eval := *b.Eval
		eval.RunID = up
		if err := st.SaveEval(filepath.Join(st.RunsDir(), filepath.FromSlash(up)), eval); err != nil {
			t.Fatal(err)
		}
		reports := slices.Clone(b.Judges)
		for i := range reports {
			reports[i].RunID = up
		}
		if err := st.SaveJudges(filepath.Join(st.RunsDir(), filepath.FromSlash(up)), reports); err != nil {
			t.Fatal(err)
		}
		before, after := page(id), page(up)
		if !reflect.DeepEqual(before, after) {
			t.Errorf("%s:\nbefore %v\nafter  %v", name, before, after)
		}
		if ownNames[name] && !reflect.DeepEqual(before, honest) {
			t.Errorf("%s is the run's own model:\ngot  %v\nwant %v", name, before, honest)
		}
		raw, _ := json.Marshal(before["total"])
		scores[string(raw)] = true
	}
	if len(scores) < 4 {
		t.Errorf("the names must lead to different judges and scores: %v", scores)
	}
}

// Every generated name that something marks as private is refused in all four fields. The client
// sends nothing that the server refuses, and what gets through shows no secret.
func TestPrivateNamesNeverGetThrough(t *testing.T) {
	dst, ts := judgeTestServer(t)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	refused, sent := 0, 0
	for p, place := range namePlaces {
		for i, provider := range nameProviders {
			for j, model := range []string{"qwen4-35b-a3b", "claude-opus-5-6", "swarm", "gpt-oss:20b"} {
				for k, ending := range nameEndings {
					name := place + provider.text + model + ending
					marked := showsSecret([]byte(place + ending))
					for field := range 4 {
						m := runstore.RunMeta{Task: "r-wet-lot", User: "demo", Harness: "omp", SuiteVersion: "2.0", Model: "qwen4", IsLocal: (i+j+k)%2 == 0, Recipe: &runstore.RecipeInfo{ID: "x"}}
						*[]*string{&m.Model, &m.ProducingRoute, &m.Recipe.Model, &m.Recipe.WeightsRepo}[field] = name
						err := m.CheckNames()
						if marked && err == nil || place+ending == "" && err != nil || err != nil && showsSecret([]byte(err.Error())) {
							t.Fatalf("%q, field %d: %v", name, field, err)
						}
						if err != nil {
							refused++
						}
						if (p+i+j+k+field)%23 != 0 { // some of them through the real client
							continue
						}
						_, subErr := client.Submit(ts.URL, "", runstore.RunBundle{Meta: m, Eval: &runstore.EvalReport{Passed: true}})
						if (subErr != nil) != (err != nil) || subErr != nil && (strings.Contains(subErr.Error(), "HTTP") || showsSecret([]byte(subErr.Error()))) {
							t.Fatalf("%q, field %d: the client says %v, the rule %v", name, field, subErr, err)
						}
						if err == nil {
							sent++
						}
					}
				}
			}
		}
	}
	if refused < 1000 || sent < 100 {
		t.Errorf("%d names refused and %d sent, so this proves little", refused, sent)
	}
	if showsSecret(logged.Bytes()) {
		t.Error("the log shows a secret")
	}
	_ = filepath.WalkDir(dst.Root, func(path string, d os.DirEntry, _ error) error {
		if raw, _ := os.ReadFile(path); showsSecret(raw) || strings.Contains(path, "alice-secret") {
			t.Errorf("the store shows a secret in %s", d.Name())
		}
		return nil
	})
}

// No common form of a model name is refused, or an honest run could not be published.
func TestHonestNamesAreAccepted(t *testing.T) {
	names := append(slices.Collect(maps.Keys(unusualModels)), "https://huggingface.co/org/model.gguf/resolve/main/file.gguf", "bedrock/arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-5-6-v1:0",
		"Qwen/Qwen4-35B@fp8", "Qwen/Qwen4-35B@Q4_K_M", "Qwen/Qwen4-35B@main", "@cf/meta/llama-4-8b", "accounts/fireworks/models/qwen4", "https://github.com/ggml-org/llama.cpp")
	for vendor, models := range publishedModels {
		for _, model := range models {
			names = append(names, ownForms(vendor, model)...)
		}
	}
	_, ts := judgeTestServer(t)
	for i, name := range names {
		if showsSecret([]byte(name)) {
			continue
		}
		for _, local := range []bool{false, true} {
			m := runstore.RunMeta{Task: "r-wet-lot", User: "demo", Harness: "omp", SuiteVersion: "2.0", IsLocal: local,
				Model: name, ProducingRoute: name, Recipe: &runstore.RecipeInfo{ID: "x", Model: name, WeightsRepo: name}}
			if err := client.CheckNames(m); err != nil {
				t.Errorf("%s, local %v: %v", name, local, err)
			}
			if i%10 == 0 || i < len(unusualModels)+8 { // some of them all the way
				if _, err := client.Submit(ts.URL, "", runstore.RunBundle{Meta: m, Eval: &runstore.EvalReport{Passed: true}}); err != nil {
					t.Errorf("%s, local %v: %v", name, local, err)
				}
			}
		}
	}
}

// The runner shortens "/home/alice-secret/qwen4" to "alice-secret/qwen4", which reads as a public
// name. The client must still refuse the run, with and without a recipe.
func TestRunOfAModelPathIsNotUploaded(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, ts := judgeTestServer(t)
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, recipe := range []*runstore.RecipeInfo{nil, {ID: "x", Model: "Qwen/Qwen4-35B-A3B"}} {
		b, err := runner.Execute(context.Background(), src, runner.RunRequest{
			Task: tasks.Task{ID: "r-wet-lot", Prompt: "build a scene", SuiteVersion: "2.0"}, User: "demo", Harness: "custom", Model: "/home/alice-secret/qwen4", Recipe: recipe,
			CustomCmd: `echo '<canvas></canvas>' > index.html`, DisableHUD: true, SkipPower: true, SkipMetrics: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		b.Eval = &runstore.EvalReport{Passed: true}
		if _, err := client.Submit(ts.URL, "", b); err == nil || !strings.Contains(err.Error(), "producing_route holds a file path") || showsSecret([]byte(err.Error())) || strings.Contains(err.Error(), b.Dir) {
			t.Errorf("recipe %v: %v", recipe != nil, err)
		}
	}
}
