package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// The ID of a pair of the feed is a ticket: it holds the pair itself, encrypted and authenticated
// (AES-GCM). The server therefore keeps nothing for an open pair, and nobody can push out the pairs
// of others by asking for many. The key lives as long as the server, so a restart ends all tickets.
//
// All tickets have the same length, and two tickets for one pair look unrelated. A ticket that was
// changed, cut, made up, given to somebody else or is too old gets the same answer.

// ticketAge is how long a pair can be judged.
const ticketAge = 2 * time.Hour

// pairNonce is the random number of a ticket. The vote keeps it, so that a pair is judged once.
type pairNonce [12]byte

// nameTag stands for a run or a segment in a ticket, which must not have a length that tells names
// apart.
type nameTag [8]byte

func tagOf(name string) nameTag {
	sum := sha256.Sum256([]byte(name))
	return nameTag(sum[:8])
}

// ticket is what a pair ID holds. Its fields have a fixed size for encoding/binary.
type ticket struct {
	Voter   [16]byte
	Made    int64
	RunA    nameTag
	RunB    nameTag
	Segment nameTag
	Light   bool
	Kind    uint8 // index in roundKinds
	Round   [6]byte
	Day     int32 // the day of a daily round, in days since 1970
}

type ticketOffice struct{ seal cipher.AEAD }

func newTicketOffice() *ticketOffice {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // only for a key of the wrong length
	}
	seal, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &ticketOffice{seal: seal}
}

// Strict, so that each ticket can be written in one way only.
var ticketText = base64.RawURLEncoding.Strict()

func (o *ticketOffice) write(t ticket) string {
	plain, err := binary.Append(nil, binary.LittleEndian, t)
	if err != nil {
		panic(err) // only for a type without a fixed size
	}
	var nonce pairNonce
	_, _ = rand.Read(nonce[:])
	return ticketText.EncodeToString(o.seal.Seal(nonce[:], nonce[:], plain, nil))
}

func (o *ticketOffice) read(id string) (t ticket, nonce pairNonce, ok bool) {
	raw, err := ticketText.DecodeString(id)
	if err != nil || len(raw) < len(nonce) || strings.ContainsAny(id, "\r\n") {
		return t, nonce, false
	}
	copy(nonce[:], raw)
	plain, err := o.seal.Open(nil, nonce[:], raw[len(nonce):], nil)
	if err != nil {
		return t, nonce, false
	}
	n, err := binary.Decode(plain, binary.LittleEndian, &t)
	return t, nonce, err == nil && n == len(plain)
}

// ticketVoter is voterMark in a fixed size.
func ticketVoter(mark string) [16]byte {
	sum := sha256.Sum256([]byte(mark))
	return [16]byte(sum[:16])
}

// ticketPair returns the pair of a ticket for the voter it was given to.
func (s *Server) ticketPair(id, mark string) (*blindPair, bool) {
	t, nonce, ok := s.tickets.read(id)
	if !ok || t.Voter != ticketVoter(mark) || roundNow().Sub(time.UnixMilli(t.Made)) > ticketAge || int(t.Kind) >= len(roundKinds) {
		return nil, false
	}
	d, err := s.feedData()
	if err != nil {
		return nil, false
	}
	a, b := d.byTag[t.RunA], d.byTag[t.RunB]
	if a == nil || b == nil {
		return nil, false // withdrawn in the meantime
	}
	p := &blindPair{ID: id, Light: t.Light, SuiteVersion: tasks.SuiteVersionV2, Task: a.run.Meta.Task, CreatedAt: time.UnixMilli(t.Made), Nonce: &nonce}
	for seg := range a.parts {
		if tagOf(seg) == t.Segment {
			p.Segment = seg
		}
	}
	if p.Segment == "" || b.parts[p.Segment].rel == "" {
		return nil, false
	}
	p.SideA = arenaSide{ClipID: a.run.Meta.ID, VideoRel: a.parts[p.Segment].rel, Run: a.run}
	p.SideB = arenaSide{ClipID: b.run.Meta.ID, VideoRel: b.parts[p.Segment].rel, Run: b.run}
	if kind := roundKinds[t.Kind]; kind == "daily" {
		p.Round = dailyPrefix + time.Unix(int64(t.Day)*86400, 0).UTC().Format(time.DateOnly)
	} else {
		p.Round = kind + ":" + hex.EncodeToString(t.Round[:])
	}
	return p, true
}

// openPair finds a pair by its ID: one of /compare, which the server keeps, or one of the feed.
func (s *Server) openPair(id, mark string) (*blindPair, bool) {
	s.mu.Lock()
	p, ok := s.pairs[id]
	s.mu.Unlock()
	if ok {
		return p, true
	}
	return s.ticketPair(id, mark)
}

// filmVoter is who asks for a film. An address with a wrong sign-in belongs to nobody.
func (s *Server) filmVoter(r *http.Request) string {
	res, present, _, err := s.authenticate(r)
	if err != nil {
		return "?"
	}
	if present {
		return voterMark(voterIdentity{verified: true}, res.voter)
	}
	return voterMark(voterIdentity{}, strings.TrimSpace(r.URL.Query().Get("voter")))
}

// duplicate reports whether a verified voter has judged this matchup before, in any round or on
// /compare. votes are all votes of the voter.
func (d *feedData) duplicate(votes []runstore.VoteRecord, p *blindPair) bool {
	own := map[string]string{p.SideA.ClipID: arenaSideSystem(p.SideA), p.SideB.ClipID: arenaSideSystem(p.SideB)}
	want := canonicalPairKey(p.Task, p.Segment, own[p.SideA.ClipID], own[p.SideB.ClipID])
	for _, v := range votes {
		if v.SuiteVersion == p.SuiteVersion && d.matchup(v, own) == want {
			return true
		}
	}
	return false
}

// matchup names what a vote was about: the scene, its part and the two systems. A verified voter
// judges each matchup once, so this one key decides what a round leaves out and what a vote is
// refused for. known has systems that d may not know yet.
func (d *feedData) matchup(v runstore.VoteRecord, known map[string]string) string {
	system := func(clip string) string {
		if k := known[clip]; k != "" {
			return k
		}
		if k := d.systems[clip]; k != "" {
			return k
		}
		return clip
	}
	return canonicalPairKey(v.Task, v.Segment, system(v.RunA), system(v.RunB))
}
