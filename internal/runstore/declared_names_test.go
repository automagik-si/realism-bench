package runstore

import (
	"strings"
	"testing"
)

// honestNames are the forms of a public name.
var honestNames = []string{
	"claude-opus-5-6[1m]", "claude-opus-5-6@20260101[1m]", "vertex_ai/claude-opus-5-6@2026-01-01", "publishers/google/models/gemini-4-neon",
	"us.anthropic.claude-opus-5-6-v1:0", "anthropic.claude-3-sonnet-v1:0:200k", "bedrock/us-east-1/deepseek.r1-v1:0", "qwen.qwen3.8-27b-v1:0", "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-5-6-v1:0",
	"bedrock/arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-5-6-v1:0",
	"gpt-oss:20b", "qwen4:235b-instruct-q4_K_M", "mistral-large:2407", "command-r:35b-08-2024-q4_0", "llama3:instruct", "qwen4:35b@sha256:4e5f06d72b5a4e5f", "ollama/qwen4:iq2_xxs", "qwen4:UD-Q4_K_XL",
	"hf.co/unsloth/Qwen4-35B-GGUF:Q4_K_M", "registry.ollama.ai/library/qwen4:35b", "openrouter/anthropic/claude-opus-5-6:free", "deepseek/deepseek-v4:nitro",
	"accounts/fireworks/models/qwen4", "@cf/meta/llama-4-8b", "workers-ai/@cf/meta/llama-4-8b", "z.ai/glm-5.2", "llama.cpp/qwen4", "Qwen/Qwen2.5.1-7B", "local/n/a-high",
	"unsloth/Qwen4-35B-GGUF@4e5f06d72b5a", "example/Qwen4-35B@main", "example/Qwen4-35B@v1.2", "example/Qwen4-GPTQ@gptq-4bit-32g-actorder_True", "example/Qwen4-exl2@4.0bpw",
	"Qwen/Qwen4-35B@fp8", "Qwen/Qwen4-35B@bf16", "Qwen/Qwen4-35B@fp16", "Qwen/Qwen4-35B@nvfp4", "Qwen/Qwen4-35B@Q4_K_M",
	"qwen4:fp8", "qwen4:fp16", "qwen4:bf16", "qwen4:nvfp4", "qwen4:q4_K_M",
	"unsloth/Qwen4-35B-GGUF/Qwen4-35B-Q4_K_M-00001-of-00002.gguf", "Qwen4-35B.i1-Q4_K_M.gguf", "Qwen4-35B.BF16.safetensors",
	"hf://Qwen/Qwen4-35B", "https://huggingface.co/Qwen/Qwen4-35B/", "https://huggingface.co/org/model.gguf/resolve/main/file.gguf", "https://huggingface.co/Qwen/Qwen4-35B/tree/4e5f06d72b5a",
	"https://github.com/ggml-org/llama.cpp", "https://github.com/example/w/tree/v1.2", "https://github.com/example/w/blob/main/models/qwen4.gguf",
}

func fieldsWith(name string) map[string]RunMeta {
	return map[string]RunMeta{
		"model":               {Model: name},
		"producing_route":     {Model: "qwen4", ProducingRoute: name},
		"recipe.model":        {Model: "qwen4", Recipe: &RecipeInfo{Model: name}},
		"recipe.weights_repo": {Model: "qwen4", Recipe: &RecipeInfo{WeightsRepo: name}},
	}
}

func TestCheckNames(t *testing.T) {
	for kind, names := range map[string][]string{
		"": append([]string{"", "///", " Qwen/Qwen4 ", "alice-box/qwen4", "local/alice/qwen4", "alice@main"}, honestNames...), // the private ones read like public ones
		privatePath: {"/home/alice/qwen4.gguf", "/srv/alice/qwen4", "/models/qwen4", "/ data/alice/qwen4", "/ alice/qwen4", "~/alice/qwen4", "~alice", "../alice/qwen4", "local/../alice/qwen4", ".cache/alice/qwen4",
			"home/alice", "home/alice/qwen4", "local/Users/alice/qwen4", "//alice/share/qwen4", "file:///srv/alice/qwen4", "file:/srv/alice/qwen4"},
		privateWindows: {`C:\Users\alice\qwen4.gguf`, "C:/Users/alice/qwen4.gguf", `\\alice\share\qwen4`, `alice\qwen4`, "C:alice", "local/C:alice"},
		privateHost: {"10.0.0.5", "10.0.0.5/qwen4", "10.0.0.5:8000/qwen4", "vllm-10.0.0.5/qwen4", "fe80::1", "[fe80::1]:8000", "[fe80::1]:8000/qwen4", "vllm-fd00::5", "qwen4:fd00::5", "qwen4:2001:db8::1",
			"localhost", "localhost/qwen4", "qwen4:localhost", "alice:8000/qwen4", "alice:8000", "alice:hunter/qwen4", "qwen4:alice", "qwen4:alice:8000", "qwen4:alice:hunter",
			"alice.local", "meta.local", "alice.local/qwen4", "alice.ai/qwen4", "alice.ts.net:8000/qwen4", "llm.alice.com", "llm.alice.com:main", "alice.anthropic.claude-opus-5-6", "qwen4:box.alice.com",
			"https://hf.co", "https://github.com/x/y/tree/alice", "https://github.com/alice", "https://llm.alice.com/v1/qwen4", "http://box/qwen4", "s3://alice/qwen4", "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-opus-5-6-v1:0"},
		privateLogin: {"alice:hunter@box/qwen4", "alice@box/qwen4", "alice@example.com", "https://alice:hunter@github.com/x/y", "https://hunter@huggingface.co/x/y", "alice:hunter@20260101", "qwen4@box", "qwen4@10.0.0.5", "a@main@box",
			"qwen4@refs/../../home/alice/qwen4", "qwen4@refs/alice.local/qwen4", "qwen4@alice.local_4bit", "qwen4@4bit_alice.ts.net", "qwen4@4bit_alice"},
		privateQuery: {"https://github.com/x/y?token=hunter", "qwen4#alice", "%2Fhome%2Falice%2Fqwen4", "$HOME/qwen4"},
		privateOther: {"qwen4 alice", "x/alice/y/qwen4"},
	} {
		for _, name := range names {
			for field, m := range fieldsWith(name) {
				got := ""
				if err := m.CheckNames(); err != nil {
					got = err.Error()
				}
				if kind == "" && got != "" || kind != "" && !strings.HasPrefix(got, field+" holds "+kind+";") {
					t.Errorf("%s %q: %q, want kind %q", field, name, got, kind)
				}
			}
		}
	}
	// Only a name that is cleaned before anybody sees it may have a word in front.
	const alias = "alice-box/Qwen/Qwen4"
	if (RunMeta{Model: alias, ProducingRoute: alias, Recipe: &RecipeInfo{Model: alias}}).CheckNames() != nil || (&RecipeInfo{WeightsRepo: alias}).CheckNames() == nil {
		t.Error("a word in front of org/model must pass in all fields but recipe.weights_repo")
	}
}

// A private part is refused wherever it stands in an honest name. A plain word passes only where an
// organization, a model or a file has its name, which is the stated limit.
func TestPrivatePartIsRefusedAnywhere(t *testing.T) {
	marked := []string{"alice-secret.local", "alice-secret.ai", "llm.alice-secret.com", "10.0.0.5", "fd00::5", "2001:db8::1", "[fe80::1]", "alice-secret:8000", "alice-secret:hunter", "alice-secret@box", "alice-secret:hunter@box",
		"/srv/alice-secret", "/srv/alice-secret/", "/home/alice-secret/", "~/alice-secret/", "../alice-secret/", `C:\alice-secret\`, `\\alice-secret\`, "C:/alice-secret/", "http://alice-secret/", "?alice-secret", "#alice-secret", "%2Falice-secret", " alice-secret "}
	refused := func(name string) {
		t.Helper()
		for field, m := range fieldsWith(name) {
			if err := m.CheckNames(); err == nil || strings.Contains(err.Error(), "secret") {
				t.Errorf("%s %q: %v", field, name, err)
			}
		}
	}
	for _, name := range honestNames {
		for at := range len(name) + 1 {
			for _, part := range marked {
				if at > 0 && at < len(name) || strings.TrimSpace(part) == part {
					refused(name[:at] + part + name[at:])
				}
			}
			// In a tag or a revision, a plain word is refused, too.
			leaf := strings.LastIndex(name, "/") + 1
			if mark := strings.IndexAny(name[leaf:], ":@"); mark >= 0 && at > leaf+mark {
				refused(name[:at] + "alice-secret" + name[at:])
				refused(name[:at] + "-alice-secret-" + name[at:])
			}
		}
		if !strings.HasSuffix(name, "/") && !strings.HasSuffix(name, "[1m]") {
			refused(name + ":alice-secret")
			refused(name + "@alice-secret")
		}
	}
}

// The runner stores a path only when its short form would still hold a folder.
func TestRouteToRecord(t *testing.T) {
	for _, tc := range []struct {
		name  string
		local bool
		want  string
	}{
		{"/home/alice/qwen4", true, "/home/alice/qwen4"},
		{"/home/alice/qwen4", false, "/home/alice/qwen4"},
		{`C:\Users\alice\qwen4`, true, `C:\Users\alice\qwen4`},
		{"/models/qwen4", true, "local/qwen4"},
		{"10.0.0.5:8000/qwen4", true, "local/qwen4"},
		{"alice-box/Qwen/Qwen4", false, "Qwen/Qwen4"},
	} {
		if got := RouteToRecord(tc.name, tc.local); got != tc.want {
			t.Errorf("%s, local %v: %s, want %s", tc.name, tc.local, got, tc.want)
		}
	}
}
