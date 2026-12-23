package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

// feedStore has 100 runs and 5,000 votes, 60 of them by the voter "me".
func feedStore(tb testing.TB) *runstore.Store {
	tb.Helper()
	st, err := runstore.Open(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	var runs []runstore.RunMeta
	for _, scene := range canonicalV2Scenes {
		for i := range 20 {
			model := fmt.Sprintf("maker/model-%c-%d", 'a'+i%12, i)
			id, dir, err := st.NewRunDir(scene, "omp", model)
			if err != nil {
				tb.Fatal(err)
			}
			m := runstore.RunMeta{ID: id, Task: scene, SuiteVersion: "2.0", User: "tester", Harness: "omp", Model: model, StartedAt: time.Now().UTC(), WallSeconds: 300}
			if err := st.SaveMeta(dir, m); err != nil {
				tb.Fatal(err)
			}
			if err := st.SaveEval(dir, runstore.EvalReport{RunID: id, Task: scene, SuiteVersion: "2.0", Passed: true, VideoFile: "showcase.mp4", SegmentVideos: []string{"segments/seg_0.mp4"}}); err != nil {
				tb.Fatal(err)
			}
			for _, name := range []string{"showcase.mp4", "segments/seg_0.mp4"} {
				putFile(tb, filepath.Join(dir, name), []byte("film"))
			}
			runs = append(runs, m)
		}
	}
	var lines bytes.Buffer
	for i := range 5000 {
		scene := i % len(canonicalV2Scenes) * 20
		a, b := runs[scene+i/5%20], runs[scene+(i/5+1+i/100%19)%20]
		voter := fmt.Sprintf("v%d", i%700)
		if i%83 == 0 {
			voter = "me"
		}
		_ = json.NewEncoder(&lines).Encode(runstore.VoteRecord{ID: fmt.Sprint(i), SuiteVersion: "2.0", Task: a.Task, Segment: "seg_0", RunA: a.ID, RunB: b.ID, Outcome: []string{"A", "B", "tie"}[i%3], Voter: voter, CreatedAt: time.Now().UTC(), Round: "free:x"})
	}
	putFile(tb, st.VotesPath(), lines.Bytes())
	return st
}

// go test ./internal/server -run - -bench Round -cpu 2
func BenchmarkRound(b *testing.B) {
	h := server.New(server.Options{Store: feedStore(b), ValidRunsOnly: true}).Handler()
	get := func(url string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != 200 {
			b.Fatal(w.Code, w.Body)
		}
		return w
	}
	for _, kind := range []string{"free", "daily", "versions"} {
		b.Run(kind, func(b *testing.B) {
			get("/api/v1/arena/round?voter=me&kind=" + kind)
			for b.Loop() {
				get("/api/v1/arena/round?voter=me&kind=" + kind)
			}
		})
	}
	b.Run("vote", func(b *testing.B) {
		var ids []string
		n := 0
		for b.Loop() {
			voter := fmt.Sprintf("bench%d", n/10)
			if len(ids) == 0 {
				b.StopTimer()
				for _, p := range decodeB[roundResp](b, get("/api/v1/arena/round?voter="+voter).Body.Bytes()).Pairs {
					ids = append(ids, p.PairID)
				}
				b.StartTimer()
			}
			body, _ := json.Marshal(map[string]any{"pair_id": ids[0], "outcome": "A", "voter": voter, "vote_key": "k"})
			ids = ids[1:]
			n++
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/arena/vote", bytes.NewReader(body)))
			if w.Code != 200 {
				b.Fatal(w.Code, w.Body)
			}
		}
	})
}

func decodeB[T any](tb testing.TB, data []byte) (out T) {
	tb.Helper()
	if err := json.Unmarshal(data, &out); err != nil {
		tb.Fatal(err)
	}
	return out
}
