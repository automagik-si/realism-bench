package server

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func bookVote(voter string) runstore.VoteRecord {
	return runstore.VoteRecord{ID: voter, Task: "t", RunA: "t/1", RunB: "t/2", Voter: voter, VoterTier: "unverified", Outcome: "A"}
}

// voteLines is a vote file with one vote of each voter.
func voteLines(t *testing.T, voters ...string) []byte {
	t.Helper()
	var out []byte
	for _, v := range voters {
		line, err := json.Marshal(bookVote(v))
		if err != nil {
			t.Fatal(err)
		}
		out = append(append(out, line...), '\n')
	}
	return out
}

func newBookStore(t *testing.T) *runstore.Store {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// sameAsFile checks that the book knows exactly the votes in the file, in every index.
func sameAsFile(t *testing.T, b *voteBook, what string) {
	t.Helper()
	if err := b.update(); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	want, err := b.store.ListVotes("")
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, v := range want {
		count[v.Voter]++
	}
	films := filmsOf(bookVote(""))
	if len(b.votes) != len(want) || len(b.byVoter) != len(count) || b.rated[films] != len(want) || len(b.on(films)) != len(want) {
		t.Fatalf("%s: %d votes of %d voters, %d rated; the file has %d of %d", what, len(b.votes), len(b.byVoter), b.rated[films], len(want), len(count))
	}
	for v, n := range count {
		if got := len(b.of(ballotOwner(false, v))); got != n {
			t.Fatalf("%s: %d votes of %s, want %d", what, got, v, n)
		}
	}
}

func TestTheVoteBookFollowsEveryChangeOfTheFile(t *testing.T) {
	st := newBookStore(t)
	b := newVoteBook(st)
	path := st.VotesPath()
	write := func(p string, data []byte) {
		t.Helper()
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	own := func() {
		t.Helper()
		if err := b.append(bookVote("own")); err != nil {
			t.Fatal(err)
		}
	}
	sameAsFile(t, b, "no file")
	own()
	sameAsFile(t, b, "the first vote")
	// The same file with other, longer contents.
	write(path, voteLines(t, "longer-2", "longer-3"))
	sameAsFile(t, b, "a larger file in place")
	write(path, voteLines(t, "x"))
	sameAsFile(t, b, "a smaller file in place")
	write(path, voteLines(t, "y"))
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	sameAsFile(t, b, "a file of the same size")
	write(path+".new", voteLines(t, "a", "b", "c"))
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	sameAsFile(t, b, "another file")
	write(path, voteLines(t, "d", "e", "f", "g"))
	own()
	sameAsFile(t, b, "our vote right after another change")
	half := voteLines(t, "h")
	write(path, append(voteLines(t, "d"), half[:20]...))
	sameAsFile(t, b, "half a line")
	own()
	sameAsFile(t, b, "our vote after half a line")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	sameAsFile(t, b, "a deleted file")
	own()
	sameAsFile(t, b, "a vote after that")
}

// Our own votes are added without reading the others again. A look at a file that has not changed
// needs no more than a shared lock, also without a file and after half a line.
func TestTheVoteBookReadsOnlyWhatItMust(t *testing.T) {
	st := newBookStore(t)
	b := newVoteBook(st)
	looks := func(what string) {
		t.Helper()
		sameAsFile(t, b, what)
		b.mu.RLock()
		defer b.mu.RUnlock()
		done := make(chan error, 1)
		go func() { done <- b.update() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: a look at an unchanged file wants the lock of a writer", what)
		}
	}
	looks("no file")
	for i := range 3 {
		if err := b.append(bookVote(fmt.Sprint("v", i))); err != nil {
			t.Fatal(err)
		}
	}
	b.votes[0].ID = "still here"
	if err := b.append(bookVote("v3")); err != nil {
		t.Fatal(err)
	}
	if b.votes[0].ID != "still here" || len(b.votes) != 4 {
		t.Errorf("our own vote made the book read all %d votes again", len(b.votes))
	}
	f, err := os.OpenFile(st.VotesPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(`{"task":"t"`); err != nil {
		t.Fatal(err)
	}
	looks("half a line")
}

// Many requests on a store without a vote file: whoever finds no file must not wipe the vote that
// has just been stored, or the same pair could be judged twice.
func TestAPairCountsOnceOnAFreshStore(t *testing.T) {
	for range 150 {
		st := newBookStore(t)
		s := &Server{votes: newVoteBook(st)}
		pair := &blindPair{Nonce: &pairNonce{1, 2, 3}}
		vote := bookVote("v1")
		vote.Pair = hex.EncodeToString(pair.Nonce[:])
		var stored, refused atomic.Int32
		var voting, looking sync.WaitGroup
		stop := make(chan struct{})
		for range 4 {
			looking.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if err := s.votes.update(); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		for range 8 {
			voting.Go(func() {
				_, no, err := s.recordVote(pair, nil, vote)
				switch {
				case err != nil:
					t.Error(err)
				case no != "":
					refused.Add(1)
				default:
					stored.Add(1)
				}
			})
		}
		voting.Wait()
		close(stop)
		looking.Wait()
		votes, err := st.ListVotes("")
		if err != nil || len(votes) != 1 || stored.Load() != 1 || refused.Load() != 7 {
			t.Fatalf("%d votes in the file, %d accepted, %d refused, %v", len(votes), stored.Load(), refused.Load(), err)
		}
		sameAsFile(t, s.votes, "in the end")
	}
}

// Somebody deletes, replaces and overwrites the file while votes arrive. No request fails, and in
// the end the book knows what the file holds.
func TestTheVoteBookSurvivesChangesAtTheSameMoment(t *testing.T) {
	st := newBookStore(t)
	b := newVoteBook(st)
	path := st.VotesPath()
	some, more := voteLines(t, "a"), voteLines(t, "b", "c", "d", "e")
	var working, meddling sync.WaitGroup
	stop := make(chan struct{})
	meddling.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			var err error
			switch i % 4 {
			case 0:
				err = os.WriteFile(path, some, 0o644)
			case 1:
				err = os.WriteFile(path, more, 0o644)
			case 2:
				if err = os.Remove(path); errors.Is(err, os.ErrNotExist) {
					err = nil
				}
			case 3:
				if err = os.WriteFile(path+".new", more, 0o644); err == nil {
					err = os.Rename(path+".new", path)
				}
			}
			if err != nil {
				t.Error(err)
				return
			}
		}
	})
	for w := range 8 {
		working.Go(func() {
			for i := range 400 {
				var err error
				if w < 2 && i%4 == 0 {
					err = b.append(bookVote(fmt.Sprint("w", w)))
				} else {
					err = b.update()
				}
				if err != nil {
					t.Error(err)
					return
				}
				b.on(filmsOf(bookVote("")))
				b.of("u:a")
			}
		})
	}
	working.Wait()
	close(stop)
	meddling.Wait()
	sameAsFile(t, b, "in the end")
}
