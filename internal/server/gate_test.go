package server_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

// setGate gives stored passing runs of a model a start time and the gate of their report.
func setGate(t *testing.T, st *runstore.Store, model string, start time.Time, gate int, scenes ...string) {
	t.Helper()
	for _, scene := range scenes {
		b, err := st.Load(v23RunID(model, scene))
		if err != nil {
			t.Fatal(err)
		}
		b.Meta.StartedAt, b.Eval.GateVersion = start, gate
		dir := filepath.Join(st.RunsDir(), filepath.FromSlash(b.Meta.ID))
		if err := st.SaveMeta(dir, b.Meta); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveEval(dir, *b.Eval); err != nil {
			t.Fatal(err)
		}
	}
}

type gateRow struct {
	Model    string   `json:"model"`
	Effort   string   `json:"effort"`
	Score    int      `json:"score"`
	Rank     int      `json:"rank"`
	Eligible bool     `json:"eligible"`
	Gates    []int    `json:"gate_versions"`
	Reasons  []string `json:"exclusion_reasons"`
}

type gateBoard struct {
	Gates []int     `json:"gate_versions"`
	Rows  []gateRow `json:"rows"`
}

// row is the high-effort row of the one model that these tests change.
func (b gateBoard) row() gateRow {
	return b.Rows[slices.IndexFunc(b.Rows, func(r gateRow) bool { return r.Model == v23OpenAI && r.Effort == "high" })]
}

func gateBoardOf(t *testing.T, st *runstore.Store) (gateBoard, string) {
	t.Helper()
	code, body := v23Get(t, st, true, "/api/v1/leaderboard?suite=2.0&scoring=v2.3&vote_cutoff=2026-02-01T00:00:00Z")
	var board gateBoard
	if err := json.Unmarshal(body, &board); code != http.StatusOK || err != nil {
		t.Fatalf("leaderboard = %d: %v", code, err)
	}
	return board, string(body)
}

// The gate of a run is that of its start time. The server judges no run again: it keeps an old verdict as it
// is, says where two gates meet in one list, and ranks no verdict of the wrong gate.
func TestGatesOnTheBoard(t *testing.T) {
	st := seedPanelStore(t)
	before, raw := gateBoardOf(t, st)
	if strings.Contains(raw, "gate_version") {
		t.Fatal("a list with only the first gate must stay as it was")
	}
	old := before.row()
	if !old.Eligible || old.Rank == 0 {
		t.Fatalf("the fixture must have a rank: %+v", old)
	}

	v22 := v22GoldenResponses(t, st)
	opens := v23Stamp.Add(time.Hour)
	server.OpenSeasonWithGate(t, opens)
	if _, after := gateBoardOf(t, st); after != raw {
		t.Error("the opening changed a list of earlier runs")
	}

	for _, tc := range []struct {
		name       string
		start      time.Time
		gate       int
		scenes     []string
		board, row []int
		eligible   bool
	}{
		{"season runs with the season gate", opens, 2, canonicalV2Scenes, []int{1, 2}, []int{2}, true},
		{"one of five scenes in the season", opens, 2, canonicalV2Scenes[:1], []int{1, 2}, []int{1, 2}, true},
		{"season run with the old gate", opens, 0, canonicalV2Scenes[:1], nil, nil, false},
		{"early run with the season gate", v23Stamp, 2, canonicalV2Scenes[:1], []int{1, 2}, []int{1, 2}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGate(t, st, v23OpenAI, v23Stamp, 0, canonicalV2Scenes...)
			setGate(t, st, v23OpenAI, tc.start, tc.gate, tc.scenes...)
			board, _ := gateBoardOf(t, st)
			got := board.row()
			if !slices.Equal(board.Gates, tc.board) || !slices.Equal(got.Gates, tc.row) {
				t.Errorf("gates of the list %v and the row %v, want %v and %v", board.Gates, got.Gates, tc.board, tc.row)
			}
			if got.Eligible != tc.eligible || (got.Rank > 0) != tc.eligible || slices.Contains(got.Reasons, "wrong_gate") == tc.eligible {
				t.Errorf("eligible %v rank %d reasons %v", got.Eligible, got.Rank, got.Reasons)
			}
			if got.Score != old.Score {
				t.Errorf("score %d, was %d", got.Score, old.Score)
			}
			_, body := v23Get(t, st, true, "/api/v1/runs/"+v23RunID(v23OpenAI, tc.scenes[0])+"?scoring=v2.3")
			if strings.Contains(string(body), "wrong_gate") == tc.eligible {
				t.Error("the page of the run says something else")
			}
			for request, answer := range v22GoldenResponses(t, st) {
				if strings.Contains(request, "/runs") { // these have the start time and the report itself
					if strings.Contains(string(answer), "wrong_gate") {
						t.Errorf("v2.2 judges the version of the checks: %s", request)
					}
				} else if !bytes.Equal(answer, v22[request]) {
					t.Errorf("another answer of v2.2: %s", request)
				}
			}
		})
	}
}

func TestSubmissionNeedsTheGateOfItsStart(t *testing.T) {
	st := seedPanelStore(t)
	b, err := st.Load(v23RunID(v23OpenAI, "r-wet-lot"))
	if err != nil {
		t.Fatal(err)
	}
	opens := v23Stamp.Add(time.Hour)
	submit := func(start time.Time, gate int) (int, string) {
		meta, ev := b.Meta, *b.Eval
		meta.StartedAt, ev.GateVersion = start, gate
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		return postFailureForm(t, st, meta, func(mw *multipart.Writer) { _ = mw.WriteField("eval", string(raw)) })
	}
	if code, body := submit(opens, 2); code != http.StatusUnprocessableEntity {
		t.Errorf("season gate without an open season: %d %s", code, body)
	}
	if code, body := submit(opens, 0); code != http.StatusCreated {
		t.Errorf("no season: %d %s", code, body)
	}
	server.OpenSeasonWithGate(t, opens)
	for _, tc := range []struct {
		name  string
		start time.Time
		gate  int
		want  string
	}{
		{"season run", opens, 2, ""},
		{"early run", v23Stamp, 1, ""},
		{"early run, old report", v23Stamp, 0, ""},
		{"season run, old program", opens, 0, "asks for version 2 of the checks, but its report is from version 1. Update realism-bench to the release of this server"},
		{"early run, season gate", v23Stamp, 2, "asks for version 1 of the checks, but its report is from version 2"},
		{"later gate", opens, 3, "asks for version 2 of the checks, but its report is from version 3"},
	} {
		code, body := submit(tc.start, tc.gate)
		if ok := code == http.StatusCreated; ok != (tc.want == "") || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d %s", tc.name, code, body)
		}
	}
}
