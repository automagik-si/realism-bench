package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// v2.3 scores a corrected copy of each run, built here when the run is read. Stored runs are
// never edited, and the v2.2 formulas then apply to the copy unchanged.

const energyNotMeasured = "not_measured"

// correction is one line of <store>/corrections.jsonl.
type correction struct {
	RunID  string              `json:"run_id"` // stored or public ID
	Date   string              `json:"date"`
	Source string              `json:"source"`
	Reason string              `json:"reason"`
	Usage  *runstore.UsageInfo `json:"usage,omitempty"`  // replaces the stored block
	Energy string              `json:"energy,omitempty"` // "not_measured" withdraws the reading
	// Failure is the category of a failed run.
	Failure string `json:"failure,omitempty"`
}

func (c correction) validate() error {
	if c.RunID == "" || c.Source == "" || c.Reason == "" {
		return errors.New("run_id, source and reason are required")
	}
	if _, err := time.Parse(time.DateOnly, c.Date); err != nil {
		return errors.New("date must look like 2026-01-31")
	}
	if c.Usage == nil && c.Energy == "" && c.Failure == "" {
		return errors.New("nothing to correct")
	}
	if c.Failure != "" && !runstore.ValidFailureCategory(c.Failure) {
		return fmt.Errorf("unknown failure category %q", c.Failure)
	}
	if c.Energy != "" && c.Energy != energyNotMeasured {
		return fmt.Errorf("energy can only be %q", energyNotMeasured)
	}
	if u := c.Usage; u != nil && (u.TotalTokens <= 0 || u.InputTokens < 0 || u.CachedInputTokens < 0 || u.OutputTokens < 0 || u.ReasoningTokens < 0 ||
		u.CostUSD < 0 || math.IsInf(u.CostUSD, 0) || math.IsNaN(u.CostUSD)) {
		return errors.New("usage needs total_tokens and no negative values")
	}
	return nil
}

// loadCorrections reads the store's correction records. An invalid line is an error, because a
// correction that is silently skipped looks like a correct score. The cause is logged, and the
// error is fit to publish.
func loadCorrections(r *http.Request, st *runstore.Store) ([]correction, error) {
	raw, err := os.ReadFile(filepath.Join(st.Root, "corrections.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		logStoreError(r, err)
		return nil, errors.New("could not read corrections.jsonl")
	}
	var out []correction
	lines := bufio.NewScanner(bytes.NewReader(raw))
	lines.Buffer(nil, len(raw)+1)
	for n := 1; lines.Scan(); n++ {
		if len(bytes.TrimSpace(lines.Bytes())) == 0 {
			continue
		}
		var c correction
		dec := json.NewDecoder(bytes.NewReader(lines.Bytes()))
		dec.DisallowUnknownFields()
		err := dec.Decode(&c)
		if err == nil && dec.Decode(&struct{}{}) != io.EOF {
			err = errors.New("one JSON object per line")
		}
		if err == nil {
			err = c.validate()
		}
		if err != nil {
			err = fmt.Errorf("corrections.jsonl line %d: %w", n, err)
			logStoreError(r, err)
			return nil, err
		}
		out = append(out, c)
	}
	return out, lines.Err()
}

// scoringNotes is what v2.3 reports beside the runs. It is empty for v2.2.
type scoringNotes struct {
	unmatched []string                 // runs of correction records that fit no run
	attempts  map[string]*AttemptTally // by v22ConfigKey
}

// scoredRuns lists the runs as version scores them. Its errors are fit to publish.
func (s *Server) scoredRuns(r *http.Request, version, taskFilter string) ([]runstore.RunBundle, scoringNotes, error) {
	var notes scoringNotes
	runs, err := s.opts.Store.List(taskFilter)
	var failures []runstore.RunBundle
	if err == nil && version == scoringVersionV23 {
		failures, err = s.failureRecords(taskFilter)
	}
	if err != nil {
		_, msg := publicLoadError(r, err)
		return nil, notes, errors.New(msg)
	}
	if version != scoringVersionV23 {
		return runs, notes, nil
	}
	corrections, err := loadCorrections(r, s.opts.Store)
	if err != nil {
		return nil, notes, err
	}
	runs = append(runs, failures...)
	known, passing := map[string]bool{}, map[string]bool{}
	for i := range runs {
		id, public := runs[i].Meta.ID, runstore.PublicRunID(runs[i].Meta)
		known[id], known[public] = true, true
		passing[id], passing[public] = hasPassed(runs[i]), hasPassed(runs[i])
		correctRun(&runs[i], corrections)
	}
	for _, c := range corrections {
		if (!known[c.RunID] || (c.Failure != "" && passing[c.RunID])) && !slices.Contains(notes.unmatched, c.RunID) {
			notes.unmatched = append(notes.unmatched, c.RunID)
		}
	}
	runs, notes.attempts = settleFailures(runs)
	return runs, notes, nil
}

// correctRun applies the correction records of a Suite 2.0 run, the later line winning, and then
// the sensor rule. It replaces the blocks it changes, so other holders keep the originals, and
// returns the records in effect.
func correctRun(b *runstore.RunBundle, corrections []correction) []correction {
	if effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
		return nil
	}
	var usage, energy, failure *correction
	for i := range corrections {
		c := &corrections[i]
		if c.RunID != b.Meta.ID && c.RunID != runstore.PublicRunID(b.Meta) {
			continue
		}
		if c.Usage != nil {
			usage = c
		}
		if c.Energy != "" {
			energy = c
		}
		if c.Failure != "" && !hasPassed(*b) {
			failure = c
		}
	}
	var applied []correction
	if usage != nil {
		u := *usage.Usage
		if stored := b.Meta.Usage; stored != nil {
			u.IsLocal = u.IsLocal || stored.IsLocal
			if u.ModelsServed == nil {
				u.ModelsServed = stored.ModelsServed
			}
		}
		b.Meta.Usage = &u
		applied = append(applied, *usage)
	}
	if energy != nil && energy != usage {
		applied = append(applied, *energy)
	}
	if failure != nil {
		f := runstore.FailureInfo{Reason: failure.Reason}
		if b.Meta.Failure != nil {
			f = *b.Meta.Failure
		}
		f.Category = failure.Failure
		b.Meta.Failure = &f
		if failure != usage && failure != energy {
			applied = append(applied, *failure)
		}
	}
	if e := b.Meta.Energy; e != nil && (energy != nil || !isInferenceSensor(e.Source, b.Meta.Recipe)) {
		rejectEnergy(&b.Meta)
	}
	return applied
}

// isInferenceSensor reports whether a stored reading can be the inference hardware: a meter the
// operator named, or an NVIDIA GPU when the recipe names the hardware. hwmon and rapl measure
// the client's own CPU package or integrated GPU.
func isInferenceSensor(source string, recipe *runstore.RecipeInfo) bool {
	switch strings.TrimSpace(source) {
	case "power-cmd", "manual":
		return true
	case "nvidia-smi":
		return recipe != nil && strings.TrimSpace(recipe.HardwareGPUs) != ""
	}
	return false
}

// rejectEnergy removes a reading and the cost that rests on it. A cost from another source stays.
func rejectEnergy(meta *runstore.RunMeta) {
	meta.Energy = nil
	if meta.Usage == nil {
		return
	}
	u := *meta.Usage
	switch strings.ToLower(strings.TrimSpace(u.CostSource)) {
	case "electricity":
		u.CostUSD, u.CostSource, u.CostCoverage = 0, "", ""
	case "hybrid":
		u.CostCoverage = "partial"
	}
	meta.Usage = &u
}

// scoredSuiteBatches preloads the suite records of runs without the totals of a rejected sensor.
func (s *Server) scoredSuiteBatches(version string, runs []runstore.RunBundle) map[string]*runstore.SuiteBatchRecord {
	cache := map[string]*runstore.SuiteBatchRecord{}
	if version != scoringVersionV23 {
		return cache
	}
	for i := range runs {
		sid := runSuiteIDV22(runs[i].Meta)
		if _, seen := cache[sid]; seen || sid == "" {
			continue
		}
		cache[sid] = nil
		if batch, err := s.opts.Store.LoadSuiteBatch(sid); err == nil {
			if !isInferenceSensor(batch.EnergySource, runs[i].Meta.Recipe) {
				batch.TotalEnergyWh = 0
			}
			cache[sid] = batch
		}
	}
	return cache
}

// energyStatus says what v2.3 made of a run's stored energy reading.
func energyStatus(stored, scored *runstore.EnergyInfo) string {
	switch {
	case stored == nil:
		return "none"
	case scored == nil:
		return energyNotMeasured
	}
	return "measured"
}
