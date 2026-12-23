package server_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/server"
)

// answers sends a vote with this pair ID and asks for one of its films.
func answers(t *testing.T, base, pair, voter string) (vote, film string) {
	t.Helper()
	code, h, body := call(t, "POST", base+"/api/v1/arena/vote", map[string]any{"pair_id": pair, "outcome": "A", "voter": voter})
	vote = fmt.Sprint(code, h.Get("Content-Type"), string(body))
	code, h, body = call(t, "GET", base+"/api/v1/arena/video/"+strings.NewReplacer("\n", "%0A", "/", "%2F").Replace(pair)+"/a?voter="+voter, nil)
	return vote, fmt.Sprint(code, h.Get("Content-Type"), h.Get("Cache-Control"), string(body))
}

// Every pair ID that was changed, cut, made up, given to somebody else, or is too old gets the same
// answer, which does not say why.
func TestOnlyTheOwnFreshPairIDWorks(t *testing.T) {
	_, ts := roundServer(t)
	_, other := roundServer(t)
	start := time.Now()
	server.RoundsAt(t, start)
	id := getRound(t, ts, "voter=v1").Pairs[0].PairID
	wantVote, wantFilm := answers(t, ts.URL, "nothing", "v1")
	if !strings.HasPrefix(wantVote, "404") || !strings.HasPrefix(wantFilm, "404") {
		t.Fatal(wantVote, wantFilm)
	}
	refused := func(why, pair, voter string) {
		t.Helper()
		if vote, film := answers(t, ts.URL, pair, voter); vote != wantVote || film != wantFilm {
			t.Errorf("%s: %s and %s", why, vote, film)
		}
	}
	for i := range id {
		c := "A"
		if id[i] == 'A' {
			c = "B"
		}
		refused(fmt.Sprintf("character %d changed", i), id[:i]+c+id[i+1:], "v1")
	}
	for _, cut := range []int{1, 10, 16, 17, 40, len(id) - 1} {
		refused(fmt.Sprintf("cut to %d", cut), id[:cut], "v1")
	}
	refused("longer", id+"AAAA", "v1")
	refused("another spelling", id[:20]+"\n"+id[20:], "v1")
	refused("of another server", getRound(t, other, "voter=v1").Pairs[0].PairID, "v1")
	refused("of another voter", id, "v2")
	refused("without a voter", id, "")
	server.RoundsAt(t, start.Add(2*time.Hour+time.Second))
	refused("too old", id, "v1")

	server.RoundsAt(t, start.Add(time.Hour))
	if vote, film := answers(t, ts.URL, id, "v1"); !strings.HasPrefix(vote, "200") || !strings.HasPrefix(film, "200") {
		t.Errorf("the right one: %s and %s", vote, film)
	}
}

// A signed-in voter and a visitor who sends the same ID are two people, as for the votes.
func TestAPairIDBelongsToASignedInVoter(t *testing.T) {
	st, plain := roundServer(t)
	p := newIDP(t)
	srv := server.New(server.Options{Store: st, ValidRunsOnly: true, IDVerifier: p.verifier(t)})
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	me, other := bearer(p.passkey(t, authSubject)), bearer(p.passkey(t, otherSubject))

	code, _, body := call(t, "GET", ts.URL+"/api/v1/arena/round", nil, me)
	if code != 200 {
		t.Fatal(code, string(body))
	}
	pair := decode[roundResp](t, body).Pairs[0]
	film := func(opts ...reqOpt) int {
		code, _, _ := call(t, "GET", ts.URL+pair.SideA.VideoURL, nil, opts...)
		return code
	}
	vote := func(voter string, opts ...reqOpt) (int, []byte) {
		code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pair.PairID, "outcome": "A", "voter": voter}, opts...)
		return code, body
	}
	if got := []int{film(), film(other), film(bearer("wrong")), film(me)}; !slices.Equal(got, []int{404, 404, 404, 200}) {
		t.Errorf("films for nobody, another one, a wrong sign-in and me: %v", got)
	}
	if code, _ := vote("", other); code != 404 {
		t.Errorf("another one votes: %d", code)
	}
	if code, body := vote("", me); code != 200 {
		t.Fatalf("I vote: %d %s", code, body)
	}
	votes, err := st.ListVotes("")
	if err != nil || len(votes) != 1 {
		t.Fatal(votes, err)
	}
	// Whoever knows the stored ID of a signed-in voter is still not that voter.
	if code, _ := vote(votes[0].Voter); code != 404 {
		t.Errorf("a visitor with my ID: %d", code)
	}
	if n := getRound(t, plain, "kind=free&voter="+votes[0].Voter); len(n.Pairs) != 10 {
		t.Errorf("a visitor with my ID gets %d pairs", len(n.Pairs))
	}
	// The matchup does not come back to me, in a round of any kind.
	for range 5 {
		_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/round", nil, me)
		for _, p := range decode[roundResp](t, body).Pairs {
			code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": p.PairID, "outcome": "tie"}, me)
			if code != 200 {
				t.Fatalf("a pair of a new round: %d %s", code, body)
			}
		}
	}
}

// ?after= of a signed-in voter's pair works for that voter only, not for a visitor who sends the ID.
func TestAfterBelongsToASignedInVoter(t *testing.T) {
	p := newIDP(t)
	st, ts := votingServer(t, server.Options{IDVerifier: p.verifier(t)})
	me := bearer(p.passkey(t, authSubject))
	ask := func(query string, opts ...reqOpt) map[string]any {
		_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?"+query, nil, opts...)
		return decode[map[string]any](t, body)
	}
	voteOf := func(pair map[string]any) {
		code, _, body := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pair["pair_id"], "outcome": "A"}, me)
		if code != 200 {
			t.Fatal(code, string(body))
		}
	}
	first := ask("", me)
	id := first["pair_id"].(string)
	// The store has one pair, so an answer that leaves it out is an empty one.
	if got := ask("after="+id+"&voter=me", bearer(p.passkey(t, otherSubject))); got["available"] != true {
		t.Errorf("another voter: %v", got)
	}
	if got := ask("after=" + id + "&voter=me"); got["available"] != true {
		t.Errorf("a visitor: %v", got)
	}
	if got := ask("after="+id, me); got["available"] != false {
		t.Errorf("the voter: %v", got)
	}
	voteOf(first)
	votes, _ := st.ListVotes("")
	if len(votes) != 1 {
		t.Fatal(votes)
	}
	if got := ask("voter=" + votes[0].Voter); got["available"] != true {
		t.Errorf("a visitor with the ID of a signed-in voter has judged nothing: %v", got)
	}
}

func TestAPairIsJudgedOnceAlsoAtTheSameMoment(t *testing.T) {
	st, ts := roundServer(t)
	id := getRound(t, ts, "voter=v1").Pairs[0].PairID
	vote := func(key string) int {
		code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": id, "outcome": "A", "voter": "v1", "vote_key": key})
		return code
	}
	var wg sync.WaitGroup
	codes := make([]int, 24)
	for i := range codes {
		wg.Go(func() { codes[i] = vote(fmt.Sprintf("k%d", i)) })
	}
	wg.Wait()
	count := map[int]int{}
	for _, c := range codes {
		count[c]++
	}
	if count[200] != 1 || count[409] != len(codes)-1 {
		t.Errorf("answers: %v", count)
	}
	// Many other pairs and votes later the stored vote still decides.
	for i := range 220 {
		getRound(t, ts, "voter=other")
		if i%22 == 0 {
			playRound(t, ts, "kind=free", fmt.Sprintf("w%d", i))
		}
	}
	if code := vote("late"); code != 409 {
		t.Errorf("a second vote after many others: %d", code)
	}
	votes, err := st.ListVotes("")
	if err != nil {
		t.Fatal(err)
	}
	mine := 0
	for _, v := range votes {
		if v.Voter == "v1" {
			mine++
		}
	}
	if mine != 1 {
		t.Errorf("%d votes for one pair", mine)
	}
}

// Somebody who asks for more pairs than the server ever kept takes nothing away from others.
func TestManyRoundsDoNotEndThePairsOfOthers(t *testing.T) {
	_, ts := roundServer(t)
	id := getRound(t, ts, "voter=v1").Pairs[0].PairID
	for range 2100 {
		if code, _, body := call(t, "GET", ts.URL+"/api/v1/arena/round?voter=greedy", nil); code != 200 {
			t.Fatal(code, string(body))
		}
	}
	castVote(t, ts, map[string]any{"pair_id": id, "outcome": "A", "voter": "v1"})
}

// All pair IDs have one length, and two for the same pair have nothing in common.
func TestPairIDsLookUnrelated(t *testing.T) {
	_, ts := roundServer(t)
	parts, length := map[string]bool{}, 0
	for i := range 12 {
		for _, kind := range []string{"daily", "free", "versions"} {
			for _, p := range getRound(t, ts, fmt.Sprintf("kind=%s&voter=v%d", kind, i%2)).Pairs {
				raw, err := base64.RawURLEncoding.DecodeString(p.PairID)
				if err != nil {
					t.Fatal(err)
				}
				if length == 0 {
					length = len(raw)
				}
				if len(raw) != length {
					t.Fatalf("a %s pair has %d bytes, others %d", kind, len(raw), length)
				}
				// The daily round has the same ten pairs each time, so equal pieces would show here.
				for at := 0; at+5 <= len(raw); at++ {
					piece := fmt.Sprint(at, string(raw[at:at+5]))
					if parts[piece] {
						t.Fatalf("two pair IDs share bytes %d to %d", at, at+5)
					}
					parts[piece] = true
				}
			}
		}
	}
}

// After a restart the open pairs are gone, but not the votes.
func TestARestartEndsOpenPairsAndKeepsVotes(t *testing.T) {
	st, ts := roundServer(t)
	server.RoundsAt(t, time.Now())
	pairs := getRound(t, ts, "kind=daily&voter=v1").Pairs
	castVote(t, ts, map[string]any{"pair_id": pairs[0].PairID, "outcome": "A", "voter": "v1"})

	next := serve(t, st)
	gone, _ := answers(t, next.URL, "nothing", "v1")
	for _, p := range pairs {
		if vote, _ := answers(t, next.URL, p.PairID, "v1"); vote != gone {
			t.Fatalf("an old pair after a restart: %s", vote)
		}
	}
	round := getRound(t, next, "kind=daily&voter=v1")
	if round.Done != 1 || len(round.Pairs) != 9 {
		t.Errorf("done %d, %d left", round.Done, len(round.Pairs))
	}
	castVote(t, next, map[string]any{"pair_id": round.Pairs[0].PairID, "outcome": "A", "voter": "v1"})
}

// The server keeps runs and votes in memory, and it must see what others change in the store.
func TestTheFeedSeesChanges(t *testing.T) {
	st, ts := roundServer(t)
	server.RoundsAt(t, time.Now())
	pairs := getRound(t, ts, "kind=daily&voter=v1").Pairs
	castVote(t, ts, map[string]any{"pair_id": pairs[0].PairID, "outcome": "A", "voter": "v1"})
	votes, err := st.ListVotes("")
	if err != nil {
		t.Fatal(err)
	}
	// Another program adds a vote.
	second := votes[0]
	second.Voter = "v2"
	if err := st.AppendVote(second); err != nil {
		t.Fatal(err)
	}
	if n := getRound(t, ts, "kind=daily&voter=v2").Done; n != 1 {
		t.Errorf("an added vote: done %d", n)
	}
	// Half a line counts when it is complete.
	line := `{"task":"` + second.Task + `","segment":"` + second.Segment + `","run_a":"` + second.RunA + `","run_b":"` + second.RunB + `","voter":"v3","outcome":"A"}` + "\n"
	appendTo(t, st.VotesPath(), line[:50])
	if n := getRound(t, ts, "kind=daily&voter=v3").Done; n != 0 {
		t.Errorf("half a vote: done %d", n)
	}
	appendTo(t, st.VotesPath(), line[50:])
	if n := getRound(t, ts, "kind=daily&voter=v3").Done; n != 1 {
		t.Errorf("the whole vote: done %d", n)
	}
	// A line that a crash has cut off takes no later vote with it, so a pair still counts once.
	appendTo(t, st.VotesPath(), line[:50])
	pair := getRound(t, ts, "voter=v5").Pairs[0].PairID
	castVote(t, ts, map[string]any{"pair_id": pair, "outcome": "A", "voter": "v5"})
	if code, _, _ := call(t, "POST", ts.URL+"/api/v1/arena/vote", map[string]any{"pair_id": pair, "outcome": "B", "voter": "v5"}); code != 409 {
		t.Errorf("a second vote after a cut line: %d", code)
	}
	// The file is replaced by an older one.
	putFile(t, st.VotesPath(), nil)
	if n := getRound(t, ts, "kind=daily&voter=v2").Done; n != 0 {
		t.Errorf("an emptied file: done %d", n)
	}
	// A withdrawn run ends its pairs at once.
	id := getRound(t, ts, "kind=daily&voter=v4").Pairs[0].PairID
	runs, err := st.List("")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range runs {
		b.Eval.Passed = false
		if err := st.SaveEval(b.Dir, *b.Eval); err != nil {
			t.Fatal(err)
		}
	}
	if vote, film := answers(t, ts.URL, id, "v4"); !strings.HasPrefix(vote, "404") || !strings.HasPrefix(film, "404") {
		t.Errorf("a withdrawn run: %s and %s", vote, film)
	}
	touchRuns(t, ts)
	if n := len(getRound(t, ts, "kind=daily&voter=v4").Pairs); n != 0 {
		t.Errorf("%d pairs of withdrawn runs", n)
	}
}

func TestRoundsVotesAndUploadsAtTheSameTime(t *testing.T) {
	_, ts := roundServer(t)
	var wg sync.WaitGroup
	for i := range 8 {
		voter := fmt.Sprintf("v%d", i)
		wg.Go(func() {
			playRound(t, ts, "kind="+[]string{"free", "daily"}[i%2], voter)
			touchRuns(t, ts)
			playRound(t, ts, "kind=versions", voter)
		})
	}
	wg.Wait()
	resp, err := http.Get(ts.URL + "/api/v1/arena/round?kind=daily&voter=v1")
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	resp.Body.Close()
}
