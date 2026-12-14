package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"automagik.si/lmark/internal/client"
	"automagik.si/lmark/internal/runner"
	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/server"
	"automagik.si/lmark/internal/tasks"
	"automagik.si/lmark/web"
)

func seedRun(t *testing.T, st *runstore.Store, task, user, h, model string, fps, judgeScore float64) runstore.RunBundle {
	t.Helper()
	id, dir, err := st.NewRunDir(task, h, model)
	if err != nil {
		t.Fatal(err)
	}
	meta := runstore.RunMeta{
		ID:          id,
		Task:        task,
		User:        user,
		Harness:     h,
		Model:       model,
		StartedAt:   time.Now().UTC(),
		EndedAt:     time.Now().UTC().Add(45 * time.Second),
		WallSeconds: 45,
		SourceLOC:   1200,
	}
	if err := st.SaveMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	ev := runstore.EvalReport{
		RunID:         id,
		Task:          task,
		EvaluatedAt:   time.Now().UTC(),
		Passed:        true,
		HTTPStatus:    200,
		NonBlankRatio: 0.65,
		TestsPassed:   12,
		AvgFPS:        fps,
		VideoFile:     "showcase.mp4",
	}
	if err := st.SaveEval(dir, ev); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "showcase.mp4"), []byte("fake-mp4-bytes-for-test"), 0o644); err != nil {
		t.Fatal(err)
	}
	jr := runstore.JudgeReport{
		RunID:        id,
		JudgeHarness: "claude",
		JudgeModel:   "opus",
		JudgedAt:     time.Now().UTC(),
		Overall:      judgeScore,
		Summary:      "Solid build",
		Criteria:     []runstore.CriterionScore{{ID: "visual_fidelity", Score: 8.5, Notes: "Good"}},
	}
	if err := st.SaveJudge(dir, jr); err != nil {
		t.Fatal(err)
	}
	return runstore.RunBundle{Meta: meta, Eval: &ev, Judge: &jr, Dir: dir}
}

func TestBlindArenaNoLeakAndBradleyTerryRanking(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedRun(t, st, "dusk-regatta", "demo", "agy", "model-alpha", 60.0, 88.0)
	seedRun(t, st, "dusk-regatta", "alice", "dsh", "model-beta", 58.0, 84.0)

	wfs, err := web.DistFS()
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, WebFS: wfs, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Request blind pair and assert ZERO identity leakage!
	resp, err := http.Get(ts.URL + "/api/v1/arena/pair?task=dusk-regatta")
	if err != nil {
		t.Fatal(err)
	}
	var rawBuf bytes.Buffer
	_, _ = rawBuf.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	rawStr := strings.ToLower(rawBuf.String())
	for _, forbidden := range []string{"demo", "alice", "agy", "dsh", "model-alpha", "model-beta"} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("blind arena pair leaked %q in payload: %s", forbidden, rawBuf.String())
		}
	}
	var pair struct {
		Available bool   `json:"available"`
		PairID    string `json:"pair_id"`
		SideA     struct {
			VideoURL string `json:"video_url"`
		} `json:"side_a"`
	}
	if err := json.Unmarshal(rawBuf.Bytes(), &pair); err != nil || !pair.Available {
		t.Fatalf("expected available pair, got %s", rawBuf.String())
	}

	// 2. Opaque video URL streams cleanly
	vResp, err := http.Get(ts.URL + pair.SideA.VideoURL)
	if err != nil || vResp.StatusCode != 200 {
		t.Fatalf("arena video GET failed: err=%v status=%v", err, vResp)
	}
	_ = vResp.Body.Close()

	// 3. Submit blind vote -> identities revealed post-vote
	voteBody, _ := json.Marshal(map[string]string{"pair_id": pair.PairID, "outcome": "A", "voter": "tester"})
	vr, err := http.Post(ts.URL+"/api/v1/arena/vote", "application/json", bytes.NewReader(voteBody))
	if err != nil || vr.StatusCode != 200 {
		t.Fatalf("vote failed: err=%v status=%v", err, vr)
	}
	var reveal struct {
		Recorded bool               `json:"recorded"`
		RevealA  runstore.RunBundle `json:"reveal_a"`
		RevealB  runstore.RunBundle `json:"reveal_b"`
	}
	_ = json.NewDecoder(vr.Body).Decode(&reveal)
	_ = vr.Body.Close()
	if !reveal.Recorded || reveal.RevealA.Meta.User == "" || reveal.RevealB.Meta.Model == "" {
		t.Fatalf("expected full post-vote reveal, got %+v", reveal)
	}

	// 4. Leaderboard reflects full transparency (user + model + harness) & vote count
	lbResp, err := http.Get(ts.URL + "/api/v1/leaderboard?task=dusk-regatta")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		TotalVotes int                     `json:"total_votes"`
		Rows       []server.LeaderboardRow `json:"rows"`
	}
	_ = json.NewDecoder(lbResp.Body).Decode(&lb)
	_ = lbResp.Body.Close()
	if lb.TotalVotes != 1 || len(lb.Rows) != 2 {
		t.Fatalf("unexpected leaderboard: %+v", lb)
	}
	if lb.Rows[0].Rating <= lb.Rows[1].Rating {
		t.Fatalf("winner should outrank loser: %+v vs %+v", lb.Rows[0], lb.Rows[1])
	}

	// 5. Cloud submit round-trip into a second server instance
	cloudStore, _ := runstore.Open(t.TempDir())
	cloudSrv := server.New(server.Options{Store: cloudStore, AllowSubmit: true, SubmitToken: "tok-test"})
	defer cloudSrv.Close()
	cloudTS := httptest.NewServer(cloudSrv.Handler())
	defer cloudTS.Close()

	subRes, err := client.Submit(cloudTS.URL, "tok-test", reveal.RevealA)
	if err != nil || !subRes.OK {
		t.Fatalf("cloud submit failed: %v %+v", err, subRes)
	}
	cloudRuns, _ := cloudStore.List("dusk-regatta")
	if len(cloudRuns) != 1 || cloudRuns[0].Meta.User != reveal.RevealA.Meta.User {
		t.Fatalf("cloud run not stored cleanly: %+v", cloudRuns)
	}
}

func TestRealityTestBlindRevealAndSuiteVersioning(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Seed a v1.0 scene run with realtime=true
	b := seedRun(t, st, "r-rain-window", "demo", "agy", "model-alpha", 95.0, 92.0)
	b.Meta.SuiteVersion = "1.0"
	_ = st.SaveMeta(b.Dir, b.Meta)
	rt := true
	za := true
	b.Eval.Realtime = &rt
	b.Eval.ZeroAssetOK = &za
	_ = st.SaveEval(b.Dir, *b.Eval)

	// Seed a RealTake camera clip for r-rain-window
	rtDir := filepath.Join(st.RealTakesDir(), "take-001")
	_ = os.MkdirAll(rtDir, 0o755)
	_ = os.WriteFile(filepath.Join(rtDir, "take.mp4"), []byte("real-camera-mp4-bytes"), 0o644)
	takeMeta, _ := json.Marshal(runstore.RealTake{
		ID:           "take-001",
		SuiteVersion: "1.0",
		Task:         "r-rain-window",
		Segment:      "seg_0",
		VideoFile:    "take.mp4",
		CameraInfo:   "Sony A7S III 50mm f/1.8",
	})
	_ = os.WriteFile(filepath.Join(rtDir, "take.json"), takeMeta, 0o644)

	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Request single-clip Reality Test challenge & assert ZERO spoilers!
	resp, err := http.Get(ts.URL + "/api/v1/reality/next?suite=1.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	_, _ = raw.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	lower := strings.ToLower(raw.String())
	for _, leak := range []string{"demo", "model-alpha", "agy", "sony", "take-001", "is_real"} {
		if strings.Contains(lower, leak) {
			t.Fatalf("reality challenge leaked %q: %s", leak, raw.String())
		}
	}
	var ch struct {
		Available    bool   `json:"available"`
		ChallengeID  string `json:"challenge_id"`
		VideoURL     string `json:"video_url"`
		HasRealTakes bool   `json:"has_real_takes"`
	}
	if err := json.Unmarshal(raw.Bytes(), &ch); err != nil || !ch.Available || !ch.HasRealTakes {
		t.Fatalf("unexpected reality challenge: %s", raw.String())
	}

	// 2. Opaque video stream works
	vr, err := http.Get(ts.URL + ch.VideoURL)
	if err != nil || vr.StatusCode != 200 {
		t.Fatalf("reality video stream failed: err=%v status=%v", err, vr)
	}
	_ = vr.Body.Close()

	// 3. Submit Reality Test vote -> reveal works & double-vote blocked (409)
	body, _ := json.Marshal(map[string]any{
		"challenge_id":  ch.ChallengeID,
		"guess":         "real",
		"watch_ms":      10200,
		"giveaway_cue":  "lighting",
		"giveaway_at_s": 3.4,
	})
	vResp, err := http.Post(ts.URL+"/api/v1/reality/vote", "application/json", bytes.NewReader(body))
	if err != nil || vResp.StatusCode != 200 {
		t.Fatalf("reality vote failed: %v %v", err, vResp)
	}
	var rev struct {
		Recorded bool `json:"recorded"`
		IsReal   bool `json:"is_real"`
		Correct  bool `json:"correct"`
	}
	_ = json.NewDecoder(vResp.Body).Decode(&rev)
	_ = vResp.Body.Close()
	if !rev.Recorded {
		t.Fatalf("expected recorded=true, got %+v", rev)
	}
	dupResp, _ := http.Post(ts.URL+"/api/v1/reality/vote", "application/json", bytes.NewReader(body))
	if dupResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate reality vote, got %d", dupResp.StatusCode)
	}
	_ = dupResp.Body.Close()

	// 4. Leaderboard includes Reality reference row + suite versions + total_reality_votes
	lbResp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=1.0&realtime=1")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		ActiveSuite       string                  `json:"active_suite"`
		SuiteVersions     []string                `json:"suite_versions"`
		HasRealTakes      bool                    `json:"has_real_takes"`
		TotalRealityVotes int                     `json:"total_reality_votes"`
		Rows              []server.LeaderboardRow `json:"rows"`
	}
	_ = json.NewDecoder(lbResp.Body).Decode(&lb)
	_ = lbResp.Body.Close()
	if lb.TotalRealityVotes != 1 || !lb.HasRealTakes || len(lb.Rows) != 2 {
		t.Fatalf("unexpected leaderboard: %+v", lb)
	}
	if !lb.Rows[0].IsReality {
		t.Fatalf("expected Reality reference row pinned first, got %+v", lb.Rows[0])
	}
}

func TestEqualWeightSuiteIndexDeduplicationAndCompleteFilter(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedScene := func(task, user, h, model string, fps float64) {
		b := seedRun(t, st, task, user, h, model, fps, 90.0)
		b.Meta.SuiteVersion = "1.0"
		_ = st.SaveMeta(b.Dir, b.Meta)
		rt := fps >= 30
		za := true
		b.Eval.Realtime = &rt
		b.Eval.ZeroAssetOK = &za
		_ = st.SaveEval(b.Dir, *b.Eval)
	}

	// System A ran r-glass-counter TWICE (must NOT double-count!)
	seedScene("r-glass-counter", "demo", "codex", "model-a", 120.0)
	time.Sleep(15 * time.Millisecond)
	seedScene("r-glass-counter", "demo", "codex", "model-a", 140.0)

	// System B ran ALL 5 v1.0 scenes cleanly
	for _, sc := range []string{"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"} {
		seedScene(sc, "demo", "agy", "model-b", 60.0)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	type lbResp struct {
		Mode        string                  `json:"mode"`
		ScenesTotal int                     `json:"scenes_total"`
		Rows        []server.LeaderboardRow `json:"rows"`
	}
	getLB := func(q string) lbResp {
		resp, err := http.Get(ts.URL + "/api/v1/leaderboard?" + q)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out lbResp
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1. All Scenes: equal-weight 5x20% Suite Index
	all := getLB("suite=1.0")
	if all.Mode != "suite_index" || all.ScenesTotal != 5 || len(all.Rows) != 2 {
		t.Fatalf("unexpected All Scenes response: %+v", all)
	}
	if all.Rows[0].Model != "model-b" || all.Rows[0].Score != 4000 || all.Rows[0].ScenesCompleted != 5 || all.Rows[0].ScenesTotal != 5 {
		t.Fatalf("expected 5/5 complete system #1 with 4000, got %+v", all.Rows[0])
	}
	if all.Rows[1].Model != "model-a" || all.Rows[1].Score != 800 || all.Rows[1].ScenesCompleted != 1 || all.Rows[1].AvgSceneScore != 4000 || all.Rows[1].RunsCount != 2 {
		t.Fatalf("expected 1/5 duplicate-run system #2 with Suite Index 800 (avg 4000, 2 runs), got %+v", all.Rows[1])
	}
	if len(all.Rows[1].SceneScores) != 5 || all.Rows[1].SceneScores[1].Label != "R2" || all.Rows[1].SceneScores[1].Runs != 2 || all.Rows[1].SceneScores[1].Score != 4000 {
		t.Fatalf("expected R2 chip deduplicated with runs=2 score=4000, got %+v", all.Rows[1].SceneScores)
	}

	// 2. Single-scene head-to-head: both get full 4,000 pts
	single := getLB("suite=1.0&task=r-glass-counter")
	if single.Mode != "single_scene" || single.ScenesTotal != 1 || len(single.Rows) != 2 {
		t.Fatalf("unexpected single-scene response: %+v", single)
	}
	for _, r := range single.Rows {
		if r.Score != 4000 || r.ScenesCompleted != 1 || r.ScenesTotal != 1 {
			t.Fatalf("expected full 4000 head-to-head score on single scene, got %+v", r)
		}
	}

	// 3. Complete Only filter (5/5)
	comp := getLB("suite=1.0&complete=1")
	if len(comp.Rows) != 1 || comp.Rows[0].Model != "model-b" {
		t.Fatalf("expected only complete 5/5 system, got %+v", comp.Rows)
	}

	// 4. Tier R (3 anchored scenes)
	tierR := getLB("suite=1.0&tier=anchored")
	if tierR.Mode != "tier_index" || tierR.ScenesTotal != 3 || len(tierR.Rows) != 2 {
		t.Fatalf("unexpected Tier R response: %+v", tierR)
	}
	if tierR.Rows[0].Score != 4000 || tierR.Rows[1].Score != 1333 {
		t.Fatalf("expected Tier R scores 4000 vs 1333 (1/3 of 4000), got %d vs %d", tierR.Rows[0].Score, tierR.Rows[1].Score)
	}
}

func TestChunkedSubmissionAndSegmentDeduplication(t *testing.T) {
	srcStore, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := seedRun(t, srcStore, "r-glass-counter", "demo", "claude", "model-c", 0.6, 95.0)
	videoPayload := bytes.Repeat([]byte("chunked-mp4-frame-data-"), 50) // 1,150 bytes -> forces many tiny chunks
	if err := os.WriteFile(filepath.Join(b.Dir, "showcase.mp4"), videoPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.Dir, "segments", "seg_0.mp4"), videoPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.Dir, "screenshots", "cp_0.png"), []byte("png-shot-0"), 0o644); err != nil {
		t.Fatal(err)
	}
	b.Eval.SegmentVideos = []string{"segments/seg_0.mp4"}
	b.Eval.Screenshots = []string{"screenshots/cp_0.png"}
	_ = srcStore.SaveEval(b.Dir, *b.Eval)

	dstStore, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: dstStore, AllowSubmit: true, SubmitToken: "secret-chunk-tok"})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	prevChunk := client.ChunkSize
	client.ChunkSize = 128 // force 9 chunks for showcase.mp4
	defer func() { client.ChunkSize = prevChunk }()

	// Wrong token must fail with 401
	if _, err := client.Submit(ts.URL, "wrong-tok", b); err == nil {
		t.Fatalf("expected 401 on wrong token")
	}

	res, err := client.Submit(ts.URL, "secret-chunk-tok", b)
	if err != nil || !res.OK || res.RunID == "" {
		t.Fatalf("chunked submit failed: err=%v res=%+v", err, res)
	}
	dstDir, err := dstStore.RunDir(res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	gotVid, err := os.ReadFile(filepath.Join(dstDir, "showcase.mp4"))
	if err != nil || !bytes.Equal(gotVid, videoPayload) {
		t.Fatalf("reassembled showcase.mp4 mismatch: err=%v len=%d want=%d", err, len(gotVid), len(videoPayload))
	}
	gotSeg, err := os.ReadFile(filepath.Join(dstDir, "segments", "seg_0.mp4"))
	if err != nil || !bytes.Equal(gotSeg, videoPayload) {
		t.Fatalf("deduplicated seg_0.mp4 mismatch: err=%v len=%d want=%d", err, len(gotSeg), len(videoPayload))
	}
	gotShot, err := os.ReadFile(filepath.Join(dstDir, "screenshots", "cp_0.png"))
	if err != nil || string(gotShot) != "png-shot-0" {
		t.Fatalf("screenshot mismatch: err=%v got=%q", err, string(gotShot))
	}
}

func TestVoterDeduplicationStopsRepeatingAndMarksAllDone(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Seed 2 distinct systems on r-glass-counter (plus a duplicate run of system 1 to verify dedup!)
	seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 190.0, 90.0)
	seedRun(t, st, "r-glass-counter", "demo", "codex", "model-a", 195.0, 91.0)
	seedRun(t, st, "r-glass-counter", "demo", "claude", "model-c", 230.0, 92.0)

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Reality Test: 2 unique clips total (deduplicated from 3 runs). Judge both as voter-1 -> 3rd returns all_done!
	for step := 0; step < 2; step++ {
		resp, err := http.Get(ts.URL + "/api/v1/reality/next?voter=voter-1")
		if err != nil {
			t.Fatal(err)
		}
		var ch struct {
			Available     bool   `json:"available"`
			AllDone       bool   `json:"all_done"`
			ChallengeID   string `json:"challenge_id"`
			TotalClips    int    `json:"total_clips"`
			JudgedByVoter int    `json:"judged_by_voter"`
			Remaining     int    `json:"remaining"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&ch)
		_ = resp.Body.Close()
		if !ch.Available || ch.TotalClips != 2 || ch.JudgedByVoter != step || ch.Remaining != 2-step {
			t.Fatalf("step %d unexpected reality next: %+v", step, ch)
		}
		vb, _ := json.Marshal(map[string]any{"challenge_id": ch.ChallengeID, "guess": "ai", "voter": "voter-1"})
		vr, err := http.Post(ts.URL+"/api/v1/reality/vote", "application/json", bytes.NewReader(vb))
		if err != nil || vr.StatusCode != 200 {
			t.Fatalf("reality vote %d failed: %v %v", step, err, vr)
		}
		_ = vr.Body.Close()
	}
	doneResp, _ := http.Get(ts.URL + "/api/v1/reality/next?voter=voter-1")
	var doneR struct {
		Available bool `json:"available"`
		AllDone   bool `json:"all_done"`
		Remaining int  `json:"remaining"`
	}
	_ = json.NewDecoder(doneResp.Body).Decode(&doneR)
	_ = doneResp.Body.Close()
	if doneR.Available || !doneR.AllDone || doneR.Remaining != 0 {
		t.Fatalf("expected all_done=true after judging all clips, got %+v", doneR)
	}

	// 2. Blind A/B Arena: exactly 1 unique matchup (codex vs claude). Vote once -> 2nd returns all_done!
	pResp, _ := http.Get(ts.URL + "/api/v1/arena/pair?voter=voter-1")
	var p struct {
		Available  bool   `json:"available"`
		PairID     string `json:"pair_id"`
		TotalPairs int    `json:"total_pairs"`
		Remaining  int    `json:"remaining"`
	}
	_ = json.NewDecoder(pResp.Body).Decode(&p)
	_ = pResp.Body.Close()
	if !p.Available || p.TotalPairs != 1 || p.Remaining != 1 {
		t.Fatalf("expected 1 unique arena pair, got %+v", p)
	}
	ab, _ := json.Marshal(map[string]any{"pair_id": p.PairID, "outcome": "A", "voter": "voter-1"})
	avr, err := http.Post(ts.URL+"/api/v1/arena/vote", "application/json", bytes.NewReader(ab))
	if err != nil || avr.StatusCode != 200 {
		t.Fatalf("arena vote failed: %v %v", err, avr)
	}
	_ = avr.Body.Close()

	pDoneResp, _ := http.Get(ts.URL + "/api/v1/arena/pair?voter=voter-1")
	var pDone struct {
		Available bool `json:"available"`
		AllDone   bool `json:"all_done"`
		Remaining int  `json:"remaining"`
	}
	_ = json.NewDecoder(pDoneResp.Body).Decode(&pDone)
	_ = pDoneResp.Body.Close()
	if pDone.Available || !pDone.AllDone || pDone.Remaining != 0 {
		t.Fatalf("expected arena all_done=true after voting on all matchups, got %+v", pDone)
	}
}


func TestHonestScoringCraftVsTuringAndTelemetry(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rCloud := seedRun(t, st, "r-rain-window", "demo", "claude", "claude-sonnet-4", 60.0, 88.0)
	rCloud.Meta.SuiteVersion = "1.0"
	rCloud.Meta.WallSeconds = 600
	rCloud.Meta.Usage = &runstore.UsageInfo{
		InputTokens:  120000,
		OutputTokens: 18000,
		TotalTokens:  138000,
		CostUSD:      1.25,
		CostSource:   "harness",
	}
	if err := st.SaveMeta(rCloud.Dir, rCloud.Meta); err != nil {
		t.Fatal(err)
	}

	rLocal := seedRun(t, st, "r-rain-window", "demo", "omp", "local/Qwen/Qwen4-35B-A3B", 55.0, 82.0)
	rLocal.Meta.SuiteVersion = "1.0"
	rLocal.Meta.WallSeconds = 420
	rLocal.Meta.Usage = &runstore.UsageInfo{
		InputTokens:    95000,
		OutputTokens:   14000,
		TotalTokens:    109000,
		CostUSD:        0.0031,
		CostSource:     "electricity",
		IsLocal:        true,
	}
	rLocal.Meta.Energy = &runstore.EnergyInfo{
		EnergyWh:       20.5,
		AvgWatts:       175.7,
		PeakWatts:      190.2,
		Samples:        100,
		KWhRateUSD:     0.15,
		ElectricityUSD: 0.0031,
		Source:         "power-cmd",
	}
	if err := st.SaveMeta(rLocal.Dir, rLocal.Meta); err != nil {
		t.Fatal(err)
	}

	wfs, err := web.DistFS()
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, WebFS: wfs, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. A/B Compare: pick Clip A as better craft, with BOTH fooled flags FALSE!
	pResp, err := http.Get(ts.URL + "/api/v1/arena/pair?task=r-rain-window&voter=judge-1")
	if err != nil {
		t.Fatal(err)
	}
	var pair struct {
		Available bool   `json:"available"`
		PairID    string `json:"pair_id"`
	}
	_ = json.NewDecoder(pResp.Body).Decode(&pair)
	_ = pResp.Body.Close()
	if !pair.Available {
		t.Fatal("expected available pair")
	}

	ab, _ := json.Marshal(map[string]any{
		"pair_id":  pair.PairID,
		"outcome":  "A",
		"fooled_a": false,
		"fooled_b": false,
		"voter":    "judge-1",
	})
	avr, err := http.Post(ts.URL+"/api/v1/arena/vote", "application/json", bytes.NewReader(ab))
	if err != nil || avr.StatusCode != 200 {
		t.Fatalf("arena vote failed: %v %v", err, avr)
	}
	var avResp struct {
		FooledA bool `json:"fooled_a"`
		FooledB bool `json:"fooled_b"`
		RevealA struct {
			Meta struct {
				Model string `json:"model"`
			} `json:"meta"`
		} `json:"reveal_a"`
		RevealB struct {
			Meta struct {
				Model string `json:"model"`
			} `json:"meta"`
		} `json:"reveal_b"`
	}
	_ = json.NewDecoder(avr.Body).Decode(&avResp)
	_ = avr.Body.Close()
	winnerModel := avResp.RevealA.Meta.Model
	loserModel := avResp.RevealB.Meta.Model

	// 2. Single-Clip 1-5 Realism Ladder: rate BOTH clips as tier 3 (Good 3D / CG, NOT fooled!)
	for step := 0; step < 2; step++ {
		nr, _ := http.Get(ts.URL + "/api/v1/reality/next?task=r-rain-window&voter=judge-1")
		var ch struct {
			Available   bool   `json:"available"`
			ChallengeID string `json:"challenge_id"`
		}
		_ = json.NewDecoder(nr.Body).Decode(&ch)
		_ = nr.Body.Close()
		if !ch.Available {
			t.Fatalf("expected clip at step %d", step)
		}
		vb, _ := json.Marshal(map[string]any{
			"challenge_id": ch.ChallengeID,
			"realism_tier": 3,
			"voter":        "judge-1",
		})
		vr, err := http.Post(ts.URL+"/api/v1/reality/vote", "application/json", bytes.NewReader(vb))
		if err != nil || vr.StatusCode != 200 {
			t.Fatalf("tier vote failed: %v %v", err, vr)
		}
		var vres struct {
			Guess       string `json:"guess"`
			RealismTier int    `json:"realism_tier"`
			Correct     bool   `json:"correct"`
		}
		_ = json.NewDecoder(vr.Body).Decode(&vres)
		_ = vr.Body.Close()
		if vres.Guess != "ai" || vres.RealismTier != 3 || !vres.Correct {
			t.Fatalf("tier 3 must record guess=ai, correct=true (not fooled), got %+v", vres)
		}
	}

	// 3. Query leaderboard for single scene and verify EVERY honest invariant!
	lbResp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=1.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		Rows []struct {
			Model          string  `json:"model"`
			Provider       string  `json:"provider"`
			IsLocal        bool    `json:"is_local"`
			ScoreCraft     int     `json:"score_craft"`
			ScoreTuring    int     `json:"score_turing"`
			AvgRealismTier float64 `json:"avg_realism_tier"`
			FoolingRate    float64 `json:"fooling_rate"`
			FooledCount    int     `json:"fooled_count"`
			Wins           int     `json:"wins"`
			Losses         int     `json:"losses"`
			AvgCostUSD     float64 `json:"avg_cost_usd"`
			HasCost        bool    `json:"has_cost"`
			AvgEnergyWh    float64 `json:"avg_energy_wh"`
			HasEnergy      bool    `json:"has_energy"`
		} `json:"rows"`
	}
	_ = json.NewDecoder(lbResp.Body).Decode(&lb)
	_ = lbResp.Body.Close()
	if len(lb.Rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(lb.Rows))
	}
	byModel := map[string]int{}
	for i, r := range lb.Rows {
		byModel[r.Model] = i
		// Neither model should EVER have fooling > 0 or Turing > 0!
		if r.FoolingRate != 0 || r.FooledCount != 0 || r.ScoreTuring != 0 {
			t.Fatalf("model %s wrongly marked fooled: rate=%.1f count=%d turing=%d", r.Model, r.FoolingRate, r.FooledCount, r.ScoreTuring)
		}
		if r.AvgRealismTier != 3.0 {
			t.Fatalf("model %s expected avg_realism_tier=3.0, got %.2f", r.Model, r.AvgRealismTier)
		}
	}
	winRow := lb.Rows[byModel[winnerModel]]
	loseRow := lb.Rows[byModel[loserModel]]
	if winRow.ScoreCraft <= loseRow.ScoreCraft {
		t.Fatalf("A/B winner (%d) should have higher craft score than loser (%d)", winRow.ScoreCraft, loseRow.ScoreCraft)
	}
	// Loser has 0 wins & 1 loss, so craft must come ONLY from tier 3 (=1000 pts), zero free arena points!
	if loseRow.ScoreCraft != 1000 {
		t.Fatalf("loser expected exactly 1000 craft pts (tier 3 only, 0 from losing A/B), got %d", loseRow.ScoreCraft)
	}

	cloudRow := lb.Rows[byModel["claude-sonnet-4"]]
	localRow := lb.Rows[byModel["local/Qwen/Qwen4-35B-A3B"]]
	if cloudRow.Provider != "Anthropic" || cloudRow.IsLocal || !cloudRow.HasCost || cloudRow.AvgCostUSD != 1.25 {
		t.Fatalf("unexpected cloud telemetry row: %+v", cloudRow)
	}
	if localRow.Provider != "Alibaba" || !localRow.IsLocal || !localRow.HasEnergy || localRow.AvgEnergyWh != 20.5 {
		t.Fatalf("unexpected local telemetry row: %+v", localRow)
	}

	// 4. Verify deployment=local filter returns only the local model
	locResp, _ := http.Get(ts.URL + "/api/v1/leaderboard?suite=1.0&deployment=local")
	var locLB struct {
		Rows []struct{ Model string `json:"model"` } `json:"rows"`
	}
	_ = json.NewDecoder(locResp.Body).Decode(&locLB)
	_ = locResp.Body.Close()
	if len(locLB.Rows) != 1 || locLB.Rows[0].Model != "local/Qwen/Qwen4-35B-A3B" {
		t.Fatalf("deployment=local filter failed: %+v", locLB.Rows)
	}
}


func TestSystemKeyMergesRedundantEffortSuffix(t *testing.T) {
	a := runstore.RunMeta{User: "u", Harness: "agy", Model: "model-alpha-high", Effort: ""}
	b := runstore.RunMeta{User: "u", Harness: "agy", Model: "model-alpha-high", Effort: "high"}
	c := runstore.RunMeta{User: "u", Harness: "codex", Model: "model-beta", Effort: "high"}
	d := runstore.RunMeta{User: "u", Harness: "codex", Model: "model-beta", Effort: "xhigh"}

	if a.SystemKey() != b.SystemKey() {
		t.Fatalf("expected redundant trailing effort to merge: %q vs %q", a.SystemKey(), b.SystemKey())
	}
	if c.SystemKey() == d.SystemKey() {
		t.Fatalf("expected distinct efforts to stay separate: %q vs %q", c.SystemKey(), d.SystemKey())
	}
}

func TestSuiteV2SpeedOrchestrationScoringAndIsolation(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	seed := func(suiteVer, model string, passed bool, wallS float64, orch *runstore.OrchestrationInfo) string {
		id, dir, err := store.NewRunDir("r-rain-window", "omp", model)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveMeta(dir, runstore.RunMeta{
			ID:            id,
			Task:          "r-rain-window",
			SuiteVersion:  suiteVer,
			User:          "tester",
			Harness:       "omp",
			Model:         model,
			StartedAt:     time.Now().UTC(),
			EndedAt:       time.Now().UTC(),
			WallSeconds:   wallS,
			Orchestration: orch,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveEval(dir, runstore.EvalReport{
			RunID:        id,
			Task:         "r-rain-window",
			SuiteVersion: suiteVer,
			Passed:       passed,
			AvgFPS:       60.0,
			Realtime:     &rt,
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	seed("1.0", "model-v1-baseline", true, 180.0, nil)
	v2PassID := seed("2.0", "model-v2-swarm-pass", true, 180.0, &runstore.OrchestrationInfo{
		SuiteID:              "suite-test",
		SuiteConcurrency:     5,
		SuiteWallSeconds:     210.0,
		SubagentsSpawned:     4,
		MaxParallelSubagents: 4,
		ParallelToolBatches:  3,
		ModularFilesCreated:  5,
		EffectiveTokPerSec:   142.5,
		Source:               "omp",
	})
	seed("2.0", "model-v2-fast-fail", false, 45.0, &runstore.OrchestrationInfo{
		SuiteID:              "suite-fail",
		SuiteConcurrency:     5,
		SubagentsSpawned:     4,
		MaxParallelSubagents: 4,
		ParallelToolBatches:  3,
		ModularFilesCreated:  4,
		Source:               "omp",
	})

	srv := server.New(server.Options{Store: store})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. v1.0 leaderboard is strictly isolated & uses frozen v1.0 weights (Gate=2500, Perf=1500, Speed=0, Orch=0)
	resp1, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=1.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	var lb1 struct {
		SuiteVersions []string                `json:"suite_versions"`
		Rows          []server.LeaderboardRow `json:"rows"`
	}
	_ = json.NewDecoder(resp1.Body).Decode(&lb1)
	_ = resp1.Body.Close()
	if len(lb1.Rows) != 1 || lb1.Rows[0].Model != "model-v1-baseline" {
		t.Fatalf("v1.0 isolation failed: %+v", lb1.Rows)
	}
	if lb1.Rows[0].ScoreGate != 2500 || lb1.Rows[0].ScorePerf != 1500 || lb1.Rows[0].ScoreSpeed != 0 || lb1.Rows[0].ScoreOrch != 0 || lb1.Rows[0].Score != 4000 {
		t.Fatalf("v1.0 scoring drifted: %+v", lb1.Rows[0])
	}

	// 2. v2.0 leaderboard (RFC v2.2) awards Gate=1700 + Perf=800 + Speed=350 (unjudged qualW=0.35, 180s) +
	// Efficiency=122 (unknown cloud cost=$1.00 fallback, qualW=0.35) + Orch=0 = 2972 on pass, and 0 Gate/Speed/Efficiency/Orch on fail!
	resp2, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	var lb2 struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	_ = json.NewDecoder(resp2.Body).Decode(&lb2)
	_ = resp2.Body.Close()
	if len(lb2.Rows) != 2 {
		t.Fatalf("expected 2 v2.0 rows, got %d", len(lb2.Rows))
	}
	passRow := lb2.Rows[0]
	failRow := lb2.Rows[1]
	if passRow.Model != "model-v2-swarm-pass" || passRow.ScoreGate != 1700 || passRow.ScorePerf != 800 ||
		passRow.ScoreSpeed != 350 || passRow.ScoreEfficiency != 122 || passRow.ScoreOrch != 0 || passRow.Score != 2972 {
		t.Fatalf("unexpected v2.0 passing row score: %+v", passRow)
	}
	if passRow.AvgSubagents != 4 || passRow.MaxParallelSubagents != 4 || passRow.AvgModularFiles != 5 || passRow.SuiteWallS != 210 {
		t.Fatalf("unexpected v2.0 orchestration telemetry: %+v", passRow)
	}
	if failRow.Model != "model-v2-fast-fail" || failRow.ScoreGate != 0 || failRow.ScoreSpeed != 0 || failRow.ScoreEfficiency != 0 || failRow.ScoreOrch != 0 {
		t.Fatalf("failing v2.0 run must receive 0 gate, 0 speed, 0 efficiency & 0 orch points, got: %+v", failRow)
	}

	// 3. RunDetail exposes v2.2 gate, perf, speed, efficiency & orch=0 breakdown
	detResp, err := http.Get(ts.URL + "/api/v1/runs/" + v2PassID)
	if err != nil {
		t.Fatal(err)
	}
	var det struct {
		Score struct {
			Total           int `json:"total"`
			Gate            int `json:"gate"`
			Perf            int `json:"perf"`
			Speed           int `json:"speed"`
			ScoreEfficiency int `json:"score_efficiency"`
			Orch            int `json:"orch"`
		} `json:"score"`
	}
	_ = json.NewDecoder(detResp.Body).Decode(&det)
	_ = detResp.Body.Close()
	if det.Score.Total != 2972 || det.Score.Gate != 1700 || det.Score.Perf != 800 ||
		det.Score.Speed != 350 || det.Score.ScoreEfficiency != 122 || det.Score.Orch != 0 {
		t.Fatalf("unexpected v2 RunDetail score: %+v", det.Score)
	}
}

func TestRecipeLeaderboardCompetitionAndPatchAttach(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	seedRun := func(rec *runstore.RecipeInfo, wallS float64) string {
		id, dir, err := store.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveMeta(dir, runstore.RunMeta{
			ID:           id,
			Task:         "r-rain-window",
			SuiteVersion: "2.0",
			User:         "tester",
			Harness:      "omp",
			Model:        "Qwen/Qwen4-35B-A3B",
			StartedAt:    time.Now().UTC(),
			EndedAt:      time.Now().UTC(),
			WallSeconds:  wallS,
			Recipe:       rec,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveEval(dir, runstore.EvalReport{
			RunID:        id,
			Task:         "r-rain-window",
			SuiteVersion: "2.0",
			Passed:       true,
			AvgFPS:       60.0,
			Realtime:     &rt,
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	strataRec := &runstore.RecipeInfo{
		ID:              "qwen4/strata-6x131k",
		Badge:           "Strata v0.2.28 · UD-IQ4_XS · Q4_0 KV · 6×131K",
		Engine:          "Strata",
		HardwareGPUs:    "2× RTX 4060 Ti 16GB",
		HardwareVRAMGiB: 32,
		AgentPrompt:     "Deploy Strata 6x131K",
	}
	sglangRec := &runstore.RecipeInfo{
		ID:           "qwen4/sglang-nvfp4",
		Badge:        "SGLang NVFP4 · Vision · FP8 KV · 80K×16",
		Engine:       "SGLang",
		HardwareGPUs: "2× RTX 4060 Ti 16GB",
		AgentPrompt:  "Deploy SGLang NVFP4",
	}

	_ = seedRun(strataRec, 240)
	bareID := seedRun(nil, 360)

	srv := server.New(server.Options{Store: store, AllowSubmit: true, SubmitToken: "secret-tok"})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unauthorized PATCH is rejected with 401
	reqUnauth, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/submissions/"+bareID+"/recipe", bytes.NewReader([]byte(`{"id":"x"}`)))
	respUnauth, err := http.DefaultClient.Do(reqUnauth)
	if err != nil {
		t.Fatal(err)
	}
	_ = respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", respUnauth.StatusCode)
	}

	// 2. Authorized PATCH retroactively stamps sglangRec onto bareID in-place
	payload, _ := json.Marshal(sglangRec)
	reqOK, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/submissions/"+bareID+"/recipe", bytes.NewReader(payload))
	reqOK.Header.Set("Authorization", "Bearer secret-tok")
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on PATCH, got %d", respOK.StatusCode)
	}

	// Verify local store updated Hardware.GPU and Recipe
	updated, err := store.Load(bareID)
	if err != nil || updated.Meta.Recipe == nil || updated.Meta.Recipe.ID != sglangRec.ID || updated.Meta.Hardware.GPU != "2× RTX 4060 Ti 16GB" {
		t.Fatalf("patched run meta mismatch: %+v, err=%v", updated.Meta, err)
	}

	// 3. Same model with two different recipes competes as 2 distinct rows on the leaderboard
	lbResp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	_ = json.NewDecoder(lbResp.Body).Decode(&lb)
	_ = lbResp.Body.Close()
	if len(lb.Rows) != 2 {
		t.Fatalf("expected 2 competing recipe rows for same model, got %d: %+v", len(lb.Rows), lb.Rows)
	}
	if lb.Rows[0].Recipe == nil || lb.Rows[1].Recipe == nil || lb.Rows[0].Recipe.ID == lb.Rows[1].Recipe.ID {
		t.Fatalf("expected distinct recipes on rows: %+v", lb.Rows)
	}
}

func TestLegacyEconomicsRedirectsToAlexandria(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: store})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	noFollow := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	for _, path := range []string{"/gpu", "/calculator", "/economics"} {
		resp, err := noFollow.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("GET %s: expected 302, got %d", path, resp.StatusCode)
		}
		if loc := resp.Header.Get("Location"); loc != "https://github.com/automagik-si/alexandria" {
			t.Fatalf("GET %s: unexpected redirect Location %q", path, loc)
		}
	}

	t.Setenv("REALISM_BENCH_ALEXANDRIA_CALCULATOR_URL", "https://automagik.si/alexandria/gpu")
	resp, err := noFollow.Get(ts.URL + "/gpu")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != "https://automagik.si/alexandria/gpu" {
		t.Fatalf("expected overridden redirect Location, got %q", loc)
	}

	// Removed Alexandria-owned JSON proxies must return 404 JSON (never SPA HTML).
	for _, path := range []string{"/api/v1/gpu-economics", "/api/v1/recipes"} {
		r, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: expected 404 after split, got %d", path, r.StatusCode)
		}
	}
}

func TestPrivacyRedirectAndToastBundle(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wfs, err := web.DistFS()
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: store, WebFS: wfs})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	noFollow := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	const want = "https://automagik.si/privacy/"
	for _, path := range []string{"/privacy", "/privacy/"} {
		resp, err := noFollow.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("GET %s: expected 302, got %d", path, resp.StatusCode)
		}
		if loc := resp.Header.Get("Location"); loc != want {
			t.Fatalf("GET %s: unexpected redirect Location %q", path, loc)
		}
	}

	// The embedded SPA bundle must ship the privacy toast and its policy link.
	var bundle strings.Builder
	err = fs.WalkDir(wfs, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !(strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".html")) {
			return nil
		}
		b, err := fs.ReadFile(wfs, path)
		if err != nil {
			return err
		}
		bundle.Write(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"automagik_privacy_notice_v1", want} {
		if !strings.Contains(bundle.String(), needle) {
			t.Fatalf("embedded web bundle is missing %q", needle)
		}
	}
}

func TestPublicPrivacySanitizationOnSubmitAndRead(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: store, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	rt := true
	meta := runstore.RunMeta{
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "tester",
		Harness:      "omp",
		Model:        "privatehost/Qwen/Qwen4-35B-A3B",
		Effort:       "high",
		Command:      "omp --profile secret --model privatehost/Qwen/Qwen4-35B-A3B -p prompt",
		WallSeconds:  240,
		Usage:        &runstore.UsageInfo{IsLocal: true},
	}
	ev := runstore.EvalReport{
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		Passed:       true,
		AvgFPS:       60,
		Realtime:     &rt,
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mb, _ := json.Marshal(meta)
	eb, _ := json.Marshal(ev)
	_ = mw.WriteField("meta", string(mb))
	_ = mw.WriteField("eval", string(eb))
	_ = mw.Close()

	resp, err := http.Post(ts.URL+"/api/v1/submissions", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	var sub struct {
		RunID string `json:"run_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sub)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
	if strings.Contains(sub.RunID, "privatehost") {
		t.Fatalf("submitted run_id leaked private host alias: %q", sub.RunID)
	}

	// Verify /api/v1/runs/<id> returns canonical model and empty command.
	dr, err := http.Get(ts.URL + "/api/v1/runs/" + sub.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var detail struct {
		Meta runstore.RunMeta `json:"meta"`
	}
	_ = json.NewDecoder(dr.Body).Decode(&detail)
	_ = dr.Body.Close()
	if detail.Meta.Model != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("expected canonical model Qwen/Qwen4-35B-A3B, got %q", detail.Meta.Model)
	}
	if detail.Meta.Command != "" {
		t.Fatalf("expected command omitted from public run detail, got %q", detail.Meta.Command)
	}

	// Verify /api/v1/leaderboard exposes canonical model and host-neutral system_key.
	lr, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	_ = json.NewDecoder(lr.Body).Decode(&lb)
	_ = lr.Body.Close()
	if len(lb.Rows) != 1 {
		t.Fatalf("expected 1 leaderboard row, got %d", len(lb.Rows))
	}
	if lb.Rows[0].Model != "Qwen/Qwen4-35B-A3B" || strings.Contains(lb.Rows[0].SystemKey, "privatehost") {
		t.Fatalf("leaderboard row leaked private host alias: %+v", lb.Rows[0])
	}
}

func TestJudgePatchAttachAndLeaderboardAvg(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	runID, dir, err := store.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(dir, runstore.RunMeta{
		ID:           runID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "tester",
		Harness:      "omp",
		Model:        "Qwen/Qwen4-35B-A3B",
		WallSeconds:  300,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEval(dir, runstore.EvalReport{
		RunID:        runID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		Passed:       true,
		AvgFPS:       120,
		Realtime:     &rt,
	}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: store, AllowSubmit: true, SubmitToken: "judge-tok"})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	jr := &runstore.JudgeReport{
		JudgeHarness: "claude",
		JudgeModel:   "claude-sonnet-5-5",
		Overall:      78.5,
		Summary:      "Strong refraction and condensation droplets; headlight glare slightly flat.",
		Criteria: []runstore.CriterionScore{
			{ID: "photorealism", Score: 7.8, Notes: "Convincing glass wet trails"},
		},
	}

	// 1. Unauthorized PATCH rejected with 401
	if err := client.AttachJudge(ts.URL, "wrong-tok", runID, jr); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error with wrong token, got %v", err)
	}

	// 2. Invalid overall > 100 rejected with 400
	bad := &runstore.JudgeReport{JudgeHarness: "claude", Overall: 150, Summary: "invalid"}
	if err := client.AttachJudge(ts.URL, "judge-tok", runID, bad); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected 400 for out-of-range overall, got %v", err)
	}

	// 3. Authorized PATCH attaches judge.json in-place without duplicating runs
	if err := client.AttachJudge(ts.URL, "judge-tok", runID, jr); err != nil {
		t.Fatalf("AttachJudge failed: %v", err)
	}

	// Verify /api/v1/runs/<id> returns attached judge with canonical run_id
	dr, err := http.Get(ts.URL + "/api/v1/runs/" + runID)
	if err != nil {
		t.Fatal(err)
	}
	var detail struct {
		Judge *runstore.JudgeReport `json:"judge"`
	}
	_ = json.NewDecoder(dr.Body).Decode(&detail)
	_ = dr.Body.Close()
	if detail.Judge == nil || detail.Judge.Overall != 78.5 || detail.Judge.RunID != runID {
		t.Fatalf("unexpected judge in run detail: %+v", detail.Judge)
	}

	// Verify leaderboard has 1 row (no duplication), avg_judge_score populated, and human craft stays 0
	lr, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	_ = json.NewDecoder(lr.Body).Decode(&lb)
	_ = lr.Body.Close()
	if len(lb.Rows) != 1 {
		t.Fatalf("expected exactly 1 leaderboard row (no duplication), got %d", len(lb.Rows))
	}
	if lb.Rows[0].AvgJudgeScore != 78.5 || lb.Rows[0].JudgeModel != "claude-sonnet-5-5" {
		t.Fatalf("expected avg_judge_score=78.5 and judge_model=claude-sonnet-5-5, got %.1f / %q", lb.Rows[0].AvgJudgeScore, lb.Rows[0].JudgeModel)
	}
	if len(lb.Rows[0].SceneScores) != 1 || lb.Rows[0].SceneScores[0].JudgeScore != 78.5 {
		t.Fatalf("expected per-scene judge_score=78.5, got %+v", lb.Rows[0].SceneScores)
	}
	// Under RFC v2.2, an independent judge report seeds Visual Craft as a cold-start prior
	// (78.5/100 * 3000 = 2355, craft_source="judge"), while Turing remains strictly 0 with 0 human votes.
	if lb.Rows[0].ScoreCraft != 2355 || lb.Rows[0].CraftSource != "judge" || lb.Rows[0].ScoreTuring != 0 || lb.Rows[0].ScoreHuman != 2355 {
		t.Fatalf("expected v2.2 judge craft prior=2355 (source=judge) and turing=0, got craft=%d source=%q turing=%d human=%d",
			lb.Rows[0].ScoreCraft, lb.Rows[0].CraftSource, lb.Rows[0].ScoreTuring, lb.Rows[0].ScoreHuman)
	}
}

// seedSuiteRun stores a minimal run (meta + eval) for task in the given suite version.
func seedSuiteRun(t *testing.T, st *runstore.Store, task, suite, model string, rec *runstore.RecipeInfo, usage *runstore.UsageInfo, ev runstore.EvalReport) string {
	t.Helper()
	id, dir, err := st.NewRunDir(task, "omp", model)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{
		ID:           id,
		Task:         task,
		SuiteVersion: suite,
		User:         "tester",
		Harness:      "omp",
		Model:        model,
		StartedAt:    time.Now().UTC(),
		EndedAt:      time.Now().UTC(),
		WallSeconds:  300,
		Usage:        usage,
		Recipe:       rec,
	}); err != nil {
		t.Fatal(err)
	}
	ev.RunID = id
	ev.Task = task
	ev.SuiteVersion = suite
	if err := st.SaveEval(dir, ev); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTasksEndpointSuiteFilter(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const task = "r-rain-window"
	for i := 0; i < 2; i++ {
		seedSuiteRun(t, st, task, "2.0", "Qwen/Qwen4-35B-A3B", nil, nil, runstore.EvalReport{Passed: true})
	}
	for i := 0; i < 3; i++ {
		seedSuiteRun(t, st, task, "1.0", "Qwen/Qwen4-35B-A3B", nil, nil, runstore.EvalReport{Passed: true})
	}
	// A custom (non-catalog) task with only a 1.0 run and only a 2.0 real take.
	const custom = "zz-custom-scene"
	seedSuiteRun(t, st, custom, "1.0", "Qwen/Qwen4-35B-A3B", nil, nil, runstore.EvalReport{Passed: true})
	takes := []struct{ id, suite, task string }{{"take-2.0", "2.0", task}, {"take-1.0", "1.0", task}, {"take-custom", "2.0", custom}}
	for i, tk := range takes {
		rtDir := filepath.Join(st.RealTakesDir(), tk.id)
		if err := os.MkdirAll(rtDir, 0o755); err != nil {
			t.Fatal(err)
		}
		take, _ := json.Marshal(runstore.RealTake{ID: tk.id, SuiteVersion: tk.suite, Task: tk.task, VideoFile: "take.mp4", AddedAt: time.Now().UTC().Add(time.Duration(i) * time.Second)})
		if err := os.WriteFile(filepath.Join(rtDir, "take.json"), take, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	type tasksResp struct {
		SuiteVersion string `json:"suite_version"`
		Tasks        []struct {
			ID           string `json:"id"`
			Kind         string `json:"kind"`
			SuiteVersion string `json:"suite_version"`
			Runs         int    `json:"runs"`
			RealTakes    int    `json:"real_takes"`
		} `json:"tasks"`
	}
	cases := []struct {
		query           string
		wantSuite       string
		wantRuns        int
		wantTakes       int
		wantCustom      bool
		wantCustomSuite string
		wantCustomRuns  int
		wantCustomTakes int
	}{
		{"", "2.0", 2, 1, true, "2.0", 0, 1},
		{"?suite=2.0", "2.0", 2, 1, true, "2.0", 0, 1},
		{"?suite=1.0", "1.0", 3, 1, true, "1.0", 1, 0},
		{"?suite=v2", "2.0", 2, 1, true, "2.0", 0, 1},
		{"?suite=v1", "1.0", 3, 1, true, "1.0", 1, 0},
		{"?suite=all", "all", 5, 2, true, "all", 1, 1},
		{"?suite=ALL", "all", 5, 2, true, "all", 1, 1},
	}
	for _, q := range []string{"9.9", "v", "V"} {
		bad, err := http.Get(ts.URL + "/api/v1/tasks?suite=" + q)
		if err != nil {
			t.Fatal(err)
		}
		_ = bad.Body.Close()
		if bad.StatusCode != http.StatusBadRequest {
			t.Fatalf("tasks?suite=%s: status %d, want 400", q, bad.StatusCode)
		}
	}
	for _, tc := range cases {
		resp, err := http.Get(ts.URL + "/api/v1/tasks" + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		var got tasksResp
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got.SuiteVersion != tc.wantSuite {
			t.Fatalf("tasks%s: suite_version = %q, want %q", tc.query, got.SuiteVersion, tc.wantSuite)
		}
		found, foundCustom := false, false
		for _, it := range got.Tasks {
			if it.ID == custom {
				foundCustom = true
				if it.Kind != "custom" || it.SuiteVersion != tc.wantCustomSuite || it.Runs != tc.wantCustomRuns || it.RealTakes != tc.wantCustomTakes {
					t.Fatalf("tasks%s: custom %+v, want suite=%q runs=%d real_takes=%d", tc.query, it, tc.wantCustomSuite, tc.wantCustomRuns, tc.wantCustomTakes)
				}
				continue
			}
			if it.Kind == "custom" {
				continue
			}
			if it.SuiteVersion != tc.wantSuite {
				t.Fatalf("tasks%s: item %s suite_version = %q, want %q", tc.query, it.ID, it.SuiteVersion, tc.wantSuite)
			}
			if it.ID != task {
				continue
			}
			found = true
			if it.Runs != tc.wantRuns || it.RealTakes != tc.wantTakes {
				t.Fatalf("tasks%s: %s runs=%d real_takes=%d, want runs=%d real_takes=%d", tc.query, task, it.Runs, it.RealTakes, tc.wantRuns, tc.wantTakes)
			}
		}
		if !found {
			t.Fatalf("tasks%s: task %s missing from %+v", tc.query, task, got.Tasks)
		}
		if foundCustom != tc.wantCustom {
			t.Fatalf("tasks%s: custom task present=%v, want %v (%+v)", tc.query, foundCustom, tc.wantCustom, got.Tasks)
		}
	}
}

func TestLeaderboardRecipeModelCanonicalizesRouteAliases(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	usage := &runstore.UsageInfo{IsLocal: true}
	pass := runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt}
	swarm := &runstore.RecipeInfo{ID: "qwen4/alex-swarm", Model: "Qwen/Qwen4-35B-A3B", Engine: "Strata"}
	bench := &runstore.RecipeInfo{ID: "qwen4/strata-fp16", Model: "Qwen/Qwen4-35B-A3B", Engine: "Strata"}
	seedSuiteRun(t, st, "r-rain-window", "2.0", "local/alex-swarm", swarm, usage, pass)
	seedSuiteRun(t, st, "r-rain-window", "2.0", "local/qwen4-bench-strata-fp16", bench, usage, pass)

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	recipes := map[string]bool{}
	for _, row := range lb.Rows {
		if row.IsReality {
			continue
		}
		if row.Model != "Qwen/Qwen4-35B-A3B" || row.Provider != "Alibaba" {
			t.Fatalf("expected Qwen/Qwen4-35B-A3B by Alibaba, got model=%q provider=%q (%s)", row.Model, row.Provider, row.SystemKey)
		}
		if strings.Contains(row.SystemKey, "alex-swarm /") || strings.Contains(row.SystemKey, "qwen4-bench") {
			t.Fatalf("route alias leaked into system key: %q", row.SystemKey)
		}
		if row.Recipe == nil {
			t.Fatalf("expected recipe on row %q", row.SystemKey)
		}
		recipes[row.Recipe.ID] = true
	}
	if len(recipes) != 2 || !recipes[swarm.ID] || !recipes[bench.ID] {
		t.Fatalf("expected one row per recipe (%s, %s), got %+v", swarm.ID, bench.ID, lb.Rows)
	}
}

func TestSceneScoreFailureReason(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	longReason := "build failed (exit 1):\n  " + strings.Repeat("npm ERR! missing peer dependency three@0.170 ", 6) + "\nsee log"
	failID := seedSuiteRun(t, st, "r-rain-window", "2.0", "deepseek/deepseek-flash", nil, nil,
		runstore.EvalReport{Passed: false, FailureReason: longReason})
	passID := seedSuiteRun(t, st, "r-rain-window", "2.0", "openai/gpt-6.2-sol", nil, nil,
		runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt, FailureReason: "stale reason that must not surface"})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	seen := map[string]bool{}
	for _, row := range lb.Rows {
		for _, ss := range row.SceneScores {
			switch ss.RunID {
			case failID:
				seen[failID] = true
				if ss.Passed {
					t.Fatalf("expected failing scene for %s", failID)
				}
				if ss.FailureReason == "" || strings.Contains(ss.FailureReason, "\n") {
					t.Fatalf("expected single-line failure_reason, got %q", ss.FailureReason)
				}
				if n := len([]rune(ss.FailureReason)); n > 140 {
					t.Fatalf("failure_reason has %d runes, want <= 140: %q", n, ss.FailureReason)
				}
				if ss.FailureReason != "build failed (exit 1)" {
					t.Fatalf("unexpected failure_reason summary %q", ss.FailureReason)
				}
			case passID:
				seen[passID] = true
				if !ss.Passed || ss.FailureReason != "" {
					t.Fatalf("passing scene must not carry failure_reason: %+v", ss)
				}
			}
		}
	}
	if !seen[failID] || !seen[passID] {
		t.Fatalf("expected scene scores for both runs, got %+v", lb.Rows)
	}
}

func TestLeaderboardModelFilterMatchesPublicModel(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	usage := &runstore.UsageInfo{IsLocal: true}
	pass := runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt}
	swarm := &runstore.RecipeInfo{ID: "qwen4/alex-swarm", Model: "Qwen/Qwen4-35B-A3B", Engine: "Strata"}
	seedSuiteRun(t, st, "r-rain-window", "2.0", "local/alex-swarm", swarm, usage, pass)
	seedSuiteRun(t, st, "r-rain-window", "2.0", "deepseek/deepseek-flash", nil, nil, pass)

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, q := range []string{"Qwen/Qwen4-35B-A3B", "alex-swarm"} {
		resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&model=" + q)
		if err != nil {
			t.Fatal(err)
		}
		var lb struct {
			Rows []server.LeaderboardRow `json:"rows"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		n := 0
		for _, row := range lb.Rows {
			if row.IsReality {
				continue
			}
			n++
			if row.Model != "Qwen/Qwen4-35B-A3B" || row.Recipe == nil || row.Recipe.ID != swarm.ID {
				t.Fatalf("model=%s: unexpected row model=%q recipe=%+v", q, row.Model, row.Recipe)
			}
		}
		if n != 1 {
			t.Fatalf("model=%s: expected exactly the recipe row, got %d rows: %+v", q, n, lb.Rows)
		}
	}
}

func TestSceneScoreFailureReasonScrubsPaths(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{
		"deepseek/deepseek-flash": "open /home/alice/.realism-bench/runs/r-rain-window/run-1/realism.json: no such file or directory",
		"openai/gpt-6.2-sol":      "page error: ENOENT: no such file or directory, open '/Users/bob/workspace/acme-game/dist/index.html'",
		"google/gemini-4-pro":     `build failed in C:\Users\carol\workspace\scene\dist: exit 1 (log ~/build.log, tmp /tmp/vite-123/out.js)`,
	}
	ids := map[string]string{}
	for model, reason := range reasons {
		ids[seedSuiteRun(t, st, "r-rain-window", "2.0", model, nil, nil, runstore.EvalReport{Passed: false, FailureReason: reason})] = model
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0")
	if err != nil {
		t.Fatal(err)
	}
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	forbidden := []string{"alice", "bob", "carol", "/home", "/Users", "Users", "workspace", ".realism-bench", "acme-game", "/tmp", "build.log", `C:\`}
	seen := 0
	for _, row := range lb.Rows {
		for _, ss := range row.SceneScores {
			model, ok := ids[ss.RunID]
			if !ok {
				continue
			}
			seen++
			if model == "deepseek/deepseek-flash" && ss.FailureReason != "missing lmark.json" {
				t.Fatalf("missing-config reason = %q", ss.FailureReason)
			}
			if !ss.Evaluated || ss.Passed {
				t.Fatalf("expected evaluated failing scene, got %+v", ss)
			}
			if want := map[string]string{"openai/gpt-6.2-sol": "page error", "google/gemini-4-pro": "evaluation check failed"}[model]; want != "" && ss.FailureReason != want {
				t.Fatalf("%s failure_reason = %q, want %q", model, ss.FailureReason, want)
			}
			for _, f := range forbidden {
				if strings.Contains(ss.FailureReason, f) {
					t.Fatalf("failure_reason leaks %q: %q", f, ss.FailureReason)
				}
			}
		}
	}
	if seen != len(ids) {
		t.Fatalf("expected %d failing scenes, saw %d", len(ids), seen)
	}
}

func getLeaderboard(t *testing.T, url string) []server.LeaderboardRow {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
		t.Fatal(err)
	}
	return lb.Rows
}

func TestSummarizePublicFailureNeverLeaksPathsOrCommands(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	unicodeReason := "rendered page appears blank:\n" + strings.Repeat("ñandú 🌧️ chuva\tforte ", 20)
	cases := []struct {
		name      string
		ev        runstore.EvalReport
		want      string
		forbidden []string
	}{
		{
			name: "real missing config with spaces",
			ev:   runstore.EvalReport{FailureReason: "invalid realism.json/lmark.json: open /tmp/Foo Workspace/runs/r-rain-window/real-error/workspace/lmark.json: no such file or directory"},
			want: "missing lmark.json",
		},
		{
			name: "bare open error with spaces",
			ev:   runstore.EvalReport{FailureReason: "open /tmp/Foo Workspace/runs/r-rain-window/real-error/workspace/lmark.json: no such file or directory"},
			want: "missing lmark.json",
		},
		{
			name: "invalid config",
			ev:   runstore.EvalReport{FailureReason: `invalid lmark.json: invalid character '}' in /home/alice/scene/lmark.json`},
			want: "invalid lmark.json",
		},
		{
			name:      "windows go path error with spaces",
			ev:        runstore.EvalReport{FailureReason: `page error: stat C:\Users\Jane Doe\My Projects\scene\dist\index.html: access denied`},
			want:      "page error: stat <path>: access denied",
			forbidden: []string{"Jane", "Doe", "Projects"},
		},
		{
			name:      "browser eval error collapses to operation",
			ev:        runstore.EvalReport{FailureReason: `browser eval error: stat C:\Users\Jane Doe\My Projects\scene\dist\index.html: access denied`},
			want:      "browser eval error",
			forbidden: []string{"Jane", "Doe", "Projects"},
		},
		{
			name:      "zero-status serve timeout",
			ev:        runstore.EvalReport{FailureReason: "serve did not reach HTTP 200 (status=0, err=context deadline exceeded): npm run build --profile review-profile"},
			want:      "serve failed",
			forbidden: []string{"npm", "review-profile", "deadline"},
		},
		{
			name:      "nonzero-status serve timeout without structured status",
			ev:        runstore.EvalReport{FailureReason: "serve did not reach HTTP 200 (status=503, err=<nil>): node /srv/app/server.js --profile review-profile"},
			want:      "serve returned HTTP 503",
			forbidden: []string{"node", "review-profile"},
		},
		{
			name:      "start serve",
			ev:        runstore.EvalReport{FailureReason: `start serve: exec: "vite": executable file not found in $PATH`},
			want:      "serve failed",
			forbidden: []string{"vite", "PATH"},
		},
		{
			name:      "pick port",
			ev:        runstore.EvalReport{FailureReason: "pick port: listen tcp 127.0.0.1:0: socket: too many open files"},
			want:      "serve failed",
			forbidden: []string{"127.0.0.1", "socket"},
		},
		{
			name:      "scene tests exit form",
			ev:        runstore.EvalReport{FailureReason: "build failed (2): npx vite build --profile review-profile"},
			want:      "build failed (exit 2)",
			forbidden: []string{"vite", "review-profile"},
		},
		{
			name:      "parse rail",
			ev:        runstore.EvalReport{FailureReason: "parse rail.json: invalid character 'x' looking for beginning of value in /home/alice/rail.json"},
			want:      "invalid rail.json",
			forbidden: []string{"alice"},
		},
		{
			name:      "windows path with parentheses",
			ev:        runstore.EvalReport{FailureReason: `page error: exec C:\Program Files (x86)\Review Tools\viewer.exe: denied`},
			want:      "page error",
			forbidden: []string{"(x86)", "Review Tools", "viewer.exe", "Program", `\`},
		},
		{
			name:      "unquoted windows path followed by url",
			ev:        runstore.EvalReport{FailureReason: `page error: C:\Users\Alice\app.js see https://example.org/x?next=/home/help`},
			want:      "page error",
			forbidden: []string{"Alice", "app.js", `C:\`},
		},
		{
			name: "quoted ratios preserved",
			ev:   runstore.EvalReport{FailureReason: `console error: rendered "30/60" frames at ratio "1 / 2"`},
			want: `console error: rendered "30/60" frames at ratio "1 / 2"`,
		},
		{
			name:      "file url falls back",
			ev:        runstore.EvalReport{FailureReason: "page error: failed to load file:///home/alice/scene/index.html"},
			want:      "page error",
			forbidden: []string{"alice", "file:"},
		},
		{
			name:      "ambiguous residual path falls back",
			ev:        runstore.EvalReport{FailureReason: `page error: cannot open dist\index.html at line 12:/home/alice/x`},
			want:      "page error",
			forbidden: []string{"alice", "dist", `\`},
		},
		{
			name:      "ambiguous residual path without known prefix",
			ev:        runstore.EvalReport{FailureReason: `seek(1.00) failed: write xC:/Users/alice/tmp`},
			want:      "evaluation check failed",
			forbidden: []string{"alice"},
		},
		{
			name:      "windows path with spaces",
			ev:        runstore.EvalReport{FailureReason: `browser error: exec C:\Program Files\Jane Doe\chrome.exe failed`},
			want:      "evaluation check failed",
			forbidden: []string{"Jane", "Doe", "Program"},
		},
		{
			name:      "unc path",
			ev:        runstore.EvalReport{FailureReason: `copy from \\fileserver\share\dir\file failed`},
			want:      "evaluation check failed",
			forbidden: []string{"fileserver", "share"},
		},
		{
			name:      "scratch path",
			ev:        runstore.EvalReport{FailureReason: "chrome launch: profile /scratch/work/file locked"},
			want:      "chrome launch failed",
			forbidden: []string{"scratch", "profile"},
		},
		{
			name:      "unc path with spaces",
			ev:        runstore.EvalReport{FailureReason: `cannot read \\fileserver\My Share\file.txt: denied`},
			want:      "cannot read <path>: denied",
			forbidden: []string{"fileserver", "My Share", "file.txt"},
		},
		{
			name:      "quoted unix path with spaces",
			ev:        runstore.EvalReport{FailureReason: `failed to parse "/tmp/Foo Workspace/scene.js"`},
			want:      "evaluation check failed",
			forbidden: []string{"Foo Workspace", "scene.js"},
		},
		{
			name:      "single component unix root",
			ev:        runstore.EvalReport{FailureReason: "cannot access /scratch"},
			want:      "evaluation check failed",
			forbidden: []string{"scratch"},
		},
		{
			name: "ratios are not paths",
			ev:   runstore.EvalReport{FailureReason: "rendered 30/60 frames, ratio 1 / 2"},
			want: "rendered 30/60 frames, ratio 1 / 2",
		},
		{
			name:      "build failure text without exit code",
			ev:        runstore.EvalReport{FailureReason: "build failed: npm run build --profile review-profile"},
			want:      "build failed",
			forbidden: []string{"npm", "review-profile"},
		},
		{
			name:      "serve failure text",
			ev:        runstore.EvalReport{FailureReason: "serve failed: vite preview --profile review-profile"},
			want:      "serve failed",
			forbidden: []string{"vite", "review-profile"},
		},
		{
			name:      "video capture failure text",
			ev:        runstore.EvalReport{FailureReason: "video capture failed: ffmpeg -i /home/u/cap.mp4"},
			want:      "video capture failed",
			forbidden: []string{"ffmpeg", "cap.mp4"},
		},
		{
			name:      "build failure with command and profile args",
			ev:        runstore.EvalReport{BuildExit: 2, FailureReason: "build failed (exit 2): npx vite build --profile secret-prof --outDir /home/u/x"},
			want:      "build failed (exit 2)",
			forbidden: []string{"vite", "secret-prof"},
		},
		{
			name:      "install failure text without structured exit",
			ev:        runstore.EvalReport{FailureReason: "install failed (exit 1): npm ci --userconfig secret-npmrc"},
			want:      "install failed (exit 1)",
			forbidden: []string{"npm", "secret-npmrc"},
		},
		{
			name: "serve status",
			ev:   runstore.EvalReport{HTTPStatus: 502, FailureReason: "serve did not reach HTTP 200 (status=502): node /srv/app/server.js"},
			want: "serve returned HTTP 502",
		},
		{
			name: "dependency violation",
			ev:   runstore.EvalReport{HTTPStatus: 200, DepViolations: []string{"/home/u/scene/node_modules/evil"}, FailureReason: "dep /home/u/scene/node_modules/evil"},
			want: "dependency policy violation",
		},
		{
			name:      "windows viewer with bracketed name",
			ev:        runstore.EvalReport{FailureReason: `page error: exec C:\Program Files (x86)\Review Tools\viewer [debug].exe: denied`},
			want:      "page error",
			forbidden: []string{"[debug]", ".exe", "Review Tools", "Program", `\`},
		},
		{
			name:      "file url with spaces",
			ev:        runstore.EvalReport{FailureReason: "page error: failed to load file:///C:/Program Files/Review Tools/viewer.exe"},
			want:      "page error",
			forbidden: []string{"Files", "Review Tools", "viewer.exe", "file:"},
		},
		{
			name:      "file url without spaces",
			ev:        runstore.EvalReport{FailureReason: "page error: failed to load file:///home/alice/scene.js"},
			want:      "page error",
			forbidden: []string{"alice", "scene.js", "file:"},
		},
		{
			name:      "relative path",
			ev:        runstore.EvalReport{FailureReason: "page error: failed to load dist/assets/scene.js"},
			want:      "page error",
			forbidden: []string{"dist", "assets", "scene.js"},
		},
		{
			name:      "unix go path error with spaces",
			ev:        runstore.EvalReport{FailureReason: "stat /tmp/Foo Workspace/x: access denied"},
			want:      "stat <path>: access denied",
			forbidden: []string{"Foo", "Workspace", "/tmp"},
		},
		{
			name: "off-rail camera probe phrase preserved",
			ev:   runstore.EvalReport{FailureReason: "off-rail setCamera/getCamera probe failed"},
			want: "off-rail setCamera/getCamera probe failed",
		},
		{
			name: "off-rail huge camera mismatch keeps pose and time",
			ev:   runstore.EvalReport{FailureReason: `getCamera position off by 1e+120m after off-rail pose "reverse" at t=12.50`},
			want: `getCamera position off by 1e+120m after off-rail pose "reverse" at t=12.50`,
		},
		{
			name: "off-rail infinite camera mismatch keeps pose and time",
			ev:   runstore.EvalReport{FailureReason: `getCamera position off by +Infm after off-rail pose "reverse" at t=12.50`},
			want: `getCamera position off by +Infm after off-rail pose "reverse" at t=12.50`,
		},
		{
			name: "off-rail NaN camera mismatch keeps pose and time",
			ev:   runstore.EvalReport{FailureReason: `getCamera position off by NaNm after off-rail pose "reverse" at t=12.50`},
			want: `getCamera position off by NaNm after off-rail pose "reverse" at t=12.50`,
		},
		{
			name: "off-rail small camera mismatch keeps pose and time",
			ev:   runstore.EvalReport{FailureReason: `getCamera position off by 0.123m after off-rail pose "reverse" at t=12.50`},
			want: `getCamera position off by 0.123m after off-rail pose "reverse" at t=12.50`,
		},
		{
			name: "off-rail blank pose capture keeps pose and time",
			ev:   runstore.EvalReport{FailureReason: `off-rail camera pose "reverse" rendered blank or low-contrast frame (luma stddev 0.00) at t=12.50`},
			want: `off-rail camera pose "reverse" rendered blank or low-contrast frame (luma stddev 0.00) at t=12.50`,
		},
		{
			name: "url preserved after see",
			ev:   runstore.EvalReport{FailureReason: "See https://example.org/x?next=/home/help"},
			want: "See https://example.org/x?next=/home/help",
		},
		{
			name: "quoted ratios with apostrophe preserved",
			ev:   runstore.EvalReport{FailureReason: `Ratio "30/60" and "1 / 2" can't pass`},
			want: `Ratio "30/60" and "1 / 2" can't pass`,
		},
		{
			name: "url preserved",
			ev:   runstore.EvalReport{FailureReason: "page error: fetch https://example.org/x?next=/home/help blocked"},
			want: "page error: fetch https://example.org/x?next=/home/help blocked",
		},
	}
	ids := map[string]int{}
	for i, tc := range cases {
		model := "openai/model-" + strings.ReplaceAll(tc.name, " ", "-")
		ids[seedSuiteRun(t, st, "r-rain-window", "2.0", model, nil, nil, tc.ev)] = i
	}
	unicodeID := seedSuiteRun(t, st, "r-rain-window", "2.0", "openai/model-unicode", nil, nil, runstore.EvalReport{FailureReason: unicodeReason})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	seen := 0
	for _, row := range getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0&task=r-rain-window") {
		for _, ss := range row.SceneScores {
			if ss.RunID == unicodeID {
				seen++
				if strings.ContainsAny(ss.FailureReason, "\n\t") || len([]rune(ss.FailureReason)) != 140 || !strings.HasSuffix(ss.FailureReason, "…") {
					t.Fatalf("unicode summary = %q (%d runes)", ss.FailureReason, len([]rune(ss.FailureReason)))
				}
				continue
			}
			i, ok := ids[ss.RunID]
			if !ok {
				continue
			}
			seen++
			tc := cases[i]
			if ss.FailureReason != tc.want {
				t.Fatalf("%s: failure_reason = %q, want %q", tc.name, ss.FailureReason, tc.want)
			}
			for _, f := range tc.forbidden {
				if strings.Contains(ss.FailureReason, f) {
					t.Fatalf("%s: failure_reason leaks %q: %q", tc.name, f, ss.FailureReason)
				}
			}
		}
	}
	if seen != len(cases)+1 {
		t.Fatalf("expected %d failing scenes, saw %d", len(cases)+1, seen)
	}
}

func TestLeaderboardRecipeModelSanitizedForStoredPatchedAndHintRuns(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	pass := runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt}
	usage := &runstore.UsageInfo{IsLocal: true}
	seedSuiteRun(t, st, "r-rain-window", "2.0", "local/alex-swarm",
		&runstore.RecipeInfo{ID: "rack/two", Model: "test-rack/Weights"}, usage, pass)
	seedSuiteRun(t, st, "r-rain-window", "2.0", "local/alex-swarm",
		&runstore.RecipeInfo{ID: "rack/three", Model: "test-rack/acme/Weights"}, usage, pass)
	// Historical local/hint run without usage, energy or recipe GPU metadata.
	seedSuiteRun(t, st, "r-rain-window", "2.0", "local/hint",
		&runstore.RecipeInfo{ID: "rack/hint", Model: "test-rack/hintorg/Weights"}, nil, pass)
	bareID := seedSuiteRun(t, st, "r-rain-window", "2.0", "local/route", nil, nil, pass)

	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/submissions/"+bareID+"/recipe",
		strings.NewReader(`{"id":"rack/patched","model":"test-rack/patchorg/Weights"}`))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var patched struct {
		Recipe runstore.RecipeInfo `json:"recipe"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&patched)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || patched.Recipe.Model != "local/patchorg/Weights" {
		t.Fatalf("PATCH recipe: status=%d recipe.model=%q", resp.StatusCode, patched.Recipe.Model)
	}
	if stored, err := st.Load(bareID); err != nil || stored.Meta.Recipe == nil || stored.Meta.Recipe.Model != "local/patchorg/Weights" {
		t.Fatalf("stored patched recipe = %+v, err=%v", stored.Meta.Recipe, err)
	}

	want := map[string]string{
		"rack/two":     "local/Weights",
		"rack/three":   "local/acme/Weights",
		"rack/hint":    "local/hintorg/Weights",
		"rack/patched": "local/patchorg/Weights",
	}
	got := 0
	for _, row := range getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0") {
		if row.IsReality || row.Recipe == nil {
			continue
		}
		w, ok := want[row.Recipe.ID]
		if !ok {
			continue
		}
		got++
		if row.Recipe.Model != w || row.Model != w || !row.IsLocal {
			t.Fatalf("%s: model=%q recipe.model=%q is_local=%v, want %q local", row.Recipe.ID, row.Model, row.Recipe.Model, row.IsLocal, w)
		}
		if strings.Contains(row.SystemKey, "test-rack") {
			t.Fatalf("%s: system key leaked private prefix: %q", row.Recipe.ID, row.SystemKey)
		}
	}
	if got != len(want) {
		t.Fatalf("expected %d recipe rows, got %d", len(want), got)
	}
}

func TestClientSubmitRoundTripKeepsPublicIdentity(t *testing.T) {
	cases := []struct {
		name        string
		model       string
		recipeModel string
		usage       *runstore.UsageInfo
	}{
		{"three segment private host and unknown org", "local/alex-swarm", "test-rack/acme/Weights", &runstore.UsageInfo{IsLocal: true}},
		{"two segment private host", "local/alex-swarm", "test-rack/Weights", &runstore.UsageInfo{IsLocal: true}},
		{"known public org", "local/alex-swarm", "Qwen/Qwen4-35B-A3B", &runstore.UsageInfo{IsLocal: true}},
		{"whitespace-only recipe model", "local/route", "   ", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			rec := &runstore.RecipeInfo{ID: "rack/weights", Model: tc.recipeModel}
			id := seedSuiteRun(t, src, "r-rain-window", "2.0", tc.model, rec, tc.usage, runstore.EvalReport{Passed: true})
			b, err := src.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			local := runstore.SanitizeMetaForPublic(b.Meta)
			if local.Model == "default" || strings.Contains(local.Model, "test-rack") {
				t.Fatalf("unexpected local public model %q", local.Model)
			}

			dst, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			srv := server.New(server.Options{Store: dst, AllowSubmit: true})
			defer srv.Close()
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()
			res, err := client.Submit(ts.URL, "", b)
			if err != nil || !res.OK {
				t.Fatalf("submit failed: err=%v res=%+v", err, res)
			}
			remote, err := dst.Load(res.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if remote.Meta.Model != local.Model || remote.Meta.SystemKey() != b.Meta.SystemKey() || remote.Meta.SystemKey() != local.SystemKey() {
				t.Fatalf("identity drifted: local model=%q key=%q, remote model=%q key=%q", local.Model, local.SystemKey(), remote.Meta.Model, remote.Meta.SystemKey())
			}
			if remote.Meta.Recipe == nil || remote.Meta.Recipe.Model != local.Recipe.Model {
				t.Fatalf("recipe.model drifted: local=%q remote=%+v", local.Recipe.Model, remote.Meta.Recipe)
			}
			rows := getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0")
			if len(rows) != 1 || rows[0].Model != local.Model || rows[0].SystemKey != local.SystemKey() ||
				rows[0].Recipe == nil || rows[0].Recipe.Model != local.Recipe.Model {
				t.Fatalf("leaderboard identity drifted from local %q/%q/%q: %+v", local.Model, local.Recipe.Model, local.SystemKey(), rows)
			}
		})
	}
}

func TestRealityChipsEvaluatedAndCustomOnlyPassedCount(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	seedSuiteRun(t, st, "zz-custom-scene", "2.0", "openai/gpt-6.2-sol", nil, nil, runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt})
	rtDir := filepath.Join(st.RealTakesDir(), "take-ref")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	take, _ := json.Marshal(runstore.RealTake{ID: "take-ref", SuiteVersion: "2.0", Task: "r-rain-window", VideoFile: "take.mp4", AddedAt: time.Now().UTC()})
	if err := os.WriteFile(filepath.Join(rtDir, "take.json"), take, 0o644); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	var sawReality, sawCustom bool
	for _, row := range getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0") {
		if row.IsReality {
			sawReality = true
			if len(row.SceneScores) == 0 || row.ScenesPassed != len(row.SceneScores) {
				t.Fatalf("reality row: scenes_passed=%d scene_scores=%d", row.ScenesPassed, len(row.SceneScores))
			}
			for _, ss := range row.SceneScores {
				if !ss.Evaluated || !ss.Completed || !ss.Passed {
					t.Fatalf("reality chip %s must be evaluated, completed and passed: %+v", ss.ID, ss)
				}
			}
			continue
		}
		sawCustom = true
		if row.ScenesCompleted != 1 || row.ScenesPassed != 1 || row.PassRate != 100 {
			t.Fatalf("custom-only row: scenes_completed=%d scenes_passed=%d pass_rate=%v, want 1/1/100", row.ScenesCompleted, row.ScenesPassed, row.PassRate)
		}
	}
	if !sawReality || !sawCustom {
		t.Fatalf("expected reality and custom rows (reality=%v custom=%v)", sawReality, sawCustom)
	}
}

func TestRouteOnlyLocalSubmitKeepsLocalityAcrossRecipePatch(t *testing.T) {
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	srcID := seedSuiteRun(t, src, "r-rain-window", "2.0", "local/route",
		&runstore.RecipeInfo{ID: "rack/qwen", Model: "Qwen/Qwen4-35B-A3B"}, nil,
		runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt})
	b, err := src.Load(srcID)
	if err != nil {
		t.Fatal(err)
	}

	dst, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: dst, AllowSubmit: true, SubmitToken: "tok"})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	res, err := client.Submit(ts.URL, "tok", b)
	if err != nil || !res.OK || res.RunID == "" {
		t.Fatalf("submit failed: err=%v res=%+v", err, res)
	}

	req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/submissions/"+res.RunID+"/recipe",
		strings.NewReader(`{"id":"rack/weights","model":"test-rack/Weights"}`))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var patched struct {
		Recipe runstore.RecipeInfo `json:"recipe"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&patched)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || patched.Recipe.Model != "local/Weights" {
		t.Fatalf("PATCH recipe: status=%d recipe.model=%q", resp.StatusCode, patched.Recipe.Model)
	}

	rows := getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0&task=r-rain-window")
	found := false
	for _, row := range rows {
		if row.IsReality {
			continue
		}
		found = true
		if !row.IsLocal || row.Model != "local/Weights" || row.Recipe == nil || row.Recipe.Model != "local/Weights" {
			t.Fatalf("row is_local=%v model=%q recipe=%+v", row.IsLocal, row.Model, row.Recipe)
		}
		if strings.Contains(row.SystemKey, "test-rack") || strings.Contains(row.SystemKey, "local/route") {
			t.Fatalf("system key not host-neutral: %q", row.SystemKey)
		}
	}
	if !found {
		t.Fatalf("expected a leaderboard row, got %+v", rows)
	}
}

// TestDirectAndClientSubmitStoreIdenticalLocality submits the same raw run once as a direct
// multipart POST (server sanitizes once) and once through client.Submit (client and server
// each sanitize): both must store the same locality and public identity.
func TestDirectAndClientSubmitStoreIdenticalLocality(t *testing.T) {
	cases := []struct {
		name        string
		model       string
		recipeModel string
		wantModel   string
	}{
		{"default route with ollama recipe", "default", "ollama/Weights", "ollama/Weights"},
		{"spaced local route", " / local / Weights / ", "", "local/Weights"},
		{"host alias hiding local runtime", "default", "test-rack/local/Weights", "local/Weights"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rec *runstore.RecipeInfo
			if tc.recipeModel != "" {
				rec = &runstore.RecipeInfo{ID: "rack/w", Model: tc.recipeModel}
			}
			dst, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			srv := server.New(server.Options{Store: dst, AllowSubmit: true})
			defer srv.Close()
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()

			raw := runstore.RunMeta{Task: "r-rain-window", SuiteVersion: "2.0", User: "tester", Harness: "omp",
				Model: tc.model, Recipe: rec, StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 300}
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			mb, _ := json.Marshal(raw)
			_ = mw.WriteField("meta", string(mb))
			_ = mw.WriteField("eval", `{"passed":true}`)
			_ = mw.Close()
			resp, err := http.Post(ts.URL+"/api/v1/submissions", mw.FormDataContentType(), &body)
			if err != nil {
				t.Fatal(err)
			}
			var direct struct {
				RunID string `json:"run_id"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&direct)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusCreated || direct.RunID == "" {
				t.Fatalf("direct submit: status=%d run_id=%q", resp.StatusCode, direct.RunID)
			}

			src, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			srcID := seedSuiteRun(t, src, "r-rain-window", "2.0", tc.model, rec, nil, runstore.EvalReport{Passed: true})
			b, err := src.Load(srcID)
			if err != nil {
				t.Fatal(err)
			}
			res, err := client.Submit(ts.URL, "", b)
			if err != nil || !res.OK {
				t.Fatalf("client submit: err=%v res=%+v", err, res)
			}

			d, err := dst.Load(direct.RunID)
			if err != nil {
				t.Fatal(err)
			}
			c, err := dst.Load(res.RunID)
			if err != nil {
				t.Fatal(err)
			}
			recModel := func(m runstore.RunMeta) string {
				if m.Recipe == nil {
					return ""
				}
				return m.Recipe.Model
			}
			if !d.Meta.IsLocal || !c.Meta.IsLocal || d.Meta.Model != tc.wantModel || c.Meta.Model != tc.wantModel ||
				recModel(d.Meta) != recModel(c.Meta) || d.Meta.SystemKey() != c.Meta.SystemKey() {
				t.Fatalf("stored identity differs:\n direct is_local=%v model=%q recipe=%q key=%q\n client is_local=%v model=%q recipe=%q key=%q",
					d.Meta.IsLocal, d.Meta.Model, recModel(d.Meta), d.Meta.SystemKey(),
					c.Meta.IsLocal, c.Meta.Model, recModel(c.Meta), c.Meta.SystemKey())
			}
			if strings.Contains(d.Meta.SystemKey(), "test-rack") || strings.Contains(direct.RunID, "test-rack") || strings.Contains(res.RunID, "test-rack") {
				t.Fatalf("host alias leaked: key=%q ids=%q,%q", d.Meta.SystemKey(), direct.RunID, res.RunID)
			}
		})
	}
}

// TestPreUpgradeRunIDIsHostNeutralAndResolvable serves a run stored by a pre-upgrade runner,
// whose ID embeds the private host slug, and checks that every public surface projects the
// host-neutral ID and that the public ID resolves for run detail and media.
func TestPreUpgradeRunIDIsHostNeutralAndResolvable(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rawID := "r-rain-window/20261205-223208_manual_test-rack-weights"
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(rawID))
	if err := os.MkdirAll(filepath.Join(dir, "screenshots"), 0o755); err != nil {
		t.Fatal(err)
	}
	png := []byte("\x89PNG\r\n\x1a\nfake")
	if err := os.WriteFile(filepath.Join(dir, "screenshots", "cp_0.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	rt := true
	meta := runstore.RunMeta{ID: rawID, Task: "r-rain-window", SuiteVersion: "2.0", User: "tester", Harness: "manual",
		Model: "local/route", Recipe: &runstore.RecipeInfo{ID: "rack/w", Model: "test-rack/Weights"},
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 300}
	if err := st.SaveMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir, runstore.EvalReport{RunID: rawID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 60, Realtime: &rt}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveJudge(dir, runstore.JudgeReport{RunID: rawID, JudgeModel: "judge", Overall: 80}); err != nil {
		t.Fatal(err)
	}
	pubID := runstore.PublicRunID(meta)
	if pubID == rawID || strings.Contains(pubID, "test-rack") || !strings.HasPrefix(pubID, "r-rain-window/20261205-223208_manual_run-") {
		t.Fatalf("public ID = %q", pubID)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	get := func(path string) (int, []byte) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.Bytes()
	}

	found := false
	for _, row := range getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0") {
		if row.IsReality {
			continue
		}
		found = true
		if row.LatestRunID != pubID {
			t.Fatalf("latest_run_id = %q, want %q", row.LatestRunID, pubID)
		}
		scenes := 0
		for _, ss := range row.SceneScores {
			if ss.RunID == "" {
				continue
			}
			scenes++
			if ss.RunID != pubID || strings.Contains(ss.RunID, "test-rack") {
				t.Fatalf("scene %s run_id = %q, want %q", ss.ID, ss.RunID, pubID)
			}
		}
		if scenes == 0 {
			t.Fatalf("no scene run_id on row %+v", row)
		}
	}
	if !found {
		t.Fatal("expected a leaderboard row")
	}
	if code, body := get("/api/v1/leaderboard?suite=2.0"); code != http.StatusOK || bytes.Contains(body, []byte("test-rack")) {
		t.Fatalf("leaderboard status=%d leaks host: %v", code, bytes.Contains(body, []byte("test-rack")))
	}
	if code, body := get("/api/v1/runs"); code != http.StatusOK || bytes.Contains(body, []byte("test-rack")) || !bytes.Contains(body, []byte(pubID)) {
		t.Fatalf("runs status=%d body=%s", code, body)
	}

	code, body := get("/api/v1/runs/" + pubID)
	if code != http.StatusOK || bytes.Contains(body, []byte("test-rack")) {
		t.Fatalf("run detail status=%d body=%s", code, body)
	}
	var detail struct {
		Meta  runstore.RunMeta     `json:"meta"`
		Eval  runstore.EvalReport  `json:"eval"`
		Judge runstore.JudgeReport `json:"judge"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Meta.ID != pubID || detail.Eval.RunID != pubID || detail.Judge.RunID != pubID || detail.Meta.Model != "local/Weights" {
		t.Fatalf("detail ids meta=%q eval=%q judge=%q model=%q, want %q", detail.Meta.ID, detail.Eval.RunID, detail.Judge.RunID, detail.Meta.Model, pubID)
	}
	if code, _ := get("/api/v1/runs/" + rawID); code != http.StatusOK {
		t.Fatalf("raw ID no longer resolves: %d", code)
	}

	if code, body := get("/media/" + pubID + "/screenshots/cp_0.png"); code != http.StatusOK || !bytes.Equal(body, png) {
		t.Fatalf("media via public ID: status=%d body=%q", code, body)
	}
	if code, _ := get("/media/" + rawID + "/screenshots/cp_0.png"); code != http.StatusOK {
		t.Fatalf("media via raw ID: status=%d", code)
	}
	if code, _ := get("/media/" + pubID + "/screenshots/missing.png"); code != http.StatusNotFound {
		t.Fatalf("missing media via public ID: status=%d", code)
	}
	if code, _ := get("/media/" + pubID + "/%2e%2e/%2e%2e/meta.json"); code == http.StatusOK {
		t.Fatal("media traversal via public ID served a file")
	}

	// Projection never rewrites the stored run.
	b, err := st.Load(rawID)
	if err != nil || b.Meta.ID != rawID || b.Eval.RunID != rawID || b.Judge.RunID != rawID {
		t.Fatalf("stored run mutated: err=%v meta=%q eval=%q judge=%q", err, b.Meta.ID, b.Eval.RunID, b.Judge.RunID)
	}
}

// seedPreUpgradeRun stores a run whose ID was minted before host aliases were stripped, with a
// screenshot, the given eval report and a judge report, and returns its raw ID, dir and image.
func seedPreUpgradeRun(t *testing.T, st *runstore.Store, ev runstore.EvalReport) (string, string, []byte) {
	t.Helper()
	rawID := "r-rain-window/20261205-223208_manual_test-rack-weights"
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(rawID))
	if err := os.MkdirAll(filepath.Join(dir, "screenshots"), 0o755); err != nil {
		t.Fatal(err)
	}
	png := []byte("\x89PNG\r\n\x1a\nfake")
	if err := os.WriteFile(filepath.Join(dir, "screenshots", "cp_0.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	meta := runstore.RunMeta{ID: rawID, Task: "r-rain-window", SuiteVersion: "2.0", User: "tester", Harness: "manual",
		Model: "local/route", Recipe: &runstore.RecipeInfo{ID: "rack/w", Model: "test-rack/Weights"},
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 300}
	if err := st.SaveMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	ev.RunID, ev.Task, ev.SuiteVersion = rawID, "r-rain-window", "2.0"
	if err := st.SaveEval(dir, ev); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveJudge(dir, runstore.JudgeReport{RunID: rawID, JudgeModel: "judge", Overall: 80}); err != nil {
		t.Fatal(err)
	}
	return rawID, dir, png
}

func httpDo(t *testing.T, method, url, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func TestRunEndpointsSanitizeStoredEvalFailureReason(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rawDir := filepath.Join(st.RunsDir(), "r-rain-window", "20261205-223208_manual_test-rack-weights")
	reason := "invalid realism.json/lmark.json: open " + filepath.Join(rawDir, "workspace", "lmark.json") + ": no such file or directory"
	rawID, _, _ := seedPreUpgradeRun(t, st, runstore.EvalReport{Passed: false, FailureReason: reason})
	b, err := st.Load(rawID)
	if err != nil {
		t.Fatal(err)
	}
	pubID := runstore.PublicRunID(b.Meta)

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	forbidden := []string{"test-rack", "workspace/lmark.json", "/workspace", rawDir, st.RunsDir(), "no such file"}
	for _, path := range []string{"/api/v1/runs", "/api/v1/runs/" + pubID} {
		code, body := httpDo(t, http.MethodGet, ts.URL+path, "")
		if code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, code, body)
		}
		for _, f := range forbidden {
			if bytes.Contains(body, []byte(f)) {
				t.Fatalf("GET %s leaks %q: %s", path, f, body)
			}
		}
		if !bytes.Contains(body, []byte(`"failure_reason":"missing lmark.json"`)) {
			t.Fatalf("GET %s missing public failure summary: %s", path, body)
		}
	}
	// The stored report is never rewritten.
	if b, err := st.Load(rawID); err != nil || b.Eval.FailureReason != reason {
		t.Fatalf("stored eval mutated: err=%v reason=%q", err, b.Eval.FailureReason)
	}
}

func TestPublicRunIDStableAcrossJudgeAndRecipePatch(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	rawID, _, png := seedPreUpgradeRun(t, st, runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt})

	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	latest := func() string {
		t.Helper()
		for _, row := range getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0") {
			if !row.IsReality {
				return row.LatestRunID
			}
		}
		t.Fatal("expected a leaderboard row")
		return ""
	}
	pubID := latest()
	if pubID == "" || pubID == rawID || strings.Contains(pubID, "test-rack") {
		t.Fatalf("leaderboard public ID = %q", pubID)
	}
	checkResolves := func(stage string) {
		t.Helper()
		if code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+pubID, ""); code != http.StatusOK || bytes.Contains(body, []byte("test-rack")) {
			t.Fatalf("%s: GET run status=%d body=%s", stage, code, body)
		}
		if code, body := httpDo(t, http.MethodGet, ts.URL+"/media/"+pubID+"/screenshots/cp_0.png", ""); code != http.StatusOK || !bytes.Equal(body, png) {
			t.Fatalf("%s: GET media status=%d body=%q", stage, code, body)
		}
		if got := latest(); got != pubID {
			t.Fatalf("%s: leaderboard latest_run_id = %q, want %q", stage, got, pubID)
		}
	}
	checkResolves("before PATCH")

	code, body := httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+pubID+"/judge", `{"judge_model":"judge-2","overall":70,"summary":"ok"}`)
	if code != http.StatusOK || bytes.Contains(body, []byte("test-rack")) {
		t.Fatalf("PATCH judge status=%d body=%s", code, body)
	}
	var jresp struct {
		RunID string               `json:"run_id"`
		Judge runstore.JudgeReport `json:"judge"`
	}
	if err := json.Unmarshal(body, &jresp); err != nil {
		t.Fatal(err)
	}
	if jresp.RunID != pubID || jresp.Judge.RunID != pubID {
		t.Fatalf("PATCH judge run_id=%q judge.run_id=%q, want %q", jresp.RunID, jresp.Judge.RunID, pubID)
	}
	checkResolves("after PATCH judge")

	code, body = httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+pubID+"/recipe", `{"id":"rack/w","model":"Qwen/Weights"}`)
	if code != http.StatusOK || bytes.Contains(body, []byte("test-rack")) {
		t.Fatalf("PATCH recipe status=%d body=%s", code, body)
	}
	var rresp struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &rresp); err != nil {
		t.Fatal(err)
	}
	if rresp.RunID != pubID {
		t.Fatalf("PATCH recipe run_id=%q, want %q", rresp.RunID, pubID)
	}
	checkResolves("after PATCH recipe")

	// Stored records keep the raw run ID.
	b, err := st.Load(rawID)
	if err != nil || b.Meta.ID != rawID || b.Judge == nil || b.Judge.RunID != rawID || b.Meta.Recipe == nil || b.Meta.Recipe.Model != "Qwen/Weights" {
		t.Fatalf("stored run: err=%v meta=%q judge=%+v recipe=%+v", err, b.Meta.ID, b.Judge, b.Meta.Recipe)
	}
}

func TestMediaRefusesSymlinkEscape(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	rawID, dir, png := seedPreUpgradeRun(t, st, runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt})
	b, err := st.Load(rawID)
	if err != nil {
		t.Fatal(err)
	}
	pubID := runstore.PublicRunID(b.Meta)

	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP-SECRET-OUTSIDE-STORE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "screenshots", "escape.png")); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// A sibling run in the same store: a relative symlink from the first run into it stays
	// inside the runs root but must not be served through either ID of the first run.
	siblingDir := filepath.Join(st.RunsDir(), "r-rain-window", "20261205-223209_manual_sibling")
	if err := os.MkdirAll(filepath.Join(siblingDir, "screenshots"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingDir, "screenshots", "sibling-secret.png"), []byte("SIBLING-RUN-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../20261205-223209_manual_sibling/screenshots/sibling-secret.png", filepath.Join(dir, "screenshots", "sibling-link.png")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "screenshots", "sibling-link.png")); err != nil || string(got) != "SIBLING-RUN-SECRET" {
		t.Fatalf("sibling symlink fixture does not resolve: %q %v", got, err)
	}

	for _, id := range []string{pubID, rawID} {
		code, body := httpDo(t, http.MethodGet, ts.URL+"/media/"+id+"/screenshots/escape.png", "")
		if code != http.StatusNotFound || bytes.Contains(body, []byte("TOP-SECRET")) {
			t.Fatalf("symlink escape via %s: status=%d body=%q", id, code, body)
		}
		code, body = httpDo(t, http.MethodGet, ts.URL+"/media/"+id+"/screenshots/sibling-link.png", "")
		if code != http.StatusNotFound || bytes.Contains(body, []byte("SIBLING-RUN-SECRET")) {
			t.Fatalf("cross-run symlink via %s: status=%d body=%q", id, code, body)
		}
		code, body = httpDo(t, http.MethodGet, ts.URL+"/media/"+id+"/screenshots/cp_0.png", "")
		if code != http.StatusOK || !bytes.Equal(body, png) {
			t.Fatalf("legitimate media via %s: status=%d body=%q", id, code, body)
		}
	}
}

// TestRecipePatchKeepsPublishedRunID covers a pre-upgrade run whose public alias is derived
// partly from its declared recipe model: replacing that recipe must neither reveal the raw,
// host-bearing ID nor break the published detail and media links. With the route model
// "local/route" the unpinned derivation would fall back to the raw ID after the PATCH.
func TestRecipePatchKeepsPublishedRunID(t *testing.T) {
	for _, model := range []string{"local/ryzen/Weights", "local/route"} {
		t.Run(model, func(t *testing.T) { testRecipePatchKeepsPublishedRunID(t, model) })
	}
}

func testRecipePatchKeepsPublishedRunID(t *testing.T, model string) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rawID := "r-rain-window/20261205-223208_manual_local-ryzen-weights"
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(rawID))
	if err := os.MkdirAll(filepath.Join(dir, "screenshots"), 0o755); err != nil {
		t.Fatal(err)
	}
	png := []byte("\x89PNG\r\n\x1a\nfake")
	if err := os.WriteFile(filepath.Join(dir, "screenshots", "cp_0.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	rt := true
	meta := runstore.RunMeta{ID: rawID, Task: "r-rain-window", SuiteVersion: "2.0", User: "tester", Harness: "manual",
		Model: model, Recipe: &runstore.RecipeInfo{ID: "r1", Model: "ryzen/Weights"},
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 300}
	if err := st.SaveMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir, runstore.EvalReport{RunID: rawID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 60, Realtime: &rt}); err != nil {
		t.Fatal(err)
	}
	pubID := runstore.PublicRunID(meta)
	if pubID == rawID || strings.Contains(pubID, "ryzen") || !strings.HasPrefix(pubID, "r-rain-window/20261205-223208_manual_run-") || len(pubID) != len("r-rain-window/20261205-223208_manual_run-")+10 {
		t.Fatalf("public ID = %q", pubID)
	}
	// Without a pin, the new recipe alone would make the derivation fall back to the raw ID.
	unpinned := meta
	unpinned.Recipe = &runstore.RecipeInfo{ID: "r1", Model: "Qwen/Weights"}
	if got := runstore.PublicRunID(unpinned); model == "local/route" && got != rawID {
		t.Fatalf("fixture no longer exercises the recipe-dependent derivation: %q", got)
	}

	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	check := func(stage string) {
		t.Helper()
		code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/leaderboard?suite=2.0", "")
		if code != http.StatusOK || bytes.Contains(body, []byte("ryzen")) || !bytes.Contains(body, []byte(pubID)) {
			t.Fatalf("%s: leaderboard status=%d body=%s", stage, code, body)
		}
		found := false
		for _, row := range getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0") {
			if row.IsReality {
				continue
			}
			found = true
			if row.LatestRunID != pubID {
				t.Fatalf("%s: latest_run_id = %q, want %q", stage, row.LatestRunID, pubID)
			}
		}
		if !found {
			t.Fatalf("%s: expected a leaderboard row", stage)
		}
		code, body = httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+pubID, "")
		if code != http.StatusOK || bytes.Contains(body, []byte("ryzen")) || bytes.Contains(body, []byte("public_id")) {
			t.Fatalf("%s: detail status=%d body=%s", stage, code, body)
		}
		var detail struct {
			Meta runstore.RunMeta    `json:"meta"`
			Eval runstore.EvalReport `json:"eval"`
		}
		if err := json.Unmarshal(body, &detail); err != nil || detail.Meta.ID != pubID || detail.Eval.RunID != pubID {
			t.Fatalf("%s: detail ids meta=%q eval=%q err=%v, want %q", stage, detail.Meta.ID, detail.Eval.RunID, err, pubID)
		}
		code, body = httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs", "")
		if code != http.StatusOK || bytes.Contains(body, []byte("ryzen")) || bytes.Contains(body, []byte("public_id")) || !bytes.Contains(body, []byte(pubID)) {
			t.Fatalf("%s: runs status=%d body=%s", stage, code, body)
		}
		code, body = httpDo(t, http.MethodGet, ts.URL+"/media/"+pubID+"/screenshots/cp_0.png", "")
		if code != http.StatusOK || !bytes.Equal(body, png) {
			t.Fatalf("%s: media status=%d body=%q", stage, code, body)
		}
	}
	check("before PATCH")

	code, body := httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+pubID+"/recipe", `{"id":"r1","model":"Qwen/Weights"}`)
	if code != http.StatusOK || bytes.Contains(body, []byte("ryzen")) {
		t.Fatalf("PATCH recipe status=%d body=%s", code, body)
	}
	var patched struct {
		RunID  string               `json:"run_id"`
		Recipe *runstore.RecipeInfo `json:"recipe"`
	}
	if err := json.Unmarshal(body, &patched); err != nil || patched.RunID != pubID || patched.Recipe == nil || patched.Recipe.Model != "Qwen/Weights" {
		t.Fatalf("PATCH recipe response %s (err=%v), want run_id %q", body, err, pubID)
	}
	check("after PATCH")

	// The pin is persisted next to the unchanged raw ID, and a second PATCH keeps it.
	b, err := st.Load(rawID)
	if err != nil || b.Meta.ID != rawID || b.Meta.PublicID != pubID || b.Meta.Recipe == nil || b.Meta.Recipe.Model != "Qwen/Weights" {
		t.Fatalf("stored meta err=%v id=%q public_id=%q recipe=%+v", err, b.Meta.ID, b.Meta.PublicID, b.Meta.Recipe)
	}
	code, body = httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+pubID+"/recipe", `{"id":"r1","model":"ryzen/Weights"}`)
	if code != http.StatusOK || !bytes.Contains(body, []byte(`"run_id":"`+pubID+`"`)) {
		t.Fatalf("second PATCH recipe status=%d body=%s", code, body)
	}
	check("after second PATCH")
	if code, _ := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+rawID, ""); code != http.StatusOK {
		t.Fatalf("raw ID no longer resolves: %d", code)
	}
}


// TestMediaServesOnlyPublicAssets covers a historical run whose stored meta.json carries the
// raw, host-bearing ID, the pinned public_id and the recorded command: the media route must
// refuse the stored records and workspace files through both ID forms, while the published
// video, screenshot, off-rail and segment assets stay byte-identical.
func TestMediaServesOnlyPublicAssets(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rawID := "r-rain-window/20261205-223208_manual_local-ryzen-weights"
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(rawID))
	for _, sub := range []string{"workspace", "screenshots", "offrail", "segments"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta := runstore.RunMeta{ID: rawID, Task: "r-rain-window", SuiteVersion: "2.0", User: "tester", Harness: "manual",
		Model: "local/ryzen/Weights", Recipe: &runstore.RecipeInfo{ID: "r1", Model: "ryzen/Weights"},
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 300}
	pubID := runstore.PublicRunID(meta)
	if pubID == rawID || strings.Contains(pubID, "ryzen") {
		t.Fatalf("public ID = %q", pubID)
	}
	meta.PublicID = pubID
	meta.Command = "lmark run --host ryzen"
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	private := map[string][]byte{
		"meta.json":             rawMeta,
		"eval.json":             []byte(`{"run_id":"` + rawID + `","public_id":"` + pubID + `","Command":"ryzen"}`),
		"judge.json":            []byte(`{"run_id":"` + rawID + `","public_id":"` + pubID + `","Command":"ryzen"}`),
		"workspace/lmark.json":  []byte(`{"run_id":"` + rawID + `","public_id":"` + pubID + `","Command":"ryzen"}`),
		"screenshots/meta.json": rawMeta,
	}
	public := map[string][]byte{
		"showcase.mp4":          []byte("\x00\x00\x00\x18ftypmp42showcase"),
		"screenshots/cp_0.png":  []byte("\x89PNG\r\n\x1a\ncp0"),
		"offrail/cp_0_left.png": []byte("\x89PNG\r\n\x1a\nleft"),
		"segments/seg_0.mp4":    []byte("\x00\x00\x00\x18ftypmp42seg0"),
	}
	for _, files := range []map[string][]byte{private, public} {
		for rel, data := range files {
			if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	stored, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || !bytes.Contains(stored, []byte("ryzen")) || !bytes.Contains(stored, []byte(`"public_id":"`+pubID+`"`)) || !bytes.Contains(stored, []byte(`"command"`)) {
		t.Fatalf("fixture meta.json lacks the private fields (err=%v): %s", err, stored)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, id := range []string{rawID, pubID} {
		for rel := range private {
			code, body := httpDo(t, http.MethodGet, ts.URL+"/media/"+id+"/"+rel, "")
			lower := bytes.ToLower(body)
			if code != http.StatusNotFound || bytes.Contains(lower, []byte("ryzen")) || bytes.Contains(lower, []byte("public_id")) || bytes.Contains(lower, []byte("command")) {
				t.Fatalf("private %s via %s: status=%d body=%q", rel, id, code, body)
			}
		}
		for rel, want := range public {
			code, body := httpDo(t, http.MethodGet, ts.URL+"/media/"+id+"/"+rel, "")
			if code != http.StatusOK || !bytes.Equal(body, want) {
				t.Fatalf("public %s via %s: status=%d body=%q", rel, id, code, body)
			}
		}
	}
}

// seedMediaRun stores a historical run with a pinned public alias, its private records
// (meta.json, eval.json, judge.json, a workspace file) and the four kinds of published media,
// and returns the store, both IDs, the run directory and the published media by asset path.
func seedMediaRun(t *testing.T) (*runstore.Store, string, string, string, map[string][]byte) {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rawID := "r-rain-window/20261205-223208_manual_local-ryzen-weights"
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(rawID))
	for _, sub := range []string{"workspace", "screenshots", "offrail", "segments"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta := runstore.RunMeta{ID: rawID, Task: "r-rain-window", SuiteVersion: "2.0", User: "tester", Harness: "manual",
		Model: "local/ryzen/Weights", Recipe: &runstore.RecipeInfo{ID: "r1", Model: "ryzen/Weights"},
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 300}
	pubID := runstore.PublicRunID(meta)
	if pubID == rawID || strings.Contains(pubID, "ryzen") {
		t.Fatalf("public ID = %q", pubID)
	}
	meta.PublicID = pubID
	meta.Command = "lmark run --host ryzen SECRET-META"
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"meta.json":            rawMeta,
		"eval.json":            []byte(`{"run_id":"` + rawID + `","note":"SECRET-EVAL"}`),
		"judge.json":           []byte(`{"run_id":"` + rawID + `","note":"SECRET-JUDGE"}`),
		"workspace/lmark.json": []byte(`{"note":"SECRET-WORKSPACE"}`),
		"workspace/frame.png":  []byte("SECRET-WORKSPACE-PNG"),
	}
	public := map[string][]byte{
		"showcase.mp4":          []byte("\x00\x00\x00\x18ftypmp42showcase"),
		"screenshots/cp_0.png":  []byte("\x89PNG\r\n\x1a\ncp0"),
		"offrail/cp_0_left.png": []byte("\x89PNG\r\n\x1a\nleft"),
		"segments/seg_0.mp4":    []byte("\x00\x00\x00\x18ftypmp42seg0"),
	}
	for _, m := range []map[string][]byte{files, public} {
		for rel, data := range m {
			if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return st, rawID, pubID, dir, public
}

// mediaSecretMarkers are byte strings that only the private records and files outside the
// published media contain.
var mediaSecretMarkers = [][]byte{[]byte("SECRET"), []byte("ryzen"), []byte("public_id"), []byte("command")}

func assertMediaNotFound(t *testing.T, client *http.Client, url string) {
	t.Helper()
	code, body := firstResponse(t, client, url)
	lower := bytes.ToLower(body)
	for _, marker := range mediaSecretMarkers {
		if bytes.Contains(lower, bytes.ToLower(marker)) {
			t.Fatalf("GET %s leaked %q: status=%d body=%q", url, marker, code, body)
		}
	}
	if code != http.StatusNotFound {
		t.Fatalf("GET %s: status=%d, want 404; body=%q", url, code, body)
	}
}

// firstResponse issues a GET and returns the first response, never following a redirect.
func firstResponse(t *testing.T, client *http.Client, url string) (int, []byte) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func noRedirectClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// TestMediaRefusesSymlinkedComponents covers symlinks in any media path component: a same-run
// file link to a private record, a same-run directory link onto the run root or its workspace,
// and links to a sibling run or outside the store must all be 404 through both IDs, without a
// byte of the target, while the regular media files stay byte-identical.
func TestMediaRefusesSymlinkedComponents(t *testing.T) {
	type scenario struct {
		name    string
		arrange func(t *testing.T, st *runstore.Store, dir string)
		refused []string
		served  []string
	}
	symlink := func(t *testing.T, target, link string) {
		t.Helper()
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	mustResolve := func(t *testing.T, link, marker string) {
		t.Helper()
		if got, err := os.ReadFile(link); err != nil || !strings.Contains(string(got), marker) {
			t.Fatalf("fixture %s does not resolve to %q: %q %v", link, marker, got, err)
		}
	}
	scenarios := []scenario{{
		name: "same-run file links to records",
		arrange: func(t *testing.T, _ *runstore.Store, dir string) {
			symlink(t, "../meta.json", filepath.Join(dir, "screenshots", "cp_0.png"))
			symlink(t, "meta.json", filepath.Join(dir, "showcase.mp4"))
			symlink(t, "../eval.json", filepath.Join(dir, "segments", "seg_1.mp4"))
			symlink(t, "../judge.json", filepath.Join(dir, "offrail", "judge.png"))
			symlink(t, "../workspace/lmark.json", filepath.Join(dir, "screenshots", "ws.png"))
			mustResolve(t, filepath.Join(dir, "screenshots", "cp_0.png"), "SECRET-META")
			mustResolve(t, filepath.Join(dir, "showcase.mp4"), "SECRET-META")
		},
		refused: []string{"screenshots/cp_0.png", "showcase.mp4", "segments/seg_1.mp4", "offrail/judge.png", "screenshots/ws.png"},
		served:  []string{"offrail/cp_0_left.png", "segments/seg_0.mp4"},
	}, {
		name: "same-run directory link onto the run root",
		arrange: func(t *testing.T, _ *runstore.Store, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, "offrail")); err != nil {
				t.Fatal(err)
			}
			symlink(t, ".", filepath.Join(dir, "offrail"))
			if err := os.WriteFile(filepath.Join(dir, "root.png"), []byte("SECRET-ROOT-PNG"), 0o644); err != nil {
				t.Fatal(err)
			}
			symlink(t, "meta.json", filepath.Join(dir, "meta.png"))
			mustResolve(t, filepath.Join(dir, "offrail", "meta.png"), "SECRET-META")
			mustResolve(t, filepath.Join(dir, "offrail", "root.png"), "SECRET-ROOT-PNG")
		},
		refused: []string{"offrail/meta.png", "offrail/root.png", "offrail/cp_0_left.png"},
		served:  []string{"showcase.mp4", "screenshots/cp_0.png", "segments/seg_0.mp4"},
	}, {
		name: "same-run directory link onto the workspace",
		arrange: func(t *testing.T, _ *runstore.Store, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, "offrail")); err != nil {
				t.Fatal(err)
			}
			symlink(t, "workspace", filepath.Join(dir, "offrail"))
			symlink(t, "../meta.json", filepath.Join(dir, "workspace", "meta.png"))
			mustResolve(t, filepath.Join(dir, "offrail", "frame.png"), "SECRET-WORKSPACE-PNG")
			mustResolve(t, filepath.Join(dir, "offrail", "meta.png"), "SECRET-META")
		},
		refused: []string{"offrail/frame.png", "offrail/meta.png"},
		served:  []string{"showcase.mp4", "screenshots/cp_0.png", "segments/seg_0.mp4"},
	}, {
		name: "sibling-run and outside-store links",
		arrange: func(t *testing.T, st *runstore.Store, dir string) {
			siblingDir := filepath.Join(st.RunsDir(), "r-rain-window", "20261205-223209_manual_sibling")
			for _, sub := range []string{"screenshots", "segments"} {
				if err := os.MkdirAll(filepath.Join(siblingDir, sub), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(siblingDir, "screenshots", "s.png"), []byte("SECRET-SIBLING-PNG"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(siblingDir, "segments", "seg_9.mp4"), []byte("SECRET-SIBLING-MP4"), 0o644); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "outside.png")
			if err := os.WriteFile(outside, []byte("SECRET-OUTSIDE-STORE"), 0o644); err != nil {
				t.Fatal(err)
			}
			symlink(t, "../../20261205-223209_manual_sibling/screenshots/s.png", filepath.Join(dir, "screenshots", "sibling.png"))
			symlink(t, outside, filepath.Join(dir, "screenshots", "outside.png"))
			if err := os.RemoveAll(filepath.Join(dir, "segments")); err != nil {
				t.Fatal(err)
			}
			symlink(t, "../20261205-223209_manual_sibling/segments", filepath.Join(dir, "segments"))
			mustResolve(t, filepath.Join(dir, "screenshots", "sibling.png"), "SECRET-SIBLING-PNG")
			mustResolve(t, filepath.Join(dir, "screenshots", "outside.png"), "SECRET-OUTSIDE-STORE")
			mustResolve(t, filepath.Join(dir, "segments", "seg_9.mp4"), "SECRET-SIBLING-MP4")
		},
		refused: []string{"screenshots/sibling.png", "screenshots/outside.png", "segments/seg_9.mp4"},
		served:  []string{"showcase.mp4", "screenshots/cp_0.png", "offrail/cp_0_left.png"},
	}}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			st, rawID, pubID, dir, public := seedMediaRun(t)
			sc.arrange(t, st, dir)
			srv := server.New(server.Options{Store: st})
			defer srv.Close()
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()
			client := noRedirectClient()
			for _, id := range []string{rawID, pubID} {
				for _, rel := range sc.refused {
					assertMediaNotFound(t, client, ts.URL+"/media/"+id+"/"+rel)
				}
				for _, rel := range sc.served {
					code, body := firstResponse(t, client, ts.URL+"/media/"+id+"/"+rel)
					if code != http.StatusOK || !bytes.Equal(body, public[rel]) {
						t.Fatalf("regular %s via %s: status=%d body=%q", rel, id, code, body)
					}
				}
			}
		})
	}
}

// TestMediaMalformedPathsAre404OnFirstResponse drives the public router and records the first
// response without following redirects: every malformed media path must be a 404, never a 400,
// a mux 307 or the bytes of the asset its cleaned form would name.
func TestMediaMalformedPathsAre404OnFirstResponse(t *testing.T) {
	st, rawID, pubID, _, public := seedMediaRun(t)
	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	client := noRedirectClient()

	for _, id := range []string{rawID, pubID} {
		task, run, _ := strings.Cut(id, "/")
		for _, p := range []string{
			"/media/" + id + "/screenshots/..foo.png",
			"/media/" + id + "/screenshots/../meta.json",
			"/media/" + id + "/screenshots/../showcase.mp4",
			"/media/" + id + "/showcase.mp4/",
			"/media/" + id + "/screenshots/cp_0.png/",
			"/media/" + id + "//showcase.mp4",
			"/media/" + id + "/screenshots//cp_0.png",
			"/media//" + id + "/showcase.mp4",
			"/media/" + task + "//" + run + "/showcase.mp4",
			"/media/" + id + "/./showcase.mp4",
			"/media/" + id + "/%2e%2e/%2e%2e/meta.json",
			"/media/" + id + "/screenshots/%2E%2E/meta.json",
			"/media/" + id + "/screenshots%2fcp_0.png",
			"/media/" + task + "%2F" + run + "/showcase.mp4",
			"/media/" + id + "/screenshots%5ccp_0.png",
			"/media/" + id + "/",
			"/media/" + id,
			"/media/",
		} {
			assertMediaNotFound(t, client, ts.URL+p)
		}
		for _, rel := range []string{"showcase.mp4", "screenshots/cp_0.png"} {
			code, body := firstResponse(t, client, ts.URL+"/media/"+id+"/"+rel)
			if code != http.StatusOK || !bytes.Equal(body, public[rel]) {
				t.Fatalf("legitimate %s via %s: status=%d body=%q", rel, id, code, body)
			}
		}
	}
}

// countRunDirs returns how many run directories exist under the store's runs/ tree.
func countRunDirs(t *testing.T, st *runstore.Store) int {
	t.Helper()
	n := 0
	tasks, err := os.ReadDir(st.RunsDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, td := range tasks {
		if !td.IsDir() {
			continue
		}
		runs, err := os.ReadDir(filepath.Join(st.RunsDir(), td.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, rd := range runs {
			if rd.IsDir() {
				n++
			}
		}
	}
	return n
}

func TestPatchJudgeRejectsSelfJudgingAndInvalidReports(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	qwen := seedRun(t, st, "r-rain-window", "demo", "omp", "Qwen/Qwen4-35B-A3B", 60, 80)
	opus := seedRun(t, st, "r-glass-counter", "demo", "claude", "claude-opus-5-5", 60, 80)
	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	patch := func(runID, body string) (int, []byte) {
		return httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+runID+"/judge", body)
	}
	cases := []struct {
		name, runID, body, wantErr string
	}{
		{"exact self judge", qwen.Meta.ID, `{"judge_harness":"omp","judge_model":"Qwen/Qwen4-35B-A3B","overall":90,"summary":"great"}`, "independent"},
		{"leaf self judge", qwen.Meta.ID, `{"judge_harness":"omp","judge_model":"qwen4-35b-a3b","overall":90,"summary":"great"}`, "independent"},
		{"host-prefixed self judge", qwen.Meta.ID, `{"judge_model":"privatehost/Qwen/Qwen4-35B-A3B","overall":90,"summary":"great"}`, "independent"},
		{"effort suffix self judge", opus.Meta.ID, `{"judge_harness":"claude","judge_model":"claude-opus-5-5-high","overall":90,"summary":"great"}`, "independent"},
		{"NaN overall", qwen.Meta.ID, `{"judge_model":"claude-opus-5-5","overall":NaN,"summary":"x"}`, "invalid judge JSON"},
		{"negative overall", qwen.Meta.ID, `{"judge_model":"claude-opus-5-5","overall":-1,"summary":"x"}`, "[0, 100]"},
		{"overall above 100", qwen.Meta.ID, `{"judge_model":"claude-opus-5-5","overall":100.5,"summary":"x"}`, "[0, 100]"},
		{"empty judge_model", qwen.Meta.ID, `{"judge_harness":"claude","judge_model":"  ","overall":70,"summary":"x"}`, "judge_model"},
	}
	for _, tc := range cases {
		code, body := patch(tc.runID, tc.body)
		if code != http.StatusBadRequest || !strings.Contains(string(body), tc.wantErr) {
			t.Errorf("%s: status=%d body=%s, want 400 containing %q", tc.name, code, body, tc.wantErr)
		}
	}
	// Rejections leave the seeded judge report untouched.
	if b, err := st.Load(qwen.Meta.ID); err != nil || b.Judge == nil || b.Judge.JudgeModel != "opus" {
		t.Fatalf("rejected PATCH changed stored judge: err=%v judge=%+v", err, b.Judge)
	}

	code, body := patch(qwen.Meta.ID, `{"judge_harness":"claude","judge_model":"claude-opus-5-5","overall":72,"summary":"independent"}`)
	if code != http.StatusOK {
		t.Fatalf("independent judge: status=%d body=%s", code, body)
	}
	if b, err := st.Load(qwen.Meta.ID); err != nil || b.Judge == nil || b.Judge.JudgeModel != "claude-opus-5-5" || b.Judge.Overall != 72 {
		t.Fatalf("independent judge not stored: err=%v judge=%+v", err, b.Judge)
	}
}

func TestSubmitValidatesJudgeBeforeCreatingRun(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	meta := runstore.RunMeta{
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "omp",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    time.Now().UTC(),
	}
	mb, _ := json.Marshal(meta)
	post := func(judge string) (int, string) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("meta", string(mb))
		_ = mw.WriteField("eval", `{"passed":true}`)
		if judge != "" {
			_ = mw.WriteField("judge", judge)
		}
		_ = mw.Close()
		resp, err := http.Post(ts.URL+"/api/v1/submissions", mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	for name, judge := range map[string]string{
		"malformed JSON": `{"judge_model": "claude-opus-5-5", "overall": `,
		"self judge":     `{"judge_harness":"omp","judge_model":"qwen4-35b-a3b","overall":95,"summary":"mine"}`,
		"empty model":    `{"judge_harness":"claude","overall":70,"summary":"x"}`,
		"out of range":   `{"judge_model":"claude-opus-5-5","overall":101,"summary":"x"}`,
	} {
		code, body := post(judge)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status=%d body=%s, want 400", name, code, body)
		}
		if n := countRunDirs(t, st); n != 0 {
			t.Fatalf("%s: rejected submission left %d run directories on disk", name, n)
		}
	}

	code, body := post(`{"judge_harness":"claude","judge_model":"claude-opus-5-5","overall":72,"summary":"independent"}`)
	if code != http.StatusCreated {
		t.Fatalf("independent judge submit: status=%d body=%s", code, body)
	}
	var sub struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(body), &sub); err != nil || sub.RunID == "" {
		t.Fatalf("submit response %s: %v", body, err)
	}
	if n := countRunDirs(t, st); n != 1 {
		t.Fatalf("accepted submission created %d run directories, want 1", n)
	}
	b, err := st.Load(sub.RunID)
	if err != nil || b.Judge == nil || b.Judge.JudgeModel != "claude-opus-5-5" || b.Judge.RunID != sub.RunID {
		t.Fatalf("stored judge: err=%v judge=%+v", err, b.Judge)
	}
}

// judgeTestServer starts a submit-enabled server over a fresh store.
func judgeTestServer(t *testing.T) (*runstore.Store, *httptest.Server) {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return st, ts
}

// postSubmission posts a multipart submission with meta and, when withJudge is set, a judge
// field carrying judge verbatim (even when it is empty).
func postSubmission(t *testing.T, ts *httptest.Server, meta runstore.RunMeta, withJudge bool, judge string) (int, string) {
	t.Helper()
	mb, _ := json.Marshal(meta)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("meta", string(mb))
	_ = mw.WriteField("eval", `{"passed":true}`)
	if withJudge {
		_ = mw.WriteField("judge", judge)
	}
	_ = mw.Close()
	resp, err := http.Post(ts.URL+"/api/v1/submissions", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

// TestSubmitKeepsSubmittedRouteAliasForJudgeChecks covers a submission whose recipe replaces the
// submitted model route: a judge naming that route is refused on POST and on a later PATCH
// /judge, and the internal alias never appears in public responses.
func TestSubmitKeepsSubmittedRouteAliasForJudgeChecks(t *testing.T) {
	st, ts := judgeTestServer(t)
	meta := runstore.RunMeta{
		Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "omp",
		Model: "test-rack/alex-swarm", IsLocal: true, StartedAt: time.Now().UTC(),
		Recipe:       &runstore.RecipeInfo{ID: "rack/x", Model: "Qwen/Qwen4-35B-A3B"},
		ModelAliases: []string{"client/supplied"},
	}
	for _, jm := range []string{"alex-swarm", "test-rack/alex-swarm", "local/alex-swarm-high", "ALEX-SWARM"} {
		code, body := postSubmission(t, ts, meta, true, `{"judge_model":"`+jm+`","overall":90,"summary":"mine"}`)
		if code != http.StatusBadRequest || !strings.Contains(body, "independent") {
			t.Errorf("POST judge %q: status=%d body=%s, want 400 independent", jm, code, body)
		}
	}
	if n := countRunDirs(t, st); n != 0 {
		t.Fatalf("rejected submissions left %d run directories", n)
	}

	code, body := postSubmission(t, ts, meta, false, "")
	if code != http.StatusCreated {
		t.Fatalf("submit: status=%d body=%s", code, body)
	}
	var sub struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(body), &sub); err != nil || sub.RunID == "" {
		t.Fatalf("submit response %s: %v", body, err)
	}
	b, err := st.Load(sub.RunID)
	if err != nil || b.Meta.Model != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("stored meta: %+v %v", b.Meta, err)
	}
	if want := []string{"local/alex-swarm"}; strings.Join(b.Meta.ModelAliases, ",") != strings.Join(want, ",") {
		t.Fatalf("stored aliases = %v, want %v (client-supplied aliases dropped)", b.Meta.ModelAliases, want)
	}

	patch := func(body string) (int, []byte) {
		return httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+sub.RunID+"/judge", body)
	}
	if code, body := patch(`{"judge_model":"alex-swarm","overall":90,"summary":"mine"}`); code != http.StatusBadRequest {
		t.Fatalf("PATCH judge matching submitted route: status=%d body=%s, want 400", code, body)
	}
	if code, body := patch(`{"judge_model":"claude-opus-5-5","overall":70,"summary":"ok"}`); code != http.StatusOK {
		t.Fatalf("independent PATCH judge: status=%d body=%s", code, body)
	}
	for _, path := range []string{"/api/v1/runs/" + sub.RunID, "/api/v1/runs"} {
		code, raw := httpDo(t, http.MethodGet, ts.URL+path, "")
		if code != http.StatusOK || strings.Contains(string(raw), "model_aliases") || strings.Contains(string(raw), "alex-swarm") {
			t.Fatalf("GET %s exposes internal aliases: status=%d body=%s", path, code, raw)
		}
	}
}

// TestPatchRecipeRevalidatesAttachedJudge covers a recipe update whose declared model is the
// attached judge's own model: it is refused before anything is saved. An unrelated recipe is
// accepted and the previous public model is kept as an alias for later judge checks.
func TestPatchRecipeRevalidatesAttachedJudge(t *testing.T) {
	st, ts := judgeTestServer(t)
	run := seedRun(t, st, "r-rain-window", "demo", "omp", "Qwen/Qwen4-35B-A3B", 60, 80) // judge "opus"
	recipe := func(body string) (int, []byte) {
		return httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+run.Meta.ID+"/recipe", body)
	}
	if code, body := recipe(`{"id":"r1","model":"anthropic/opus"}`); code != http.StatusBadRequest || !strings.Contains(string(body), "judge") {
		t.Fatalf("conflicting recipe: status=%d body=%s, want 400", code, body)
	}
	if b, err := st.Load(run.Meta.ID); err != nil || b.Meta.Recipe != nil {
		t.Fatalf("refused recipe was saved: %+v %v", b.Meta.Recipe, err)
	}

	if code, body := recipe(`{"id":"r2","model":"acme/Other-Weights"}`); code != http.StatusOK {
		t.Fatalf("independent recipe: status=%d body=%s", code, body)
	}
	b, err := st.Load(run.Meta.ID)
	if err != nil || b.Meta.Recipe == nil || b.Meta.PublicModel() != "acme/Other-Weights" {
		t.Fatalf("recipe not stored: %+v %v", b.Meta, err)
	}
	if strings.Join(b.Meta.ModelAliases, ",") != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("previous public model not kept as alias: %v", b.Meta.ModelAliases)
	}
	code, body := httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+run.Meta.ID+"/judge", `{"judge_model":"qwen4-35b-a3b","overall":90,"summary":"mine"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("judge matching the pre-recipe model: status=%d body=%s, want 400", code, body)
	}
}

// TestJudgeRequiresConcreteIndependentModel covers judge identities that name no model and
// effort-suffixed self judges across the whole effort vocabulary, on PATCH and POST.
func TestJudgeRequiresConcreteIndependentModel(t *testing.T) {
	st, ts := judgeTestServer(t)
	opus := seedRun(t, st, "r-glass-counter", "demo", "claude", "claude-opus-5-5", 60, 80)
	patch := func(body string) (int, []byte) {
		return httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+opus.Meta.ID+"/judge", body)
	}
	for _, jm := range []string{"default", "DEFAULT", " Default ", "///", " / / ", "   ", "default-high"} {
		body := `{"judge_model":"` + jm + `","overall":70,"summary":"x"}`
		if code, resp := patch(body); code != http.StatusBadRequest || !strings.Contains(string(resp), "judge_model") {
			t.Errorf("judge_model %q: status=%d body=%s, want 400", jm, code, resp)
		}
	}
	for _, suffix := range []string{"-minimal", "-low", "-medium", "-high", "-xhigh", "-max", "-ultra", "-fast", "-ultra-fast"} {
		body := `{"judge_model":"anthropic/claude-opus-5-5` + suffix + `","overall":70,"summary":"x"}`
		if code, resp := patch(body); code != http.StatusBadRequest || !strings.Contains(string(resp), "independent") {
			t.Errorf("self judge %q: status=%d body=%s, want 400 independent", suffix, code, resp)
		}
	}
	meta := runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B"}
	for _, jm := range []string{"default", "///", "qwen4-35b-a3b-minimal", "Qwen/Qwen4-35B-A3B-ultra"} {
		if code, resp := postSubmission(t, ts, meta, true, `{"judge_model":"`+jm+`","overall":70,"summary":"x"}`); code != http.StatusBadRequest {
			t.Errorf("POST judge %q: status=%d body=%s, want 400", jm, code, resp)
		}
	}
	if n := countRunDirs(t, st); n != 1 {
		t.Fatalf("rejected submissions created run directories: %d, want only the seed", n)
	}
}

// TestJudgeFieldPresenceAndRequiredOverall covers a judge field that is present but empty and
// reports without a numeric overall: all refused with no run directory created, while a
// legitimate overall of 0 is accepted on POST and PATCH.
func TestJudgeFieldPresenceAndRequiredOverall(t *testing.T) {
	st, ts := judgeTestServer(t)
	meta := runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B"}
	for name, judge := range map[string]string{
		"empty field":      "",
		"blank field":      "  \n ",
		"missing overall":  `{"judge_model":"claude-opus-5-5","summary":"x"}`,
		"null overall":     `{"judge_model":"claude-opus-5-5","overall":null,"summary":"x"}`,
		"string overall":   `{"judge_model":"claude-opus-5-5","overall":"90","summary":"x"}`,
		"non-object judge": `null`,
	} {
		if code, body := postSubmission(t, ts, meta, true, judge); code != http.StatusBadRequest {
			t.Errorf("POST %s: status=%d body=%s, want 400", name, code, body)
		}
		if n := countRunDirs(t, st); n != 0 {
			t.Fatalf("POST %s left %d run directories", name, n)
		}
	}
	code, body := postSubmission(t, ts, meta, true, `{"judge_model":"claude-opus-5-5","overall":0}`)
	if code != http.StatusCreated {
		t.Fatalf("POST overall 0: status=%d body=%s", code, body)
	}
	var sub struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(body), &sub); err != nil || sub.RunID == "" {
		t.Fatalf("submit response %s: %v", body, err)
	}
	if b, err := st.Load(sub.RunID); err != nil || b.Judge == nil || b.Judge.Overall != 0 {
		t.Fatalf("overall 0 judge not stored: %+v %v", b.Judge, err)
	}

	patch := func(body string) (int, []byte) {
		return httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+sub.RunID+"/judge", body)
	}
	for name, body := range map[string]string{
		"empty body":      "",
		"missing overall": `{"judge_model":"claude-sonnet-5-5","summary":"x"}`,
		"null overall":    `{"judge_model":"claude-sonnet-5-5","overall":null,"summary":"x"}`,
	} {
		if code, resp := patch(body); code != http.StatusBadRequest {
			t.Errorf("PATCH %s: status=%d body=%s, want 400", name, code, resp)
		}
	}
	if code, resp := patch(`{"judge_model":"claude-sonnet-5-5","overall":0}`); code != http.StatusOK {
		t.Fatalf("PATCH overall 0: status=%d body=%s", code, resp)
	}
	if b, err := st.Load(sub.RunID); err != nil || b.Judge == nil || b.Judge.JudgeModel != "claude-sonnet-5-5" || b.Judge.Overall != 0 {
		t.Fatalf("PATCH overall 0 not stored: %+v %v", b.Judge, err)
	}
}

// TestRunnerToClientSubmitPreservesProducingRoute runs a real runner.Execute whose recipe
// replaces the route it was produced through, then submits the bundle with client.Submit over
// both upload paths. The server must see the producing route exactly as for a direct multipart
// POST: a self-judge naming the route is refused on POST and on a later PATCH /judge.
func TestRunnerToClientSubmitPreservesProducingRoute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	recipe := &runstore.RecipeInfo{ID: "qwen4/5090", Model: "Qwen/Qwen4-35B-A3B"}
	bundle, err := runner.Execute(context.Background(), src, runner.RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene", SuiteVersion: "2.0"},
		User:        "tester",
		Harness:     "custom",
		Model:       "local/alex-swarm",
		Recipe:      recipe,
		CustomCmd:   `echo '<canvas></canvas>' > index.html`,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("runner.Execute: %v", err)
	}
	if bundle.Meta.Model != "Qwen/Qwen4-35B-A3B" || strings.Join(bundle.Meta.ModelAliases, ",") != "local/alex-swarm" {
		t.Fatalf("runner meta model=%q aliases=%v", bundle.Meta.Model, bundle.Meta.ModelAliases)
	}
	bundle.Eval = &runstore.EvalReport{Passed: true}

	// The reference: a direct multipart POST of the raw route plus recipe.
	dst, ts := judgeTestServer(t)
	rawMeta := runstore.RunMeta{Task: "r-rain-window", SuiteVersion: "2.0", User: "tester", Harness: "custom",
		Model: "local/alex-swarm", Recipe: recipe, StartedAt: time.Now().UTC()}
	code, body := postSubmission(t, ts, rawMeta, false, "")
	if code != http.StatusCreated {
		t.Fatalf("direct submit: status=%d body=%s", code, body)
	}
	var direct struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(body), &direct); err != nil {
		t.Fatal(err)
	}
	ref, err := dst.Load(direct.RunID)
	if err != nil {
		t.Fatal(err)
	}

	// A server that does not advertise chunked uploads forces client.Submit's multipart path.
	noChunk := http.NewServeMux()
	noChunk.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := server.New(server.Options{Store: dst, AllowSubmit: true})
	t.Cleanup(srv.Close)
	noChunk.Handle("/", srv.Handler())
	monoTS := httptest.NewServer(noChunk)
	t.Cleanup(monoTS.Close)

	for path, url := range map[string]string{"chunked": ts.URL, "multipart": monoTS.URL} {
		t.Run(path, func(t *testing.T) {
			before := countRunDirs(t, dst)
			for _, jm := range []string{"local/alex-swarm", "alex-swarm-high"} {
				selfJudged := bundle
				selfJudged.Judge = &runstore.JudgeReport{JudgeModel: jm, Overall: 95, Summary: "mine"}
				if _, err := client.Submit(url, "", selfJudged); err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "independent") {
					t.Fatalf("self-judged submit with %q: err=%v, want HTTP 400 independent", jm, err)
				}
			}
			if n := countRunDirs(t, dst); n != before {
				t.Fatalf("refused submissions created %d run directories", n-before)
			}

			res, err := client.Submit(url, "", bundle)
			if err != nil || !res.OK || res.RunID == "" {
				t.Fatalf("submit: err=%v res=%+v", err, res)
			}
			got, err := dst.Load(res.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Meta.Model != ref.Meta.Model || got.Meta.IsLocal != ref.Meta.IsLocal || !got.Meta.IsLocal ||
				strings.Join(got.Meta.ModelAliases, ",") != strings.Join(ref.Meta.ModelAliases, ",") ||
				strings.Join(got.Meta.ModelAliases, ",") != "local/alex-swarm" ||
				got.Meta.Recipe == nil || got.Meta.Recipe.Model != "Qwen/Qwen4-35B-A3B" {
				t.Fatalf("client-submitted identity differs from direct POST:\n client model=%q local=%v aliases=%v recipe=%+v\n direct model=%q local=%v aliases=%v",
					got.Meta.Model, got.Meta.IsLocal, got.Meta.ModelAliases, got.Meta.Recipe, ref.Meta.Model, ref.Meta.IsLocal, ref.Meta.ModelAliases)
			}
			patch := func(body string) (int, []byte) {
				return httpDo(t, http.MethodPatch, url+"/api/v1/submissions/"+res.RunID+"/judge", body)
			}
			if code, body := patch(`{"judge_model":"local/alex-swarm","overall":90,"summary":"mine"}`); code != http.StatusBadRequest || !strings.Contains(string(body), "independent") {
				t.Fatalf("PATCH judge local/alex-swarm: status=%d body=%s, want 400", code, body)
			}
			if code, body := patch(`{"judge_model":"claude-opus-5-5","overall":70,"summary":"ok"}`); code != http.StatusOK {
				t.Fatalf("independent PATCH judge: status=%d body=%s", code, body)
			}
		})
	}
}

// TestRunnerToClientSubmitKeepsProducingRouteAfterRecipeReplacement produces a run through
// "local/alex-swarm" with recipe model Qwen/Qwen4, then replaces the recipe with Qwen/Updated as
// submit --recipe does before uploading. Sorted aliases would now start with Qwen/Qwen4, but the
// client must still send the producing route, so the server refuses a judge naming it on POST
// and on a later PATCH /judge, while the public run omits the internal routing metadata.
func TestRunnerToClientSubmitKeepsProducingRouteAfterRecipeReplacement(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := runner.Execute(context.Background(), src, runner.RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene", SuiteVersion: "2.0"},
		User:        "tester",
		Harness:     "custom",
		Model:       "local/alex-swarm",
		Recipe:      &runstore.RecipeInfo{ID: "qwen4/5090", Model: "Qwen/Qwen4"},
		CustomCmd:   `echo '<canvas></canvas>' > index.html`,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("runner.Execute: %v", err)
	}
	if bundle.Meta.ProducingRoute != "local/alex-swarm" {
		t.Fatalf("runner producing route = %q", bundle.Meta.ProducingRoute)
	}
	bundle.Eval = &runstore.EvalReport{Passed: true}
	// submit --recipe replaces the local recipe before upload.
	bundle.Meta.Recipe = &runstore.RecipeInfo{ID: "qwen-updated/5090", Model: "Qwen/Updated"}

	dst, ts := judgeTestServer(t)
	noChunk := http.NewServeMux()
	noChunk.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := server.New(server.Options{Store: dst, AllowSubmit: true})
	t.Cleanup(srv.Close)
	noChunk.Handle("/", srv.Handler())
	monoTS := httptest.NewServer(noChunk)
	t.Cleanup(monoTS.Close)

	for path, url := range map[string]string{"chunked": ts.URL, "multipart": monoTS.URL} {
		t.Run(path, func(t *testing.T) {
			before := countRunDirs(t, dst)
			selfJudged := bundle
			selfJudged.Judge = &runstore.JudgeReport{JudgeModel: "local/alex-swarm", Overall: 95, Summary: "mine"}
			if _, err := client.Submit(url, "", selfJudged); err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "independent") {
				t.Fatalf("self-judged submit: err=%v, want HTTP 400 independent", err)
			}
			if n := countRunDirs(t, dst); n != before {
				t.Fatalf("refused submission created %d run directories", n-before)
			}

			res, err := client.Submit(url, "", bundle)
			if err != nil || !res.OK || res.RunID == "" {
				t.Fatalf("submit: err=%v res=%+v", err, res)
			}
			got, err := dst.Load(res.RunID)
			if err != nil {
				t.Fatal(err)
			}
			hasRoute := false
			for _, a := range got.Meta.ModelAliases {
				hasRoute = hasRoute || a == "local/alex-swarm"
			}
			if got.Meta.Model != "Qwen/Updated" || !hasRoute || got.Meta.ProducingRoute != "local/alex-swarm" || !got.Meta.IsLocal {
				t.Fatalf("stored model=%q aliases=%v producing_route=%q local=%v", got.Meta.Model, got.Meta.ModelAliases, got.Meta.ProducingRoute, got.Meta.IsLocal)
			}
			code, body := httpDo(t, http.MethodPatch, url+"/api/v1/submissions/"+res.RunID+"/judge", `{"judge_model":"local/alex-swarm","overall":90,"summary":"mine"}`)
			if code != http.StatusBadRequest || !strings.Contains(string(body), "independent") {
				t.Fatalf("PATCH judge local/alex-swarm: status=%d body=%s, want 400", code, body)
			}
			code, body = httpDo(t, http.MethodGet, url+"/api/v1/runs/"+res.RunID, "")
			if code != http.StatusOK {
				t.Fatalf("GET run: status=%d body=%s", code, body)
			}
			if strings.Contains(string(body), "producing_route") || strings.Contains(string(body), "model_aliases") || strings.Contains(string(body), "alex-swarm") {
				t.Fatalf("public run exposes routing metadata: %s", body)
			}
		})
	}
}

// TestClientSubmitCarriesProducingRouteForLegacyAndModelLessRecipe covers the two restamps that
// once lost the producing route: a bundle from the preceding runner (no ProducingRoute, the route
// as its sole alias) restamped with a new recipe model, and a current bundle restamped with a
// recipe that declares no model. Over both transports the server must store the producing
// route and refuse a judge matching any identity of the run on POST and on PATCH.
func TestClientSubmitCarriesProducingRouteForLegacyAndModelLessRecipe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, err := runner.Execute(context.Background(), src, runner.RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene", SuiteVersion: "2.0"},
		User:        "tester",
		Harness:     "custom",
		Model:       "local/alex-swarm",
		Recipe:      &runstore.RecipeInfo{ID: "qwen4/5090", Model: "Qwen/Qwen4"},
		CustomCmd:   `echo '<canvas></canvas>' > index.html`,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("runner.Execute: %v", err)
	}
	base.Eval = &runstore.EvalReport{Passed: true}
	legacy := base
	legacy.Meta.ProducingRoute = ""
	legacy.Meta.Model = "Qwen/Qwen4"
	legacy.Meta.ModelAliases = []string{"local/alex-swarm"}
	legacy.Meta.Recipe = &runstore.RecipeInfo{ID: "r2", Model: "Qwen/Updated"}
	current := base
	current.Meta.ProducingRoute = "local/alex-swarm"
	current.Meta.Model = "Qwen/Qwen4"
	current.Meta.Recipe = &runstore.RecipeInfo{ID: "custom", Model: ""}

	dst, ts := judgeTestServer(t)
	noChunk := http.NewServeMux()
	noChunk.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := server.New(server.Options{Store: dst, AllowSubmit: true})
	t.Cleanup(srv.Close)
	noChunk.Handle("/", srv.Handler())
	monoTS := httptest.NewServer(noChunk)
	t.Cleanup(monoTS.Close)

	cases := []struct {
		name      string
		bundle    runstore.RunBundle
		wantModel string
		judges    []string
	}{
		{"legacy", legacy, "Qwen/Updated", []string{"local/alex-swarm"}},
		{"model-less recipe", current, "Qwen/Qwen4", []string{"Qwen/Qwen4", "local/alex-swarm"}},
	}
	for _, tc := range cases {
		for path, url := range map[string]string{"chunked": ts.URL, "multipart": monoTS.URL} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				for _, jm := range tc.judges {
					before := countRunDirs(t, dst)
					selfJudged := tc.bundle
					selfJudged.Judge = &runstore.JudgeReport{JudgeModel: jm, Overall: 95, Summary: "mine"}
					if _, err := client.Submit(url, "", selfJudged); err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "independent") {
						t.Fatalf("POST judged by %s: err=%v, want HTTP 400 independent", jm, err)
					}
					if n := countRunDirs(t, dst); n != before {
						t.Fatalf("refused submission created %d run directories", n-before)
					}
				}
				res, err := client.Submit(url, "", tc.bundle)
				if err != nil || !res.OK || res.RunID == "" {
					t.Fatalf("submit: err=%v res=%+v", err, res)
				}
				got, err := dst.Load(res.RunID)
				if err != nil {
					t.Fatal(err)
				}
				hasRoute := false
				for _, a := range got.Meta.ModelAliases {
					hasRoute = hasRoute || a == "local/alex-swarm"
				}
				if got.Meta.Model != tc.wantModel || !hasRoute || got.Meta.ProducingRoute != "local/alex-swarm" {
					t.Fatalf("stored model=%q aliases=%v producing_route=%q, want model %q with route local/alex-swarm", got.Meta.Model, got.Meta.ModelAliases, got.Meta.ProducingRoute, tc.wantModel)
				}
				for _, jm := range tc.judges {
					code, body := httpDo(t, http.MethodPatch, url+"/api/v1/submissions/"+res.RunID+"/judge", `{"judge_model":"`+jm+`","overall":90,"summary":"mine"}`)
					if code != http.StatusBadRequest || !strings.Contains(string(body), "independent") {
						t.Fatalf("PATCH judge %s: status=%d body=%s, want 400", jm, code, body)
					}
				}
			})
		}
	}
}

// TestClientSubmitPreservesRouteWhenAttachingFirstRecipe uploads a run recorded before any
// recipe (its route lives only in Model, with no ProducingRoute and no aliases) after its first
// recipe is attached. The original model must survive as the producing route and an alias, so
// judging with it is refused on POST and PATCH while an independent judge is accepted.
func TestClientSubmitPreservesRouteWhenAttachingFirstRecipe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base, err := runner.Execute(context.Background(), src, runner.RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene", SuiteVersion: "2.0"},
		User:        "tester",
		Harness:     "custom",
		Model:       "local/alex-swarm",
		CustomCmd:   `echo '<canvas></canvas>' > index.html`,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("runner.Execute: %v", err)
	}
	base.Eval = &runstore.EvalReport{Passed: true}
	older := base
	older.Meta.Model = "local/alex-swarm"
	older.Meta.ProducingRoute = ""
	older.Meta.ModelAliases = nil
	older.Meta.Recipe = &runstore.RecipeInfo{ID: "r1", Model: "Qwen/Updated"}

	dst, ts := judgeTestServer(t)
	noChunk := http.NewServeMux()
	noChunk.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := server.New(server.Options{Store: dst, AllowSubmit: true})
	t.Cleanup(srv.Close)
	noChunk.Handle("/", srv.Handler())
	monoTS := httptest.NewServer(noChunk)
	t.Cleanup(monoTS.Close)

	for path, url := range map[string]string{"chunked": ts.URL, "multipart": monoTS.URL} {
		t.Run(path, func(t *testing.T) {
			before := countRunDirs(t, dst)
			selfJudged := older
			selfJudged.Judge = &runstore.JudgeReport{JudgeModel: "local/alex-swarm", Overall: 95, Summary: "mine"}
			if _, err := client.Submit(url, "", selfJudged); err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "independent") {
				t.Fatalf("POST judged by the producing route: err=%v, want HTTP 400 independent", err)
			}
			if n := countRunDirs(t, dst); n != before {
				t.Fatalf("refused submission created %d run directories", n-before)
			}
			judged := older
			judged.Judge = &runstore.JudgeReport{JudgeModel: "claude-opus-5-5", Overall: 80, Summary: "independent"}
			if res, err := client.Submit(url, "", judged); err != nil || !res.OK || res.RunID == "" {
				t.Fatalf("POST with an independent judge: err=%v res=%+v", err, res)
			}

			res, err := client.Submit(url, "", older)
			if err != nil || !res.OK || res.RunID == "" {
				t.Fatalf("submit: err=%v res=%+v", err, res)
			}
			got, err := dst.Load(res.RunID)
			if err != nil {
				t.Fatal(err)
			}
			hasRoute := false
			for _, a := range got.Meta.ModelAliases {
				hasRoute = hasRoute || a == "local/alex-swarm"
			}
			if got.Meta.Model != "Qwen/Updated" || got.Meta.ProducingRoute != "local/alex-swarm" || !hasRoute {
				t.Fatalf("stored model=%q producing_route=%q aliases=%v, want Qwen/Updated with route and alias local/alex-swarm", got.Meta.Model, got.Meta.ProducingRoute, got.Meta.ModelAliases)
			}
			judgeURL := url + "/api/v1/submissions/" + res.RunID + "/judge"
			if code, body := httpDo(t, http.MethodPatch, judgeURL, `{"judge_model":"local/alex-swarm","overall":90,"summary":"mine"}`); code != http.StatusBadRequest || !strings.Contains(string(body), "independent") {
				t.Fatalf("PATCH judge local/alex-swarm: status=%d body=%s, want 400", code, body)
			}
			if code, body := httpDo(t, http.MethodPatch, judgeURL, `{"judge_model":"claude-opus-5-5","overall":90,"summary":"independent"}`); code != http.StatusOK {
				t.Fatalf("PATCH independent judge: status=%d body=%s, want 200", code, body)
			}
		})
	}
}

// patchResult is one concurrent PATCH response.
type patchResult struct {
	code int
	body string
	err  error
}

// concurrentPatch sends a PATCH from a goroutine without calling t.Fatal there.
func concurrentPatch(url, body string, start <-chan struct{}, out *patchResult, wg *sync.WaitGroup) {
	defer wg.Done()
	<-start
	req, err := http.NewRequest(http.MethodPatch, url, strings.NewReader(body))
	if err != nil {
		out.err = err
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		out.err = err
		return
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	out.code, out.body = resp.StatusCode, buf.String()
}

// TestConcurrentRecipeAndJudgePatchNeverStoreSelfJudgment races PATCH /recipe (declaring
// claude-opus-5-5) against PATCH /judge (judging with claude-opus-5-5) on the same run, addressed
// by raw ID and by public alias ID. Each update alone is valid; together they would make the
// judge the evaluated model. Exactly one must fail with 400 and the stored pair must never be a
// self-judgment.
func TestConcurrentRecipeAndJudgePatchNeverStoreSelfJudgment(t *testing.T) {
	const recipeBody = `{"id":"race/opus","model":"claude-opus-5-5"}`
	const judgeBody = `{"judge_model":"claude-opus-5-5","overall":70,"summary":"race"}`
	check := func(t *testing.T, st *runstore.Store, rawID string, recipe, judge patchResult) {
		t.Helper()
		for name, r := range map[string]patchResult{"recipe": recipe, "judge": judge} {
			if r.err != nil {
				t.Fatalf("%s PATCH: %v", name, r.err)
			}
			if r.code != http.StatusOK && r.code != http.StatusBadRequest {
				t.Fatalf("%s PATCH: status=%d body=%s", name, r.code, r.body)
			}
		}
		if (recipe.code == http.StatusOK) == (judge.code == http.StatusOK) {
			t.Fatalf("want exactly one PATCH refused: recipe=%d %s judge=%d %s", recipe.code, recipe.body, judge.code, judge.body)
		}
		b, err := st.Load(rawID)
		if err != nil {
			t.Fatal(err)
		}
		recipeStored := b.Meta.Recipe != nil && b.Meta.Recipe.Model == "claude-opus-5-5"
		judgeStored := b.Judge != nil && b.Judge.JudgeModel == "claude-opus-5-5"
		if recipeStored && judgeStored {
			t.Fatalf("stored a self-judging pair: model=%q judge=%q", b.Meta.PublicModel(), b.Judge.JudgeModel)
		}
		if recipeStored != (recipe.code == http.StatusOK) || judgeStored != (judge.code == http.StatusOK) {
			t.Fatalf("stored state disagrees with responses: recipe stored=%v (%d), judge stored=%v (%d)",
				recipeStored, recipe.code, judgeStored, judge.code)
		}
	}
	race := func(baseURL, recipeID, judgeID string) (patchResult, patchResult) {
		var recipe, judge patchResult
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go concurrentPatch(baseURL+"/api/v1/submissions/"+recipeID+"/recipe", recipeBody, start, &recipe, &wg)
		go concurrentPatch(baseURL+"/api/v1/submissions/"+judgeID+"/judge", judgeBody, start, &judge, &wg)
		close(start)
		wg.Wait()
		return recipe, judge
	}

	t.Run("raw ID", func(t *testing.T) {
		st, ts := judgeTestServer(t)
		for i := 0; i < 25; i++ {
			run := seedRun(t, st, "r-rain-window", "demo", "omp", "Qwen/Qwen4-35B-A3B", 60, 80)
			recipe, judge := race(ts.URL, run.Meta.ID, run.Meta.ID)
			check(t, st, run.Meta.ID, recipe, judge)
		}
	})
	t.Run("raw and public alias ID", func(t *testing.T) {
		for i := 0; i < 10; i++ {
			st, ts := judgeTestServer(t)
			rawID, _, _ := seedPreUpgradeRun(t, st, runstore.EvalReport{Passed: true})
			b, err := st.Load(rawID)
			if err != nil {
				t.Fatal(err)
			}
			pubID := runstore.PublicRunID(b.Meta)
			if pubID == rawID {
				t.Fatalf("seed run has no distinct public ID")
			}
			recipeID, judgeID := rawID, pubID
			if i%2 == 1 {
				recipeID, judgeID = pubID, rawID
			}
			recipe, judge := race(ts.URL, recipeID, judgeID)
			check(t, st, rawID, recipe, judge)
		}
	})
}

// TestJudgeRejectsProviderQualifiedDefaultLeaf covers judge routes whose leaf is "default"
// behind a provider or host prefix: they name no concrete model and are refused on PATCH and
// POST without creating a run.
func TestJudgeRejectsProviderQualifiedDefaultLeaf(t *testing.T) {
	st, ts := judgeTestServer(t)
	run := seedRun(t, st, "r-rain-window", "demo", "omp", "Qwen/Qwen4-35B-A3B", 60, 80)
	meta := runstore.RunMeta{Task: "r-rain-window", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B"}
	for _, jm := range []string{"local/default", "openai/default", "local/default-high", "OpenAI/Default", " local / default ", "privatehost/org/default-xhigh"} {
		body := `{"judge_model":"` + jm + `","overall":70,"summary":"x"}`
		code, resp := httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+run.Meta.ID+"/judge", body)
		if code != http.StatusBadRequest || !strings.Contains(string(resp), "judge_model must identify a concrete model") {
			t.Errorf("PATCH judge_model %q: status=%d body=%s, want 400 concrete model", jm, code, resp)
		}
		if code, resp := postSubmission(t, ts, meta, true, body); code != http.StatusBadRequest || !strings.Contains(resp, "judge_model must identify a concrete model") {
			t.Errorf("POST judge_model %q: status=%d body=%s, want 400 concrete model", jm, code, resp)
		}
	}
	if n := countRunDirs(t, st); n != 1 {
		t.Fatalf("refused submissions created run directories: %d, want only the seed", n)
	}
	// A model that merely contains "default" in its leaf is still concrete.
	if code, resp := httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+run.Meta.ID+"/judge", `{"judge_model":"acme/default-judge-v2","overall":70,"summary":"x"}`); code != http.StatusOK {
		t.Fatalf("concrete judge with default in its name: status=%d body=%s", code, resp)
	}
}

func TestLeaderboardBestPerModelCompleteAndScreenshots(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	allScenes := []string{"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"}
	rt := true
	seedV2 := func(task, model, effort string, rec *runstore.RecipeInfo, fps float64, wallS float64, passed bool, writeShots bool) string {
		t.Helper()
		id, dir, err := st.NewRunDir(task, "alex", model)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SaveMeta(dir, runstore.RunMeta{
			ID:           id,
			Task:         task,
			SuiteVersion: "2.0",
			User:         "tester",
			Harness:      "alex",
			Model:        model,
			Effort:       effort,
			WallSeconds:  wallS,
			Recipe:       rec,
		}); err != nil {
			t.Fatal(err)
		}
		ev := runstore.EvalReport{
			RunID:        id,
			Task:         task,
			SuiteVersion: "2.0",
			Passed:       passed,
			AvgFPS:       fps,
			Realtime:     &rt,
		}
		if writeShots {
			for _, name := range []string{"cp_0.png", "cp_1.png", "cp_2.png"} {
				p := filepath.Join(dir, "screenshots", name)
				if err := os.WriteFile(p, []byte("png-"+name), 0o644); err != nil {
					t.Fatal(err)
				}
				ev.CheckpointShots = append(ev.CheckpointShots, "screenshots/"+name)
				ev.Screenshots = append(ev.Screenshots, "screenshots/"+name)
			}
		}
		if err := st.SaveEval(dir, ev); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Model A (Qwen/Qwen4-35B-A3B):
	// - Stack 1 (strata): 5/5 passing, fast (higher score) + screenshots on r-rain-window
	// - Stack 2 (vllm): 5/5 passing, slower (lower score)
	// - Stack 3 (ollama): partial 2/5 passing
	recStrata := &runstore.RecipeInfo{ID: "qwen4/strata-fp8", Engine: "Strata", Model: "Qwen/Qwen4-35B-A3B"}
	recVLLM := &runstore.RecipeInfo{ID: "qwen4/vllm-fp8", Engine: "vLLM", Model: "Qwen/Qwen4-35B-A3B"}
	recOllama := &runstore.RecipeInfo{ID: "qwen4/ollama", Engine: "Ollama", Model: "Qwen/Qwen4-35B-A3B"}
	for i, sc := range allScenes {
		seedV2(sc, "Qwen/Qwen4-35B-A3B", "high", recStrata, 60, 180, true, i == 0)
		seedV2(sc, "Qwen/Qwen4-35B-A3B-high", "high", recVLLM, 45, 900, true, false)
	}
	seedV2("r-rain-window", "Qwen/Qwen4-35B-A3B", "", recOllama, 60, 180, true, false)
	seedV2("r-glass-counter", "Qwen/Qwen4-35B-A3B", "", recOllama, 60, 180, true, false)

	// Model B (claude-sonnet-5): 5/5 complete passing
	for _, sc := range allScenes {
		seedV2(sc, "claude-sonnet-5", "", nil, 60, 300, true, false)
	}

	// Model C (partial-only-model): only 2/5 passing
	seedV2("r-rain-window", "partial-only-model", "", nil, 60, 180, true, false)
	seedV2("r-glass-counter", "partial-only-model", "", nil, 60, 180, true, false)

	// Model D (five-with-one-fail): 5/5 completed, 4/5 passing (1 failed scene, visible in local view mode)
	for i, sc := range allScenes {
		seedV2(sc, "five-with-one-fail", "", nil, 60, 180, i != 4, false)
	}

	// Seed a RealTake so Reality row is present and never dropped by best_per_model=1.
	rtDir := filepath.Join(st.RealTakesDir(), "real-r1")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, "take.mp4"), []byte("real-mp4"), 0o644); err != nil {
		t.Fatal(err)
	}
	takeMeta, _ := json.Marshal(runstore.RealTake{
		ID: "real-r1", SuiteVersion: "2.0", Task: "r-rain-window", VideoFile: "take.mp4",
	})
	if err := os.WriteFile(filepath.Join(rtDir, "take.json"), takeMeta, 0o644); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st, ValidRunsOnly: false})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	getLB := func(q string) []server.LeaderboardRow {
		resp, err := http.Get(ts.URL + "/api/v1/leaderboard?" + q)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Rows []server.LeaderboardRow `json:"rows"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Rows
	}

	// 1. Backward compatibility: omitting best_per_model and complete returns Reality + all 6 AI systems.
	allRows := getLB("suite=2.0")
	if len(allRows) != 7 {
		t.Fatalf("omitted params: got %d rows, want 7 (Reality + 6 systems): %+v", len(allRows), allRows)
	}

	// 2. complete=1 hides partial runs and 5/5 runs with failures (keeps Reality + Strata + vLLM + Claude).
	compRows := getLB("suite=2.0&complete=1")
	if len(compRows) != 4 {
		t.Fatalf("complete=1: got %d rows, want 4 (Reality + 3 complete 5/5 passing systems): %+v", len(compRows), compRows)
	}

	// 3. best_per_model=1&complete=1 keeps Reality (#0) + single best complete 5/5 passing row per model:
	//    Strata for Qwen/Qwen4-35B-A3B (#1) and claude-sonnet-5 (#2).
	bestComp := getLB("suite=2.0&best_per_model=1&complete=1")
	if len(bestComp) != 3 {
		t.Fatalf("best_per_model=1&complete=1: got %d rows, want 3: %+v", len(bestComp), bestComp)
	}
	if !bestComp[0].IsReality || bestComp[0].Rank != 0 {
		t.Fatalf("row 0 should be Reality rank 0, got %+v", bestComp[0])
	}
	if bestComp[1].Rank != 1 || bestComp[1].Recipe == nil || bestComp[1].Recipe.ID != "qwen4/strata-fp8" {
		t.Fatalf("row 1 should be rank 1 Qwen strata stack, got %+v", bestComp[1])
	}
	if bestComp[2].Rank != 2 || bestComp[2].Model != "claude-sonnet-5" {
		t.Fatalf("row 2 should be rank 2 claude-sonnet-5, got %+v", bestComp[2])
	}

	// 4. ScreenshotURL populated on SceneScore[0] (r-rain-window) for Strata using mid-checkpoint cp_1.png,
	//    and served over /media/<run_id>/screenshots/cp_1.png.
	shotURL := bestComp[1].SceneScores[0].ScreenshotURL
	if !strings.HasSuffix(shotURL, "/screenshots/cp_1.png") || !strings.HasPrefix(shotURL, "/media/") {
		t.Fatalf("unexpected screenshot_url = %q", shotURL)
	}
	if bestComp[1].SceneScores[1].ScreenshotURL != "" {
		t.Fatalf("expected empty screenshot_url when no PNG files written, got %q", bestComp[1].SceneScores[1].ScreenshotURL)
	}
	imgCode, imgBody := httpDo(t, http.MethodGet, ts.URL+shotURL, "")
	if imgCode != http.StatusOK || string(imgBody) != "png-cp_1.png" {
		t.Fatalf("GET %s = %d %q, want 200 png-cp_1.png", shotURL, imgCode, string(imgBody))
	}

	// 5. best_per_model=1 without complete=1 includes partial-only-model and five-with-one-fail once each.
	bestAll := getLB("suite=2.0&best_per_model=1")
	if len(bestAll) != 5 {
		t.Fatalf("best_per_model=1: got %d rows, want 5 (Reality + 4 distinct models): %+v", len(bestAll), bestAll)
	}
}

func TestLeaderboardDistinctModelsTieBreakAndEscapedScreenshots(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	allScenes := []string{"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"}
	rt := true
	seed := func(task, model, effort string, rec *runstore.RecipeInfo, shotName string) {
		t.Helper()
		id, dir, err := st.NewRunDir(task, "alex", model)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SaveMeta(dir, runstore.RunMeta{
			ID:           id,
			Task:         task,
			SuiteVersion: "2.0",
			User:         "tester",
			Harness:      "alex",
			Model:        model,
			Effort:       effort,
			WallSeconds:  180,
			Recipe:       rec,
		}); err != nil {
			t.Fatal(err)
		}
		ev := runstore.EvalReport{
			RunID:        id,
			Task:         task,
			SuiteVersion: "2.0",
			Passed:       true,
			AvgFPS:       60,
			Realtime:     &rt,
		}
		if shotName != "" {
			if err := os.WriteFile(filepath.Join(dir, "screenshots", shotName), []byte("png-"+shotName), 0o644); err != nil {
				t.Fatal(err)
			}
			ev.CheckpointShots = []string{"screenshots/" + shotName}
		}
		if err := st.SaveEval(dir, ev); err != nil {
			t.Fatal(err)
		}
	}

	// Distinct model IDs gpt-5.1-codex and gpt-5.1-codex-max with empty effort must both survive best_per_model=1.
	recCodex := &runstore.RecipeInfo{ID: "openai/codex", Engine: "API", Model: "gpt-5.1-codex"}
	recCodexMax := &runstore.RecipeInfo{ID: "openai/codex-max", Engine: "API", Model: "gpt-5.1-codex-max"}
	// Tied recipes for the same model must sort deterministically by SystemKey ascending.
	recTiedA := &runstore.RecipeInfo{ID: "qwen4/alpha-stack", Engine: "Strata", Model: "Qwen/Qwen4-35B-A3B"}
	recTiedB := &runstore.RecipeInfo{ID: "qwen4/zeta-stack", Engine: "vLLM", Model: "Qwen/Qwen4-35B-A3B"}

	for i, sc := range allScenes {
		shot := ""
		if i == 0 {
			shot = "frame#1.png"
		}
		seed(sc, "gpt-5.1-codex", "", recCodex, shot)
		seed(sc, "gpt-5.1-codex-max", "", recCodexMax, "")
		seed(sc, "Qwen/Qwen4-35B-A3B", "high", recTiedA, "")
		seed(sc, "Qwen/Qwen4-35B-A3B", "high", recTiedB, "")
	}

	srv := server.New(server.Options{Store: st, ValidRunsOnly: false})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Repeated requests must return deterministic winner qwen4/alpha-stack (never flip to zeta-stack).
	var shotURL string
	for iter := 0; iter < 20; iter++ {
		resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&best_per_model=1&complete=1")
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Rows []server.LeaderboardRow `json:"rows"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			resp.Body.Close()
			t.Fatal(err)
		}
		resp.Body.Close()
		if len(out.Rows) != 3 {
			t.Fatalf("iter %d: got %d rows, want 3 (gpt-5.1-codex, gpt-5.1-codex-max, Qwen4): %+v", iter, len(out.Rows), out.Rows)
		}
		models := map[string]bool{}
		var qwenRecipe string
		for _, r := range out.Rows {
			models[r.Model] = true
			if r.Model == "Qwen/Qwen4-35B-A3B" && r.Recipe != nil {
				qwenRecipe = r.Recipe.ID
			}
			if r.Model == "gpt-5.1-codex" && len(r.SceneScores) > 0 {
				shotURL = r.SceneScores[0].ScreenshotURL
			}
		}
		if !models["gpt-5.1-codex"] || !models["gpt-5.1-codex-max"] {
			t.Fatalf("expected both gpt-5.1-codex and gpt-5.1-codex-max to survive best_per_model=1, got %v", models)
		}
		if qwenRecipe != "qwen4/alpha-stack" {
			t.Fatalf("iter %d: tied winner = %q, want deterministic qwen4/alpha-stack", iter, qwenRecipe)
		}
	}

	if !strings.HasSuffix(shotURL, "/screenshots/frame%231.png") {
		t.Fatalf("expected escaped screenshot URL ending in frame%%231.png, got %q", shotURL)
	}
	imgCode, imgBody := httpDo(t, http.MethodGet, ts.URL+shotURL, "")
	if imgCode != http.StatusOK || string(imgBody) != "png-frame#1.png" {
		t.Fatalf("GET %s = %d %q, want 200 png-frame#1.png", shotURL, imgCode, string(imgBody))
	}
}

func TestLeaderboardBestPerModelEffortMaxAuthoritativeRecipe(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	allScenes := []string{"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"}
	rt := true
	seed := func(task, model, effort string, rec *runstore.RecipeInfo, fps, wallS float64) {
		t.Helper()
		id, dir, err := st.NewRunDir(task, "alex", model)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SaveMeta(dir, runstore.RunMeta{
			ID:           id,
			Task:         task,
			SuiteVersion: "2.0",
			User:         "tester",
			Harness:      "alex",
			Model:        model,
			Effort:       effort,
			WallSeconds:  wallS,
			Recipe:       rec,
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveEval(dir, runstore.EvalReport{
			RunID:        id,
			Task:         task,
			SuiteVersion: "2.0",
			Passed:       true,
			AvgFPS:       fps,
			Realtime:     &rt,
		}); err != nil {
			t.Fatal(err)
		}
	}

	recCodex := &runstore.RecipeInfo{ID: "openai/codex", Engine: "API", Model: "gpt-5.1-codex"}
	recCodexMax := &runstore.RecipeInfo{ID: "openai/codex-max", Engine: "API", Model: "gpt-5.1-codex-max"}
	recStrata := &runstore.RecipeInfo{ID: "qwen4/strata", Engine: "Strata", Model: "Qwen/Qwen4-35B-A3B"}
	recVLLM := &runstore.RecipeInfo{ID: "qwen4/vllm", Engine: "vLLM", Model: "Qwen/Qwen4-35B-A3B"}

	for _, sc := range allScenes {
		seed(sc, "gpt-5.1-codex", "max", recCodex, 60, 180)
		seed(sc, "gpt-5.1-codex-max", "max", recCodexMax, 60, 200)
		seed(sc, "Qwen/Qwen4-35B-A3B", "high", recStrata, 60, 180)
		seed(sc, "Qwen/Qwen4-35B-A3B", "high", recVLLM, 45, 400)
		// Non-recipe route aliases with matching effort suffix still deduplicate.
		seed(sc, "claude-sonnet-5", "high", nil, 60, 220)
		seed(sc, "claude-sonnet-5-high", "high", nil, 45, 420)
	}

	srv := server.New(server.Options{Store: st, ValidRunsOnly: false})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&best_per_model=1&complete=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Rows) != 4 {
		t.Fatalf("got %d rows, want 4 (gpt-5.1-codex, gpt-5.1-codex-max, qwen4/strata, claude-sonnet-5): %+v", len(out.Rows), out.Rows)
	}
	models := map[string]int{}
	for _, r := range out.Rows {
		models[r.Model]++
		if r.Model == "Qwen/Qwen4-35B-A3B" && (r.Recipe == nil || r.Recipe.ID != "qwen4/strata") {
			t.Fatalf("expected winning stack qwen4/strata for Qwen4, got %+v", r.Recipe)
		}
	}
	if models["gpt-5.1-codex"] != 1 || models["gpt-5.1-codex-max"] != 1 {
		t.Fatalf("expected both gpt-5.1-codex and gpt-5.1-codex-max with Effort=max to survive, got %v", models)
	}
	if models["Qwen/Qwen4-35B-A3B"] != 1 || models["claude-sonnet-5"] != 1 {
		t.Fatalf("expected same-model stacks and non-recipe effort suffix to deduplicate, got %v", models)
	}
}

func TestValidateJudgeIndependenceRoleModels(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Seed a run whose worker/verifier models match prospective judges (including a private host prefix)
	id, dir, err := st.NewRunDir("r-rain-window", "alex", "anthropic/claude-opus-4-6")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{
		ID: id, Task: "r-rain-window", SuiteVersion: tasks.SuiteVersionV2,
		User: "tester", Harness: "alex", Model: "anthropic/claude-opus-4-6",
		Orchestration: &runstore.OrchestrationInfo{
			OrchestratorModel: "anthropic/claude-opus-4-6",
			WorkerModel:       "mybox.ts.net/Qwen4-35B-A3B",
			VerifierModel:     "openai/gpt-5.1-codex",
		},
	}); err != nil {
		t.Fatal(err)
	}

	patchJudge := func(judgeModel string) int {
		body, _ := json.Marshal(runstore.JudgeReport{
			JudgeHarness: "judge", JudgeModel: judgeModel, Overall: 85, Summary: "ok",
		})
		req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/submissions/"+id+"/judge", bytes.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	for _, selfJudge := range []string{"claude-opus-4-6", "Qwen/Qwen4-35B-A3B-high", "gpt-5.1-codex-max"} {
		if code := patchJudge(selfJudge); code != http.StatusBadRequest {
			t.Fatalf("judge %q returned status %d, want 400 (role model independence)", selfJudge, code)
		}
	}
	if code := patchJudge("google/gemini-2.5-pro"); code != http.StatusOK {
		t.Fatalf("independent judge returned status %d, want 200", code)
	}
}

func TestLeaderboardParetoAndSubagentCompletionRate(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedScene := func(task, model string, fps, judge float64, wh float64, outTok int64, succ, fail, spawned int) {
		b := seedRun(t, st, task, "tester", "alex", model, fps, judge)
		b.Meta.SuiteVersion = tasks.SuiteVersionV2
		if wh > 0 {
			b.Meta.Energy = &runstore.EnergyInfo{EnergyWh: wh}
		}
		if outTok > 0 {
			b.Meta.Usage = &runstore.UsageInfo{OutputTokens: outTok}
		}
		b.Meta.Orchestration = &runstore.OrchestrationInfo{
			SubagentsSpawned: spawned, SubagentsSucceeded: succ, SubagentsFailed: fail, Source: "alex",
		}
		if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
			t.Fatal(err)
		}
	}

	// System A: complete judge+energy+tokens across 2 scenes, measured 0.0% subagent completion
	seedScene("r-rain-window", "model-a", 60, 80, 50, 500_000, 0, 1, 1)
	seedScene("r-glass-counter", "model-a", 60, 80, 50, 500_000, 0, 1, 1)
	// Inferior duplicate run on r-rain-window (lower FPS) must NOT affect sa.bestRun Pareto metrics
	seedScene("r-rain-window", "model-a", 15, 20, 900, 9_000_000, 1, 0, 1)

	// System B: missing energy on 1 of 2 scenes -> visual_per_100wh omitted, negative counts -> completion omitted
	seedScene("r-rain-window", "model-b", 60, 80, 50, 1_000_000, -1, 2, 2)
	seedScene("r-glass-counter", "model-b", 60, 80, 0, 1_000_000, 1, 0, 1)

	// System C: spawned > 0 but 0 succeeded & 0 failed (unavailable) -> subagent_completion_rate omitted
	seedScene("r-rain-window", "model-c", 60, 80, 40, 1_000_000, 0, 0, 3)

	srv := server.New(server.Options{Store: st})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawResp := map[string]any{}
	if err := json.NewDecoder(resp.Body).Decode(&rawResp); err != nil {
		t.Fatal(err)
	}
	rowsRaw, _ := json.Marshal(rawResp["rows"])
	var rawMaps []map[string]any
	_ = json.Unmarshal(rowsRaw, &rawMaps)

	byModel := map[string]map[string]any{}
	for _, rm := range rawMaps {
		byModel[rm["model"].(string)] = rm
	}

	rowA := byModel["model-a"]
	if rowA["total_output_tokens"] != float64(1_000_000) {
		t.Fatalf("model-a total_output_tokens = %v, want 1000000", rowA["total_output_tokens"])
	}
	if rowA["visual_per_100wh"] != float64(160) || rowA["visual_per_mtok"] != float64(160) {
		t.Fatalf("model-a pareto = (%v, %v), want (160, 160)", rowA["visual_per_100wh"], rowA["visual_per_mtok"])
	}
	if rate, ok := rowA["subagent_completion_rate"]; !ok || rate != float64(0) {
		t.Fatalf("model-a subagent_completion_rate = (%v, ok=%v), want (0, true)", rate, ok)
	}

	rowB := byModel["model-b"]
	if _, ok := rowB["visual_per_100wh"]; ok {
		t.Fatalf("model-b visual_per_100wh should be omitted on partial energy denominator, got %v", rowB["visual_per_100wh"])
	}
	if rowB["visual_per_mtok"] != float64(80) {
		t.Fatalf("model-b visual_per_mtok = %v, want 80", rowB["visual_per_mtok"])
	}
	if _, ok := rowB["subagent_completion_rate"]; ok {
		t.Fatalf("model-b negative counts should omit subagent_completion_rate, got %v", rowB["subagent_completion_rate"])
	}

	rowC := byModel["model-c"]
	if _, ok := rowC["subagent_completion_rate"]; ok {
		t.Fatalf("model-c unavailable outcomes should omit subagent_completion_rate, got %v", rowC["subagent_completion_rate"])
	}

	// System D: 2 judged scenes with energy for both, output tokens for ONLY 1 ->
	// total_output_tokens and visual_per_mtok must be omitted, while visual_per_100wh is emitted.
	seedScene("r-rain-window", "model-d", 60, 80, 50, 500_000, 1, 0, 1)
	seedScene("r-glass-counter", "model-d", 60, 80, 50, 0, 1, 0, 1)

	resp2, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	rawResp2 := map[string]any{}
	if err := json.NewDecoder(resp2.Body).Decode(&rawResp2); err != nil {
		t.Fatal(err)
	}
	rowsRaw2, _ := json.Marshal(rawResp2["rows"])
	var rawMaps2 []map[string]any
	_ = json.Unmarshal(rowsRaw2, &rawMaps2)
	var rowD map[string]any
	for _, rm := range rawMaps2 {
		if rm["model"] == "model-d" {
			rowD = rm
		}
	}
	if rowD == nil {
		t.Fatal("missing model-d row")
	}
	if _, ok := rowD["total_output_tokens"]; ok {
		t.Fatalf("model-d partial output tokens should omit total_output_tokens, got %v", rowD["total_output_tokens"])
	}
	if _, ok := rowD["visual_per_mtok"]; ok {
		t.Fatalf("model-d partial output tokens should omit visual_per_mtok, got %v", rowD["visual_per_mtok"])
	}
	if rowD["visual_per_100wh"] != float64(160) {
		t.Fatalf("model-d visual_per_100wh = %v, want 160", rowD["visual_per_100wh"])
	}
}

func TestSubmitPublicRoleModelRoundTripAndJudgeIndependence(t *testing.T) {
	dst, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: dst, AllowSubmit: true})
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, dir, err := src.NewRunDir("r-rain-window", "alex", "anthropic/claude-opus-4-6")
	if err != nil {
		t.Fatal(err)
	}
	bundle := runstore.RunBundle{
		Dir: dir,
		Meta: runstore.RunMeta{
			ID:           id,
			Task:         "r-rain-window",
			SuiteVersion: tasks.SuiteVersionV2,
			User:         "tester",
			Harness:      "alex",
			Model:        "anthropic/claude-opus-4-6",
			StartedAt:    time.Now().UTC(),
			Orchestration: &runstore.OrchestrationInfo{
				OrchestratorModel: "box.home.arpa/v1/models",
				WorkerModel:       "C:/Users/alice/secret-weights",
				VerifierModel:     "10.0.0.5:32b",
				Source:            "alex",
			},
		},
		Eval: &runstore.EvalReport{RunID: id, Passed: true},
	}

	res, err := client.Submit(ts.URL, "", bundle)
	if err != nil || !res.OK {
		t.Fatalf("client.Submit failed: err=%v res=%+v", err, res)
	}

	runsResp, err := http.Get(ts.URL + "/api/v1/runs")
	if err != nil {
		t.Fatal(err)
	}
	defer runsResp.Body.Close()
	rawRuns, err := io.ReadAll(runsResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"home.arpa", "C:/", "alice", "10.0.0.5"} {
		if strings.Contains(string(rawRuns), secret) {
			t.Fatalf("GET /api/v1/runs leaked %q: %s", secret, string(rawRuns))
		}
	}

	// Private-prefixed worker route preserves host-neutral leaf for judge independence
	// both at submit time and on later PATCH /judge while leaking zero private host info.
	id2, dir2, err := src.NewRunDir("r-rain-window", "alex", "anthropic/claude-opus-4-6")
	if err != nil {
		t.Fatal(err)
	}
	workerBundle := runstore.RunBundle{
		Dir: dir2,
		Meta: runstore.RunMeta{
			ID:           id2,
			Task:         "r-rain-window",
			SuiteVersion: tasks.SuiteVersionV2,
			User:         "tester",
			Harness:      "alex",
			Model:        "anthropic/claude-opus-4-6",
			StartedAt:    time.Now().UTC(),
			Orchestration: &runstore.OrchestrationInfo{
				OrchestratorModel: "anthropic/claude-opus-4-6",
				WorkerModel:       "gpu-box.home.arpa/Qwen4-35B-A3B",
				VerifierModel:     "box.internal:8000/qwen4:35b",
				Source:            "alex",
			},
		},
		Eval: &runstore.EvalReport{RunID: id2, Passed: true},
	}

	// Attached matching judge must be rejected at submit time.
	withSelfJudge := workerBundle
	withSelfJudge.Judge = &runstore.JudgeReport{JudgeModel: "Qwen/Qwen4-35B-A3B-high", Overall: 90, Summary: "self"}
	if _, err := client.Submit(ts.URL, "", withSelfJudge); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected HTTP 400 for attached worker-matching judge, got %v", err)
	}

	// Clean submit succeeds and later PATCH /judge blocks matching worker & verifier leaves.
	res2, err := client.Submit(ts.URL, "", workerBundle)
	if err != nil || !res2.OK {
		t.Fatalf("workerBundle Submit failed: err=%v res=%+v", err, res2)
	}
	detailResp, err := http.Get(ts.URL + "/api/v1/runs/" + res2.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer detailResp.Body.Close()
	detailBody, _ := io.ReadAll(detailResp.Body)
	for _, secret := range []string{"home.arpa", "gpu-box", "box.internal", "8000"} {
		if strings.Contains(string(detailBody), secret) {
			t.Fatalf("run detail leaked %q: %s", secret, string(detailBody))
		}
	}
	if !strings.Contains(string(detailBody), `"local/Qwen4-35B-A3B"`) || !strings.Contains(string(detailBody), `"local/qwen4:35b"`) {
		t.Fatalf("expected host-neutral local/Qwen4-35B-A3B and local/qwen4:35b in run detail, got %s", string(detailBody))
	}
	for _, selfJudge := range []string{"Qwen/Qwen4-35B-A3B-high", "qwen4:35b-max"} {
		if err := client.AttachJudge(ts.URL, "", res2.RunID, &runstore.JudgeReport{
			JudgeModel: selfJudge, Overall: 85, Summary: "self",
		}); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
			t.Fatalf("AttachJudge(%q) = %v, want HTTP 400", selfJudge, err)
		}
	}
	if err := client.AttachJudge(ts.URL, "", res2.RunID, &runstore.JudgeReport{
		JudgeModel: "google/gemini-2.5-pro", Overall: 88, Summary: "ok",
	}); err != nil {
		t.Fatalf("independent AttachJudge failed: %v", err)
	}

	// Private DNS/IP tags across all 3 roles (including projected home-prefixed verifier)
	// never leak in /api/v1/runs or /api/v1/runs/{id}.
	id3, dir3, err := src.NewRunDir("r-rain-window", "alex", "primary")
	if err != nil {
		t.Fatal(err)
	}
	tagBundle := runstore.RunBundle{
		Dir: dir3,
		Meta: runstore.RunMeta{
			ID:           id3,
			Task:         "r-rain-window",
			SuiteVersion: tasks.SuiteVersionV2,
			User:         "tester",
			Harness:      "alex",
			Model:        "primary",
			StartedAt:    time.Now().UTC(),
			Orchestration: &runstore.OrchestrationInfo{
				OrchestratorModel: "org/qwen:192.0.2.10",
				WorkerModel:       "qwen:fixture.home.arpa",
				VerifierModel:     "/home/example/models/qwen:fixture.home.arpa",
				Source:            "alex",
			},
		},
		Eval: &runstore.EvalReport{RunID: id3, Passed: true},
	}
	res3, err := client.Submit(ts.URL, "", tagBundle)
	if err != nil || !res3.OK {
		t.Fatalf("tagBundle Submit failed: err=%v res=%+v", err, res3)
	}
	for _, endpoint := range []string{"/api/v1/runs", "/api/v1/runs/" + res3.RunID} {
		resp, err := http.Get(ts.URL + endpoint)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(raw)
		for _, secret := range []string{"fixture.home.arpa", "192.0.2.10", "/home/example"} {
			if strings.Contains(body, secret) {
				t.Fatalf("GET %s leaked %q: %s", endpoint, secret, body)
			}
		}
	}
}

func TestPatchOrchestrationLifecycle(t *testing.T) {
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dst, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: dst, AllowSubmit: true, SubmitToken: "orch-tok"})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	rt := true
	id, dir, err := src.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "showcase.mp4"), []byte("MP4-BYTES-PRESERVED"), 0o644); err != nil {
		t.Fatal(err)
	}
	bundle := runstore.RunBundle{
		Dir: dir,
		Meta: runstore.RunMeta{
			ID:           id,
			Task:         "r-rain-window",
			SuiteVersion: tasks.SuiteVersionV2,
			User:         "tester",
			Harness:      "alex",
			Model:        "Qwen/Qwen4-35B-A3B",
			StartedAt:    time.Now().UTC().Add(-3 * time.Minute),
			EndedAt:      time.Now().UTC(),
			WallSeconds:  180,
			Recipe:       &runstore.RecipeInfo{ID: "qwen4/recipe", Engine: "vLLM", Model: "Qwen/Qwen4-35B-A3B"},
			Orchestration: &runstore.OrchestrationInfo{
				ModularFilesCreated: 3,
				ParallelToolBatches: 5,
				Source:              "workspace",
			},
		},
		Eval: &runstore.EvalReport{
			RunID:     id,
			Passed:    true,
			AvgFPS:    60,
			Realtime:  &rt,
			VideoFile: "showcase.mp4",
		},
		Judge: &runstore.JudgeReport{
			JudgeModel: "google/gemini-2.5-pro",
			Overall:    88.0,
			Summary:    "independent judge",
		},
	}
	res, err := client.Submit(ts.URL, "orch-tok", bundle)
	if err != nil || !res.OK {
		t.Fatalf("Submit failed: err=%v res=%+v", err, res)
	}

	readRunOrchTelemetry := func() (subagents, maxPar, modular, scoreOrch int) {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/v1/runs/" + res.RunID)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Meta struct {
				Orchestration *runstore.OrchestrationInfo `json:"orchestration"`
			} `json:"meta"`
			Score struct {
				Orch int `json:"orch"`
			} `json:"score"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.Meta.Orchestration != nil {
			subagents = out.Meta.Orchestration.SubagentsSpawned
			maxPar = out.Meta.Orchestration.MaxParallelSubagents
			modular = out.Meta.Orchestration.ModularFilesCreated
		}
		return subagents, maxPar, modular, out.Score.Orch
	}
	readLeaderboardOrchTelemetry := func() (avgSub float64, maxPar int, avgMod float64, scoreOrch int) {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&task=r-rain-window")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var lb struct {
			Rows []server.LeaderboardRow `json:"rows"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
			t.Fatal(err)
		}
		if len(lb.Rows) != 1 {
			t.Fatalf("expected 1 leaderboard row, got %d", len(lb.Rows))
		}
		return lb.Rows[0].AvgSubagents, lb.Rows[0].MaxParallelSubagents, lb.Rows[0].AvgModularFiles, lb.Rows[0].ScoreOrch
	}

	if sub, par, mod, sc := readRunOrchTelemetry(); sub != 0 || par != 0 || mod != 3 || sc != 0 {
		t.Fatalf("initial run detail orch telemetry = (sub=%d par=%d mod=%d score_orch=%d), want (0,0,3,0)", sub, par, mod, sc)
	}
	if avgSub, par, avgMod, sc := readLeaderboardOrchTelemetry(); avgSub != 0 || par != 0 || avgMod != 3 || sc != 0 {
		t.Fatalf("initial leaderboard orch telemetry = (avgSub=%.1f par=%d avgMod=%.1f score_orch=%d), want (0,0,3,0)", avgSub, par, avgMod, sc)
	}

	// Auth rejection: missing or invalid bearer token -> 401.
	if err := client.PatchOrchestration(context.Background(), ts.URL, "wrong-tok", res.RunID, &runstore.OrchestrationInfo{
		SubagentsSpawned: 4, MaxParallelSubagents: 4, Source: "alex",
	}); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 on bad token, got %v", err)
	}

	// Judge-independence enforcement: patching a role model matching the existing judge is rejected.
	if err := client.PatchOrchestration(context.Background(), ts.URL, "orch-tok", res.RunID, &runstore.OrchestrationInfo{
		SubagentsSpawned:     4,
		MaxParallelSubagents: 4,
		WorkerModel:          "google/gemini-2.5-pro-high",
		Source:               "alex",
	}); err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "independent") {
		t.Fatalf("expected HTTP 400 judge independence failure, got %v", err)
	}

	// Successful patch: updates orchestration telemetry, sanitizes role models, preserves media/recipe/judge/wall,
	// and keeps score_orch == 0 under RFC v2.2.
	patched := &runstore.OrchestrationInfo{
		SubagentsSpawned:        4,
		MaxParallelSubagents:    4,
		ParallelToolBatches:     8,
		ToolCallsTotal:          81,
		ModularFilesCreated:     4,
		OrchestratorModel:       "gpu-box.home.arpa:8000/anthropic/claude-opus-4-6",
		OrchestratorModelSource: "parsed",
		WorkerModel:             "test-rack.internal/Qwen/Qwen4-35B-A3B",
		Source:                  "alex",
	}
	if err := client.PatchOrchestration(context.Background(), ts.URL, "orch-tok", res.RunID, patched); err != nil {
		t.Fatalf("PatchOrchestration failed: %v", err)
	}

	if sub, par, mod, sc := readRunOrchTelemetry(); sub != 4 || par != 4 || mod != 4 || sc != 0 {
		t.Fatalf("patched run detail orch telemetry = (sub=%d par=%d mod=%d score_orch=%d), want (4,4,4,0)", sub, par, mod, sc)
	}
	if avgSub, par, avgMod, sc := readLeaderboardOrchTelemetry(); avgSub != 4 || par != 4 || avgMod != 4 || sc != 0 {
		t.Fatalf("patched leaderboard orch telemetry = (avgSub=%.1f par=%d avgMod=%.1f score_orch=%d), want (4,4,4,0)", avgSub, par, avgMod, sc)
	}

	detailResp, err := http.Get(ts.URL + "/api/v1/runs/" + res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer detailResp.Body.Close()
	detailRaw, _ := io.ReadAll(detailResp.Body)
	detailBody := string(detailRaw)
	for _, secret := range []string{"home.arpa", "gpu-box", "test-rack.internal", "8000", "orchestrator_model_source"} {
		if strings.Contains(detailBody, secret) {
			t.Fatalf("run detail leaked %q: %s", secret, detailBody)
		}
	}
	stored, err := dst.Load(res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Meta.WallSeconds != 180 || stored.Meta.Recipe == nil || stored.Meta.Recipe.ID != "qwen4/recipe" ||
		stored.Judge == nil || stored.Judge.Overall != 88.0 || stored.Eval == nil || !stored.Eval.Passed {
		t.Fatalf("patch mutated unrelated fields: meta=%+v judge=%+v eval=%+v", stored.Meta, stored.Judge, stored.Eval)
	}
	mp4Bytes, err := os.ReadFile(filepath.Join(stored.Dir, "showcase.mp4"))
	if err != nil || string(mp4Bytes) != "MP4-BYTES-PRESERVED" {
		t.Fatalf("showcase.mp4 not preserved: err=%v data=%q", err, string(mp4Bytes))
	}

	// Submissions disabled -> 403.
	roSrv := server.New(server.Options{Store: dst, AllowSubmit: false})
	defer roSrv.Close()
	roTS := httptest.NewServer(roSrv.Handler())
	defer roTS.Close()
	if err := client.PatchOrchestration(context.Background(), roTS.URL, "", res.RunID, patched); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("expected HTTP 403 when AllowSubmit=false, got %v", err)
	}
}

func TestGEODiscoveryEndpointsAndMetadata(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wfs, err := web.DistFS()
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, WebFS: wfs})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, tc := range []struct {
		path     string
		wantType string
		mustHave []string
	}{
		{
			path:     "/robots.txt",
			wantType: "text/plain",
			mustHave: []string{"User-agent: *", "Allow: /", "Disallow: /api/v1/admin/", "Sitemap: https://realism.automagik.si/sitemap.xml"},
		},
		{
			path:     "/sitemap.xml",
			wantType: "application/xml",
			mustHave: []string{"https://realism.automagik.si/", "https://realism.automagik.si/compare", "https://realism.automagik.si/rate", "https://realism.automagik.si/about"},
		},
		{
			path:     "/llms.txt",
			wantType: "text/plain",
			mustHave: []string{
				"https://realism.automagik.si",
				"/api/v1/leaderboard?suite=2.0&best_per_model=1&complete=1",
				"/api/v1/health",
				"https://automagik.si",
				"https://weunfold.ai",
				"https://github.com/automagik-si/realism-bench",
			},
		},
	} {
		resp, err := http.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ct := resp.Header.Get("Content-Type")
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(ct, tc.wantType) || strings.Contains(ct, "text/html") {
			t.Fatalf("GET %s: status=%d Content-Type=%q, want 200 %s (not text/html)", tc.path, resp.StatusCode, ct, tc.wantType)
		}
		body := string(raw)
		for _, sub := range tc.mustHave {
			if !strings.Contains(body, sub) {
				t.Fatalf("GET %s missing %q in body:\n%s", tc.path, sub, body)
			}
		}
		if tc.path == "/sitemap.xml" {
			var urlset struct {
				XMLName xml.Name `xml:"urlset"`
				URLs    []struct {
					Loc string `xml:"loc"`
				} `xml:"url"`
			}
			if err := xml.Unmarshal(raw, &urlset); err != nil || len(urlset.URLs) == 0 {
				t.Fatalf("invalid sitemap.xml: err=%v urls=%d", err, len(urlset.URLs))
			}
		}
	}

	// Verify web/index.html and embedded dist/index.html contain canonical, meta description, OG, and valid JSON-LD.
	srcHTML, err := os.ReadFile(filepath.Join("..", "..", "web", "index.html"))
	if err != nil {
		t.Fatalf("read web/index.html: %v", err)
	}
	distResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	distHTML, _ := io.ReadAll(distResp.Body)
	distResp.Body.Close()
	if distResp.StatusCode != http.StatusOK || !strings.Contains(distResp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / unexpected response: %d %q", distResp.StatusCode, distResp.Header.Get("Content-Type"))
	}

	for name, htmlBytes := range map[string][]byte{
		"web/index.html":      srcHTML,
		"web/dist/index.html": distHTML,
	} {
		html := string(htmlBytes)
		for _, tag := range []string{
			`<meta name="description"`,
			`<link rel="canonical" href="https://realism.automagik.si/"`,
			`property="og:title"`,
			`property="og:description"`,
			`property="og:type"`,
			`property="og:url"`,
			`property="og:site_name"`,
			`name="twitter:card"`,
			`<script type="application/ld+json">`,
		} {
			if !strings.Contains(html, tag) {
				t.Fatalf("%s missing %q", name, tag)
			}
		}
		start := strings.Index(html, `<script type="application/ld+json">`)
		end := strings.Index(html[start:], `</script>`)
		if start < 0 || end < 0 {
			t.Fatalf("%s missing closing JSON-LD script tag", name)
		}
		jsonStr := strings.TrimSpace(html[start+len(`<script type="application/ld+json">`) : start+end])
		var doc map[string]any
		if err := json.Unmarshal([]byte(jsonStr), &doc); err != nil {
			t.Fatalf("%s invalid JSON-LD: %v\n%s", name, err, jsonStr)
		}
		for _, want := range []string{"SoftwareApplication", "Dataset", "Organization", "Automagik", "WeUnfold", "https://automagik.si", "https://weunfold.ai", "https://github.com/automagik-si/realism-bench"} {
			if !strings.Contains(jsonStr, want) {
				t.Fatalf("%s JSON-LD missing %q", name, want)
			}
		}
	}

	licBytes, err := os.ReadFile(filepath.Join("..", "..", "LICENSE"))
	if err != nil {
		t.Fatalf("read LICENSE: %v", err)
	}
	normalizedLic := bytes.ReplaceAll(licBytes, []byte("\r\n"), []byte("\n"))
	sum := sha256.Sum256(normalizedLic)
	const wantApache20SHA256 = "cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30"
	if got := hex.EncodeToString(sum[:]); got != wantApache20SHA256 {
		t.Fatalf("LICENSE SHA-256 = %s, want official Apache-2.0 %s", got, wantApache20SHA256)
	}
}

func TestPatchOrchestrationSanitizationStrictValidationAndPathFreeErrors(t *testing.T) {
	const rootMarker = "SYNTHETIC_STORE_ROOT_MARKER_9482"
	storeRoot := filepath.Join(t.TempDir(), rootMarker)
	dst, err := runstore.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{
		Store:         dst,
		AllowSubmit:   true,
		SubmitToken:   "orch-tok",
		ValidRunsOnly: true,
	})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, dir, err := src.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "showcase.mp4"), []byte("MP4-BYTES"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true
	bundle := runstore.RunBundle{
		Dir: dir,
		Meta: runstore.RunMeta{
			ID:           id,
			Task:         "r-rain-window",
			SuiteVersion: tasks.SuiteVersionV2,
			User:         "tester",
			Harness:      "alex",
			Model:        "Qwen/Qwen4-35B-A3B",
			StartedAt:    now.Add(-time.Minute),
			EndedAt:      now,
			WallSeconds:  120,
			Orchestration: &runstore.OrchestrationInfo{
				SubagentsSpawned:     4,
				MaxParallelSubagents: 4,
				ParallelToolBatches:  8,
				ToolCallsTotal:       81,
				ModularFilesCreated:  4,
				Source:               "alex",
			},
		},
		Eval: &runstore.EvalReport{
			RunID:     id,
			Passed:    true,
			AvgFPS:    60,
			Realtime:  &rt,
			VideoFile: "showcase.mp4",
		},
	}
	res, err := client.Submit(ts.URL, "orch-tok", bundle)
	if err != nil || !res.OK {
		t.Fatalf("Submit failed: err=%v res=%+v", err, res)
	}

	readScoreOrch := func() int {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/v1/runs/" + res.RunID)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Score struct {
				Orch int `json:"orch"`
			} `json:"score"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Score.Orch
	}

	rawPatch := func(runID, payload string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/submissions/"+runID+"/orchestration", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer orch-tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if got := readScoreOrch(); got != 0 {
		t.Fatalf("initial score_orch = %d, want 0 under RFC v2.2", got)
	}

	// Finding 4: Empty {}, miswrapped {"orchestration": ...}, and all-null bodies MUST return 400
	// and leave stored metadata & score_orch=0 untouched.
	for _, badBody := range []string{
		`{}`,
		`{"orchestration":{"subagents_spawned":4}}`,
		`{"subagents_spawned":null}`,
	} {
		code, body := rawPatch(res.RunID, badBody)
		if code != http.StatusBadRequest {
			t.Fatalf("PATCH %s status = %d, want 400 (body=%s)", badBody, code, body)
		}
		if got := readScoreOrch(); got != 0 {
			t.Fatalf("PATCH %s mutated score_orch to %d, want 0", badBody, got)
		}
		stored, err := dst.Load(res.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Meta.Orchestration == nil || stored.Meta.Orchestration.SubagentsSpawned != 4 {
			t.Fatalf("PATCH %s mutated stored metadata: %+v", badBody, stored.Meta.Orchestration)
		}
	}

	// Finding 1: Synthetic private path markers in source & suite_id must appear in NONE of:
	// PATCH response, persisted metadata, GET /api/v1/runs/<id>, GET /api/v1/runs.
	const srcMarker = "/synthetic/private/source-marker-771"
	const suiteMarker = "/synthetic/private/suite-marker-882"
	patchPayload := `{"source":"` + srcMarker + `","suite_id":"` + suiteMarker + `","subagents_spawned":4,"max_parallel_subagents":4,"parallel_tool_batches":8,"tool_calls_total":81,"modular_files_created":4}`
	code, patchRespBody := rawPatch(res.RunID, patchPayload)
	if code != http.StatusOK {
		t.Fatalf("PATCH valid payload with unsafe source/suite_id status = %d, want 200 (body=%s)", code, patchRespBody)
	}
	for _, marker := range []string{srcMarker, suiteMarker, "source-marker-771", "suite-marker-882"} {
		if strings.Contains(patchRespBody, marker) {
			t.Fatalf("PATCH response leaked %q: %s", marker, patchRespBody)
		}
	}
	stored, err := dst.Load(res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	metaDiskBytes, err := os.ReadFile(filepath.Join(stored.Dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{srcMarker, suiteMarker, "source-marker-771", "suite-marker-882"} {
		if strings.Contains(string(metaDiskBytes), marker) {
			t.Fatalf("persisted meta.json leaked %q: %s", marker, string(metaDiskBytes))
		}
	}
	for _, endpoint := range []string{"/api/v1/runs/" + res.RunID, "/api/v1/runs"} {
		resp, err := http.Get(ts.URL + endpoint)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		for _, marker := range []string{srcMarker, suiteMarker, "source-marker-771", "suite-marker-882"} {
			if strings.Contains(string(raw), marker) {
				t.Fatalf("GET %s leaked %q: %s", endpoint, marker, string(raw))
			}
		}
	}

	// Finding 4 control: Explicit zero measurement {"subagents_spawned": 0} is accepted when valid.
	code, body := rawPatch(res.RunID, `{"subagents_spawned":0}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH explicit zero status = %d, want 200 (body=%s)", code, body)
	}
	storedAfterZero, err := dst.Load(res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if storedAfterZero.Meta.Orchestration == nil || storedAfterZero.Meta.Orchestration.SubagentsSpawned != 0 {
		t.Fatalf("expected explicit zero stored, got %+v", storedAfterZero.Meta.Orchestration)
	}

	// Finding 8: Path-free load & save errors on PATCH /orchestration (never leak rootMarker).
	metaPath := filepath.Join(stored.Dir, "meta.json")
	movedAside := filepath.Join(stored.Dir, "meta.json.bak")
	if err := os.Rename(metaPath, movedAside); err != nil {
		t.Fatal(err)
	}
	code, loadErrBody := rawPatch(res.RunID, `{"subagents_spawned":1}`)
	if code != http.StatusNotFound {
		t.Fatalf("missing meta.json status = %d, want 404 (body=%s)", code, loadErrBody)
	}
	if strings.Contains(loadErrBody, rootMarker) || strings.Contains(loadErrBody, storeRoot) {
		t.Fatalf("load error leaked store path: %s", loadErrBody)
	}
	if err := os.Rename(movedAside, metaPath); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(stored.Dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stored.Dir, 0o755) })
	code, saveErrBody := rawPatch(res.RunID, `{"subagents_spawned":2}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("read-only dir save error status = %d, want 500 (body=%s)", code, saveErrBody)
	}
	if strings.Contains(saveErrBody, rootMarker) || strings.Contains(saveErrBody, storeRoot) {
		t.Fatalf("save error leaked store path: %s", saveErrBody)
	}
}

func TestRFCv22Suite1Invariance(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	id, dir, err := store.NewRunDir("r-rain-window", "codex", "openai/gpt-5.4")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.SaveMeta(dir, runstore.RunMeta{
		ID:           id,
		Task:         "r-rain-window",
		SuiteVersion: "1.0",
		User:         "tester",
		Harness:      "codex",
		Model:        "openai/gpt-5.4",
		StartedAt:    now.Add(-3 * time.Minute),
		EndedAt:      now,
		WallSeconds:  180,
		Usage:        &runstore.UsageInfo{CostUSD: 0.05, CostSource: "harness"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEval(dir, runstore.EvalReport{
		RunID:        id,
		Task:         "r-rain-window",
		SuiteVersion: "1.0",
		Passed:       true,
		AvgFPS:       60.0,
		P95FrameMs:   16.7,
		P99FrameMs:   20.0,
		Realtime:     &rt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveJudge(dir, runstore.JudgeReport{
		RunID:        id,
		JudgeHarness: "claude",
		JudgeModel:   "anthropic/claude-opus-4-6",
		JudgedAt:     now,
		Overall:      90.0,
		Summary:      "high judge score must not affect frozen v1.0",
	}); err != nil {
		t.Fatal(err)
	}
	// Add 2 human votes: 1 tier=5 (fooled) and 1 tier=5 (not fooled via tier=5 -> actually tier=5 counts fooled=100% >= 50% -> Turing=3000)
	if err := store.AppendRealityVote(runstore.RealityVote{
		ID:          "rv-v1-1",
		Task:        "r-rain-window",
		ClipID:      id,
		RealismTier: 5,
		Guess:       "real",
		VoterTier:   runstore.VoterTierPublicPasskey,
		CreatedAt:   now,
	}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: store})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=1.0&task=r-rain-window&tier=all")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
		t.Fatal(err)
	}
	if len(lb.Rows) != 1 {
		t.Fatalf("expected 1 Suite 1.0 row, got %d", len(lb.Rows))
	}
	row := lb.Rows[0]
	// Suite 1.0 frozen weights: Gate=2500 + Perf=1500 + Craft=2000 (tier=5) + Turing=3000 (100%>=50% fooled) = 9000
	if row.ScoreGate != 2500 || row.ScorePerf != 1500 || row.ScoreCraft != 2000 || row.ScoreTuring != 3000 ||
		row.ScoreHuman != 5000 || row.ScoreSpeed != 0 || row.ScoreEfficiency != 0 || row.ScoreOrch != 0 ||
		row.CraftSource != "" || row.Score != 9000 {
		t.Fatalf("Suite 1.0 scoring drifted under RFC v2.2: %+v", row)
	}

	detResp, err := http.Get(ts.URL + "/api/v1/runs/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer detResp.Body.Close()
	var det struct {
		Score struct {
			Total           int    `json:"total"`
			Gate            int    `json:"gate"`
			Perf            int    `json:"perf"`
			Craft           int    `json:"craft"`
			Turing          int    `json:"turing"`
			Speed           int    `json:"speed"`
			ScoreEfficiency int    `json:"score_efficiency"`
			Orch            int    `json:"orch"`
			CraftSource     string `json:"craft_source"`
		} `json:"score"`
	}
	if err := json.NewDecoder(detResp.Body).Decode(&det); err != nil {
		t.Fatal(err)
	}
	if det.Score.Total != 9000 || det.Score.Gate != 2500 || det.Score.Perf != 1500 ||
		det.Score.Craft != 2000 || det.Score.Turing != 3000 || det.Score.Speed != 0 ||
		det.Score.ScoreEfficiency != 0 || det.Score.Orch != 0 || det.Score.CraftSource != "" {
		t.Fatalf("Suite 1.0 RunDetail drifted under RFC v2.2: %+v", det.Score)
	}
}

func TestRFCv22OutcomeOrderingLiveScenario(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scenes := []string{"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"}
	now := time.Now().UTC()

	type fixture struct {
		harness  string
		model    string
		judge    float64
		wallS    float64
		costUSD  float64
		energyWh float64
		isLocal  bool
		fps      float64
		p95      float64
		p99      float64
		realtime bool
		peakSub  int
	}
	fixtures := []fixture{
		{
			harness: "codex", model: "openai/gpt-6.3-astra",
			judge: 84.3, wallS: 513, costUSD: 0.135, fps: 190, p95: 7.0, p99: 12.0, realtime: true, peakSub: 1,
		},
		{
			harness: "agy", model: "google/gemini-4-neon-high",
			judge: 69.0, wallS: 1213, costUSD: 1.59, fps: 106, p95: 17.0, p99: 31.0, realtime: false, peakSub: 4,
		},
		{
			harness: "agy", model: "google/gemini-4-hydrogen-high",
			judge: 60.4, wallS: 1050, costUSD: 1.85, fps: 111, p95: 16.0, p99: 29.0, realtime: false, peakSub: 4,
		},
		{
			harness: "omp", model: "Qwen/Qwen4-35B",
			judge: 41.6, wallS: 2467, energyWh: 40.0, isLocal: true, fps: 275, p95: 5.0, p99: 9.0, realtime: true, peakSub: 4,
		},
		{
			harness: "codex", model: "openai/gpt-6-luna",
			judge: 26.5, wallS: 744, costUSD: 0.286, fps: 376, p95: 3.5, p99: 6.0, realtime: true, peakSub: 4,
		},
	}

	for _, fx := range fixtures {
		for _, sc := range scenes {
			id, dir, err := store.NewRunDir(sc, fx.harness, fx.model)
			if err != nil {
				t.Fatal(err)
			}
			meta := runstore.RunMeta{
				ID:           id,
				Task:         sc,
				SuiteVersion: "2.0",
				User:         "bench",
				Harness:      fx.harness,
				Model:        fx.model,
				IsLocal:      fx.isLocal,
				StartedAt:    now.Add(-time.Duration(fx.wallS) * time.Second),
				EndedAt:      now,
				WallSeconds:  fx.wallS,
				Orchestration: &runstore.OrchestrationInfo{
					SubagentsSpawned:     fx.peakSub,
					MaxParallelSubagents: fx.peakSub,
					ModularFilesCreated:  4,
					SuiteConcurrency:     5,
				},
			}
			if fx.costUSD > 0 {
				meta.Usage = &runstore.UsageInfo{CostUSD: fx.costUSD, CostSource: "harness", IsLocal: fx.isLocal}
			}
			if fx.energyWh > 0 {
				meta.Energy = &runstore.EnergyInfo{
					EnergyWh:       fx.energyWh,
					ElectricityUSD: (fx.energyWh / 1000.0) * 0.15,
					Source:         "hwmon",
				}
			}
			if err := store.SaveMeta(dir, meta); err != nil {
				t.Fatal(err)
			}
			rt := fx.realtime
			if err := store.SaveEval(dir, runstore.EvalReport{
				RunID:        id,
				Task:         sc,
				SuiteVersion: "2.0",
				Passed:       true,
				AvgFPS:       fx.fps,
				P95FrameMs:   fx.p95,
				P99FrameMs:   fx.p99,
				Realtime:     &rt,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveJudge(dir, runstore.JudgeReport{
				RunID:        id,
				JudgeHarness: "claude",
				JudgeModel:   "anthropic/claude-opus-4-6",
				JudgedAt:     now,
				Overall:      fx.judge,
				Summary:      "cross-family visual judge",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	srv := server.New(server.Options{Store: store})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{
		"openai/gpt-6.3-astra",
		"google/gemini-4-neon-high",
		"google/gemini-4-hydrogen-high",
		"Qwen/Qwen4-35B",
		"openai/gpt-6-luna",
	}
	if len(lb.Rows) != len(wantOrder) {
		t.Fatalf("expected %d rows, got %d", len(wantOrder), len(lb.Rows))
	}
	for i, wantModel := range wantOrder {
		r := lb.Rows[i]
		if r.Model != wantModel {
			t.Fatalf("rank %d model = %q (score=%d), want %q (all rows: %+v)", i+1, r.Model, r.Score, wantModel, lb.Rows)
		}
		if r.ScoreOrch != 0 {
			t.Fatalf("rank %d (%s) score_orch = %d, want 0", i+1, r.Model, r.ScoreOrch)
		}
		if r.CraftSource != "judge" {
			t.Fatalf("rank %d (%s) craft_source = %q, want judge", i+1, r.Model, r.CraftSource)
		}
		if r.ScoreTuring != 0 {
			t.Fatalf("rank %d (%s) score_turing = %d, want 0 at cold start", i+1, r.Model, r.ScoreTuring)
		}
		if r.ScoreHuman != r.ScoreCraft+r.ScoreTuring {
			t.Fatalf("rank %d (%s) score_human=%d != craft(%d)+turing(%d)", i+1, r.Model, r.ScoreHuman, r.ScoreCraft, r.ScoreTuring)
		}
		sum := r.ScoreGate + r.ScorePerf + r.ScoreHuman + r.ScoreSpeed + r.ScoreEfficiency
		if r.Score != sum {
			t.Fatalf("rank %d (%s) score=%d != sum(%d)", i+1, r.Model, r.Score, sum)
		}
	}
	lead := lb.Rows[0].Score - lb.Rows[1].Score
	if lead <= 1000 {
		t.Fatalf("expected gpt-6.3-astra to lead #2 by >1000 pts, got %d (%d vs %d)", lead, lb.Rows[0].Score, lb.Rows[1].Score)
	}
	// Verify local Qwen4-35B energyWh -> $0.006 electricity earned full quality-weighted efficiency (416 pts)
	if lb.Rows[3].ScoreEfficiency != 416 {
		t.Fatalf("expected Qwen4-35B local energy efficiency = 416, got %d", lb.Rows[3].ScoreEfficiency)
	}
}

func TestRFCv22AntiGamingGuards(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true
	seed := func(model string, passed bool, judge float64, wallS, costUSD float64, isLocal bool, fps float64) {
		id, dir, err := store.NewRunDir("r-rain-window", "codex", model)
		if err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:           id,
			Task:         "r-rain-window",
			SuiteVersion: "2.0",
			User:         "bench",
			Harness:      "codex",
			Model:        model,
			IsLocal:      isLocal,
			StartedAt:    now.Add(-time.Duration(wallS) * time.Second),
			EndedAt:      now,
			WallSeconds:  wallS,
		}
		if costUSD > 0 {
			meta.Usage = &runstore.UsageInfo{CostUSD: costUSD, CostSource: "harness", IsLocal: isLocal}
		}
		if err := store.SaveMeta(dir, meta); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveEval(dir, runstore.EvalReport{
			RunID:        id,
			Task:         "r-rain-window",
			SuiteVersion: "2.0",
			Passed:       passed,
			AvgFPS:       fps,
			Realtime:     &rt,
		}); err != nil {
			t.Fatal(err)
		}
		if judge > 0 {
			if err := store.SaveJudge(dir, runstore.JudgeReport{
				RunID:        id,
				JudgeHarness: "claude",
				JudgeModel:   "anthropic/claude-opus-4-6",
				JudgedAt:     now,
				Overall:      judge,
				Summary:      "test",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	seed("failed-high-judge", false, 95.0, 60, 0.01, false, 120)
	seed("unjudged-fast-cheap", true, 0, 180, 0.05, false, 60)
	seed("unknown-cloud-cost", true, 80.0, 180, 0, false, 60)
	seed("local-floor-cost", true, 80.0, 180, 0, true, 60)
	seed("primitive-700fps", true, 15.0, 60, 0.01, false, 700)

	srv := server.New(server.Options{Store: store})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
		t.Fatal(err)
	}
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	failed := byModel["failed-high-judge"]
	if failed.ScoreGate != 0 || failed.ScoreCraft != 0 || failed.CraftSource != "" ||
		failed.ScoreSpeed != 0 || failed.ScoreEfficiency != 0 || failed.ScoreOrch != 0 {
		t.Fatalf("failed run must earn 0 gate/craft/speed/efficiency: %+v", failed)
	}

	unjudged := byModel["unjudged-fast-cheap"]
	if unjudged.ScoreCraft != 0 || unjudged.CraftSource != "" || unjudged.ScoreSpeed != 350 || unjudged.ScoreEfficiency != 350 {
		t.Fatalf("unjudged run must use conservative qualW=0.35 (speed=350, eff=350, craft=0): %+v", unjudged)
	}

	unknownCloud := byModel["unknown-cloud-cost"]
	localFloor := byModel["local-floor-cost"]
	// Unknown cloud cost uses $1.00 fallback: costRaw = 1 - ln(20)/ln(100) ~= 0.349485, * 0.80 * 1000 = 280
	if unknownCloud.ScoreEfficiency != 280 {
		t.Fatalf("unknown cloud cost must use $1.00 conservative fallback (eff=280), got %d", unknownCloud.ScoreEfficiency)
	}
	// Local floor uses $0.01 <= $0.05: costRaw = 1.0, * 0.80 * 1000 = 800
	if localFloor.ScoreEfficiency != 800 {
		t.Fatalf("local floor cost must yield eff=800, got %d", localFloor.ScoreEfficiency)
	}

	prim := byModel["primitive-700fps"]
	// 700 FPS capped at 60 FPS (perf=800), low quality 0.15 clamped to qualW=0.25 -> speed=250, eff=250
	if prim.ScorePerf != 800 || prim.ScoreSpeed != 250 || prim.ScoreEfficiency != 250 {
		t.Fatalf("primitive 700 FPS scene must cap perf=800 and floor qualW=0.25 (speed=250, eff=250): %+v", prim)
	}
}

func TestRFCv22BayesianHumanVoteBlend(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true
	id, dir, err := store.NewRunDir("r-rain-window", "codex", "openai/gpt-6.3-astra")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(dir, runstore.RunMeta{
		ID:           id,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "bench",
		Harness:      "codex",
		Model:        "openai/gpt-6.3-astra",
		StartedAt:    now.Add(-5 * time.Minute),
		EndedAt:      now,
		WallSeconds:  300,
		Usage:        &runstore.UsageInfo{CostUSD: 0.10, CostSource: "harness"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEval(dir, runstore.EvalReport{
		RunID:        id,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		Passed:       true,
		AvgFPS:       60,
		Realtime:     &rt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveJudge(dir, runstore.JudgeReport{
		RunID:        id,
		JudgeHarness: "claude",
		JudgeModel:   "anthropic/claude-opus-4-6",
		JudgedAt:     now,
		Overall:      80.0, // judgeCraft = 2400
		Summary:      "prior",
	}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: store})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	fetchRow := func() server.LeaderboardRow {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&task=r-rain-window&tier=all")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var lb struct {
			Rows []server.LeaderboardRow `json:"rows"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
			t.Fatal(err)
		}
		if len(lb.Rows) != 1 {
			t.Fatalf("expected 1 row, got %d", len(lb.Rows))
		}
		return lb.Rows[0]
	}

	// 1. Cold start (0 human votes): 100% judge prior
	r0 := fetchRow()
	if r0.ScoreCraft != 2400 || r0.CraftSource != "judge" || r0.ScoreTuring != 0 {
		t.Fatalf("0 human votes: want craft=2400 source=judge turing=0, got craft=%d source=%q turing=%d",
			r0.ScoreCraft, r0.CraftSource, r0.ScoreTuring)
	}

	// 2. 8 human votes at tier=4 (humanCraft = 1500, fooled = 0): exact 50/50 blend -> (1500 + 2400)/2 = 1950
	for i := 0; i < 8; i++ {
		if err := store.AppendRealityVote(runstore.RealityVote{
			ID:          fmt.Sprintf("rv-blend-%d", i),
			Task:        "r-rain-window",
			ClipID:      id,
			RealismTier: 4,
			Guess:       "ai",
			VoterTier:   runstore.VoterTierPublicPasskey,
			CreatedAt:   now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	r8 := fetchRow()
	if r8.ScoreCraft != 1950 || r8.CraftSource != "blended" || r8.ScoreTuring != 0 {
		t.Fatalf("8 human votes: want craft=1950 source=blended turing=0, got craft=%d source=%q turing=%d",
			r8.ScoreCraft, r8.CraftSource, r8.ScoreTuring)
	}

	// 3. 80 total human votes at tier=4 (humanW = 80/88 = 10/11): human dominates -> round(10/11*1500 + 1/11*2400) = 1582
	for i := 8; i < 80; i++ {
		if err := store.AppendRealityVote(runstore.RealityVote{
			ID:          fmt.Sprintf("rv-blend-%d", i),
			Task:        "r-rain-window",
			ClipID:      id,
			RealismTier: 4,
			Guess:       "ai",
			VoterTier:   runstore.VoterTierPublicPasskey,
			CreatedAt:   now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	r80 := fetchRow()
	if r80.ScoreCraft != 1582 || r80.CraftSource != "blended" || r80.ScoreTuring != 0 {
		t.Fatalf("80 human votes: want craft=1582 source=blended turing=0, got craft=%d source=%q turing=%d",
			r80.ScoreCraft, r80.CraftSource, r80.ScoreTuring)
	}

	// 4. Add 80 Reality Test tier=5 votes (50% fooled overall -> full 2500 Turing bonus)
	for i := 0; i < 80; i++ {
		if err := store.AppendRealityVote(runstore.RealityVote{
			ID:          fmt.Sprintf("rv-fool-%d", i),
			Task:        "r-rain-window",
			ClipID:      id,
			RealismTier: 5,
			Guess:       "real",
			VoterTier:   runstore.VoterTierPublicPasskey,
			CreatedAt:   now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rFool := fetchRow()
	if rFool.ScoreTuring != 2500 {
		t.Fatalf("50%% fooled Reality Test must award full v2.2 Turing=2500, got %d", rFool.ScoreTuring)
	}
}

func TestRFCv22RealTimeSmoothnessAndDynamicRecalc(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rtFalse := false

	seedEval := func(model string, avgFPS, p95, p99 float64, softGL bool, judge float64, wallS, costUSD float64) string {
		id, dir, err := store.NewRunDir("r-rain-window", "agy", model)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveMeta(dir, runstore.RunMeta{
			ID:           id,
			Task:         "r-rain-window",
			SuiteVersion: "2.0",
			User:         "bench",
			Harness:      "agy",
			Model:        model,
			StartedAt:    now.Add(-time.Duration(wallS) * time.Second),
			EndedAt:      now,
			WallSeconds:  wallS,
			Usage:        &runstore.UsageInfo{CostUSD: costUSD, CostSource: "harness"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveEval(dir, runstore.EvalReport{
			RunID:        id,
			Task:         "r-rain-window",
			SuiteVersion: "2.0",
			Passed:       true,
			SoftwareGL:   softGL,
			AvgFPS:       avgFPS,
			P95FrameMs:   p95,
			P99FrameMs:   p99,
			Realtime:     &rtFalse,
		}); err != nil {
			t.Fatal(err)
		}
		if judge > 0 {
			if err := store.SaveJudge(dir, runstore.JudgeReport{
				RunID:        id,
				JudgeHarness: "claude",
				JudgeModel:   "anthropic/claude-opus-4-6",
				JudgedAt:     now,
				Overall:      judge,
				Summary:      "stored judge",
			}); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}

	// Pre-existing runs written directly to store before server startup (tests dynamic recalculation)
	smoothID := seedEval("smooth-p99-ok", 100, 17, 31, false, 80.0, 360, 0.20)
	spikyID := seedEval("spiky-p99-bad", 100, 17, 120, false, 80.0, 360, 0.20)
	_ = seedEval("softgl-run", 100, 17, 31, true, 80.0, 360, 0.20)

	// Duplicate scene runs for same system: higher-judge run must beat faster low-judge run!
	_ = seedEval("dedup-model", 120, 10, 20, false, 25.0, 180, 0.05)
	betterID := seedEval("dedup-model", 100, 12, 24, false, 85.0, 500, 0.20)

	srv := server.New(server.Options{Store: store})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/leaderboard?suite=2.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var lb struct {
		Rows []server.LeaderboardRow `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lb); err != nil {
		t.Fatal(err)
	}
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	smoothRow := byModel["smooth-p99-ok"]
	spikyRow := byModel["spiky-p99-bad"]
	softRow := byModel["softgl-run"]
	dedupRow := byModel["dedup-model"]

	if smoothRow.ScorePerf != 800 {
		t.Fatalf("smooth p95=17 p99=31 realtime=false must earn score_perf=800, got %d", smoothRow.ScorePerf)
	}
	if spikyRow.ScorePerf != 600 {
		t.Fatalf("spiky p99=120 realtime=false must earn score_perf=600 (no smoothness bonus), got %d", spikyRow.ScorePerf)
	}
	if softRow.ScorePerf != 0 {
		t.Fatalf("software GL run must earn score_perf=0, got %d", softRow.ScorePerf)
	}
	if len(dedupRow.SceneScores) != 1 || dedupRow.SceneScores[0].RunID != betterID {
		t.Fatalf("expected isBetterSceneRun to pick higher-judge run %q, got %+v", betterID, dedupRow.SceneScores)
	}

	// Verify dynamic recalculation on GET /api/v1/runs/<id> matches leaderboard identically
	for _, tc := range []struct {
		id  string
		row server.LeaderboardRow
	}{
		{smoothID, smoothRow},
		{spikyID, spikyRow},
	} {
		dr, err := http.Get(ts.URL + "/api/v1/runs/" + tc.id)
		if err != nil {
			t.Fatal(err)
		}
		var det struct {
			Score struct {
				Total           int    `json:"total"`
				Gate            int    `json:"gate"`
				Perf            int    `json:"perf"`
				Craft           int    `json:"craft"`
				Turing          int    `json:"turing"`
				Speed           int    `json:"speed"`
				ScoreEfficiency int    `json:"score_efficiency"`
				Orch            int    `json:"orch"`
				CraftSource     string `json:"craft_source"`
			} `json:"score"`
		}
		if err := json.NewDecoder(dr.Body).Decode(&det); err != nil {
			t.Fatal(err)
		}
		_ = dr.Body.Close()
		if det.Score.Total != tc.row.Score || det.Score.Gate != tc.row.ScoreGate ||
			det.Score.Perf != tc.row.ScorePerf || det.Score.Craft != tc.row.ScoreCraft ||
			det.Score.Turing != tc.row.ScoreTuring || det.Score.Speed != tc.row.ScoreSpeed ||
			det.Score.ScoreEfficiency != tc.row.ScoreEfficiency || det.Score.Orch != 0 ||
			det.Score.CraftSource != tc.row.CraftSource {
			t.Fatalf("RunDetail (%s) mismatch vs leaderboard: det=%+v row=%+v", tc.id, det.Score, tc.row)
		}
	}
}
