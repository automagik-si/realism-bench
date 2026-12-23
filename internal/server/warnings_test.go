package server

import (
	"slices"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func TestPublicBundleCleansWarnings(t *testing.T) {
	const kept = "live playback: play() failed, so the check may have compared a scene that never played: js exception: Error: no playback"
	stored := []string{kept, "live playback: play() failed: js exception: Error at /home/alice/main.js:3"}
	b := &runstore.RunBundle{Eval: &runstore.EvalReport{Passed: true, Warnings: slices.Clone(stored)}}
	if got, want := publicBundle(b).Eval.Warnings, []string{kept, "live playback: play() failed"}; !slices.Equal(got, want) {
		t.Errorf("public warnings %q, want %q", got, want)
	}
	if !slices.Equal(b.Eval.Warnings, stored) {
		t.Errorf("the stored warnings changed: %q", b.Eval.Warnings)
	}
}
