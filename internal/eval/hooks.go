package eval

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// hookBinding is the function through which hooks.js reports. hooks.js takes it off the page, so that a
// submission can neither call it nor replace it.
const hookBinding = "__rbReport"

// runtimeAntiCheatJS runs in every new page and frame before the scripts of the submission.
//
//go:embed hooks.js
var runtimeAntiCheatJS string

const (
	maxHookHits      = 64
	maxContextLosses = 16
	maxReportBytes   = 256
)

// hooksFor returns hooks.js for one Chrome, with the name of the event that starts and ends the samples of the
// frame rate.
func hooksFor(samplerEvent string) string {
	return strings.Replace(runtimeAntiCheatJS, "SAMPLER_EVENT", samplerEvent, 1)
}

// sendSamplerEvent sends the event of the frame samples into the page. It comes from a JavaScript world of its
// own, where every builtin is the one of Chrome.
func (c *cdpClient) sendSamplerEvent(detail any, timeout time.Duration) error {
	if c.ownWorld == 0 {
		raw, err := c.callTimeout("Page.getFrameTree", nil, timeout)
		if err != nil {
			return err
		}
		var tree struct {
			FrameTree struct {
				Frame struct {
					ID string `json:"id"`
				} `json:"frame"`
			} `json:"frameTree"`
		}
		if err := json.Unmarshal(raw, &tree); err != nil {
			return err
		}
		if raw, err = c.callTimeout("Page.createIsolatedWorld", map[string]any{"frameId": tree.FrameTree.Frame.ID}, timeout); err != nil {
			return err
		}
		var world struct {
			ID int `json:"executionContextId"`
		}
		if err := json.Unmarshal(raw, &world); err != nil {
			return err
		}
		c.ownWorld = world.ID
	}
	return c.evalIn(c.ownWorld, fmt.Sprintf("dispatchEvent(new CustomEvent(%q, { detail: %v }))", c.samplerEvent, detail), nil, timeout)
}

// startFrameSamples plays the scene from the start and records its frames.
func (c *cdpClient) startFrameSamples(durS float64, timeout time.Duration) error {
	if err := c.sendSamplerEvent(durS, timeout); err != nil {
		return err
	}
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	if c.framesFailed != "" {
		return fmt.Errorf("js exception: %s", c.framesFailed)
	}
	return nil
}

// endFrameSamples returns [ms since the frame before, time of the scene, ms of Chrome's clock] of every frame.
func (c *cdpClient) endFrameSamples(timeout time.Duration) ([][3]float64, error) {
	if err := c.sendSamplerEvent("null", timeout); err != nil {
		return nil, err
	}
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	total, played, _ := strings.Cut(c.framesEnd, " ")
	if total != strconv.Itoa(len(c.frameSamples)/3) {
		return nil, fmt.Errorf("the page sent %d frame samples, want %q", len(c.frameSamples)/3, total)
	}
	// The frames of a scene that stands still are no playback.
	if n, err := strconv.Atoi(played); err != nil || n < minFrameSamples {
		return nil, fmt.Errorf("%w (got %s)", errTooFewFrames, played)
	}
	var samples [][3]float64
	for s := range slices.Chunk(c.frameSamples, 3) {
		samples = append(samples, [3]float64(s))
	}
	return samples, nil
}

// hookReport keeps one report of hooks.js.
func (c *cdpClient) hookReport(payload string) {
	kind, text, _ := strings.Cut(payload, " ")
	numbers := text
	if len(text) > maxReportBytes {
		text = strings.ToValidUTF8(text[:maxReportBytes], "")
	}
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	switch {
	case kind == "frames":
		for _, field := range strings.Fields(numbers) {
			v, err := strconv.ParseFloat(field, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				v = 0
			}
			c.frameSamples = append(c.frameSamples, v)
		}
	case kind == "framesend":
		c.framesEnd = text
	case kind == "framesfailed":
		c.framesFailed = text
	case kind == "ready":
		c.hooksReady = true
	case kind == "hit" && len(c.hookHits) < maxHookHits:
		c.hookHits = mergeUnique(c.hookHits, text)
	case kind == "lost" && len(c.contextLosses) < maxContextLosses:
		c.contextLosses = mergeUnique(c.contextLosses, text)
	case kind == "gl" && !isSoftwareRenderer(c.glRenderer): // software counts, whatever else the page has
		c.glRenderer = text
	case kind == "gpu" && !isSoftwareRenderer(c.gpuAdapter):
		c.gpuAdapter = text
	}
}

// graphicsCard returns the name of the graphics card that the current page has used so far.
func (c *cdpClient) graphicsCard() string {
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	if isSoftwareRenderer(c.glRenderer) { // software counts, whichever API has it
		return c.glRenderer
	}
	return cmp.Or(c.gpuAdapter, c.glRenderer)
}

// collectHookHits returns what every page of the session reported. Its error means that the connection to
// Chrome is gone, so reports may be missing.
func collectHookHits(cdp *cdpClient) (hooks, losses []string, err error) {
	// Chrome itself answers this one, also when the page is blocked, and after the reports.
	if _, err = cdp.callTimeout("Browser.getVersion", nil, 30*time.Second); err != nil {
		err = fmt.Errorf("the evaluator lost the connection to Chrome, so it may have missed a call of a forbidden API: %w", err)
	}
	cdp.eventMu.Lock()
	defer cdp.eventMu.Unlock()
	return slices.Clone(cdp.hookHits), slices.Clone(cdp.contextLosses), err
}
