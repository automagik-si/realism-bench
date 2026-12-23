package eval

import (
	"cmp"
	_ "embed"
	"fmt"
	"slices"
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

// hookReport keeps one report of hooks.js.
func (c *cdpClient) hookReport(payload string) {
	kind, text, _ := strings.Cut(payload, " ")
	if len(text) > maxReportBytes {
		text = strings.ToValidUTF8(text[:maxReportBytes], "")
	}
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	switch {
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
