package client

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"automagik.si/lmark/internal/runstore"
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
