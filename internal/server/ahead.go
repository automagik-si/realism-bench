package server

import (
	"crypto/sha256"
	"fmt"
)

// handOut says who got an open pair or film. A page that loads the next one ahead names the open
// one with ?after=, so that it does not come twice.
//
// An answer that leaves an item out says something about that item. So only its own voter gets such
// an answer, and only one: whoever could ask again and again, and reveal each answer with a vote
// under another name, would find the one that never comes. In every other case the request is
// answered as if it had no ?after=.
type handOut struct {
	voter string // see voterMark
	named bool   // ?after= has been answered once
}

// voterMark tells voters apart. It is a hash because clients choose their voter IDs, of any length,
// and open items stay in memory. It is empty for a request without a voter ID.
func voterMark(vid voterIdentity, voter string) string {
	if voter == "" {
		return ""
	}
	return fmt.Sprintf("%t:%x", vid.verified, sha256.Sum256([]byte(voter)))
}

// leaveOut reports whether the answer to this voter may leave the open item out. The caller holds
// s.mu.
func (h *handOut) leaveOut(voter string, voted bool) bool {
	if voter == "" || h.voter != voter || voted || h.named {
		return false
	}
	h.named = true
	return true
}
