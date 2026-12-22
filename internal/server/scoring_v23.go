package server

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const scoringVersionV23 = "v2.3"

// defaultScoringVersion is what every endpoint answers without ?scoring=. Changing it to v2.3 is
// the switch described in docs/rfc-v2.3-scoring-evidence.md. Only tests assign it.
var defaultScoringVersion = scoringVersionV22

// isSuite2Scoring reports whether version names a Suite 2.0 score, whose JSON has the v2.2 shape.
func isSuite2Scoring(version string) bool {
	return version == scoringVersionV22 || version == scoringVersionV23
}

// newerScoring reports whether version a comes after b, comparing the numbers: v2.10 follows v2.9.
func newerScoring(a, b string) bool {
	var va, vb [2]int
	_, _ = fmt.Sscanf(a, "v%d.%d", &va[0], &va[1])
	_, _ = fmt.Sscanf(b, "v%d.%d", &vb[0], &vb[1])
	return slices.Compare(va[:], vb[:]) > 0
}

// scoringVersion returns the version a request asks for. The public server refuses one newer
// than the default, so that a deployment cannot show v2.3 scores before the switch.
func (s *Server) scoringVersion(q url.Values) (string, error) {
	version := strings.TrimSpace(q.Get("scoring"))
	switch {
	case version == "":
		return defaultScoringVersion, nil
	case !isSuite2Scoring(version):
		return "", fmt.Errorf("unknown scoring version %q (want %s or %s)", version, scoringVersionV22, scoringVersionV23)
	case s.opts.ValidRunsOnly && newerScoring(version, defaultScoringVersion):
		return "", fmt.Errorf("scoring version %s is not published yet", version)
	}
	return version, nil
}

// --- Season and judge panel ---

// season is the data record that fixes the judges. Changing a seat or a correction needs a new
// panel ID and a new score for every run.
type season struct {
	ID string `json:"id"`
	// OpensAt is when failed first attempts start to pin their scene. Nil: never yet.
	OpensAt *time.Time `json:"opens_at"`
	Panel   judgePanel `json:"panel"`
}

type judgePanel struct {
	ID    string      `json:"id"`
	Seats []judgeSeat `json:"seats"`
}

type judgeSeat struct {
	Judge      string  `json:"judge"`
	Family     string  `json:"family"`
	Effort     string  `json:"effort"` // the effort the seat is measured and run at; recorded, not checked
	Correction float64 `json:"correction"`
}

//go:embed season.json
var seasonJSON []byte

var currentSeason = func() season {
	sn, err := parseSeason(seasonJSON)
	if err != nil {
		panic(err)
	}
	return sn
}()

func parseSeason(raw []byte) (season, error) {
	var sn season
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sn); err != nil {
		return season{}, fmt.Errorf("season record: %w", err)
	}
	if sn.ID == "" || sn.Panel.ID == "" || len(sn.Panel.Seats) == 0 {
		return season{}, errors.New("season record needs an id, a panel id and at least one seat")
	}
	seated := map[string]bool{}
	for _, seat := range sn.Panel.Seats {
		if runstore.IsPlaceholderModel(seat.Judge) || !modelFamilies(seat.Judge)[seat.Family] || seated[seat.Family] {
			return season{}, fmt.Errorf("season record: seat %q needs a concrete model of its own family, one seat per family", seat.Judge)
		}
		seated[seat.Family] = true
	}
	return sn, nil
}

var openAISeries = regexp.MustCompile(`(^|[^a-z0-9])o[1-9][0-9]?($|[^a-z0-9])`)

// modelFamilies returns the judge providers whose models a name mentions.
func modelFamilies(names ...string) map[string]bool {
	out := map[string]bool{}
	for _, name := range names {
		name = strings.ToLower(name)
		for word, family := range map[string]string{
			"gemini": "google", "gemma": "google", "gpt": "openai", "codex": "openai", "claude": "anthropic",
		} {
			if strings.Contains(name, word) {
				out[family] = true
			}
		}
		if openAISeries.MatchString(name) {
			out["openai"] = true
		}
	}
	return out
}

// runFamilies returns every family that had a part in the run. The harness does not count:
// Qwen inside Claude Code is not a Claude model.
func runFamilies(meta runstore.RunMeta) map[string]bool {
	names := append(ownModelNames(meta), servedModels(meta)...)
	if o := meta.Orchestration; o != nil {
		names = append(names, o.OrchestratorModel, o.WorkerModel, o.VerifierModel)
	}
	return modelFamilies(names...)
}

// judgeKey identifies a judge without its provider path and effort suffix.
func judgeKey(model string) string {
	if keys := judgeModelKeys(model); len(keys) == 2 {
		return keys[1]
	}
	return ""
}

// panelReport is a stored report, with its raw score, and what the panel made of it.
type panelReport struct {
	RunID        string    `json:"run_id"`
	JudgeHarness string    `json:"judge_harness,omitempty"`
	JudgeModel   string    `json:"judge_model"`
	JudgeEffort  string    `json:"judge_effort,omitempty"`
	JudgedAt     time.Time `json:"judged_at"`
	Overall      float64   `json:"overall"`
	Correction   float64   `json:"correction"`
	Summary      string    `json:"summary"`
	// The judge's notes, with the names and shapes of the v2.2 "judge" block.
	Strengths []string                  `json:"strengths,omitempty"`
	Issues    []string                  `json:"issues,omitempty"`
	Criteria  []runstore.CriterionScore `json:"criteria"`
	Blind     bool                      `json:"blind"`
	Counted   bool                      `json:"counted"`
	Reason    string                    `json:"reason,omitempty"` // why it does not count
}

// judgeVerdict is what Visual Craft needs to know about the judging of one run.
type judgeVerdict struct {
	valid   bool
	score   float64 // 0..100
	models  []string
	status  string // v2.3: complete | partial | pending | error (the reports cannot be read)
	panel   string
	reports []panelReport
}

// judge combines a run's reports: the mean of the corrected scores of every seat whose family
// did not make the run. A missing seat leaves the run without a valid verdict.
func (p judgePanel) judge(b *runstore.RunBundle) judgeVerdict {
	v := judgeVerdict{status: "pending", panel: p.ID, reports: []panelReport{}}
	own := runFamilies(b.Meta)
	expected := map[string]judgeSeat{}
	seats := map[string]judgeSeat{}
	for _, seat := range p.Seats {
		seats[judgeKey(seat.Judge)] = seat
		if !own[seat.Family] {
			expected[judgeKey(seat.Judge)] = seat
		}
	}
	sum := 0.0
	for _, jr := range b.Judges {
		key := judgeKey(jr.JudgeModel)
		seat, seated := seats[key]
		_, wanted := expected[key]
		rep := panelReport{
			RunID: runstore.PublicRunID(b.Meta), JudgeHarness: jr.JudgeHarness, JudgeModel: jr.JudgeModel, JudgeEffort: jr.JudgeEffort,
			JudgedAt: jr.JudgedAt, Overall: jr.Overall, Correction: seat.Correction, Summary: jr.Summary, Blind: jr.Blind,
			Strengths: jr.Strengths, Issues: jr.Issues, Criteria: jr.Criteria,
		}
		switch {
		case !seated:
			rep.Reason = "not_on_panel"
		case own[seat.Family]:
			rep.Reason = "own_family"
		case !isValidStoredReport(jr, b.Meta):
			rep.Reason = "invalid"
		case !jr.Blind:
			rep.Reason = "not_blind"
		case !wanted:
			rep.Reason = "duplicate"
		default:
			rep.Counted = true
			delete(expected, key)
			sum += jr.Overall + seat.Correction
			v.models = append(v.models, strings.TrimSpace(jr.JudgeModel))
		}
		v.reports = append(v.reports, rep)
	}
	switch {
	case b.JudgesErr != nil:
		v.status = "error"
	case len(v.models) == 0:
	case len(expected) > 0:
		v.status = "partial"
	default:
		v.status, v.valid = "complete", true
		v.score = math.Min(100, math.Max(0, sum/float64(len(v.models))))
	}
	return v
}

// judgeVerdictFor returns the verdict of one scoring version on a run.
func judgeVerdictFor(version string, b *runstore.RunBundle) judgeVerdict {
	if version == scoringVersionV23 && b != nil {
		return currentSeason.Panel.judge(b)
	}
	valid, score, model := validateStoredJudgeForV22(b)
	return judgeVerdict{valid: valid, score: score, models: []string{model}}
}

// logStoreError tells the operator why a request failed on the store. The answer itself must not
// say it, because the cause can name local paths. The request path holds the endpoint and run ID.
func logStoreError(r *http.Request, err error) {
	log.Printf("store error: %s: %s", logText(r.Method+" "+r.URL.Path), logText(err.Error()))
}

// logText quotes text that a visitor can influence, so that it stays on one line, and cuts it to
// about 300 characters. The end stays, because a file error says there what went wrong.
func logText(text string) string {
	quoted := strconv.QuoteToASCII(text)
	if len(quoted) <= 300 {
		return quoted
	}
	return quoted[:200] + " ... " + quoted[len(quoted)-95:]
}

// writeStoreErr logs the cause and answers 500 with msg alone.
func writeStoreErr(w http.ResponseWriter, r *http.Request, msg string, err error) {
	logStoreError(r, err)
	writeErr(w, http.StatusInternalServerError, msg)
}

// publicLoadError is the answer to runs that could not be loaded. A broken store is also logged.
func publicLoadError(r *http.Request, err error) (code int, msg string) {
	if errors.Is(err, runstore.ErrUnreadable) {
		logStoreError(r, err)
		return http.StatusInternalServerError, "could not read the run store"
	}
	return http.StatusNotFound, "run not found"
}

// errPanelStore marks a failure of the store, not of the report. Its cause can name local paths,
// so the endpoint answers only this text.
var errPanelStore = errors.New("could not store the panel report")

// checkPanelReport runs the checks that need no stored run.
func checkPanelReport(jr runstore.JudgeReport) error {
	if jr.OverallMissing {
		return errors.New("judge report must include a numeric overall score")
	}
	return validateJudgeReportShape(jr)
}

// AddPanelReport stores a judge report in the run's judges.json. It replaces an earlier report
// of the same judge, except that a report that is not blind never replaces a blind one.
func AddPanelReport(st *runstore.Store, runID string, jr runstore.JudgeReport) (runstore.JudgeReport, error) {
	if err := checkPanelReport(jr); err != nil {
		return jr, err
	}
	b, err := st.Load(runID)
	if err != nil {
		return jr, err
	}
	return addPanelReport(st, b, jr)
}

// addPanelReport adds a checked report to a loaded run.
func addPanelReport(st *runstore.Store, b runstore.RunBundle, jr runstore.JudgeReport) (runstore.JudgeReport, error) {
	if b.JudgesErr != nil {
		return jr, fmt.Errorf("%w: judges.json is unreadable and was left as it is: %w", errPanelStore, b.JudgesErr)
	}
	if err := validateJudgeIndependence(jr, b.Meta); err != nil {
		return jr, err
	}
	jr.RunID = b.Meta.ID
	if jr.JudgedAt.IsZero() {
		jr.JudgedAt = time.Now().UTC()
	}
	var kept []runstore.JudgeReport
	for _, old := range b.Judges {
		if judgeKey(old.JudgeModel) != judgeKey(jr.JudgeModel) {
			kept = append(kept, old)
		} else if old.Blind && !jr.Blind {
			return jr, errors.New("a report that is not blind cannot replace a blind one")
		}
	}
	if err := st.SaveJudges(b.Dir, append(kept, jr)); err != nil {
		return jr, fmt.Errorf("%w: %w", errPanelStore, err)
	}
	return jr, nil
}

// handlePanelReport adds one report to a published run: PATCH /api/v1/submissions/<id>/judges.
func (s *Server) handlePanelReport(w http.ResponseWriter, r *http.Request, runID string) {
	if r.Method != http.MethodPatch {
		writeErr(w, http.StatusMethodNotAllowed, "PATCH required")
		return
	}
	jr, err := decodeJudgeReport(http.MaxBytesReader(w, r.Body, 512<<10))
	if err == nil {
		err = checkPanelReport(jr)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, pubID, code, msg := func() (runstore.JudgeReport, string, int, string) {
		s.patchMu.Lock()
		defer s.patchMu.Unlock()
		b, err := s.loadRun(runID)
		if err != nil {
			code, msg := publicLoadError(r, err)
			return jr, "", code, msg
		}
		saved, err := addPanelReport(s.opts.Store, b, jr)
		switch {
		case errors.Is(err, errPanelStore):
			logStoreError(r, err)
			return saved, "", http.StatusInternalServerError, errPanelStore.Error()
		case err != nil:
			return saved, "", http.StatusBadRequest, err.Error()
		}
		return saved, runstore.PublicRunID(b.Meta), http.StatusOK, ""
	}()
	if msg != "" {
		writeErr(w, code, msg)
		return
	}
	saved.RunID = pubID
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": pubID, "judge": saved})
}

// --- Comparing versions ---

// CompareScoring returns the full Suite 2.0 leaderboard of a local store under v2.2 and v2.3,
// with the same vote cutoff, as the JSON the leaderboard endpoint answers. It only reads.
func CompareScoring(st *runstore.Store, taskFilter string) (v22, v23 json.RawMessage, err error) {
	s := &Server{opts: Options{Store: st}}
	cutoff := time.Now().UTC().Format(time.RFC3339Nano)
	board := func(version string) (json.RawMessage, error) {
		q := url.Values{"suite": {tasks.SuiteVersionV2}, "scoring": {version}, "vote_cutoff": {cutoff}, "task": {taskFilter}}
		req, err := http.NewRequest(http.MethodGet, "/api/v1/leaderboard?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		w := &memResponse{header: http.Header{}, code: http.StatusOK}
		s.handleLeaderboard(w, req)
		if w.code != http.StatusOK {
			return nil, fmt.Errorf("%s leaderboard: %s", version, strings.TrimSpace(w.body.String()))
		}
		return w.body.Bytes(), nil
	}
	if v22, err = board(scoringVersionV22); err != nil {
		return nil, nil, err
	}
	v23, err = board(scoringVersionV23)
	return v22, v23, err
}

type memResponse struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (m *memResponse) Header() http.Header         { return m.header }
func (m *memResponse) WriteHeader(code int)        { m.code = code }
func (m *memResponse) Write(p []byte) (int, error) { return m.body.Write(p) }
