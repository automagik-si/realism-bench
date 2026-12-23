package eval

import (
	"context"
	"errors"
	"fmt"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// chromeParts runs the parts of one evaluation in Chrome: the checks, the film and the frame rate. A crash of
// Chrome can be the fault of the machine, so the part that it ends is measured again from its start, in a new
// Chrome. That happens once in an evaluation, and never when the scene could win something by it.
type chromeParts struct {
	ctx     context.Context
	rep     *runstore.EvalReport
	logStep func(string)
	final   func() string // why the part must not be measured again, or ""
	repeat  string        // what the user can do after a crash that the machine caused
	lost    bool          // once already
}

// errMeasureAgain means that Chrome was lost for the first time, and that the part may be measured again.
var errMeasureAgain = errors.New("Chrome was lost")

// run measures one part in sess, or in a Chrome that launch starts, and once more if that is allowed. It
// returns the Chrome that is still open. An error means that Chrome did not start, or that its reports about
// the submission are not complete.
func (p *chromeParts) run(what string, sess *chromeSession, launch func() (*chromeSession, error), measure func(*cdpClient)) (*chromeSession, error) {
	sess, err := p.try(what, sess, launch, measure)
	if errors.Is(err, errMeasureAgain) {
		sess, err = p.try(what, nil, launch, measure)
	}
	return sess, err
}

// try measures one part once. Everything that Chrome reported stays in the report, also from a try that is
// followed by another one.
func (p *chromeParts) try(what string, sess *chromeSession, launch func() (*chromeSession, error), measure func(*cdpClient)) (*chromeSession, error) {
	if sess == nil {
		var err error
		if sess, err = launch(); err != nil {
			return nil, err
		}
	}
	before := *p.rep
	measure(sess.cdp)
	err := collectSessionTelemetry(sess.cdp, p.rep)
	if err == nil {
		return sess, nil
	}
	sess.Close()
	if p.ctx.Err() != nil || errors.Is(err, errChromeStart) {
		return nil, err
	}
	fault := p.final()
	switch {
	case p.lost:
		return nil, fmt.Errorf("Chrome was lost twice in this evaluation, the second time during %s. If the machine was the reason, %s: %w", what, p.repeat, err)
	case sess.cdp.tooLarge.Load():
		return nil, fmt.Errorf("the page sent more data at once than the evaluator accepts, during %s: %w", what, err)
	case fault != "":
		return nil, fmt.Errorf("Chrome was lost during %s, which is not measured again because %s. If the machine was the reason, %s: %w", what, fault, p.repeat, err)
	}
	p.lost = true
	before.LostFrames = p.rep.LostFrames
	*p.rep = before // the scene has reported no error and no forbidden call, or it would have a fault
	p.rep.Warnings = append(p.rep.Warnings, "Chrome was lost once, during "+what+", so this part was measured again from its start in a new Chrome")
	p.logStep("WARN: Chrome crashed or its connection was lost during " + what + ". Measuring this part once more in a new Chrome…")
	return nil, fmt.Errorf("%w during %s: %w", errMeasureAgain, what, err)
}
