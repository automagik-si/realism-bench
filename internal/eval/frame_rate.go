package eval

import "errors"

// rateOutcome says how one attempt at the frame rate ended.
type rateOutcome int

const (
	rateNotTried  rateOutcome = iota
	rateMeasured              // there is a frame rate
	rateTimedOut              // a step got no answer in time, or there were too few frames
	rateFault                 // the submission failed for another reason
	rateLostLate              // Chrome was lost after it began to load the submission
	rateLostEarly             // Chrome was lost before that, or did not start
)

// rateOutcomeOf judges one attempt. loaded says that Chrome began to load the submission, err is the error of
// the measurement, and lost the one of the reports at its end.
func rateOutcomeOf(loaded bool, err, lost error) rateOutcome {
	switch {
	case !loaded:
		return rateLostEarly
	case lost != nil || errors.Is(err, errChromeLost):
		return rateLostLate
	case err == nil:
		return rateMeasured
	case isTimeout(err):
		return rateTimedOut
	}
	return rateFault
}

// rateDecision says what the attempts at the frame rate mean for a run that passed its checks.
type rateDecision int

const (
	rateKeepsVerdict rateDecision = iota // save the verdict
	rateNeedsMachine                     // save it only if this machine is fast enough, see checkMachine
	rateNoVerdict                        // not evaluated
)

// decideRate weighs both attempts. What says something about the submission comes first: a frame rate, a fault,
// or a loss that may hide a report, which also fails the run. Then comes a timeout, which can be the fault of
// the machine. A Chrome that never loaded the submission says nothing, so it never hides the other attempt.
func decideRate(first, second rateOutcome) rateDecision {
	either := func(o rateOutcome) bool { return first == o || second == o }
	switch {
	case either(rateMeasured), either(rateFault), either(rateLostLate):
		return rateKeepsVerdict
	case either(rateTimedOut):
		return rateNeedsMachine
	case either(rateLostEarly):
		return rateNoVerdict
	}
	return rateKeepsVerdict // the frame rate was not wanted
}
