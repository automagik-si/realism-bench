package server

import (
	"testing"
	"time"
)

// OpenSeasonAt sets the opening of the current season for one test.
func OpenSeasonAt(t *testing.T, at time.Time) {
	t.Helper()
	old := currentSeason
	currentSeason.OpensAt = &at
	t.Cleanup(func() { currentSeason = old })
}

// MixedModels is the rule for runs that more than one model served.
var MixedModels = mixedModels

// SetSubmitMemory changes how much of a submission is held in memory for one test.
func SetSubmitMemory(t *testing.T, bytes int64) {
	t.Helper()
	old := submitMemory
	submitMemory = bytes
	t.Cleanup(func() { submitMemory = old })
}
