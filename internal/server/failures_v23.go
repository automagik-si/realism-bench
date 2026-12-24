package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// Failure records: published failed attempts, and what v2.3 makes of any failed run.

// submitFailure stores a failed attempt from its metadata alone.
func (s *Server) submitFailure(w http.ResponseWriter, r *http.Request, meta runstore.RunMeta) {
	refuse := func(msg string) {
		writeErr(w, http.StatusUnprocessableEntity, "failure record rejected: "+msg)
	}
	if len(r.MultipartForm.File) > 0 || len(r.MultipartForm.Value) != 1 {
		refuse("it carries metadata only, without evaluation, judge report or media")
		return
	}
	f := *meta.Failure
	f.Reason = sanitizeFailureText(f.Reason)
	if effectiveSuiteVersion(meta.SuiteVersion) != tasks.SuiteVersionV2 || !runstore.ValidFailureCategory(f.Category) || f.Reason == "" || meta.StartedAt.IsZero() {
		refuse("it needs suite_version 2.0, a known category, a reason and started_at")
		return
	}
	meta.Failure = &f
	var err error
	if meta.ID, err = s.storeFailure(meta); err != nil {
		writeSaveErr(w, r, "failed to store submission", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "run_id": meta.ID, "url": "/runs/" + meta.ID})
}

// storeFailure returns the public ID of the attempt's record. An attempt that is sent again keeps the
// record it has: the same scene and setup, started at the same time.
func (s *Server) storeFailure(meta runstore.RunMeta) (string, error) {
	s.failureMu.Lock()
	defer s.failureMu.Unlock()
	stored, err := s.failureRecords(meta.Task)
	if err != nil {
		return "", err
	}
	for _, b := range stored {
		if b.Meta.StartedAt.Equal(meta.StartedAt) && b.Meta.Task == meta.Task && setupOf(b.Meta) == setupOf(meta) {
			return runstore.PublicRunID(b.Meta), nil
		}
	}
	store := s.opts.Store.Failures()
	if err := os.MkdirAll(store.Root, 0o755); err != nil {
		return "", err
	}
	id, dir, err := store.NewFailureDir(meta.Task, meta.Harness, meta.Model)
	if err != nil {
		return "", err
	}
	meta.ID, meta.Failure.ReceivedAt = id, time.Now().UTC()
	u := s.beginUpload(dir)
	defer u.end()
	u.run.mu.Lock()
	defer u.run.mu.Unlock()
	if err := u.saveJSON("meta.json", meta); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return id, nil
}

// isPublishedFailure reports whether a run is a record that submitFailure stored.
func isPublishedFailure(meta runstore.RunMeta) bool {
	return runstore.IsFailureID(meta.ID) && meta.Failure != nil && !meta.Failure.ReceivedAt.IsZero()
}

// failureRecords lists the published failures of Suite 2.0, each with the failed evaluation that
// pages and scores read. Nothing reads any other record.
func (s *Server) failureRecords(taskFilter string) ([]runstore.RunBundle, error) {
	list, err := s.opts.Store.Failures().List(taskFilter)
	var out []runstore.RunBundle
	for _, b := range list {
		if !isPublishedFailure(b.Meta) || effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
			continue
		}
		b.Eval = &runstore.EvalReport{
			RunID: b.Meta.ID, Task: b.Meta.Task, SuiteVersion: b.Meta.SuiteVersion,
			EvaluatedAt: b.Meta.Failure.ReceivedAt, FailureReason: b.Meta.Failure.Reason,
		}
		out = append(out, b)
	}
	return out, err
}

// loadFailure finds a failure record by its stored or public ID.
func (s *Server) loadFailure(id string) (runstore.RunBundle, error) {
	task, _, _ := strings.Cut(id, "/")
	list, err := s.failureRecords(task)
	if err != nil {
		return runstore.RunBundle{}, err
	}
	for _, b := range list {
		if b.Meta.ID == id || runstore.PublicRunID(b.Meta) == id {
			return b, nil
		}
	}
	return runstore.RunBundle{}, errors.New("run not found")
}

// setup holds the fields that tell one exact setup from another.
type setup struct{ user, harness, model, effort, recipe, recipeGPU, hostGPU string }

func setupOf(m runstore.RunMeta) setup {
	s := setup{user: m.User, harness: m.Harness, model: m.PublicModel(), effort: strings.TrimSpace(m.Effort), recipe: m.RecipeID(), hostGPU: normalizeHardwareToken(m.Hardware.GPU)}
	if m.Recipe != nil {
		s.recipeGPU = normalizeHardwareToken(m.Recipe.HardwareGPUs)
	}
	return s
}

// setupKey is v22ConfigKey, by which a board groups its rows, except that two setups never share
// one. v2.2 joins the fields with " / ", so a field that holds a separator itself can make two
// setups read the same. Then the key also spells out the fields.
func setupKey(m runstore.RunMeta) string {
	key, s := v22ConfigKey(m), setupOf(m)
	unclear := strings.Contains(s.effort, ":") || strings.Contains(s.recipeGPU+s.hostGPU, "@")
	for _, field := range []string{s.user, s.harness, s.model, s.effort, s.recipe} {
		unclear = unclear || strings.Contains(field, " /") || strings.Contains(field, "/ ")
	}
	if unclear {
		key += fmt.Sprintf(" / setup:%q", s)
	}
	return key
}

// setupKeyOf returns how a scoring version tells the rows of Suite 2.0 apart.
func setupKeyOf(version string) func(runstore.RunMeta) string {
	if version == scoringVersionV23 {
		return setupKey
	}
	return v22ConfigKey
}

// sceneOfSetup is one scene of one exact setup, by its setupKey.
type sceneOfSetup struct{ setup, task string }

// AttemptTally counts the attempts of one exact setup.
type AttemptTally struct {
	Passed         int `json:"attempts_passed"`
	Attempts       int `json:"attempts"` // without infrastructure failures
	Infrastructure int `json:"infrastructure_failures"`
	Unclassified   int `json:"unclassified_failures"`
	// Unevaluated are attempts without a verdict. They are in Attempts, so that nobody can hide a bad one by
	// not evaluating it. A server that shows only valid runs has none.
	Unevaluated int `json:"unevaluated_attempts,omitempty"`

	undecided bool // an unclassified failure may be the first attempt of a scene
}

// needsReview reports whether a person must still classify a failure that may pin a scene.
func (t *AttemptTally) needsReview() bool { return t != nil && t.undecided }

// tallyOf adds up the scenes of a setup that shows accepts.
func (sc scoredStore) tallyOf(setup string, shows func(task string) bool) *AttemptTally {
	var sum AttemptTally
	for scene, t := range sc.attempts {
		if scene.setup == setup && shows(scene.task) {
			sum.Passed += t.Passed
			sum.Attempts += t.Attempts
			sum.Infrastructure += t.Infrastructure
			sum.Unclassified += t.Unclassified
			sum.Unevaluated += t.Unevaluated
			sum.undecided = sum.undecided || t.undecided
		}
	}
	return &sum
}

func hasPassed(b runstore.RunBundle) bool {
	return b.Eval != nil && b.Eval.Passed && !b.Eval.StarterUnmodified
}

// unevaluated stands in the place of a failure category for a run without a verdict.
const unevaluated = "unevaluated"

// failureCategory is empty for a run that passed.
func failureCategory(b runstore.RunBundle) string {
	switch {
	case hasPassed(b):
		return ""
	case b.Eval == nil && b.Meta.Failure == nil:
		return unevaluated
	case b.Meta.Failure == nil || !runstore.ValidFailureCategory(b.Meta.Failure.Category):
		return runstore.FailureUnclassified
	}
	return b.Meta.Failure.Category
}

// includes reports whether a run belongs to the season. The start time is the submitter's claim,
// so a failure that the server already had at the opening is from before it in any case.
func (sn season) includes(m runstore.RunMeta) bool {
	if sn.OpensAt == nil || m.StartedAt.Before(*sn.OpensAt) {
		return false
	}
	return !isPublishedFailure(m) || !m.Failure.ReceivedAt.Before(*sn.OpensAt)
}

// mayPin reports whether a failure of this run can take its scene: a run of the season, on a
// scene of the suite, with an exact setup. A local setup is only exact with its recipe. An API
// model has none.
func mayPin(m runstore.RunMeta) bool {
	return currentSeason.includes(m) && isCanonicalSceneID(m.Task) && (m.RecipeID() != "" || !m.EffectiveIsLocal())
}

// settleAttempts counts the attempts of every scene and returns the runs that count for scores.
// Of the failures, only one that came first does. The unchanged v2.2 rule then pins the earliest
// run that is left.
func (s *Server) settleAttempts(runs []runstore.RunBundle) ([]runstore.RunBundle, map[sceneOfSetup]*AttemptTally) {
	attempts := map[sceneOfSetup]*AttemptTally{}
	first := map[sceneOfSetup]time.Time{} // start of the earliest attempt that counts
	sceneOf := func(m runstore.RunMeta) sceneOfSetup { return sceneOfSetup{setupKey(m), m.Task} }
	// Another suite has scenes of the same names. Its runs are no attempts at these.
	otherSuite := func(b runstore.RunBundle) bool {
		return effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2
	}
	for _, b := range runs {
		if otherSuite(b) {
			continue
		}
		scene, category := sceneOf(b.Meta), failureCategory(b)
		// A run that this server hides counts as an attempt, as in v2.2, but no number shows it.
		if s.isRunVisible(b) {
			t := attempts[scene]
			if t == nil {
				t = &AttemptTally{}
				attempts[scene] = t
			}
			switch category {
			case "":
				t.Passed++
			case runstore.FailureInfrastructure:
				t.Infrastructure++
				continue
			case runstore.FailureUnclassified:
				t.Unclassified++
			case unevaluated:
				t.Unevaluated++
			}
			t.Attempts++
			if category != "" && (category == runstore.FailureUnclassified || !mayPin(b.Meta)) {
				continue
			}
		}
		if at := b.Meta.StartedAt; !at.IsZero() && (first[scene].IsZero() || at.Before(first[scene])) {
			first[scene] = at
		}
	}
	var scored []runstore.RunBundle
	for _, b := range runs {
		scene, category := sceneOf(b.Meta), failureCategory(b)
		if category == "" || otherSuite(b) || !s.isRunVisible(b) {
			scored = append(scored, b)
			continue
		}
		if category == runstore.FailureInfrastructure {
			continue
		}
		start, t := first[scene], attempts[scene]
		pins := mayPin(b.Meta) && (start.IsZero() || !b.Meta.StartedAt.After(start))
		if category == runstore.FailureUnclassified {
			t.undecided, pins = t.undecided || pins, false
		}
		if pins {
			// Of two attempts that started together the failure is first. v2.2 would compare IDs.
			b.Meta.StartedAt = b.Meta.StartedAt.Add(-time.Nanosecond)
		}
		// The operator still sees a scene of their own store that has only failed. It scores 0
		// either way.
		if pins || (t.Passed == 0 && !isPublishedFailure(b.Meta)) {
			scored = append(scored, b)
		}
	}
	return scored, attempts
}
