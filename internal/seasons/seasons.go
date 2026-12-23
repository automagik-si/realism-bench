// Package seasons holds the record of the current season, which the evaluator and the server share: when it
// opens and which version of the checks its runs must pass.
package seasons

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// Season is the part of the record that does not concern the judges.
type Season struct {
	ID string `json:"id"`
	// OpensAt is the one switch of the season. From then on failed first attempts pin their scene, and new
	// runs are judged by Gate. Nil: never yet.
	OpensAt *time.Time `json:"opens_at"`
	// Gate is the version of the checks for the runs of this season, see runstore.EvalReport.
	Gate int `json:"gate"`
}

// Record is the season record as shipped.
//
//go:embed season.json
var Record []byte

// Current is the shipped season.
var Current = func() Season {
	var s Season
	if err := json.Unmarshal(Record, &s); err != nil {
		panic(fmt.Errorf("season record: %w", err))
	}
	if err := s.Check(); err != nil {
		panic(err)
	}
	return s
}()

// Check refuses a record that this version cannot apply. The first gate is from before the seasons, so a
// season never has it.
func (s Season) Check() error {
	switch {
	case s.ID == "":
		return errors.New("season record needs an id")
	case s.Gate <= runstore.FirstGate || s.Gate > runstore.LatestGate:
		return fmt.Errorf("season record: gate %d is not a gate for a season, this version knows up to %d", s.Gate, runstore.LatestGate)
	case s.OpensAt != nil && s.OpensAt.IsZero():
		return errors.New("season record: opens_at is not a real time")
	}
	return nil
}

// GateOf returns the version of the checks that judges a run, whenever it is evaluated: that of the season
// for a run of Suite 2.0 that started in it, and the first one for every other run.
func (s Season) GateOf(suite string, startedAt time.Time) int {
	if suite != tasks.SuiteVersionV2 || s.OpensAt == nil || startedAt.Before(*s.OpensAt) {
		return runstore.FirstGate
	}
	return s.Gate
}
