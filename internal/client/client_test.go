package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func TestSubmitRefusesUnpublishableRunsLocallyWithoutHTTP(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("unexpected HTTP request %s %s for unpublishable run", r.Method, r.URL.Path)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer ts.Close()

	baseMeta := runstore.RunMeta{
		ID:      "r-rain-window/20261206-100000_omp_model",
		Task:    "r-rain-window",
		User:    "demo",
		Harness: "omp",
		Model:   "Qwen/Qwen4-35B-A3B",
	}

	cases := []struct {
		name    string
		bundle  runstore.RunBundle
		wantSub string
	}{
		{
			name:    "nil eval",
			bundle:  runstore.RunBundle{Meta: baseMeta, Eval: nil},
			wantSub: "eval.passed=true",
		},
		{
			name:    "failed eval",
			bundle:  runstore.RunBundle{Meta: baseMeta, Eval: &runstore.EvalReport{Passed: false, FailureReason: "blank frame"}},
			wantSub: "eval.passed=true",
		},
		{
			name:    "unmodified starter even with passed=true",
			bundle:  runstore.RunBundle{Meta: baseMeta, Eval: &runstore.EvalReport{Passed: true, StarterUnmodified: true}},
			wantSub: "unmodified starter",
		},
		{
			name: "model default",
			bundle: runstore.RunBundle{
				Meta: runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "default"},
				Eval: &runstore.EvalReport{Passed: true},
			},
			wantSub: "placeholder",
		},
		{
			name: "model local/default",
			bundle: runstore.RunBundle{
				Meta: runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "local/default", IsLocal: true},
				Eval: &runstore.EvalReport{Passed: true},
			},
			wantSub: "placeholder",
		},
		{
			name: "model unknown",
			bundle: runstore.RunBundle{
				Meta: runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "unknown"},
				Eval: &runstore.EvalReport{Passed: true},
			},
			wantSub: "placeholder",
		},
		{
			name: "model none",
			bundle: runstore.RunBundle{
				Meta: runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "none"},
				Eval: &runstore.EvalReport{Passed: true},
			},
			wantSub: "placeholder",
		},
		{
			name: "model null",
			bundle: runstore.RunBundle{
				Meta: runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "null"},
				Eval: &runstore.EvalReport{Passed: true},
			},
			wantSub: "placeholder",
		},
		{
			name: "model n/a local",
			bundle: runstore.RunBundle{
				Meta: runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "n/a", IsLocal: true},
				Eval: &runstore.EvalReport{Passed: true},
			},
			wantSub: "placeholder",
		},
		{
			name: "model blank",
			bundle: runstore.RunBundle{
				Meta: runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "   "},
				Eval: &runstore.EvalReport{Passed: true},
			},
			wantSub: "placeholder",
		},
		{
			name: "recipe placeholder model",
			bundle: runstore.RunBundle{
				Meta: runstore.RunMeta{
					Task: "r-rain-window", User: "demo", Harness: "omp", Model: "local/alex-swarm", IsLocal: true,
					Recipe: &runstore.RecipeInfo{ID: "r1", Model: "default"},
				},
				Eval: &runstore.EvalReport{Passed: true},
			},
			wantSub: "placeholder",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Submit(ts.URL, "tok", tc.bundle)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("expected 0 HTTP requests for locally rejected submissions, got %d", n)
	}
}

func TestValidatePublishableAcceptsRealAndRecipeResolvedModels(t *testing.T) {
	valid := []runstore.RunBundle{
		{
			Meta: runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "claude", Model: "claude-opus-4-6"},
			Eval: &runstore.EvalReport{Passed: true},
		},
		{
			Meta: runstore.RunMeta{
				Task: "r-rain-window", User: "demo", Harness: "omp", Model: "default",
				Recipe: &runstore.RecipeInfo{ID: "qwen4/5090", Model: "Qwen/Qwen4-35B-A3B"},
			},
			Eval: &runstore.EvalReport{Passed: true},
		},
	}
	for i, b := range valid {
		if err := ValidatePublishable(b); err != nil {
			t.Fatalf("case %d: unexpected error: %v", i, err)
		}
	}
}

func TestSubmitEnforcesMediaAllowlistAndNoFollowInBothUploadModes(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		modeName := "monolithic"
		if chunked {
			modeName = "chunked"
		}
		t.Run(modeName, func(t *testing.T) {
			var uploadHits atomic.Int32
			var uploadedBodies []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
					_ = json.NewEncoder(w).Encode(map[string]any{"chunked_upload": chunked})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/submissions":
					uploadHits.Add(1)
					raw, _ := io.ReadAll(r.Body)
					uploadedBodies = append(uploadedBodies, string(raw))
					_ = json.NewEncoder(w).Encode(SubmitResult{OK: true, RunID: "run-123", URL: "/runs/run-123", ChunkedUpload: chunked})
				case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/submissions/run-123/file"):
					uploadHits.Add(1)
					raw, _ := io.ReadAll(r.Body)
					uploadedBodies = append(uploadedBodies, string(raw))
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			parentDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(parentDir, "outside.png"), []byte("OUTSIDE_SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			bundleDir := filepath.Join(parentDir, "run-bundle")
			if err := os.MkdirAll(filepath.Join(bundleDir, "screenshots"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, runstore.StarterExcludedFile), []byte(`{"version":1,"path_hashes":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "video.mp4"), []byte("VALID_VIDEO_BYTES"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "screenshots", "frame_01.png"), []byte("VALID_PNG_BYTES"), 0o644); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" {
				if err := os.Symlink("../"+runstore.StarterExcludedFile, filepath.Join(bundleDir, "screenshots", "evil.png")); err != nil {
					t.Fatal(err)
				}
			}

			baseMeta := runstore.RunMeta{
				ID:      "r-rain-window/20261206-100000_qwen_model",
				Task:    "r-rain-window",
				User:    "demo",
				Harness: "qwen",
				Model:   "Qwen/Qwen4-35B-A3B",
			}

			badCases := []struct {
				name string
				eval *runstore.EvalReport
			}{
				{
					name: "starter_excluded.json in Screenshots",
					eval: &runstore.EvalReport{Passed: true, Screenshots: []string{runstore.StarterExcludedFile}},
				},
				{
					name: "starter_excluded.json in VideoFile",
					eval: &runstore.EvalReport{Passed: true, VideoFile: runstore.StarterExcludedFile},
				},
				{
					name: "parent traversal ../outside.png",
					eval: &runstore.EvalReport{Passed: true, Screenshots: []string{"../outside.png"}},
				},
			}
			if runtime.GOOS != "windows" {
				badCases = append(badCases, struct {
					name string
					eval *runstore.EvalReport
				}{
					name: "symlink screenshots/evil.png -> ../starter_excluded.json",
					eval: &runstore.EvalReport{Passed: true, Screenshots: []string{"screenshots/evil.png"}},
				})
			}

			for _, tc := range badCases {
				t.Run("rejects "+tc.name, func(t *testing.T) {
					beforeHits := uploadHits.Load()
					_, err := Submit(ts.URL, "tok", runstore.RunBundle{
						Dir:  bundleDir,
						Meta: baseMeta,
						Eval: tc.eval,
					})
					if err == nil {
						t.Fatalf("Submit(%s) = nil error, want rejection", tc.name)
					}
					if uploadHits.Load() != beforeHits {
						t.Fatalf("Submit(%s) sent HTTP upload despite invalid media path", tc.name)
					}
				})
			}

			t.Run("accepts valid screenshots/frame_01.png and video.mp4", func(t *testing.T) {
				uploadedBodies = nil
				res, err := Submit(ts.URL, "tok", runstore.RunBundle{
					Dir:  bundleDir,
					Meta: baseMeta,
					Eval: &runstore.EvalReport{
						Passed:      true,
						VideoFile:   "video.mp4",
						Screenshots: []string{"screenshots/frame_01.png"},
					},
				})
				if err != nil {
					t.Fatalf("Submit(valid): %v", err)
				}
				if !res.OK || res.RunID != "run-123" {
					t.Fatalf("unexpected SubmitResult: %+v", res)
				}
				joined := strings.Join(uploadedBodies, "\n")
				if !strings.Contains(joined, "VALID_VIDEO_BYTES") || !strings.Contains(joined, "VALID_PNG_BYTES") {
					t.Fatalf("expected valid video and screenshot bytes in upload")
				}
			})
		})
	}
}

func TestPatchOrchestration(t *testing.T) {
	var gotMethod, gotPath, gotAuth string
	var gotBody runstore.OrchestrationInfo
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	orch := &runstore.OrchestrationInfo{
		SubagentsSpawned:     4,
		MaxParallelSubagents: 4,
		ParallelToolBatches:  8,
		ToolCallsTotal:       81,
		ModularFilesCreated:  4,
		Source:               "alex",
	}
	if err := PatchOrchestration(context.Background(), ts.URL, "secret-tok", "r-rain-window/run-1", orch); err != nil {
		t.Fatalf("PatchOrchestration failed: %v", err)
	}
	if gotMethod != http.MethodPatch || gotPath != "/api/v1/submissions/r-rain-window/run-1/orchestration" {
		t.Fatalf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer secret-tok" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if gotBody.SubagentsSpawned != 4 || gotBody.MaxParallelSubagents != 4 || gotBody.ParallelToolBatches != 8 || gotBody.ToolCallsTotal != 81 {
		t.Fatalf("unexpected payload: %+v", gotBody)
	}

	if err := PatchOrchestration(context.Background(), ts.URL, "wrong-tok", "r-rain-window/run-1", orch); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 on wrong token, got %v", err)
	}
	if err := PatchOrchestration(context.Background(), ts.URL, "secret-tok", "r-rain-window/run-1", nil); err == nil {
		t.Fatalf("expected error for nil orchestration")
	}
}

func TestPatchOrchestrationSanitizesWireAndRejectsUnrepresentableRole(t *testing.T) {
	var hits int
	var wireRaw string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		wireRaw = string(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	localOrch := &runstore.OrchestrationInfo{
		SuiteID:                 "/home/synth-user/private-suite",
		SubagentsSpawned:        4,
		MaxParallelSubagents:    4,
		ParallelToolBatches:     8,
		ToolCallsTotal:          81,
		ModularFilesCreated:     4,
		OrchestratorModel:       "gpu-box.home.arpa:8000/anthropic/claude-opus-4-6",
		OrchestratorModelSource: "parsed",
		WorkerModel:             "/home/synth-user/models/qwen4-35b",
		VerifierModel:           "10.0.0.5:8080/openai/gpt-5.1-codex",
		Source:                  "/home/synth-user/private-source",
	}
	if err := PatchOrchestration(context.Background(), ts.URL, "tok", "r-rain-window/run-1", localOrch); err != nil {
		t.Fatalf("PatchOrchestration failed: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected 1 HTTP request, got %d", hits)
	}
	for _, secret := range []string{"synth-user", "home.arpa", "gpu-box", "10.0.0.5", "8000", "8080", "private-suite", "private-source", "orchestrator_model_source"} {
		if strings.Contains(wireRaw, secret) {
			t.Fatalf("wire PATCH payload leaked %q: %s", secret, wireRaw)
		}
	}
	var got runstore.OrchestrationInfo
	if err := json.Unmarshal([]byte(wireRaw), &got); err != nil {
		t.Fatalf("decode wire JSON: %v", err)
	}
	if got.OrchestratorModel != "local/claude-opus-4-6" || got.WorkerModel != "local/qwen4-35b" || got.VerifierModel != "local/gpt-5.1-codex" {
		t.Fatalf("unexpected projected wire role models: %+v", got)
	}
	if got.Source != "" || got.SuiteID != "" {
		t.Fatalf("expected unsafe source/suite_id stripped on wire, got %+v", got)
	}
	if localOrch.WorkerModel != "/home/synth-user/models/qwen4-35b" ||
		localOrch.OrchestratorModel != "gpu-box.home.arpa:8000/anthropic/claude-opus-4-6" ||
		localOrch.OrchestratorModelSource != "parsed" ||
		localOrch.Source != "/home/synth-user/private-source" ||
		localOrch.SuiteID != "/home/synth-user/private-suite" {
		t.Fatalf("PatchOrchestration mutated caller struct: %+v", localOrch)
	}

	hits = 0
	for _, bad := range []*runstore.OrchestrationInfo{
		{SubagentsSpawned: 4, WorkerModel: "http://localhost:8000/v1/models", Source: "alex"},
		{SubagentsSpawned: 4, OrchestratorModel: `C:\Users\synth\secret.gguf`, Source: "alex"},
		{SubagentsSpawned: 4, VerifierModel: "/opt/private/verifier-bin", Source: "alex"},
	} {
		if err := PatchOrchestration(context.Background(), ts.URL, "tok", "r-rain-window/run-1", bad); err == nil {
			t.Fatalf("expected error for unrepresentable role in %+v", bad)
		}
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests on unrepresentable roles, got %d", hits)
	}
}

func TestSubmitCarriesSuiteJSONMeterIntoUploadedMeta(t *testing.T) {
	for _, tc := range []struct {
		name      string
		suiteJSON string
		wantWh    float64
	}{
		{
			name:      "total_energy_wh",
			suiteJSON: `{"suite_id":"suite-meter-1","suite_version":"2.0","total_energy_wh":100.0}`,
			wantWh:    100.0,
		},
		{
			name:      "rig_energy_wh",
			suiteJSON: `{"suite_id":"suite-meter-2","suite_version":"2.0","rig_energy_wh":85.5}`,
			wantWh:    85.5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			suiteID := "suite-meter-1"
			if tc.name == "rig_energy_wh" {
				suiteID = "suite-meter-2"
			}
			suiteDir := filepath.Join(st.SuitesDir(), suiteID)
			if err := os.MkdirAll(suiteDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(suiteDir, "suite.json"), []byte(tc.suiteJSON), 0o644); err != nil {
				t.Fatal(err)
			}

			runID, dir, err := st.NewRunDir("r-rain-window", "qwen", "org/model")
			if err != nil {
				t.Fatal(err)
			}
			meta := runstore.RunMeta{
				ID:               runID,
				Task:             "r-rain-window",
				SuiteVersion:     "2.0",
				User:             "demo",
				Harness:          "qwen",
				Model:            "org/model",
				IsLocal:          true,
				EndpointLocality: "local",
				Energy:           &runstore.EnergyInfo{EnergyWh: 1.0, Source: "nvidia-smi"},
				Orchestration:    &runstore.OrchestrationInfo{SuiteID: suiteID},
			}
			if err := st.SaveMeta(dir, meta); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveEval(dir, runstore.EvalReport{RunID: runID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true}); err != nil {
				t.Fatal(err)
			}
			bundle, err := st.Load(runID)
			if err != nil {
				t.Fatal(err)
			}

			var gotMeta runstore.RunMeta
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
					_ = json.NewEncoder(w).Encode(map[string]any{"chunked_upload": false})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/submissions":
					if err := r.ParseMultipartForm(8 << 20); err != nil {
						t.Errorf("parse multipart: %v", err)
						http.Error(w, "bad form", http.StatusBadRequest)
						return
					}
					if err := json.Unmarshal([]byte(r.FormValue("meta")), &gotMeta); err != nil {
						t.Errorf("decode uploaded meta: %v", err)
						http.Error(w, "bad meta", http.StatusBadRequest)
						return
					}
					_ = json.NewEncoder(w).Encode(SubmitResult{OK: true, RunID: "cloud-1", URL: "/runs/cloud-1"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			if _, err := Submit(ts.URL, "tok", bundle); err != nil {
				t.Fatalf("Submit failed: %v", err)
			}
			if gotMeta.Energy == nil || !gotMeta.Energy.SharedBatch || gotMeta.Energy.SuiteEnergyWh != tc.wantWh {
				t.Fatalf("uploaded meta.Energy = %+v, want SharedBatch=true SuiteEnergyWh=%.1f", gotMeta.Energy, tc.wantWh)
			}
			// Must not mutate caller's bundle.Meta.Energy in place.
			if bundle.Meta.Energy.SharedBatch || bundle.Meta.Energy.SuiteEnergyWh != 0 {
				t.Fatalf("Submit mutated caller bundle.Meta.Energy: %+v", bundle.Meta.Energy)
			}
		})
	}
}

func TestSubmitConflictingSuiteMeterRejectedAndNilEnergyCarriesMeter(t *testing.T) {
	setupBundle := func(t *testing.T, suiteWh float64, energy *runstore.EnergyInfo) runstore.RunBundle {
		t.Helper()
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const suiteID = "suite-r5-6a"
		suiteDir := filepath.Join(st.SuitesDir(), suiteID)
		if err := os.MkdirAll(suiteDir, 0o755); err != nil {
			t.Fatal(err)
		}
		suiteJSON := fmt.Sprintf(`{"suite_id":%q,"suite_version":"2.0","total_energy_wh":%.2f}`, suiteID, suiteWh)
		if err := os.WriteFile(filepath.Join(suiteDir, "suite.json"), []byte(suiteJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		runID, dir, err := st.NewRunDir("r-rain-window", "qwen", "org/model")
		if err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:               runID,
			Task:             "r-rain-window",
			SuiteVersion:     "2.0",
			User:             "demo",
			Harness:          "qwen",
			Model:            "org/model",
			IsLocal:          true,
			EndpointLocality: "local",
			Energy:           energy,
			Orchestration:    &runstore.OrchestrationInfo{SuiteID: suiteID},
		}
		if err := st.SaveMeta(dir, meta); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveEval(dir, runstore.EvalReport{RunID: runID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true}); err != nil {
			t.Fatal(err)
		}
		bundle, err := st.Load(runID)
		if err != nil {
			t.Fatal(err)
		}
		return bundle
	}

	var hits int
	var gotMeta runstore.RunMeta
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"chunked_upload": false})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/submissions":
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if err := json.Unmarshal([]byte(r.FormValue("meta")), &gotMeta); err != nil {
				http.Error(w, "bad meta", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(SubmitResult{OK: true, RunID: "cloud-1", URL: "/runs/cloud-1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	// 1. Conflicting 5 Wh meta against 100 Wh suite.json must be rejected BEFORE any HTTP call.
	t.Run("reject_downgraded_5wh_vs_100wh_manifest", func(t *testing.T) {
		hits = 0
		b := setupBundle(t, 100.0, &runstore.EnergyInfo{EnergyWh: 1.0, SuiteEnergyWh: 5.0, SharedBatch: true, Source: "nvidia-smi"})
		if _, err := Submit(ts.URL, "tok", b); err == nil {
			t.Fatalf("expected Submit to reject conflicting 5 Wh meta vs 100 Wh manifest")
		}
		if hits != 0 {
			t.Fatalf("expected zero HTTP requests on conflicting manifest, got %d", hits)
		}
	})

	// 2. Reverse conflict (100 Wh meta against 5 Wh suite.json) must also be rejected.
	t.Run("reject_reverse_100wh_vs_5wh_manifest", func(t *testing.T) {
		hits = 0
		b := setupBundle(t, 5.0, &runstore.EnergyInfo{EnergyWh: 20.0, SuiteEnergyWh: 100.0, SharedBatch: true, Source: "nvidia-smi"})
		if _, err := Submit(ts.URL, "tok", b); err == nil {
			t.Fatalf("expected Submit to reject conflicting 100 Wh meta vs 5 Wh manifest")
		}
		if hits != 0 {
			t.Fatalf("expected zero HTTP requests on reverse conflict, got %d", hits)
		}
	})

	// 3. nil Energy against 100 Wh suite.json must carry meter-only evidence without inventing EnergyWh.
	t.Run("nil_energy_carries_meter_only_evidence", func(t *testing.T) {
		hits = 0
		gotMeta = runstore.RunMeta{}
		b := setupBundle(t, 100.0, nil)
		if _, err := Submit(ts.URL, "tok", b); err != nil {
			t.Fatalf("Submit with nil Energy failed: %v", err)
		}
		if gotMeta.Energy == nil || !gotMeta.Energy.SharedBatch || gotMeta.Energy.SuiteEnergyWh != 100.0 || gotMeta.Energy.EnergyWh != 0 {
			t.Fatalf("uploaded meta.Energy = %+v, want SharedBatch=true SuiteEnergyWh=100 EnergyWh=0", gotMeta.Energy)
		}
		if b.Meta.Energy != nil {
			t.Fatalf("Submit mutated caller bundle.Meta.Energy: %+v", b.Meta.Energy)
		}
	})

	// 4. Matching 100 Wh meta against 100 Wh suite.json succeeds and enforces SharedBatch=true.
	t.Run("matching_suite_energy_succeeds", func(t *testing.T) {
		hits = 0
		gotMeta = runstore.RunMeta{}
		b := setupBundle(t, 100.0, &runstore.EnergyInfo{EnergyWh: 20.0, SuiteEnergyWh: 100.0, Source: "nvidia-smi"})
		if _, err := Submit(ts.URL, "tok", b); err != nil {
			t.Fatalf("Submit with matching suite_energy_wh failed: %v", err)
		}
		if gotMeta.Energy == nil || !gotMeta.Energy.SharedBatch || gotMeta.Energy.SuiteEnergyWh != 100.0 || gotMeta.Energy.EnergyWh != 20.0 {
			t.Fatalf("uploaded meta.Energy = %+v, want SharedBatch=true SuiteEnergyWh=100 EnergyWh=20", gotMeta.Energy)
		}
	})

	// 5. Mixed-total regression (5.00, 4.99, 4.98, 4.97, 4.96 Wh against 5.00 Wh suite.json):
	//    exact 5.00 Wh succeeds, while EVERY differing positive total (4.99..4.96 Wh) is rejected
	//    BEFORE any HTTP request (never silently raised to 5.00 Wh).
	t.Run("reject_mixed_positive_totals_against_5wh_manifest", func(t *testing.T) {
		for _, declaredWh := range []float64{5.00, 4.99, 4.98, 4.97, 4.96} {
			hits = 0
			gotMeta = runstore.RunMeta{}
			b := setupBundle(t, 5.00, &runstore.EnergyInfo{
				EnergyWh:      1.0,
				SuiteEnergyWh: declaredWh,
				SharedBatch:   true,
				Source:        "nvidia-smi",
			})
			_, err := Submit(ts.URL, "tok", b)
			if declaredWh == 5.00 {
				if err != nil {
					t.Fatalf("Submit(%.2f Wh vs 5.00 Wh manifest) unexpected error: %v", declaredWh, err)
				}
				if gotMeta.Energy == nil || !gotMeta.Energy.SharedBatch || gotMeta.Energy.SuiteEnergyWh != 5.00 {
					t.Fatalf("uploaded meta.Energy = %+v, want SharedBatch=true SuiteEnergyWh=5.00", gotMeta.Energy)
				}
				continue
			}
			if err == nil {
				t.Fatalf("Submit(%.2f Wh vs 5.00 Wh manifest) succeeded; want pre-HTTP rejection", declaredWh)
			}
			if hits != 0 {
				t.Fatalf("Submit(%.2f Wh vs 5.00 Wh manifest) made %d HTTP requests, want 0", declaredWh, hits)
			}
		}
	})
}

// The client refuses private names before it sends anything. The server could not see them all:
// cleaning shortens "/srv/alice-secret/qwen4" on a local run to "local/alice-secret/qwen4".
func TestPrivateNamesAreRefusedBeforeUpload(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer ts.Close()
	const bad = "/srv/alice-secret/qwen4"
	for field, m := range map[string]runstore.RunMeta{
		"model":               {Model: bad},
		"producing_route":     {Model: "qwen4", ModelAliases: []string{bad}},
		"recipe.model":        {Model: "qwen4", Recipe: &runstore.RecipeInfo{ID: "x", Model: bad}},
		"recipe.weights_repo": {Model: "qwen4", Recipe: &runstore.RecipeInfo{ID: "x", WeightsRepo: bad}},
	} {
		m.Task, m.User, m.Harness, m.IsLocal = "r-rain-window", "demo", "omp", true
		_, err := Submit(ts.URL, "tok", runstore.RunBundle{Meta: m, Eval: &runstore.EvalReport{Passed: true}})
		errs := []error{err}
		if m.Recipe != nil {
			errs = append(errs, AttachRecipe(ts.URL, "tok", "r-rain-window/x", m.Recipe))
		}
		for _, err := range errs {
			if err == nil || !strings.Contains(err.Error(), field+" holds") || strings.Contains(err.Error(), "secret") {
				t.Errorf("%s: %v", field, err)
			}
		}
	}
	// Cleaning leaves "tree/sha256:…" of this public link, which the server refuses.
	if _, err := Submit(ts.URL, "tok", runstore.RunBundle{Meta: runstore.RunMeta{Model: "https://huggingface.co/x/y/tree/sha256:4e5f06d72b5a"}, Eval: &runstore.EvalReport{Passed: true}}); err == nil || !strings.Contains(err.Error(), "model holds") {
		t.Errorf("a link that cleaning breaks: %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}
