package eval

import (
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func TestEvalSeedIsUnpredictableThenStable(t *testing.T) {
	fresh := runstore.RunBundle{Meta: runstore.RunMeta{ID: "run-1"}}
	a, b := evalSeedFor(fresh), evalSeedFor(fresh)
	if a == 0 || b == 0 || a == b {
		t.Errorf("two first evaluations drew %d and %d, want different non-zero seeds", a, b)
	}
	if derived := DeriveEvalSeed("run-1"); a == derived || b == derived {
		t.Errorf("the seed can be computed from the run ID")
	}
	again := fresh
	again.Eval = &runstore.EvalReport{EvalSeed: 77}
	if got := evalSeedFor(again); got != 77 {
		t.Errorf("re-evaluation seed = %d, want the recorded 77", got)
	}
	old := fresh
	old.Eval = &runstore.EvalReport{}
	if got := evalSeedFor(old); got != DeriveEvalSeed("run-1") {
		t.Errorf("a report without a recorded seed = %d, want the original formula", got)
	}
}
