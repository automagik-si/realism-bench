package voicegate

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactEndpointStripsSecretsIPsHostnamesAndCustomPaths(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "unconfigured"},
		{"http://127.0.0.1:8405/v1/audio/speech", "http://loopback/v1/audio/speech"},
		{"ws://localhost:7700/v1/live?token=secret123", "ws://loopback/v1/live"},
		{"https://user:supersecret@private.internal.corp:8443/v1/audio/speech?api_key=xyz", "https://redacted-host/v1/audio/speech"},
		{"https://private.corp/tenants/acme-secret-key/custom", "https://redacted-host/redacted-path"},
		{"http://100.64.0.42:8103/v1/audio/transcriptions", "http://redacted-ip/v1/audio/transcriptions"},
		{"http://198.51.100.42:8000/v1/chat/completions", "http://redacted-ip/v1/chat/completions"},
		{"http://192.0.2.10:443/v1/live", "http://redacted-ip/v1/live"},
	}

	for _, tc := range cases {
		got := RedactEndpoint(tc.in)
		if got != tc.want {
			t.Fatalf("RedactEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
		for _, forbidden := range []string{"secret", "acme-secret-key", "100.64", "198.51", "192.0.2", "private.internal", "api_key", "token="} {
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

func validTestReceipt() *Receipt {
	cells := make(map[string]BargeInCellResult, len(requiredGV2CellSpecs))
	for _, spec := range requiredGV2CellSpecs {
		cells[spec.key] = BargeInCellResult{
			Locale: spec.locale, SNRdB: spec.snrDB,
			PassedUnder300: 20, Measured: 20, Total: 20, Ratio: "20/20",
			P50StopMs: 25, P95StopMs: 60, MaxStopMs: 80, Passed: true,
		}
	}
	return &Receipt{
		GeneratedAtUTC: "2026-12-14T20:00:00Z", AlexGitSHA: "a6779ac3b768b14baf296b809be38450b821c06e",
		CorpusSHA256: ExpectedCorpusSHA256, ModelID: "Qwen/Qwen4-35B-A3B", LiveExecution: true,
		TTSEndpointRedacted: RedactEndpoint("http://127.0.0.1:8000/v1/audio/speech"),
		STTEndpointRedacted: RedactEndpoint("http://127.0.0.1:8001/v1/audio/transcriptions"),
		WSEndpointRedacted:  RedactEndpoint("ws://127.0.0.1:7700/v1/live"),
		Suites: SuitesSummary{
			GV1: GV1SuiteResult{Executed: true, Passed: true, CorpusSHA256Verified: true, OfflineGuardPassed: true, OfflineNegativesRatio: "40/40", OfflinePositivesRatio: "40/40", LivePromptsTarget: 64, LivePromptsExecuted: 64, TTSDispatchesInspected: 64},
			GV2: GV2SuiteResult{Executed: true, Passed: true, EchoOnlyTotal: 20, EchoOnlyRatio: "0/20", PositiveMicSpeechVerified: true, NearEndCells: cells, DelegatedBrainSurvivedOnBargeIn: true, DelegatedBrainCancelledOnStopWork: true},
			GV3: GV3SuiteResult{Executed: true, Passed: true, SmallTalkTurns: 6, SmallTalkWarmP95TTFAMs: 210, DeepToolTurns: 2, DeepToolBrainAdmittedCount: 2, DeepToolAckMaxTTFAMs: 240, DeepToolSummariesExactOne: 2, SupersessionVerified: true, DuplicateUtteranceRejected: true},
			GV4: GV4SuiteResult{Executed: true, Passed: true, NegotiatedSampleRateHz: SampleRateHz, TotalAudioFramesVerified: 300, TTSDispatchCount: 271, TTSCompleteCount: 271, MuteUnmuteCycles: 6, PostMuteMicRecoveryVerified: true, WordBoundaryVADVerified: true, MidListPrematureInterruptions: 0, MultiPauseEnumerationVerified: true},
		},
		LatencyMs: LatencySummary{
			MouthTTFAMs:     LatencyHistogram{Count: 72, MinMs: 180, P50Ms: 210, P95Ms: 240, MaxMs: 260},
			BargeInStopMs:   LatencyHistogram{Count: 120, MinMs: 10, P50Ms: 25, P95Ms: 60, MaxMs: 80},
			BrainAdmittedMs: LatencyHistogram{Count: 2, MinMs: 80, P50Ms: 90, P95Ms: 95, MaxMs: 95},
		},
	}
}

func TestSignAndVerifyReceiptTamperUnknownFieldsAndHMAC(t *testing.T) {
	key := []byte("super-secret-ci-hmac-key-2026")
	r := validTestReceipt()

	signed, err := SignReceiptWithKey(r, key)
	if err != nil {
		t.Fatalf("SignReceiptWithKey failed: %v", err)
	}
	if !r.OverallPass || !r.Suites.GV5.Passed || !r.Suites.GV5.KeyedHMACVerified {
		t.Fatalf("expected overall_pass & GV5 & HMAC pass, got pass=%v gv5=%+v", r.OverallPass, r.Suites.GV5)
	}
	if err := VerifyReceiptWithKey(signed, key); err != nil {
		t.Fatalf("VerifyReceiptWithKey failed on valid receipt: %v", err)
	}
	if err := VerifyReceiptWithKey(signed, []byte("wrong-key")); err == nil {
		t.Fatal("expected VerifyReceiptWithKey to reject wrong HMAC key")
	}

	// Tamper with a known field -> VerifyReceipt MUST fail.
	tampered := strings.Replace(string(signed), `"Qwen/Qwen4-35B-A3B"`, `"tampered-model"`, 1)
	if err := VerifyReceipt([]byte(tampered)); err == nil {
		t.Fatal("expected VerifyReceipt to reject tampered receipt")
	}

	// Add an unknown/extra JSON field -> VerifyReceipt MUST fail (DisallowUnknownFields).
	withExtra := strings.Replace(string(signed), `"overall_pass": true,`, `"overall_pass": true, "injected_field": "evil",`, 1)
	if err := VerifyReceiptWithKey([]byte(withExtra), key); err == nil {
		t.Fatal("expected VerifyReceiptWithKey to reject unknown/extra JSON field")
	}

	// Duplicate JSON key (Astra R2 repro) -> VerifyReceiptWithKey MUST fail!
	dupKey := bytes.Replace(signed, []byte("{"), []byte(`{"overall_pass":false,`), 1)
	if err := VerifyReceiptWithKey(dupKey, key); err == nil {
		t.Fatal("expected VerifyReceiptWithKey to reject duplicate overall_pass JSON key")
	}

	// Unkeyed VerifyReceipt MUST refuse to certify an overall_pass=true receipt without HMAC key.
	if err := VerifyReceipt(signed); err == nil {
		t.Fatal("expected unkeyed VerifyReceipt to reject overall_pass=true without HMAC key")
	}

	// Unkeyed SignReceipt emits receipt_authenticated=false and overall_pass=false.
	unkeyed := validTestReceipt()
	unkeyedBytes, err := SignReceipt(unkeyed)
	if err != nil {
		t.Fatalf("unkeyed SignReceipt failed: %v", err)
	}
	if unkeyed.OverallPass || unkeyed.ReceiptAuthenticated || unkeyed.Suites.GV5.Passed {
		t.Fatalf("unkeyed receipt must not pass overall: overall=%v auth=%v gv5=%+v", unkeyed.OverallPass, unkeyed.ReceiptAuthenticated, unkeyed.Suites.GV5)
	}
	if err := VerifyReceipt(unkeyedBytes); err != nil {
		t.Fatalf("unkeyed honest failing receipt must still verify: %v", err)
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
	if err := VerifyReceiptWithKey(diskBytes, key); err != nil {
		t.Fatalf("VerifyReceiptWithKey failed on written file: %v", err)
	}
}

func TestSignReceiptProvenancePreservesGV5FailureAndRedactsLeaks(t *testing.T) {
	t.Run("rejects_short_sha_trivial_model_and_unconfigured_endpoints", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*Receipt)
		}{
			{"short_sha", func(r *Receipt) { r.AlexGitSHA = "0dadb0c2" }},
			{"x_sha", func(r *Receipt) { r.AlexGitSHA = "x" }},
			{"zero_sha", func(r *Receipt) { r.AlexGitSHA = strings.Repeat("0", 40) }},
			{"trivial_model", func(r *Receipt) { r.ModelID = "x" }},
			{"unconfigured_tts", func(r *Receipt) { r.TTSEndpointRedacted = "unconfigured" }},
			{"unconfigured_stt", func(r *Receipt) { r.STTEndpointRedacted = "unconfigured" }},
			{"unpinned_corpus", func(r *Receipt) { r.CorpusSHA256 = strings.Repeat("a", 64) }},
			{"not_live", func(r *Receipt) { r.LiveExecution = false }},
			{"incomplete_suite_live_false", func(r *Receipt) { r.Suites.GV3.Executed = false }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := validTestReceipt()
				tc.mutate(r)
				if _, err := SignReceipt(r); err != nil {
					t.Fatalf("SignReceipt error: %v", err)
				}
				if r.OverallPass || r.Suites.GV5.Passed {
					t.Fatalf("%s: expected overall_pass=false and GV5.Passed=false, got overall=%v gv5=%+v", tc.name, r.OverallPass, r.Suites.GV5)
				}
			})
		}
	})

	t.Run("never_overwrites_preexisting_gv5_failure", func(t *testing.T) {
		r := validTestReceipt()
		r.Suites.GV5.Executed = true
		r.Suites.GV5.Passed = false
		r.Suites.GV5.Failures = []string{"custom_integrity_failure"}
		if _, err := SignReceipt(r); err != nil {
			t.Fatal(err)
		}
		if r.Suites.GV5.Passed || r.OverallPass {
			t.Fatalf("SignReceipt overwrote pre-existing G-V5 failure: gv5=%+v overall=%v", r.Suites.GV5, r.OverallPass)
		}
	})

	t.Run("redacts_raw_dial_addresses_secrets_and_spoken_pii", func(t *testing.T) {
		r := validTestReceipt()
		r.Blocker = `dial tcp 10.20.30.40:7700: connect: connection refused for https://corp.internal/secret/path?token=abc123 user@example.com "Meu CPF é 123.456.789-00"`
		r.Suites.GV1.Failures = []string{`case-1: Bearer supersecret99 in "Oi vc meu telefone"`}
		signed, err := SignReceipt(r)
		if err != nil {
			t.Fatal(err)
		}
		text := string(signed)
		for _, leak := range []string{"10.20.30.40", "7700", "corp.internal", "/secret/path", "abc123", "user@example.com", "123.456.789-00", "supersecret99", "meu telefone"} {
			if strings.Contains(text, leak) {
				t.Fatalf("signed receipt leaked sensitive substring %q in:\n%s", leak, text)
			}
		}
	})

	t.Run("rejects_email_in_model_id_and_zero_evidence_passing_receipt", func(t *testing.T) {
		key := []byte("review-example-key")
		r := validTestReceipt()
		r.ModelID = "person@example.invalid"
		signed, err := SignReceiptWithKey(r, key)
		if err != nil {
			t.Fatal(err)
		}
		if r.OverallPass || r.Suites.GV5.Passed {
			t.Fatalf("email in model_id must fail G-V5/overall_pass: %+v", r.Suites.GV5)
		}
		if bytes.Contains(signed, []byte("person@example.invalid")) {
			t.Fatalf("email in model_id survived serialization:\n%s", string(signed))
		}

		// Zero-evidence receipt claiming passed=true on all suites MUST be rejected!
		zeroEv := validTestReceipt()
		zeroEv.Suites = SuitesSummary{
			GV1: GV1SuiteResult{Executed: true, Passed: true},
			GV2: GV2SuiteResult{Executed: true, Passed: true, NearEndCells: map[string]BargeInCellResult{}},
			GV3: GV3SuiteResult{Executed: true, Passed: true},
			GV4: GV4SuiteResult{Executed: true, Passed: true},
		}
		if _, err := SignReceiptWithKey(zeroEv, key); err != nil {
			t.Fatal(err)
		}
		if zeroEv.OverallPass || zeroEv.Suites.GV1.Passed || zeroEv.Suites.GV2.Passed || zeroEv.Suites.GV3.Passed || zeroEv.Suites.GV4.Passed {
			t.Fatalf("zero-evidence receipt must fail all suite flags & overall_pass: %+v", zeroEv.Suites)
		}

		// Astra R3 #8: contradictory ratios, counts, cell latency, and empty histograms MUST fail both Sign & Verify!
		contradictions := []struct {
			name   string
			mutate func(*Receipt)
		}{
			{"gv1_bad_neg_ratio", func(r *Receipt) { r.Suites.GV1.OfflineNegativesRatio = "0/40" }},
			{"gv2_cell_misses_and_p95_800", func(r *Receipt) {
				for k, c := range r.Suites.GV2.NearEndCells {
					c.P95StopMs, c.MaxStopMs, c.LatencyMisses, c.Ratio = 800, 1000, 20, "0/20"
					r.Suites.GV2.NearEndCells[k] = c
				}
			}},
			{"gv2_empty_hist", func(r *Receipt) { r.LatencyMs.BargeInStopMs = LatencyHistogram{} }},
			{"gv3_empty_brain_hist", func(r *Receipt) { r.LatencyMs.BrainAdmittedMs = LatencyHistogram{} }},
			{"gv4_one_frame", func(r *Receipt) { r.Suites.GV4.TotalAudioFramesVerified = 1 }},
			// Astra R4 #8 independent mutations:
			{"r4_gv2_wrong_cell_identity", func(r *Receipt) {
				c := r.Suites.GV2.NearEndCells["pt-BR/-3dB"]
				c.SNRdB = 6
				r.Suites.GV2.NearEndCells["pt-BR/-3dB"] = c
			}},
			{"r4_gv2_20_of_20_with_max_900", func(r *Receipt) {
				c := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
				c.MaxStopMs = 900
				r.Suites.GV2.NearEndCells["pt-BR/0dB"] = c
				r.LatencyMs.BargeInStopMs.MaxMs = 900
			}},
			{"r4_gv2_global_max_exceeds_every_cell", func(r *Receipt) {
				r.LatencyMs.BargeInStopMs.MaxMs = 250
			}},
			{"r4_gv3_all_ttfa_samples_2000ms", func(r *Receipt) {
				r.LatencyMs.MouthTTFAMs = LatencyHistogram{Count: 72, MinMs: 2000, P50Ms: 2000, P95Ms: 2000, MaxMs: 2000}
			}},
			{"r4_gv4_one_dispatch_despite_65_inspected", func(r *Receipt) {
				r.Suites.GV1.TTSDispatchesInspected = 65
				r.Suites.GV4.TTSDispatchCount = 1
				r.Suites.GV4.TTSCompleteCount = 1
			}},
			{"r4_gv4_mid_list_premature_interruption", func(r *Receipt) {
				r.Suites.GV4.MidListPrematureInterruptions = 1
			}},
			{"r4_gv4_multi_pause_unverified", func(r *Receipt) {
				r.Suites.GV4.MultiPauseEnumerationVerified = false
			}},
			// Astra R5 #8 & G-V4 receipt regressions:
			{"r5_gv4_96_dispatches_claiming_120_near_end", func(r *Receipt) {
				r.Suites.GV4.TTSDispatchCount = 96
				r.Suites.GV4.TTSCompleteCount = 96
			}},
			// Astra R6 #4: 221 and 260 dispatches (< 261 floor counting all 60 echo cues) MUST fail!
			{"r6_gv4_221_dispatches_below_261_floor", func(r *Receipt) {
				r.Suites.GV4.TTSDispatchCount = 221
				r.Suites.GV4.TTSCompleteCount = 221
			}},
			{"r6_gv4_260_dispatches_below_261_floor", func(r *Receipt) {
				r.Suites.GV4.TTSDispatchCount = 260
				r.Suites.GV4.TTSCompleteCount = 260
			}},
			{"r5_gv3_10000_ttfa_samples_for_271_dispatches", func(r *Receipt) {
				r.Suites.GV4.TTSDispatchCount = 271
				r.Suites.GV4.TTSCompleteCount = 271
				r.LatencyMs.MouthTTFAMs.Count = 10000
			}},
			{"r5_gv2_global_p95_below_every_cell_p95", func(r *Receipt) {
				r.LatencyMs.BargeInStopMs.MinMs = 0.2
				r.LatencyMs.BargeInStopMs.P50Ms = 25
				r.LatencyMs.BargeInStopMs.P95Ms = 0.44
				for k, c := range r.Suites.GV2.NearEndCells {
					c.P50StopMs, c.P95StopMs, c.MaxStopMs = 25, 60, 80
					r.Suites.GV2.NearEndCells[k] = c
				}
			}},
			{"r5_gv2_global_p95_below_1ms_min_cell_p95", func(r *Receipt) {
				for k, c := range r.Suites.GV2.NearEndCells {
					c.P50StopMs, c.P95StopMs, c.MaxStopMs = 0.5, 1.0, 2.0
					r.Suites.GV2.NearEndCells[k] = c
				}
				r.LatencyMs.BargeInStopMs = LatencyHistogram{Count: 120, MinMs: 0.2, P50Ms: 0.44, P95Ms: 0.44, MaxMs: 2.0}
			}},
			// Round 8 G-V2 19/20 permitted miss accounting contradictions:
			{"r8_gv2_19_of_20_undetected_mismatched_hist_count_120", func(r *Receipt) {
				c := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
				c.PassedUnder300, c.Measured, c.LatencyMisses, c.Ratio = 19, 19, 1, "19/20"
				r.Suites.GV2.NearEndCells["pt-BR/0dB"] = c
				// Leaves BargeInStopMs.Count == 120 instead of sum(measured) == 119.
			}},
			{"r8_gv2_19_of_20_undetected_max_350_contradicts_zero_measured_misses", func(r *Receipt) {
				c := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
				c.PassedUnder300, c.Measured, c.LatencyMisses, c.Ratio, c.MaxStopMs = 19, 19, 1, "19/20", 350
				r.Suites.GV2.NearEndCells["pt-BR/0dB"] = c
				r.LatencyMs.BargeInStopMs.Count = 119
				r.LatencyMs.BargeInStopMs.MaxMs = 350
			}},
			{"r8_gv2_19_of_20_measured_miss_max_80_contradicts_slow_miss", func(r *Receipt) {
				c := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
				c.PassedUnder300, c.Measured, c.LatencyMisses, c.Ratio, c.MaxStopMs = 19, 20, 1, "19/20", 80
				r.Suites.GV2.NearEndCells["pt-BR/0dB"] = c
			}},
			{"r8_gv2_18_of_20_undetected_fails", func(r *Receipt) {
				c := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
				c.PassedUnder300, c.Measured, c.LatencyMisses, c.Ratio = 18, 18, 2, "18/20"
				r.Suites.GV2.NearEndCells["pt-BR/0dB"] = c
				r.LatencyMs.BargeInStopMs.Count = 118
			}},
			{"r8_gv2_19_of_20_with_1_integrity_failure_fails", func(r *Receipt) {
				c := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
				c.PassedUnder300, c.Measured, c.LatencyMisses, c.IntegrityFailures, c.Ratio = 19, 19, 0, 1, "19/20"
				r.Suites.GV2.NearEndCells["pt-BR/0dB"] = c
				r.LatencyMs.BargeInStopMs.Count = 119
			}},
		}
		for _, tc := range contradictions {
			r := validTestReceipt()
			tc.mutate(r)
			// Verify SignReceiptWithKey blocks overall_pass=true.
			if _, err := SignReceiptWithKey(r, key); err != nil {
				t.Fatal(err)
			}
			if r.OverallPass {
				t.Fatalf("%s: SignReceiptWithKey must reject contradictory receipt", tc.name)
			}
			// Also forge a signed receipt claiming overall_pass=true and confirm VerifyReceiptWithKey rejects it!
			f := validTestReceipt()
			tc.mutate(f)
			f.Schema, f.ReceiptAuthenticated, f.OverallPass = ReceiptSchemaVersion, true, true
			f.Suites.GV5 = GV5SuiteResult{Passed: true, Executed: true, CanonicalSigned: true, SignatureVerified: true, KeyedHMACVerified: true}
			raw, _ := json.Marshal(f)
			sum := sha256.Sum256(raw)
			f.ReceiptSHA256 = hex.EncodeToString(sum[:])
			mac := hmac.New(sha256.New, key)
			_, _ = mac.Write(raw)
			f.ReceiptHMACSHA256 = hex.EncodeToString(mac.Sum(nil))
			forged, _ := json.Marshal(f)
			if err := VerifyReceiptWithKey(forged, key); err == nil {
				t.Fatalf("%s: VerifyReceiptWithKey must reject forged contradictory receipt", tc.name)
			}
		}

		// Astra R5 #8: Removing mid_list_premature_interruptions from signed JSON MUST fail VerifyReceiptWithKey!
		validR := validTestReceipt()
		signedValid, err := SignReceiptWithKey(validR, key)
		if err != nil {
			t.Fatal(err)
		}
		omitted := strings.Replace(string(signedValid), `"mid_list_premature_interruptions": 0,`, "", 1)
		if omitted == string(signedValid) {
			t.Fatal("failed to strip mid_list_premature_interruptions from signed JSON fixture")
		}
		if err := VerifyReceiptWithKey([]byte(omitted), key); err == nil {
			t.Fatal("VerifyReceiptWithKey MUST reject signed JSON omitting mid_list_premature_interruptions")
		}
		// Astra R6 #4: Replacing mid_list_premature_interruptions zero with JSON null MUST fail VerifyReceiptWithKey!
		nulled := strings.Replace(string(signedValid), `"mid_list_premature_interruptions": 0,`, `"mid_list_premature_interruptions": null,`, 1)
		if nulled == string(signedValid) {
			t.Fatal("failed to replace mid_list_premature_interruptions with null")
		}
		if err := VerifyReceiptWithKey([]byte(nulled), key); err == nil {
			t.Fatal("VerifyReceiptWithKey MUST reject null mid_list_premature_interruptions")
		}
		nulledBool := strings.Replace(string(signedValid), `"multi_pause_enumeration_verified": true`, `"multi_pause_enumeration_verified": null`, 1)
		if nulledBool == string(signedValid) {
			t.Fatal("failed to replace multi_pause_enumeration_verified with null")
		}
		if err := VerifyReceiptWithKey([]byte(nulledBool), key); err == nil {
			t.Fatal("VerifyReceiptWithKey MUST reject null multi_pause_enumeration_verified")
		}
	})
}

func TestGV2ReceiptReconciles19Of20PermittedDetectionAndLatencyMisses(t *testing.T) {
	key := []byte("r8-gv2-19-of-20-key")

	t.Run("19_of_20_clean_undetected_miss_passes_and_verifies", func(t *testing.T) {
		r := validTestReceipt()
		c := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
		c.PassedUnder300, c.Measured, c.LatencyMisses, c.IntegrityFailures, c.Ratio = 19, 19, 1, 0, "19/20"
		r.Suites.GV2.NearEndCells["pt-BR/0dB"] = c
		r.LatencyMs.BargeInStopMs.Count = 119

		signed, err := SignReceiptWithKey(r, key)
		if err != nil {
			t.Fatalf("SignReceiptWithKey failed: %v", err)
		}
		if !r.OverallPass || !r.Suites.GV2.Passed {
			t.Fatalf("expected 19/20 clean undetected miss to pass overall & G-V2, got overall=%v gv2=%+v gv5=%+v",
				r.OverallPass, r.Suites.GV2, r.Suites.GV5)
		}
		if err := VerifyReceiptWithKey(signed, key); err != nil {
			t.Fatalf("VerifyReceiptWithKey failed: %v", err)
		}
	})

	t.Run("19_of_20_measured_slow_miss_passes_and_verifies", func(t *testing.T) {
		r := validTestReceipt()
		c := r.Suites.GV2.NearEndCells["pt-BR/0dB"]
		c.PassedUnder300, c.Measured, c.LatencyMisses, c.IntegrityFailures, c.Ratio = 19, 20, 1, 0, "19/20"
		c.MaxStopMs = 340
		r.Suites.GV2.NearEndCells["pt-BR/0dB"] = c
		r.LatencyMs.BargeInStopMs.Count = 120
		r.LatencyMs.BargeInStopMs.MaxMs = 340

		signed, err := SignReceiptWithKey(r, key)
		if err != nil {
			t.Fatalf("SignReceiptWithKey failed: %v", err)
		}
		if !r.OverallPass || !r.Suites.GV2.Passed {
			t.Fatalf("expected 19/20 measured slow miss to pass overall & G-V2, got overall=%v gv2=%+v gv5=%+v",
				r.OverallPass, r.Suites.GV2, r.Suites.GV5)
		}
		if err := VerifyReceiptWithKey(signed, key); err != nil {
			t.Fatalf("VerifyReceiptWithKey failed: %v", err)
		}
	})
}
