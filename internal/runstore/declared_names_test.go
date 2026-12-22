package runstore

import (
	"strings"
	"testing"
)

func TestCheckNames(t *testing.T) {
	for kind, names := range map[string][]string{
		"": { // honest names, and private ones that read like them
			"", "///", "claude-opus-5-6[1m]", "claude-opus-5-6@20260101[1m]", "publishers/google/models/gemini-4-neon", "vertex_ai/claude-opus-5-6@20260101",
			"us.anthropic.claude-opus-5-6-v1:0", "anthropic.claude-3-sonnet-v1:0:200k", "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-5-6-v1:0",
			"gpt-oss:20b", "qwen4:235b-instruct-q4_K_M", "mistral-large:2407", "qwen4:35b@sha256:4e5f06d72b5a4e5f", "hf.co/unsloth/Qwen4-35B-GGUF:Q4_K_M", "registry.ollama.ai/library/qwen4:35b",
			"openrouter/anthropic/claude-opus-5-6:free", "accounts/fireworks/models/qwen4", "@cf/meta/llama-4-8b", "workers-ai/@cf/meta/llama-4-8b", "z.ai/glm-5.2", "llama.cpp/qwen4",
			"unsloth/Qwen4-35B-GGUF@4e5f06d72b5a", "example/Qwen4-35B@refs/pr/1", "example/Qwen4-GPTQ@gptq-4bit-32g-actorder_True", "example/Qwen4-exl2@4.0bpw",
			"unsloth/Qwen4-35B-GGUF/Q4_K_M.gguf", "Qwen4-35B.Q4_K_M.gguf", "qwen4.Q4.imatrix.gguf", "whisper-medium.en", "model.pt", "home/qwen4",
			"hf://Qwen/Qwen4-35B", "https://huggingface.co/Qwen/Qwen4-35B/tree/main", "https://github.com/example/w/tree/v1.2", " / local / Weights / ", "local/n/a-high",
			"alice-box/qwen4", "local/alice/qwen4", "qwen4:alice", "alice@main",
		},
		privatePath: {"/home/alice/qwen4.gguf", "/Users/alice/qwen4", "/srv/alice/qwen4", "/models/qwen4", "~/alice/qwen4", "~alice", "../alice/qwen4", "local/../alice/qwen4", ".cache/alice/qwen4",
			"home/alice/qwen4", "local/Users/alice/qwen4", "/ home / alice / qwen4", "//alice/share/qwen4", "file:///srv/alice/qwen4", "file:/srv/alice/qwen4"},
		privateWindows: {`C:\Users\alice\qwen4.gguf`, "C:/Users/alice/qwen4.gguf", `\\alice\share\qwen4`, `alice\qwen4`},
		privateHost: {"10.0.0.5", "10.0.0.5/qwen4", "10.0.0.5:8000/qwen4", "vllm-10.0.0.5/qwen4", "qwen4@10.0.0.5", "fe80::1", "[fe80::1]:8000", "[fe80::1]:8000/qwen4", "localhost/qwen4", "alice:8000/qwen4", "alice:8000", "alice:hunter/qwen4",
			"alice.local", "alice.local/qwen4", "alice.ts.net:8000/qwen4", "llm.alice.com", "llm.alice.com:main", "llm.alice.com/qwen4", "alice.example/qwen4", "qwen4:box.alice.com",
			"https://llm.alice.com/v1/qwen4", "http://box/qwen4", "s3://alice/qwen4", "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-opus-5-6-v1:0"},
		privateLogin: {"alice:hunter@box/qwen4", "alice@box/qwen4", "alice@example.com", "https://alice:hunter@github.com/x/y", "https://hunter@huggingface.co/x/y", "alice:hunter@20260101", "qwen4@box", "a@main@box"},
		privateQuery: {"https://github.com/x/y?token=hunter", "qwen4#alice", "%2Fhome%2Falice%2Fqwen4", "$HOME/qwen4"},
	} {
		for _, name := range names {
			for field, m := range map[string]RunMeta{
				"model":               {Model: name},
				"producing_route":     {Model: "qwen4", ProducingRoute: name},
				"recipe.model":        {Model: "qwen4", Recipe: &RecipeInfo{Model: name}},
				"recipe.weights_repo": {Model: "qwen4", Recipe: &RecipeInfo{WeightsRepo: name}},
			} {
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
