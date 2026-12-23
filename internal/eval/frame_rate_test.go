package eval

import (
	"errors"
	"fmt"
	"testing"
)

// Every pair of outcomes of the two attempts at the frame rate.
func TestDecideRate(t *testing.T) {
	const (
		keep    = rateKeepsVerdict
		machine = rateNeedsMachine
		none    = rateNoVerdict
	)
	names := []string{"not tried", "rate", "timeout", "fault of the submission", "lost after load", "lost before load"}
	want := [6][6]rateDecision{
		//                 not tried rate  timeout  fault late  early
		rateNotTried:  {keep, keep, machine, keep, keep, none},
		rateMeasured:  {keep, keep, keep, keep, keep, keep},
		rateTimedOut:  {machine, keep, machine, keep, keep, machine},
		rateFault:     {keep, keep, keep, keep, keep, keep},
		rateLostLate:  {keep, keep, keep, keep, keep, keep},
		rateLostEarly: {none, keep, machine, keep, keep, none},
	}
	for first, row := range want {
		for second, want := range row {
			if got := decideRate(rateOutcome(first), rateOutcome(second)); got != want {
				t.Errorf("%s, then %s: got %d, want %d", names[first], names[second], got, want)
			}
		}
	}
}

func TestRateOutcomeOf(t *testing.T) {
	timeout, fault := fmt.Errorf("read: %w", errTooFewFrames), errors.New("no playback")
	late, early := fmt.Errorf("cdp: %w", errChromeLost), fmt.Errorf("%w: refused", errChromeStart)
	for _, tc := range []struct {
		loaded    bool
		err, lost error
		want      rateOutcome
	}{
		{true, nil, nil, rateMeasured},
		{true, timeout, nil, rateTimedOut},
		{true, fault, nil, rateFault},
		{true, late, late, rateLostLate},
		{true, late, nil, rateLostLate},
		// The frames were in before the loss, but a report may be missing.
		{true, nil, late, rateLostLate},
		{true, timeout, late, rateLostLate},
		{true, fault, late, rateLostLate},
		{true, nil, timeout, rateLostLate}, // no answer about the reports either
		{false, early, early, rateLostEarly},
		{false, early, nil, rateLostEarly},
		{false, timeout, timeout, rateLostEarly},
	} {
		if got := rateOutcomeOf(tc.loaded, tc.err, tc.lost); got != tc.want {
			t.Errorf("loaded=%v, %v, %v: got %d, want %d", tc.loaded, tc.err, tc.lost, got, tc.want)
		}
	}
}
