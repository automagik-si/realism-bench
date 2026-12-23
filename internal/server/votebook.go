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

// voteBook keeps the side-by-side votes in memory. The file stays the only truth. Only a line that
// the server itself has just written is added to what is known; after any other change of the file
// all of it is read again.
type voteBook struct {
	store *runstore.Store

	mu      sync.RWMutex
	file    os.FileInfo // the file that is in here, nil when there is none
	votes   []runstore.VoteRecord
	byVoter map[string][]int32    // by ballotOwner
	byFilms map[[2]string][]int32 // by filmsOf
	byPair  map[pairNonce]int32   // votes of the feed, by the pair they answer
	rated   map[[2]string]int     // how many of byFilms the public rating counts
}

func newVoteBook(st *runstore.Store) *voteBook {
	b := &voteBook{store: st}
	b.reset()
	return b
}

// ballotOwner is who cast a vote. A visitor who is not signed in may send the ID of one who is.
func ballotOwner(verified bool, voter string) string {
	if verified {
		return "v:" + voter
	}
	return "u:" + voter
}

// update takes in what has changed in the file. Usually nothing has, and that costs one look at it.
func (b *voteBook) update() error {
	b.mu.RLock()
	known := b.isCurrent()
	b.mu.RUnlock()
	if known {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reread()
}

func (b *voteBook) isCurrent() bool {
	st, err := os.Stat(b.store.VotesPath())
	if errors.Is(err, os.ErrNotExist) {
		return b.file == nil
	}
	return err == nil && b.holds(st)
}

func (b *voteBook) holds(st os.FileInfo) bool {
	return b.file != nil && os.SameFile(b.file, st) && b.file.Size() == st.Size() && b.file.ModTime().Equal(st.ModTime())
}

// reread reads the file unless it is the one that is in here. The caller holds the lock, and what
// another request has done in the meantime counts. A change while it reads is found by the next look,
// because the size and time are the ones from before.
func (b *voteBook) reread() error {
	f, err := os.Open(b.store.VotesPath())
	if errors.Is(err, os.ErrNotExist) {
		if b.file != nil {
			b.reset()
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if b.holds(st) {
		return nil
	}
	all, err := io.ReadAll(io.LimitReader(f, st.Size()))
	if err != nil {
		return err
	}
	b.reset()
	b.file = st
	for line := range bytes.Lines(all) {
		b.addLine(line)
	}
	return nil
}

// append stores a vote and adds it to what is known.
func (b *voteBook) append(v runstore.VoteRecord) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.reread(); err != nil {
		return err
	}
	if err := b.store.AppendVote(v); err != nil {
		return err
	}
	if !b.addOwn(v) {
		return b.reread()
	}
	return nil
}

// addOwn adds the vote that was just written, if the file has grown by exactly this line.
func (b *voteBook) addOwn(v runstore.VoteRecord) bool {
	line, err := json.Marshal(v)
	if err != nil {
		return false
	}
	line = append(line, '\n')
	f, err := os.Open(b.store.VotesPath())
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	at := int64(0)
	if b.file != nil {
		if at = b.file.Size(); !os.SameFile(b.file, st) {
			return false
		}
	}
	end := make([]byte, len(line))
	if st.Size() != at+int64(len(line)) {
		return false
	}
	if _, err := f.ReadAt(end, at); err != nil || !bytes.Equal(end, line) {
		return false
	}
	b.file = st
	b.addLine(line)
	return true
}

// addLine leaves out what is no vote, as the store does. That may be a line which another program is
// still writing; when it is complete, the file has changed.
func (b *voteBook) addLine(line []byte) {
	var v runstore.VoteRecord
	if json.Unmarshal(line, &v) == nil {
		b.add(v)
	}
}

func (b *voteBook) reset() {
	b.file, b.votes = nil, nil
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
