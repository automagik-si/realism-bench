package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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

	line int
}

// CorrectionNote is what an answer says about a correction in effect.
type CorrectionNote struct {
	Date   string   `json:"date"`
	Source string   `json:"source"`
	Reason string   `json:"reason"`
	Fields []string `json:"fields"` // what it corrects
}

// fields names what the record corrects.
func (c correction) fields() []string {
	var out []string
	if c.Usage != nil {
		out = append(out, "usage")
	}
	if c.Energy != "" {
		out = append(out, "energy")
	}
	if c.Failure != "" {
		out = append(out, "failure")
	}
	return out
}

// Costs that a correction can state: the ones that the v2.2 cost rules know.
var (
	costSources   = []string{"harness", "pricing_table", "manual", "billed", "api", "hybrid", "electricity"}
	costCoverages = []string{"", "complete", "partial", "incomplete"}
)

func (c correction) validate() error {
	for _, text := range []string{c.RunID, c.Source, c.Reason} {
		if strings.TrimSpace(text) == "" {
			return errors.New("run_id, source and reason are required")
		}
	}
	if _, err := time.Parse(time.DateOnly, c.Date); err != nil {
		return errors.New("date must look like 2026-01-31")
	}
	if len(c.fields()) == 0 {
		return errors.New("nothing to correct")
	}
	if c.Failure != "" && !runstore.ValidFailureCategory(c.Failure) {
		return fmt.Errorf("unknown failure category %q", c.Failure)
	}
	if c.Energy != "" && c.Energy != energyNotMeasured {
		return fmt.Errorf("energy can only be %q", energyNotMeasured)
	}
	u := c.Usage
	switch {
	case u == nil:
	case u.TotalTokens <= 0 || u.InputTokens < 0 || u.CachedInputTokens < 0 || u.OutputTokens < 0 || u.ReasoningTokens < 0 || u.CostUSD < 0:
		return errors.New("usage needs total_tokens and no negative values")
	case (u.CostUSD > 0) != (u.CostSource != ""):
		return errors.New("a positive cost_usd and its cost_source need each other")
	case u.CostSource != "" && !slices.Contains(costSources, u.CostSource):
		return fmt.Errorf("unknown cost_source %q", u.CostSource)
	case !slices.Contains(costCoverages, u.CostCoverage):
		return fmt.Errorf("unknown cost_coverage %q", u.CostCoverage)
	case u.CostCoverage != "" && u.CostSource == "":
		return errors.New("cost_coverage needs a cost")
	}
	return u.CheckModelsServed()
}

var fieldName = regexp.MustCompile(`^[a-z0-9_]+$`)

// checkKeys refuses what encoding/json accepts silently: a repeated key, and a known one in other
// letters. It reads one object, after its opening brace, that has already been decoded. The keys of
// models_served are model names, not fields.
func checkKeys(dec *json.Decoder, fields bool) error {
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := tok.(string)
		if seen[key] || (fields && !fieldName.MatchString(key)) {
			return fmt.Errorf("repeated or unknown field %q", key)
		}
		seen[key] = true
		if tok, err = dec.Token(); err == nil && tok == json.Delim('{') {
			err = checkKeys(dec, key != "models_served")
		}
		if err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

func parseCorrection(line []byte) (correction, error) {
	var c correction
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, err
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		return c, errors.New("one JSON object per line")
	}
	keys := json.NewDecoder(bytes.NewReader(line))
	_, _ = keys.Token()
	if err := checkKeys(keys, true); err != nil {
		return c, err
	}
	return c, c.validate()
}

// corrections are the checked records of a store, resolved to its runs.
type corrections struct {
	byRun     map[string][]correction // by stored run ID, in file order
	unmatched []string                // targets that are no Suite 2.0 run, or no failed one
	records   int
	missing   bool // the store has no corrections file
}

// loadCorrections reads the store's correction records and finds their runs among all of its runs.
// An invalid line is an error, because a correction that is silently skipped looks like a correct
// score. The error is fit to publish; logCause gets the cause, which can name local paths.
func loadCorrections(logCause func(error), st *runstore.Store, runs []runstore.RunBundle) (corrections, error) {
	raw, err := os.ReadFile(filepath.Join(st.Root, "corrections.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return corrections{missing: true}, nil
	}
	if err != nil {
		logCause(err)
		return corrections{}, errors.New("could not read corrections.jsonl")
	}
	out, err := resolveCorrections(raw, runs)
	if err != nil {
		err = fmt.Errorf("corrections.jsonl %w", err)
		logCause(err)
	}
	return out, err
}

// LogStoreRecords logs in one line, without paths, how many correction and failure records the store
// has, or why v2.3 cannot use them. Without the corrections file v2.3 shows uncorrected scores.
func (s *Server) LogStoreRecords() {
	runs, err := s.opts.Store.List("")
	if err != nil {
		log.Print("scoring records: could not read the run store")
		return
	}
	failures, err := s.failureRecords("")
	failed := fmt.Sprintf("failure records: %d", len(failures))
	if err != nil {
		failed = "could not read the failure records"
	}
	cs, err := loadCorrections(func(error) {}, s.opts.Store, append(runs, failures...))
	corrected := fmt.Sprintf("correction records: %d (targets not found: %d)", cs.records, len(cs.unmatched))
	switch {
	case err != nil:
		corrected = logText(err.Error())
	case cs.missing:
		corrected = "corrections.jsonl is missing, so v2.3 corrects nothing"
	}
	log.Printf("scoring records: %s; %s", corrected, failed)
}

func resolveCorrections(raw []byte, runs []runstore.RunBundle) (corrections, error) {
	byID := map[string]*runstore.RunBundle{}
	for i := range runs {
		byID[runstore.PublicRunID(runs[i].Meta)] = &runs[i]
	}
	for i := range runs {
		byID[runs[i].Meta.ID] = &runs[i]
	}
	out := corrections{byRun: map[string][]correction{}}
	correctedOn := map[string]int{} // line by run and field
	n := 0
	for line := range bytes.Lines(raw) {
		n++
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		c, err := parseCorrection(line)
		if err != nil {
			return corrections{}, fmt.Errorf("line %d: %w", n, err)
		}
		c.line = n
		out.records++
		id, run := c.RunID, byID[c.RunID]
		if run != nil {
			id = run.Meta.ID
		}
		for _, field := range c.fields() {
			key := field + " " + id
			if first := correctedOn[key]; first > 0 {
				return corrections{}, fmt.Errorf("line %d: line %d already corrects the %s of this run", n, first, field)
			}
			correctedOn[key] = n
		}
		if run != nil && effectiveSuiteVersion(run.Meta.SuiteVersion) == tasks.SuiteVersionV2 {
			fits := c.Failure == "" || !hasPassed(*run)
			if !fits {
				c.Failure = "" // the rest of the record still applies
			}
			if len(c.fields()) > 0 {
				out.byRun[id] = append(out.byRun[id], c)
			}
			if fits {
				continue
			}
		}
		if run != nil {
			id = runstore.PublicRunID(run.Meta)
		}
		if !slices.Contains(out.unmatched, id) {
			out.unmatched = append(out.unmatched, id)
		}
	}
	return out, nil
}

// notes describes the records in effect on a run, in file order.
func (cs corrections) notes(meta runstore.RunMeta) []CorrectionNote {
	out := []CorrectionNote{}
	for _, c := range cs.byRun[meta.ID] {
		out = append(out, CorrectionNote{Date: c.Date, Source: c.Source, Reason: c.Reason, Fields: c.fields()})
	}
	return out
}

// withdrawn reports whether a record withdraws the run's energy reading.
func (cs corrections) withdrawn(meta runstore.RunMeta) bool {
	return slices.ContainsFunc(cs.byRun[meta.ID], func(c correction) bool { return c.Energy != "" })
}

// correct applies the records of a Suite 2.0 run and then the sensor rule. It replaces the blocks
// it changes, so other holders keep the originals.
func (cs corrections) correct(b *runstore.RunBundle) {
	if effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
		return
	}
	for _, c := range cs.byRun[b.Meta.ID] {
		if c.Usage != nil {
			u := *c.Usage
			if stored := b.Meta.Usage; stored != nil {
				u.IsLocal = u.IsLocal || stored.IsLocal
				if u.ModelsServed == nil {
					u.ModelsServed = stored.ModelsServed
				}
			}
			b.Meta.Usage = &u
		}
		if c.Failure != "" {
			f := runstore.FailureInfo{Reason: c.Reason}
			if b.Meta.Failure != nil {
				f = *b.Meta.Failure
			}
			f.Category = c.Failure
			b.Meta.Failure = &f
		}
	}
	if e := b.Meta.Energy; cs.withdrawn(b.Meta) || (e != nil && !isInferenceSensor(e.Source, b.Meta.Recipe)) {
		rejectEnergy(&b.Meta)
	}
}

// scoredStore is a store as one scoring version reads it.
type scoredStore struct {
	runs []runstore.RunBundle // of the requested task
	// v2.3 only:
	all         []runstore.RunBundle // every run, whatever the task, without failure records
	corrections corrections
	batches     map[string]*runstore.SuiteBatchRecord // suite records by suite ID
	attempts    map[sceneOfSetup]*AttemptTally        // of the requested task
}

// scoredRuns loads the store as version scores it. v2.3 always reads all of it, so that its
// answers do not depend on the filter. The errors are fit to publish.
func (s *Server) scoredRuns(r *http.Request, version, taskFilter string) (scoredStore, error) {
	list := func(from func(string) ([]runstore.RunBundle, error), task string) ([]runstore.RunBundle, error) {
		runs, err := from(task)
		if err != nil {
			_, msg := publicLoadError(r, err)
			err = errors.New(msg)
		}
		return runs, err
	}
	out := scoredStore{batches: map[string]*runstore.SuiteBatchRecord{}}
	var err error
	if version != scoringVersionV23 {
		out.runs, err = list(s.opts.Store.List, taskFilter)
		return out, err
	}
	if out.all, err = list(s.opts.Store.List, ""); err != nil {
		return out, err
	}
	failures, err := list(s.failureRecords, "")
	if err != nil {
		return out, err
	}
	every := slices.Concat(out.all, failures)
	if out.corrections, err = loadCorrections(func(err error) { logStoreError(r, err) }, s.opts.Store, every); err != nil {
		return out, err
	}
	// A failure record says nothing about the energy of a suite, so only runs count there.
	for _, b := range out.all {
		out.addToSuite(s.opts.Store, b.Meta)
	}
	for i := range every {
		out.corrections.correct(&every[i])
	}
	out.all, _ = s.settleAttempts(every[:len(out.all)])
	if taskFilter != "" {
		every = slices.DeleteFunc(every, func(b runstore.RunBundle) bool {
			return filepath.Base(filepath.Dir(b.Dir)) != taskFilter
		})
	}
	out.runs, out.attempts = s.settleAttempts(every)
	return out, nil
}

// addToSuite loads the record of a run's suite. Its energy total counts only if every run of the
// suite accepts the sensor and none of their readings is withdrawn.
func (sc *scoredStore) addToSuite(st *runstore.Store, meta runstore.RunMeta) {
	sid := runSuiteIDV22(meta)
	if sid == "" || effectiveSuiteVersion(meta.SuiteVersion) != tasks.SuiteVersionV2 {
		return
	}
	batch, seen := sc.batches[sid]
	if !seen {
		batch, _ = st.LoadSuiteBatch(sid) // nil when the suite has no record
		sc.batches[sid] = batch
	}
	if batch != nil && (sc.corrections.withdrawn(meta) || !isInferenceSensor(batch.EnergySource, meta.Recipe)) {
		batch.TotalEnergyWh = 0
	}
}

// isInferenceSensor reports whether a stored reading can be the inference hardware: a meter the
// operator named, or an NVIDIA GPU when the recipe names the hardware. hwmon and rapl measure
// the client's own CPU package or integrated GPU, and manual is a wattage that somebody typed in.
func isInferenceSensor(source string, recipe *runstore.RecipeInfo) bool {
	switch strings.TrimSpace(source) {
	case "power-cmd":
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

// energyStatus says what v2.3 made of a run's stored energy reading.
func (cs corrections) energyStatus(stored, scored runstore.RunMeta) string {
	switch {
	case stored.Energy == nil:
		return "none"
	case scored.Energy != nil:
		return "measured"
	case strings.TrimSpace(stored.Energy.Source) == "manual" && !cs.withdrawn(stored):
		return "estimated"
	}
	return energyNotMeasured
}
