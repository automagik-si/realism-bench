package server

import (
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
	if !runstore.ValidFailureCategory(f.Category) || strings.TrimSpace(f.Reason) == "" || meta.StartedAt.IsZero() {
		refuse("it needs a known category, a reason and started_at")
		return
	}
	f.Reason, f.ReceivedAt = sanitizeFailureText(f.Reason), time.Now().UTC()
	meta.Failure = &f
	store := s.opts.Store.Failures()
	err := os.MkdirAll(store.Root, 0o755)
	if err == nil {
		var dir string
		// The prefix keeps the ID apart from every run's, which lives in another folder.
		if meta.ID, dir, err = store.NewRunDir(meta.Task, "failed-"+meta.Harness, meta.Model); err == nil {
			err = store.SaveMeta(dir, meta)
		}
	}
	if err != nil {
		writeStoreErr(w, r, "failed to store submission", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "run_id": meta.ID, "url": "/runs/" + meta.ID})
}

// isPublishedFailure reports whether a run is a record that submitFailure stored.
func isPublishedFailure(meta runstore.RunMeta) bool {
	return meta.Failure != nil && !meta.Failure.ReceivedAt.IsZero()
}

// failureRecords lists the published failures, each with the failed evaluation that pages and
// scores read.
func (s *Server) failureRecords(taskFilter string) ([]runstore.RunBundle, error) {
	list, err := s.opts.Store.Failures().List(taskFilter)
	var out []runstore.RunBundle
	for _, b := range list {
		if !isPublishedFailure(b.Meta) {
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
func (s *Server) loadFailure(id string) (runstore.RunBundle, bool, error) {
	task, _, _ := strings.Cut(id, "/")
	list, err := s.failureRecords(task)
	for _, b := range list {
		if b.Meta.ID == id || runstore.PublicRunID(b.Meta) == id {
			return b, true, nil
		}
	}
	return runstore.RunBundle{}, false, err
}

// AttemptTally counts the attempts of one exact setup.
type AttemptTally struct {
	Passed         int `json:"attempts_passed"`
	Attempts       int `json:"attempts"` // without infrastructure failures
	Infrastructure int `json:"infrastructure_failures"`
	Unclassified   int `json:"unclassified_failures"`

	undecided bool // an unclassified failure of this season
}

// needsReview reports whether a person must still classify a failure that may pin a scene.
func (t *AttemptTally) needsReview() bool { return t != nil && t.undecided }

func hasPassed(b runstore.RunBundle) bool {
	return b.Eval != nil && b.Eval.Passed && !b.Eval.StarterUnmodified
}

// includes reports whether a run belongs to the season. The start time is the submitter's claim,
// so a failure that the server already had at the opening is from before it in any case.
func (sn season) includes(m runstore.RunMeta) bool {
	if sn.OpensAt == nil || m.StartedAt.Before(*sn.OpensAt) {
		return false
	}
	return !isPublishedFailure(m) || !m.Failure.ReceivedAt.Before(*sn.OpensAt)
}

// settleFailures counts the attempts of every setup and drops the failures that must not pin
// their scene. What stays is pinned by the unchanged v2.2 rule: the earliest start wins.
func settleFailures(runs []runstore.RunBundle) (scored []runstore.RunBundle, attempts map[string]*AttemptTally) {
	attempts = map[string]*AttemptTally{}
	passed := map[string]bool{}
	for _, b := range runs {
		if effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
			continue
		}
		key := v22ConfigKey(b.Meta)
		if attempts[key] == nil {
			attempts[key] = &AttemptTally{}
		}
		if hasPassed(b) {
			attempts[key].Passed++
			attempts[key].Attempts++
			passed[key+"\x00"+b.Meta.Task] = true
		}
	}
	for _, b := range runs {
		if effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 || hasPassed(b) {
			scored = append(scored, b)
			continue
		}
		key, category := v22ConfigKey(b.Meta), runstore.FailureUnclassified
		if b.Meta.Failure != nil {
			category = b.Meta.Failure.Category
		}
		tally, inSeason := attempts[key], currentSeason.includes(b.Meta)
		switch category {
		case runstore.FailureInfrastructure:
			tally.Infrastructure++
			continue
		case runstore.FailureUnclassified:
			tally.Unclassified++
			tally.undecided = tally.undecided || inSeason
		}
		tally.Attempts++
		// A local setup is only exact with its recipe; an API model has none.
		exact := b.Meta.Recipe != nil || !b.Meta.EffectiveIsLocal()
		pins := inSeason && exact && category != runstore.FailureUnclassified
		// The operator still sees a scene of their own store that has only failed. It scores 0
		// either way.
		onlyFailed := !isPublishedFailure(b.Meta) && !passed[key+"\x00"+b.Meta.Task]
		if pins || onlyFailed {
			scored = append(scored, b)
		}
	}
	return scored, attempts
}
