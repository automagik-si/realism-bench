package server

import (
	"slices"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// The keys that tell the rows of Suite 2.0 apart, in v2.2 and in v2.3.
var (
	V22ConfigKey = v22ConfigKey
	SetupKey     = setupKey
)

// CopyHashed copies a film to the private file that a sync uploads.
var CopyHashed = copyHashed

// OpenSeasonAt sets the opening of the current season for one test. The runs of these tests have reports of
// the first gate, so the season keeps it. See OpenSeasonWithGate.
func OpenSeasonAt(t *testing.T, at time.Time) {
	t.Helper()
	old := currentSeason
	currentSeason.OpensAt, currentSeason.Gate = &at, runstore.FirstGate
	t.Cleanup(func() { currentSeason = old })
}

// OpenSeasonWithGate opens the season for one test with the gate that it ships with.
func OpenSeasonWithGate(t *testing.T, at time.Time) {
	t.Helper()
	gate := currentSeason.Gate
	OpenSeasonAt(t, at)
	currentSeason.Gate = gate
}

// MixedModels is the rule for runs that another model served.
func MixedModels(meta runstore.RunMeta) bool { return mixedModels(meta) }

// RunFamilies are the vendors whose judges do not judge the run.
func RunFamilies(meta runstore.RunMeta) map[string]bool { return runFamilies(meta) }

// DropJudgeCorrections sets the judge corrections of the current season to 0 for one test, so that
// its expectations do not follow the shipped numbers.
func DropJudgeCorrections(t *testing.T) {
	t.Helper()
	old := currentSeason
	currentSeason.Panel.Seats = slices.Clone(old.Panel.Seats)
	for i := range currentSeason.Panel.Seats {
		currentSeason.Panel.Seats[i].Correction = 0
	}
	t.Cleanup(func() { currentSeason = old })
}

// SetSubmitMemory changes how much of a submission is held in memory for one test.
func SetSubmitMemory(t *testing.T, bytes int64) {
	t.Helper()
	old := submitMemory
	submitMemory = bytes
	t.Cleanup(func() { submitMemory = old })
}

// SetMaxRunBytes changes the limit for all files of a run for one test.
func SetMaxRunBytes(t *testing.T, bytes int64) {
	t.Helper()
	old := maxRunBytes
	maxRunBytes = bytes
	t.Cleanup(func() { maxRunBytes = old })
}

// KeepV22Default makes v2.2 the default again for one test, as it was before v2.3.
func KeepV22Default(t *testing.T) {
	t.Helper()
	old := defaultScoringVersion
	defaultScoringVersion = scoringVersionV22
	t.Cleanup(func() { defaultScoringVersion = old })
}

// RoundsAt sets the clock of the daily round for one test.
func RoundsAt(t *testing.T, at time.Time) {
	t.Helper()
	old := roundNow
	roundNow = func() time.Time { return at }
	t.Cleanup(func() { roundNow = old })
}

// BaseModelsOf maps model names, as runs give them, to their base models.
func BaseModelsOf(models []string) map[string]string {
	plain := make([]string, len(models))
	for i, m := range models {
		plain[i] = plainModelName(m)
	}
	bases, out := baseModels(plain), map[string]string{}
	for i, m := range models {
		out[m] = bases[plain[i]]
	}
	return out
}

// TasteWorth is what the pairs a-b and c-d would teach after the given answers ("A", "B" or "tie").
func TasteWorth(games [][3]string, a, b, c, d string) (float64, float64) {
	models := map[string]bool{a: true, b: true, c: true, d: true}
	t := newTaste(models)
	for _, g := range games {
		t.add(g[0], g[1], g[2])
	}
	t.fit()
	return t.worth(a, b), t.worth(c, d)
}

// LockRunFolder locks a run as a slow request would.
func LockRunFolder(s *Server, dir string) (unlock func()) {
	u := s.beginUpload(dir)
	u.run.mu.Lock()
	return func() {
		u.run.mu.Unlock()
		u.end()
	}
}
