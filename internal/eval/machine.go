package eval

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// errMachineSlow means that a step of the evaluation took too long, and that a page with almost nothing in
// it is slow on this machine too. That says nothing about the submission.
var errMachineSlow = errors.New("this machine was too slow to judge the scene")

// errTooFewFrames is a frame-rate attempt whose time was over before the scene had drawn four frames.
const errTooFewFrames = timeoutError("insufficient frames: < 4")

const minFrameSamples = 4 // see errTooFewFrames

const (
	// trivialFrameLimit is how long one frame of the trivial page may take, with its picture. It is half
	// of the shortest limit of a scene for a frame, SeekStepTimeout. At 1920x1080 a frame takes about 0.1 s
	// on a graphics card and 0.2 to 0.4 s on a software renderer.
	trivialFrameLimit  = time.Second
	trivialFrameRounds = 3
	// trivialStepLimit ends the measurement: a trivial page that needs longer for a step is slow, however
	// long it would take.
	trivialStepLimit = 5 * time.Second
)

const drawTrivialFrame = `(async () => {
	let gl = window.trivialGL;
	if (!gl) {
		const canvas = document.createElement('canvas');
		canvas.width = innerWidth;
		canvas.height = innerHeight;
		document.body.replaceChildren(canvas);
		gl = window.trivialGL = canvas.getContext('webgl2', { antialias: true, preserveDrawingBuffer: true });
	}
	gl.clearColor(Math.random(), 0.5, 0.5, 1);
	gl.clear(gl.COLOR_BUFFER_BIT);
	gl.finish();
	await new Promise((done) => requestAnimationFrame(done));
	return true;
})()`

// timeTrivialPage measures frames of a page that only clears its canvas, in a new Chrome. It returns the
// fastest one. Call it when nothing of the submission runs any more. A test replaces it.
var timeTrivialPage = func(ctx context.Context, width, height int) (time.Duration, error) {
	sess, err := launchSceneChrome(ctx, width, height, false)
	if err != nil {
		return 0, err
	}
	defer sess.Close()
	defer context.AfterFunc(ctx, sess.Close)() // ends a step that still waits
	// The first frame also starts the graphics driver, so it is not measured.
	if err := sess.cdp.evalJSONTimeout(drawTrivialFrame, nil, trivialStepLimit); err != nil {
		return 0, err
	}
	var fastest time.Duration
	for i := range trivialFrameRounds {
		start := time.Now()
		if err := sess.cdp.evalJSONTimeout(drawTrivialFrame, nil, trivialStepLimit); err != nil {
			return 0, err
		}
		if _, err := captureTimeout(sess.cdp, trivialStepLimit); err != nil {
			return 0, err
		}
		if took := time.Since(start); i == 0 || took < fastest {
			fastest = took
		}
		if fastest <= trivialFrameLimit || i == trivialFrameRounds-1 {
			break
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fastest, nil
}

// checkMachine returns an error if this machine is too slow to judge any scene. Only a slow trivial page
// is a reason: a scene that hangs, or that loaded the machine while it ran, keeps its verdict.
func checkMachine(ctx context.Context, width, height int, logStep func(string)) error {
	logStep("A step took too long. Timing a trivial page to see whether this machine is the reason…")
	took, err := timeTrivialPage(ctx, width, height)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return fmt.Errorf("%w: the trivial page failed: %w", errMachineSlow, err)
	case took > trivialFrameLimit:
		return fmt.Errorf("%w: one frame of a trivial page took %v, at most %v", errMachineSlow, took.Round(time.Millisecond), trivialFrameLimit)
	}
	logStep(fmt.Sprintf("One frame of the trivial page took %v, so the machine is fast enough and the result stands.", took.Round(time.Millisecond)))
	return nil
}
