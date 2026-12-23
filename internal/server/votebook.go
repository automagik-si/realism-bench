package server

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// voteBook keeps the side-by-side votes in memory. The file stays the only truth: every read looks
// at its size and takes in the lines that are new, whoever wrote them. A file that was replaced or
// cut is read again from the start.
type voteBook struct {
	store *runstore.Store

	mu      sync.RWMutex
	file    os.FileInfo
	read    int64 // bytes of the file that are in here
	votes   []runstore.VoteRecord
	byVoter map[string][]int32    // by ballotOwner
	byFilms map[[2]string][]int32 // by filmsOf
	byPair  map[pairNonce]int32   // votes of the feed, by the pair they answer
	rated   map[[2]string]int     // how many of byFilms the public rating counts
}

func newVoteBook(st *runstore.Store) *voteBook { return &voteBook{store: st} }

// ballotOwner is who cast a vote. A visitor who is not signed in may send the ID of one who is.
func ballotOwner(verified bool, voter string) string {
	if verified {
		return "v:" + voter
	}
	return "u:" + voter
}

// update takes in what is new in the file. Usually that costs one look at its size.
func (b *voteBook) update() error {
	b.mu.RLock()
	known, read := b.file, b.read
	b.mu.RUnlock()
	st, err := os.Stat(b.store.VotesPath())
	if errors.Is(err, os.ErrNotExist) {
		b.mu.Lock()
		b.reset()
		b.mu.Unlock()
		return nil
	}
	if err != nil {
		return err
	}
	if known != nil && os.SameFile(known, st) && st.Size() == read && st.ModTime().Equal(known.ModTime()) {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	f, err := os.Open(b.store.VotesPath())
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err = f.Stat(); err != nil {
		return err
	}
	if b.file == nil || !os.SameFile(b.file, st) || st.Size() < b.read || st.Size() == b.read && !st.ModTime().Equal(b.file.ModTime()) {
		b.reset()
	}
	b.file = st
	rest, err := io.ReadAll(io.NewSectionReader(f, b.read, st.Size()-b.read))
	if err != nil {
		return err
	}
	// Another program may be in the middle of a line. It is taken in when it is complete.
	rest = rest[:bytes.LastIndexByte(rest, '\n')+1]
	b.read += int64(len(rest))
	for line := range bytes.Lines(rest) {
		var v runstore.VoteRecord
		if json.Unmarshal(line, &v) == nil {
			b.add(v)
		}
	}
	return nil
}

func (b *voteBook) reset() {
	b.file, b.read, b.votes = nil, 0, nil
	b.byVoter, b.byFilms = map[string][]int32{}, map[[2]string][]int32{}
	b.byPair, b.rated = map[pairNonce]int32{}, map[[2]string]int{}
}

func (b *voteBook) add(v runstore.VoteRecord) {
	at, films := int32(len(b.votes)), filmsOf(v)
	b.votes = append(b.votes, v)
	owner := ballotOwner(runstore.IsVerifiedVoterTier(v.VoterTier), v.Voter)
	b.byVoter[owner] = append(b.byVoter[owner], at)
	b.byFilms[films] = append(b.byFilms[films], at)
	if countsInRating(v) {
		b.rated[films]++
	}
	if n, err := hex.DecodeString(v.Pair); err == nil && len(n) == len(pairNonce{}) {
		if _, ok := b.byPair[pairNonce(n)]; !ok {
			b.byPair[pairNonce(n)] = at
		}
	}
}

func (b *voteBook) pick(at []int32) []runstore.VoteRecord {
	out := make([]runstore.VoteRecord, len(at))
	for i, n := range at {
		out[i] = b.votes[n]
	}
	return out
}

// of returns the votes of one voter, oldest first.
func (b *voteBook) of(owner string) []runstore.VoteRecord {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.pick(b.byVoter[owner])
}

// on returns the votes on two films.
func (b *voteBook) on(films [2]string) []runstore.VoteRecord {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.pick(b.byFilms[films])
}

// answer returns the vote on a pair of the feed.
func (b *voteBook) answer(pair pairNonce) (runstore.VoteRecord, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	at, ok := b.byPair[pair]
	if !ok {
		return runstore.VoteRecord{}, false
	}
	return b.votes[at], true
}

// countRated fills in how many rated votes each pair has.
func (b *voteBook) countRated(pairs []feedPair) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for i := range pairs {
		pairs[i].voted = b.rated[pairs[i].films]
	}
}

const dailyPrefix = "daily:"

// countsInRating reports whether a vote may count in the public rating. Votes of the daily round do
// not: everybody gets the same pairs, so one can learn the names first and vote afterwards. Every
// place that shows a rating or its votes uses this rule.
func countsInRating(v runstore.VoteRecord) bool { return !strings.HasPrefix(v.Round, dailyPrefix) }

func ratedVotes(votes []runstore.VoteRecord) []runstore.VoteRecord {
	return slices.DeleteFunc(votes, func(v runstore.VoteRecord) bool { return !countsInRating(v) })
}

// othersShown is how many other people must have judged a pair before their choice is shown.
const othersShown = 10

// otherVoters counts what other people answered on the same two films, seen from side A of the given
// vote. The answers are left out while there are too few people to say anything. Votes without a
// voter ID do not count: nobody knows how many people sent them.
func otherVoters(votes []runstore.VoteRecord, mine runstore.VoteRecord) map[string]int {
	me := ballotOwner(runstore.IsVerifiedVoterTier(mine.VoterTier), mine.Voter)
	last := map[string]string{}
	for _, v := range votes {
		who := ballotOwner(runstore.IsVerifiedVoterTier(v.VoterTier), v.Voter)
		if who == me || v.Voter == "" || v.Voter == nobody {
			continue
		}
		answer := v.Outcome
		if v.RunA != mine.RunA {
			switch answer {
			case "A":
				answer = "B"
			case "B":
				answer = "A"
			}
		}
		last[who] = answer
	}
	out := map[string]int{"people": len(last)}
	if len(last) >= othersShown {
		for _, answer := range last {
			// "both_bad" is no "about the same". It counts only among the people.
			if field := map[string]string{"A": "a", "B": "b", "tie": "same"}[answer]; field != "" {
				out[field]++
			}
		}
	}
	return out
}

// nobody is stored for a vote that came without a voter ID.
const nobody = "local-voter"

// roundNow is replaced by tests.
var roundNow = time.Now
