package server

import "testing"

// Voter IDs are chosen by the client, so a visitor who is not signed in may send the ID of one who is.
func TestVoterMarkSeparatesVerifiedVoters(t *testing.T) {
	signedIn, visitor := voterIdentity{verified: true}, voterIdentity{}
	h := handOut{voter: voterMark(signedIn, "x")}
	if h.leaveOut(voterMark(visitor, "x"), false) || h.leaveOut(voterMark(signedIn, "y"), false) || h.leaveOut(voterMark(signedIn, "x"), true) {
		t.Fatal("somebody else's item, or a judged one, was left out")
	}
	if nobody := (handOut{}); nobody.leaveOut(voterMark(visitor, ""), false) {
		t.Fatal("an item without a voter was left out")
	}
	if !h.leaveOut(voterMark(signedIn, "x"), false) || h.leaveOut(voterMark(signedIn, "x"), false) {
		t.Fatal("the own open item must be left out exactly once")
	}
}
