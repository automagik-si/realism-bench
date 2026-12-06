package tasks

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestBuiltinTasksFallback(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	t.Setenv("REALISM_BENCH_TASKS_DIR", "")
	t.Setenv("LMARK_TASKS_DIR", "")

	list, err := List()
	if err != nil {
		t.Fatalf("List() failed outside repo: %v", err)
	}
	if len(list) < 5 {
		t.Fatalf("expected at least 5 built-in scenes, got %d", len(list))
	}
	dusk, err := Load("dusk-regatta")
	if err != nil {
		t.Fatalf("Load(dusk-regatta) failed: %v", err)
	}
	if dusk.Prompt == "" || dusk.Title == "" || dusk.SuiteVersion != "1.0" {
		t.Fatalf("dusk-regatta unexpected v1 task: %+v", dusk)
	}

	// Verify embedded v2.0 prompts load outside repo too
	listV2, err := ListForSuite("2.0")
	if err != nil {
		t.Fatalf("ListForSuite(2.0) failed outside repo: %v", err)
	}
	if len(listV2) != len(list) {
		t.Fatalf("v2 list length %d != v1 %d", len(listV2), len(list))
	}
	for _, sceneID := range []string{"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"} {
		t1, err := LoadForSuite(sceneID, "1.0")
		if err != nil {
			t.Fatalf("LoadForSuite(%s, 1.0): %v", sceneID, err)
		}
		t2, err := LoadForSuite(sceneID, "2.0")
		if err != nil {
			t.Fatalf("LoadForSuite(%s, 2.0): %v", sceneID, err)
		}
		if t1.SuiteVersion != "1.0" || t2.SuiteVersion != "2.0" {
			t.Fatalf("%s suite versions mismatch: v1=%q v2=%q", sceneID, t1.SuiteVersion, t2.SuiteVersion)
		}
		if t1.Prompt == t2.Prompt {
			t.Fatalf("%s v2 prompt should differ from v1 prompt", sceneID)
		}
		if !strings.Contains(t2.Prompt, "Parallel Swarm") || !strings.Contains(t2.Prompt, "src/scene/shared.js") {
			t.Fatalf("%s v2 prompt missing parallel swarm contract", sceneID)
		}
		if !bytes.Equal(t1.RailBytes, t2.RailBytes) {
			t.Fatalf("%s v1 and v2 rails must match identically", sceneID)
		}
	}
}

func TestNormalizeSuiteVersion(t *testing.T) {
	cases := map[string]string{
		"":     "1.0",
		"1":    "1.0",
		"1.0":  "1.0",
		"v1":   "1.0",
		"v1.0": "1.0",
		"2":    "2.0",
		"2.0":  "2.0",
		"v2":   "2.0",
		"V2.0": "2.0",
	}
	for in, want := range cases {
		got, err := NormalizeSuiteVersion(in)
		if err != nil || got != want {
			t.Fatalf("NormalizeSuiteVersion(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	for _, in := range []string{"3.0", "v", "V", " v "} {
		if _, err := NormalizeSuiteVersion(in); err == nil {
			t.Fatalf("expected error for unsupported suite %q", in)
		}
	}
}
