package voicegate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactEndpointStripsSecretsIPsAndHostnames(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "unconfigured"},
		{"http://127.0.0.1:8405/v1/audio/speech", "http://loopback/v1/audio/speech"},
		{"ws://localhost:7700/v1/live?token=secret123", "ws://loopback/v1/live"},
		{"https://user:supersecret@private.internal.corp:8443/v1/audio/speech?api_key=xyz", "https://redacted-host/v1/audio/speech"},
		{"http://100.64.0.42:8103/v1/audio/transcriptions", "http://redacted-ip/v1/audio/transcriptions"},
		{"http://198.51.100.42:8000/v1/chat/completions", "http://redacted-ip/v1/chat/completions"},
		{"http://192.0.2.10:443/v1/live", "http://redacted-ip/v1/live"},
	}

	for _, tc := range cases {
		got := RedactEndpoint(tc.in)
		if got != tc.want {
			t.Fatalf("RedactEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
		for _, forbidden := range []string{"secret", "100.64", "198.51", "192.0.2", "private.internal", "api_key", "token="} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("redacted output %q leaked %q", got, forbidden)
			}
		}
	}
}

func TestComputeHistogram(t *testing.T) {
	samples := []float64{100, 200, 300, 400, 500, 600, 700, 800, 900, 1000}
	h := ComputeHistogram(samples)
	if h.Count != 10 || h.MinMs != 100 || h.P50Ms != 500 || h.P95Ms != 1000 || h.MaxMs != 1000 {
		t.Fatalf("unexpected histogram: %+v", h)
	}
}

func TestSignAndVerifyReceiptAndTamperDetection(t *testing.T) {
	r := &Receipt{
		GeneratedAtUTC:      "2026-12-14T20:00:00Z",
		AlexGitSHA:          "0dadb0c29d29f4dd79e5d1829072bc864eafbf4e",
		CorpusSHA256:        ExpectedCorpusSHA256,
		ModelID:             "Qwen/Qwen4-35B-A3B",
		TTSEndpointRedacted: RedactEndpoint("http://127.0.0.1:8000/v1/audio/speech"),
		WSEndpointRedacted:  RedactEndpoint("ws://127.0.0.1:7700/v1/live"),
		LiveExecution:       true,
		Suites: SuitesSummary{
			GV1: GV1SuiteResult{Executed: true, Passed: true},
			GV2: GV2SuiteResult{Executed: true, Passed: true, NearEndCells: map[string]BargeInCellResult{}},
			GV3: GV3SuiteResult{Executed: true, Passed: true},
			GV4: GV4SuiteResult{Executed: true, Passed: true},
		},
	}

	signed, err := SignReceipt(r)
	if err != nil {
		t.Fatalf("SignReceipt failed: %v", err)
	}
	if !r.OverallPass {
		t.Fatal("expected overall_pass=true when all 5 suites pass live")
	}
	if err := VerifyReceipt(signed); err != nil {
		t.Fatalf("VerifyReceipt failed on valid receipt: %v", err)
	}

	// Tamper with a single field -> VerifyReceipt MUST fail.
	tampered := strings.Replace(string(signed), `"Qwen/Qwen4-35B-A3B"`, `"tampered-model"`, 1)
	if err := VerifyReceipt([]byte(tampered)); err == nil {
		t.Fatal("expected VerifyReceipt to reject tampered receipt")
	}

	// WriteReceiptFile atomic write round-trip.
	outPath := filepath.Join(t.TempDir(), "nested", "receipt.json")
	if err := WriteReceiptFile(outPath, signed); err != nil {
		t.Fatalf("WriteReceiptFile failed: %v", err)
	}
	diskBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyReceipt(diskBytes); err != nil {
		t.Fatalf("VerifyReceipt failed on written file: %v", err)
	}
}

func TestSignReceiptFailsClosedIfAnySuiteNotPassedOrNotLive(t *testing.T) {
	r := &Receipt{
		GeneratedAtUTC:      "2026-12-14T20:00:00Z",
		AlexGitSHA:          "0dadb0c29d29f4dd79e5d1829072bc864eafbf4e",
		CorpusSHA256:        ExpectedCorpusSHA256,
		ModelID:             "Qwen/Qwen4-35B-A3B",
		TTSEndpointRedacted: "unconfigured",
		WSEndpointRedacted:  "ws://loopback/v1/live",
		LiveExecution:       false,
		Suites: SuitesSummary{
			GV1: GV1SuiteResult{Executed: true, Passed: true},
			GV2: GV2SuiteResult{Executed: true, Passed: true},
			GV3: GV3SuiteResult{Executed: true, Passed: true},
			GV4: GV4SuiteResult{Executed: true, Passed: true},
		},
	}
	if _, err := SignReceipt(r); err != nil {
		t.Fatal(err)
	}
	if r.OverallPass {
		t.Fatal("expected overall_pass=false when LiveExecution is false")
	}
}
