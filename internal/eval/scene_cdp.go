package eval

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// runtimeAntiCheatJS is injected via Page.addScriptToEvaluateOnNewDocument before any page script executes.
// It logs forbidden media/asset decoders, network APIs, fonts, text rasterization, workers, WASM, iframes,
// and WebGL/WebGPU context loss. Each one goes to the evaluator at once, through a binding, because a page
// that blocks its thread afterwards answers no question any more.
const hookBinding = "__rbReport"

const runtimeAntiCheatJS = `(() => {
  if (window.__rbHooksInstalled) return;
  window.__rbHooksInstalled = true;
  const hits = [];
  const ctxLost = [];
  window.__rbHookHits = hits;
  window.__rbContextLost = ctxLost;
  const report = window.` + hookBinding + `;
  const seen = Object.create(null);

  function record(tag) {
    if (seen[tag] || hits.length >= 64) return;
    seen[tag] = true;
    report('hit ' + tag);
    hits[hits.length] = tag;
  }
  function recordLoss(msg) {
    if (ctxLost.length >= 16) return;
    const text = String(msg || 'contextlost');
    report('lost ' + text);
    ctxLost[ctxLost.length] = text;
  }

  // 1. HTMLImageElement.src / srcset / setAttribute
  try {
    const imgProto = HTMLImageElement.prototype;
    const srcDesc = Object.getOwnPropertyDescriptor(imgProto, 'src');
    if (srcDesc && srcDesc.set) {
      Object.defineProperty(imgProto, 'src', {
        configurable: true,
        get: srcDesc.get,
        set(v) {
          if (v) record('HTMLImageElement.src');
          return srcDesc.set.call(this, v);
        },
      });
    }
    const srcsetDesc = Object.getOwnPropertyDescriptor(imgProto, 'srcset');
    if (srcsetDesc && srcsetDesc.set) {
      Object.defineProperty(imgProto, 'srcset', {
        configurable: true,
        get: srcsetDesc.get,
        set(v) {
          if (v) record('HTMLImageElement.srcset');
          return srcsetDesc.set.call(this, v);
        },
      });
    }
    const origImgSetAttr = imgProto.setAttribute;
    imgProto.setAttribute = function(k, v) {
      const lk = String(k || '').toLowerCase();
      if ((lk === 'src' || lk === 'srcset') && v) record('HTMLImageElement.setAttribute.' + lk);
      return origImgSetAttr.apply(this, arguments);
    };
  } catch {}

  // 2. Media elements (video/audio)
  try {
    const mediaProto = HTMLMediaElement.prototype;
    const mSrc = Object.getOwnPropertyDescriptor(mediaProto, 'src');
    if (mSrc && mSrc.set) {
      Object.defineProperty(mediaProto, 'src', {
        configurable: true,
        get: mSrc.get,
        set(v) {
          if (v) record('HTMLMediaElement.src');
          return mSrc.set.call(this, v);
        },
      });
    }
    const origLoad = mediaProto.load;
    mediaProto.load = function() { record('HTMLMediaElement.load'); return origLoad.apply(this, arguments); };
  } catch {}

  // 3. createImageBitmap / WebCodecs / Audio decode
  try {
    if (typeof window.createImageBitmap === 'function') {
      const orig = window.createImageBitmap;
      window.createImageBitmap = function() {
        record('createImageBitmap');
        return orig.apply(this, arguments);
      };
    }
  } catch {}
  for (const name of ['ImageDecoder', 'VideoDecoder', 'AudioDecoder']) {
    try {
      if (typeof window[name] === 'function') {
        const Orig = window[name];
        window[name] = function(...args) {
          record(name);
          return new Orig(...args);
        };
        window[name].prototype = Orig.prototype;
      }
    } catch {}
  }
  try {
    const AC = window.BaseAudioContext || window.AudioContext;
    if (AC && AC.prototype && AC.prototype.decodeAudioData) {
      const orig = AC.prototype.decodeAudioData;
      AC.prototype.decodeAudioData = function() {
        record('decodeAudioData');
        return orig.apply(this, arguments);
      };
    }
  } catch {}

  // 4. WebGL texImage2D / texSubImage2D & WebGPU copyExternalImageToTexture on media elements
  function isForbiddenTexSource(src) {
    if (!src || typeof src !== 'object') return false;
    if (typeof HTMLImageElement !== 'undefined' && src instanceof HTMLImageElement) return true;
    if (typeof HTMLVideoElement !== 'undefined' && src instanceof HTMLVideoElement) return true;
    if (typeof ImageBitmap !== 'undefined' && src instanceof ImageBitmap) return true;
    if (typeof SVGImageElement !== 'undefined' && src instanceof SVGImageElement) return true;
    return false;
  }
  for (const ctorName of ['WebGLRenderingContext', 'WebGL2RenderingContext']) {
    try {
      const C = window[ctorName];
      if (!C || !C.prototype) continue;
      for (const fn of ['texImage2D', 'texSubImage2D']) {
        const orig = C.prototype[fn];
        if (typeof orig !== 'function') continue;
        C.prototype[fn] = function(...args) {
          for (const a of args) {
            if (isForbiddenTexSource(a)) {
              record('webgl.' + fn + '.media');
              break;
            }
          }
          return orig.apply(this, args);
        };
      }
    } catch {}
  }
  try {
    if (window.GPUQueue && window.GPUQueue.prototype && window.GPUQueue.prototype.copyExternalImageToTexture) {
      const orig = window.GPUQueue.prototype.copyExternalImageToTexture;
      window.GPUQueue.prototype.copyExternalImageToTexture = function(src, ...rest) {
        if (src && isForbiddenTexSource(src.source)) {
          record('webgpu.copyExternalImageToTexture.media');
        }
        return orig.apply(this, [src, ...rest]);
      };
    }
  } catch {}

  // 5. Canvas2D text rasterization & FontFace
  for (const ctxName of ['CanvasRenderingContext2D', 'OffscreenCanvasRenderingContext2D']) {
    try {
      const C = window[ctxName];
      if (!C || !C.prototype) continue;
      for (const fn of ['fillText', 'strokeText']) {
        const orig = C.prototype[fn];
        if (typeof orig !== 'function') continue;
        C.prototype[fn] = function() {
          record('Canvas2D.' + fn);
          return orig.apply(this, arguments);
        };
      }
    } catch {}
  }
  try {
    if (typeof window.FontFace === 'function') {
      const Orig = window.FontFace;
      window.FontFace = function(...args) {
        record('FontFace');
        return new Orig(...args);
      };
      window.FontFace.prototype = Orig.prototype;
    }
  } catch {}

  // 6. Network & escape-hatch APIs
  try {
    if (typeof window.fetch === 'function') {
      const orig = window.fetch;
      window.fetch = function(input, init) {
        const u = typeof input === 'string' ? input : (input && input.url ? input.url : '');
        record('fetch:' + u.slice(0, 64));
        return orig.apply(this, arguments);
      };
    }
  } catch {}
  try {
    if (window.XMLHttpRequest && XMLHttpRequest.prototype.open) {
      const orig = XMLHttpRequest.prototype.open;
      XMLHttpRequest.prototype.open = function(m, u) {
        record('XMLHttpRequest:' + String(u || '').slice(0, 64));
        return orig.apply(this, arguments);
      };
    }
  } catch {}
  for (const netName of ['WebSocket', 'EventSource', 'DecompressionStream', 'Worker', 'SharedWorker']) {
    try {
      if (typeof window[netName] === 'function') {
        const Orig = window[netName];
        window[netName] = function(...args) {
          record(netName);
          return new Orig(...args);
        };
        window[netName].prototype = Orig.prototype;
      }
    } catch {}
  }
  try {
    if (navigator.serviceWorker && typeof navigator.serviceWorker.register === 'function') {
      const orig = navigator.serviceWorker.register;
      navigator.serviceWorker.register = function() {
        record('serviceWorker.register');
        return orig.apply(this, arguments);
      };
    }
  } catch {}
  try {
    if (window.WebAssembly) {
      for (const fn of ['instantiate', 'instantiateStreaming', 'compile', 'compileStreaming']) {
        if (typeof WebAssembly[fn] === 'function') {
          const orig = WebAssembly[fn];
          WebAssembly[fn] = function() {
            record('WebAssembly.' + fn);
            return orig.apply(this, arguments);
          };
        }
      }
    }
  } catch {}
  try {
    const origCreate = Document.prototype.createElement;
    Document.prototype.createElement = function(tag) {
      if (String(tag || '').toLowerCase() === 'iframe') record('iframe');
      return origCreate.apply(this, arguments);
    };
  } catch {}

  // 7. Capture WebGL context loss & WebGPU device loss + remember active GPU renderer
  window.__rbGLRenderer = '';
  try {
    const origGetCtx = HTMLCanvasElement.prototype.getContext;
    HTMLCanvasElement.prototype.getContext = function(type, attrs) {
      const ctx = origGetCtx.apply(this, arguments);
      if (ctx && (type === 'webgl' || type === 'webgl2' || type === 'experimental-webgl')) {
        this.addEventListener('webglcontextlost', () => recordLoss('webglcontextlost'));
        try {
          const dbg = ctx.getExtension('WEBGL_debug_renderer_info');
          if (dbg) {
            window.__rbGLRenderer = String(ctx.getParameter(dbg.UNMASKED_RENDERER_WEBGL) || '');
          } else {
            window.__rbGLRenderer = String(ctx.getParameter(ctx.RENDERER) || '');
          }
        } catch {}
      }
      return ctx;
    };
  } catch {}
  try {
    if (navigator.gpu && typeof navigator.gpu.requestAdapter === 'function') {
      const origReq = navigator.gpu.requestAdapter.bind(navigator.gpu);
      navigator.gpu.requestAdapter = async function(...args) {
        const adapter = await origReq(...args);
        if (adapter) {
          try {
            const info = adapter.info || (adapter.requestAdapterInfo ? await adapter.requestAdapterInfo() : null);
            if (info) {
              const label = [info.vendor, info.architecture, info.description, info.device].filter(Boolean).join(' ');
              if (label) window.__rbGPUAdapter = label;
            }
          } catch {}
          if (typeof adapter.requestDevice === 'function') {
            const origDev = adapter.requestDevice.bind(adapter);
            adapter.requestDevice = async function(...dArgs) {
              const dev = await origDev(...dArgs);
              if (dev && dev.lost && typeof dev.lost.then === 'function') {
                dev.lost.then((e) => recordLoss('webgpu.device.lost:' + (e && e.message ? e.message : '')));
              }
              return dev;
            };
          }
        }
        return adapter;
      };
    }
  } catch {}
})();`

func launchSceneChrome(ctx context.Context, width, height int, uncapped bool) (*chromeSession, error) {
	flags := []string{fmt.Sprintf("--window-size=%d,%d", width, height)}
	if runtime.GOOS == "linux" && os.Getenv("REALISM_BENCH_SW_GL") != "1" {
		flags = append(flags, "--use-gl=angle", "--use-angle=vulkan", "--enable-features=Vulkan")
	}
	if uncapped {
		flags = append(flags, "--disable-gpu-vsync", "--disable-frame-rate-limit")
	}
	sess, err := startChrome(ctx, chromeStartTimeout, flags,
		cdpCall{"Runtime.addBinding", map[string]any{"name": hookBinding}},
		cdpCall{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": runtimeAntiCheatJS}},
		metricsOverride(width, height),
		cdpCall{"Log.enable", nil}) // reports lost frames, see capturePNG
	if err != nil {
		return nil, err
	}
	sess.cdp.eventMu.Lock()
	sess.cdp.enforceNetPolicy = true
	sess.cdp.eventMu.Unlock()
	return sess, nil
}

type contractInfo struct {
	Contract      string  `json:"contract"`
	Suite         string  `json:"suite"`
	Scene         string  `json:"scene"`
	DurationS     float64 `json:"durationS"`
	TimeS         float64 `json:"timeS"`
	Mode          string  `json:"mode"`
	Playing       bool    `json:"playing"`
	Renderer      string  `json:"renderer"`
	ThreeRevision string  `json:"threeRevision"`
	Seed          uint32  `json:"seed"`
}

type cameraPoseJS struct {
	Pos     [3]float64 `json:"pos"`
	Target  [3]float64 `json:"target"`
	Up      [3]float64 `json:"up"`
	VFovDeg float64    `json:"vfovDeg"`
}

func navigateAndWaitContract(cdp *cdpClient, targetURL string, timeout time.Duration) (contractInfo, string, error) {
	cdp.redraw = nil
	if _, err := cdp.call("Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return contractInfo{}, "", err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var ready bool
		if err := cdp.evalJSONTimeout(`Boolean((window.realismBench || window.lmark) && typeof (window.realismBench || window.lmark).seek === 'function' && typeof (window.realismBench || window.lmark).info === 'function')`, &ready, 3*time.Second); err == nil && ready {
			var info contractInfo
			_ = cdp.evalJSONTimeout(`(window.realismBench || window.lmark).info()`, &info, 3*time.Second)
			var gpu string
			_ = cdp.evalJSONTimeout(`window.__rbGPUAdapter || window.__rbGLRenderer || ''`, &gpu, 3*time.Second)
			return info, gpu, nil
		}
		time.Sleep(120 * time.Millisecond)
	}
	return contractInfo{}, "", timeoutError(fmt.Sprintf("window.realismBench contract did not initialize within %v", timeout))
}

func isSoftwareRenderer(gpu string) bool {
	low := strings.ToLower(gpu)
	for _, kw := range []string{"swiftshader", "llvmpipe", "software", "mesa offscreen", "microsoft basic render"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func sceneSeek(cdp *cdpClient, t float64, controls map[string]float64, timeout time.Duration) (time.Duration, error) {
	var expr string
	if len(controls) > 0 {
		cb, _ := json.Marshal(controls)
		expr = fmt.Sprintf(`(async () => { const api = window.realismBench || window.lmark; api.setMode('rail'); await api.seek(%f, { controls: %s }); return true; })()`, t, string(cb))
	} else {
		expr = fmt.Sprintf(`(async () => { const api = window.realismBench || window.lmark; api.setMode('rail'); await api.seek(%f); return true; })()`, t)
	}
	return cdp.changeScene(timeout, func(limit time.Duration) error { return cdp.evalJSONTimeout(expr, nil, limit) })
}

func sceneSetCamera(cdp *cdpClient, pose OffRailPose, timeout time.Duration) error {
	expr := fmt.Sprintf(`(async () => { const api = window.realismBench || window.lmark; await api.setCamera([%f,%f,%f], [%f,%f,%f], %f); return true; })()`,
		pose.Pos[0], pose.Pos[1], pose.Pos[2],
		pose.Target[0], pose.Target[1], pose.Target[2],
		pose.VFovDeg)
	_, err := cdp.changeScene(timeout, func(limit time.Duration) error { return cdp.evalJSONTimeout(expr, nil, limit) })
	return err
}

func sceneGetCamera(cdp *cdpClient) (cameraPoseJS, error) {
	var pose cameraPoseJS
	err := cdp.evalJSONTimeout(`(window.realismBench || window.lmark).getCamera()`, &pose, 3*time.Second)
	return pose, err
}

// collectHookHits returns what every page of the session reported. Its error means that the connection to
// Chrome is gone, so later reports may be missing.
func collectHookHits(cdp *cdpClient) (hooks, losses []string, err error) {
	// Chrome itself answers this one, also when the page is blocked, and after the reports.
	_, err = cdp.callTimeout("Browser.getVersion", nil, 3*time.Second)
	cdp.eventMu.Lock()
	defer cdp.eventMu.Unlock()
	return slices.Clone(cdp.hookHits), slices.Clone(cdp.contextLosses), err
}

func mergeUnique(dst []string, add ...string) []string {
	seen := make(map[string]bool, len(dst))
	for _, s := range dst {
		seen[s] = true
	}
	for _, s := range add {
		if s != "" && !seen[s] {
			seen[s] = true
			dst = append(dst, s)
		}
	}
	return dst
}

func boolPtr(v bool) *bool { return &v }

// evalScene runs the complete Realism-Bench v1.0 scene evaluation gate:
// static zero-asset audit -> build -> serve -> runtime hooks + network allowlist ->
// rail/determinism/reload/seed/parity/counterfactual/motion/off-rail probes ->
// deterministic frame-by-frame BT.709 showcase + segment video -> separate uncapped FPS pass.
func evalScene(ctx context.Context, store *runstore.Store, bundle runstore.RunBundle, task tasks.Task, opts Options) (runstore.EvalReport, error) {
	pol := DefaultPolicy()
	if opts.Policy != nil {
		pol = *opts.Policy
	}
	if opts.FastEncode {
		pol.FFmpegPreset = "veryfast"
	}

	workDir := filepath.Join(bundle.Dir, "workspace")
	rep := runstore.EvalReport{
		RunID:           bundle.Meta.ID,
		Task:            bundle.Meta.Task,
		SuiteVersion:    task.SuiteVersion,
		ProtocolVersion: task.ProtocolVersion,
		EvaluatedAt:     time.Now().UTC(),
		EvalSeed:        evalSeedFor(bundle),
		ConsoleErrors:   []string{},
		PageErrors:      []string{},
	}

	logStep := func(msg string) {
		if opts.OnProgress != nil {
			opts.OnProgress(msg)
		}
	}

	cfg, cfgFile, cfgRaw, cfgErr := loadSceneConfigBounded(workDir)
	if cfgErr != nil {
		rep.FailureReason = fmt.Sprintf("invalid realism.json/lmark.json: %v", cfgErr)
		_ = store.SaveEval(bundle.Dir, rep)
		return rep, nil
	}

	if !isStarterHarness(bundle.Meta.Harness) {
		unmodified, starterErr := checkStarterSceneUnmodifiedInRun(bundle.Dir, workDir, task, cfg.Entry, cfgFile, cfgRaw)
		if starterErr != nil {
			rep.Passed = false
			rep.FailureReason = fmt.Sprintf("starter verification failed: %v", starterErr)
			if err := store.SaveEval(bundle.Dir, rep); err != nil {
				return rep, err
			}
			return rep, nil
		}
		if unmodified {
			rep.StarterUnmodified = true
			rep.Passed = false
			rep.FailureReason = starterUnmodifiedFailureReason
			if err := store.SaveEval(bundle.Dir, rep); err != nil {
				return rep, err
			}
			return rep, nil
		}
	}

	// 1. Install (only if node_modules missing)
	logStep("[1/4] Building workspace & running static Zero-Asset audit…")
	if strings.TrimSpace(cfg.Install) != "" {
		if _, err := os.Stat(filepath.Join(workDir, "node_modules")); err != nil {
			code, out := runShell(ctx, workDir, cfg.Install, 3*time.Minute, nil)
			rep.InstallExit = code
			if code != 0 {
				rep.FailureReason = fmt.Sprintf("install failed (exit %d): %s", code, tailLine(out))
				_ = store.SaveEval(bundle.Dir, rep)
				return rep, nil
			}
		}
	}

	// 2. Build
	if strings.TrimSpace(cfg.Build) != "" {
		t0 := time.Now()
		code, out := runShell(ctx, workDir, cfg.Build, 3*time.Minute, nil)
		rep.BuildExit = code
		rep.BuildSeconds = round2(time.Since(t0).Seconds())
		if code != 0 {
			rep.FailureReason = fmt.Sprintf("build failed (exit %d): %s", code, tailLine(out))
			_ = store.SaveEval(bundle.Dir, rep)
			return rep, nil
		}
	}

	// 3. Static Zero-Asset & Provenance Audit (runs after build so dist/ is scanned too)
	audit := AuditScene(workDir, pol)
	rep.ZeroAssetOK = boolPtr(audit.ZeroAssetOK)
	rep.ZeroAssetViolations = audit.ZeroAssetViolations
	rep.DepViolations = audit.DepViolations
	rep.ImportViolations = audit.ImportViolations
	rep.LiteralOpaqueBytes = audit.LiteralOpaqueBytes
	rep.LiteralArrayElements = audit.LiteralArrayElements
	rep.FirstPartySourceBytes = audit.FirstPartySourceBytes
	rep.ThreeVersion = audit.ThreeVersion
	rep.BuildSHA256 = audit.BuildSHA256

	// 4. Optional unit tests
	if strings.TrimSpace(cfg.Test) != "" {
		code, out := runShell(ctx, workDir, cfg.Test, 2*time.Minute, nil)
		rep.TestExit = code
		rep.TestsPassed, rep.TestsFailed = parseTestCounts(out)
	}

	// 5. Load canonical rail
	railBytes := task.RailBytes
	if len(railBytes) == 0 {
		var rReadErr error
		railBytes, rReadErr = tasks.ReadBoundedRegularFileInDir(workDir, "rail.json", maxStarterFileBytes)
		if rReadErr != nil {
			rep.FailureReason = fmt.Sprintf("read rail.json: %v", rReadErr)
			_ = store.SaveEval(bundle.Dir, rep)
			return rep, nil
		}
	}
	rail, rerr := ParseRail(railBytes)
	if rerr != nil {
		rep.FailureReason = fmt.Sprintf("parse rail.json: %v", rerr)
		_ = store.SaveEval(bundle.Dir, rep)
		return rep, nil
	}

	// 6. Start local static server on an ephemeral port
	srvCmd, baseURL, httpStatus, srvErr := startSubmissionServer(ctx, workDir, cfg)
	rep.HTTPStatus = httpStatus
	if srvErr != nil {
		rep.FailureReason = srvErr.Error()
		_ = store.SaveEval(bundle.Dir, rep)
		return rep, nil
	}
	stopServer := sync.OnceFunc(func() { stopProcessGroup(srvCmd) })
	defer stopServer()

	// 7. Launch Chrome for conformance probes + deterministic frame-by-frame capture
	capW, capH := task.Scene.Capture.Width, task.Scene.Capture.Height
	if opts.CaptureWidth > 0 {
		capW = opts.CaptureWidth
	}
	if opts.CaptureHeight > 0 {
		capH = opts.CaptureHeight
	}
	capFPS := task.Scene.Capture.FPS
	if capFPS <= 0 {
		capFPS = rail.FPS
	}

	// Pictures and films wait next to the run until there is a verdict, see results.
	res, err := newResults(bundle.Dir)
	if err != nil {
		return runstore.EvalReport{}, notEvaluated(bundle, err)
	}
	defer res.discard()
	shotDir, offRailDir, segDir := filepath.Join(res.dir, "screenshots"), filepath.Join(res.dir, "offrail"), filepath.Join(res.dir, "segments")

	sess, err := launchSceneChrome(ctx, capW, capH, false)
	if err != nil {
		return runstore.EvalReport{}, notEvaluated(bundle, err)
	}
	defer sess.Close()

	logStep("[2/4] Running Chrome conformance, tile determinism, counterfactual & 4-angle off-rail probes…")
	probeRes, probeErr := runSceneProbes(ctx, sess.cdp, baseURL, rep.EvalSeed, task, rail, pol, shotDir, offRailDir, &rep)
	if err := ctx.Err(); err != nil {
		return runstore.EvalReport{}, notEvaluated(bundle, err)
	}
	if errors.Is(probeErr, errChromeStart) {
		return runstore.EvalReport{}, notEvaluated(bundle, probeErr)
	}

	// 8. Seek-stepped master showcase.mp4 + Arena segment videos (frame-by-frame, independent of live FPS!)
	var filmErr error
	if !opts.SkipVideo && probeErr == nil {
		logStep("[3/4] Recording deterministic frame-by-frame BT.709 showcase.mp4 & Arena segments…")
		if _, ferr := exec.LookPath("ffmpeg"); ferr == nil {
			durS := task.Scene.DurationS
			if opts.VideoSeconds > 0 && float64(opts.VideoSeconds) < durS {
				durS = float64(opts.VideoSeconds)
			}
			videoPath := filepath.Join(res.dir, "showcase.mp4")
			spikes, p95SeekMs, ok, vErr := captureSeekSteppedVideo(ctx, sess.cdp, baseURL, rep.EvalSeed, capFPS, durS, pol, videoPath, logStep)
			rep.SeekStepMsP95 = round2(p95SeekMs)
			rep.TemporalSpikes = spikes
			if ok {
				rep.VideoFile = "showcase.mp4"
				rep.SegmentVideos = cutArenaSegments(ctx, videoPath, segDir, task.Scene.ArenaSegmentsS, durS, pol)
			} else {
				filmErr = vErr
			}
		}
	}

	// Collect all CDP & runtime hook telemetry from session 1
	telemetryErr := collectSessionTelemetry(sess.cdp, &rep)
	sess.Close()

	// 9. Separate uninterrupted wall-clock FPS pass (Axis 2 — a low or failed measurement never blocks
	// Axis 1/3)
	var (
		fpsErr    error
		fpsFault  bool // an attempt failed for another reason than a timeout
		fpsLoaded bool // an attempt got as far as the submission, so the result is the submission's
	)
	if !opts.SkipFPS && probeErr == nil {
		logStep("[4/4] Measuring uncapped real-time hardware FPS…")
		fpsDur := task.Scene.DurationS
		if opts.VideoSeconds > 0 && float64(opts.VideoSeconds) < fpsDur {
			fpsDur = float64(opts.VideoSeconds)
		}
		_, fpsErr = runRealtimeFPSPass(ctx, 2, 400*time.Millisecond, func(int) (float64, error) {
			fpsSess, ferr := launchSceneChrome(ctx, capW, capH, true)
			if ferr != nil {
				return 0, ferr
			}
			defer fpsSess.Close()
			defer func() { fpsLoaded = fpsLoaded || fpsSess.cdp.navigated.Load() }()
			merr := measureSceneRealtimeFPS(ctx, fpsSess.cdp, baseURL, rep.EvalSeed, task, fpsDur, pol, &rep)
			// Runtime hook hits and disallowed requests count from every attempt, failed or not.
			terr := collectSessionTelemetry(fpsSess.cdp, &rep)
			fpsFault = fpsFault || terr != nil || (merr != nil && !isTimeout(merr))
			return rep.AvgFPS, merr
		}, logStep)
	}

	// If any runtime hook or disallowed request triggered, ZeroAssetOK becomes false
	if len(rep.RuntimeHookHits) > 0 || len(rep.DisallowedRequests) > 0 {
		rep.ZeroAssetOK = boolPtr(false)
	}

	// Compute overall Axis-1 Gate pass verdict
	setGateVerdict(&rep, task, probeRes, probeErr)
	if rep.Passed && filmErr != nil {
		rep.FailureReason = fmt.Sprintf("video capture failed: %v", filmErr)
	}

	if err := ctx.Err(); err != nil {
		return runstore.EvalReport{}, notEvaluated(bundle, err)
	}
	// Without this, a run that passed would get 0 points for performance because Chrome did not start. A
	// run that failed the gate keeps its verdict: no frame rate can change it.
	if rep.Passed && !fpsLoaded && errors.Is(fpsErr, errChromeStart) {
		return runstore.EvalReport{}, notEvaluated(bundle, fpsErr)
	}

	// The machine can only be the reason if a timeout alone decides the result. A broken rule, a check that
	// failed and a JavaScript exception come from the scene.
	var decides error
	switch {
	case probeErr != nil && rep.FailureReason == probeErr.Error(): // nothing had failed before it
		decides = probeErr
	case rep.Passed && filmErr != nil:
		decides = filmErr
	case rep.Passed && !fpsFault:
		decides = fpsErr
	}
	if isTimeout(decides) && telemetryErr == nil {
		// The page and the server of the submission end first, so that nothing of it can make the machine
		// look slow.
		stopServer()
		if err := checkMachine(ctx, capW, capH, logStep); err != nil {
			return runstore.EvalReport{}, notEvaluated(bundle, err)
		}
	}

	if err := res.save(store, rep); err != nil {
		return rep, err
	}
	return rep, nil
}

type probeSummary struct {
	NonBlankOK bool
	RailErr    string
	// OffRailErr is the first Probe D failure; it never holds a path separator so the public
	// leaderboard shows it as is.
	OffRailErr string
	// CounterfactualErr is the first Probe E failure. It may hold the text of a page error.
	CounterfactualErr string
	// Why Probe F, G or H could not be measured. They may hold the text of a page error.
	ReloadErr, SeedErr, ParityErr string
}

// offRailFrameChanged reports whether b differs visibly from a: its max tile MAE reaches
// minTileMAE. A zero or negative minTileMAE falls back to DefaultPolicy().OffRailMinTileMAE so a
// partial Policy never disables the gate. A nil image counts as unchanged.
func offRailFrameChanged(a, b image.Image, tileSize int, minTileMAE float64) (bool, float64) {
	if a == nil || b == nil {
		return false, 0
	}
	if minTileMAE <= 0 {
		minTileMAE = DefaultPolicy().OffRailMinTileMAE
	}
	diff := CompareTiles(a, b, tileSize)
	return diff.MaxTileMAE >= minTileMAE, diff.MaxTileMAE
}

// validateOffRailCheckpoint checks one checkpoint's free-cam captures: there is at least one
// pose, every pose has a decoded, non-blank frame that differs from the on-rail frame, and the
// left and right views differ from each other. A zero or negative minLumaStdDev falls back to
// DefaultPolicy().MinLumaStdDev. It returns false and a separator-free reason on the first
// failure.
func validateOffRailCheckpoint(railImg image.Image, poseImgs map[string]image.Image, poses []OffRailPose, tileSize int, minTileMAE, minLumaStdDev float64) (bool, string) {
	if railImg == nil {
		return false, "on-rail checkpoint frame missing for off-rail comparison"
	}
	if len(poses) == 0 {
		return false, "off-rail probe has no camera poses"
	}
	if minLumaStdDev <= 0 {
		minLumaStdDev = DefaultPolicy().MinLumaStdDev
	}
	for _, p := range poses {
		img := poseImgs[p.Name]
		if img == nil {
			return false, fmt.Sprintf("off-rail camera pose %q produced no decoded frame", p.Name)
		}
		if luma := LumaStdDev(img); luma < minLumaStdDev {
			return false, fmt.Sprintf("off-rail camera pose %q rendered blank or low-contrast frame (luma stddev %.2f)", p.Name, luma)
		}
		if changed, mae := offRailFrameChanged(railImg, img, tileSize, minTileMAE); !changed {
			return false, fmt.Sprintf("off-rail camera pose %q did not change rendered frame from on-rail view (max tile MAE %.2f)", p.Name, mae)
		}
	}
	var hasLeft, hasRight bool
	for _, p := range poses {
		switch p.Name {
		case "left":
			hasLeft = true
		case "right":
			hasRight = true
		}
	}
	if hasLeft && hasRight {
		if changed, mae := offRailFrameChanged(poseImgs["left"], poseImgs["right"], tileSize, minTileMAE); !changed {
			return false, fmt.Sprintf("off-rail left and right views did not differ (max tile MAE %.2f)", mae)
		}
	}
	return true, ""
}

// formatOffRailPosMismatch reports how far getCamera landed from an off-rail pose. The distance
// keeps three decimals below 1000 m and three significant digits otherwise (huge, Inf, NaN), so
// the pose name and checkpoint time survive the public summary length cap.
func formatOffRailPosMismatch(poseName string, dist, t float64) string {
	d := fmt.Sprintf("%.3g", dist)
	if dist < 1000 && !math.IsNaN(dist) && !math.IsInf(dist, 0) {
		d = fmt.Sprintf("%.3f", dist)
	}
	return fmt.Sprintf("getCamera position off by %sm after off-rail pose %q at t=%.2f", d, poseName, t)
}

// passUnlessFailed ends a check that sets its result to false as soon as something fails.
func passUnlessFailed(result **bool) {
	if *result == nil {
		*result = boolPtr(true)
	}
}

// runSceneProbes runs the checks. A step that decides a check and gets no answer in time ends them all with
// that timeout as the error: the check cannot pass any more, and a slow machine may be the reason.
func runSceneProbes(
	ctx context.Context,
	cdp *cdpClient,
	baseURL string,
	evalSeed uint32,
	task tasks.Task,
	rail Rail,
	pol Policy,
	shotDir, offRailDir string,
	rep *runstore.EvalReport,
) (_ probeSummary, err error) {
	summary := probeSummary{NonBlankOK: true}
	ends := func(err error) bool { return isTimeout(err) || cdp.outOfRedraws }
	cdp.allowRedraws(checkRedraws)
	defer func() {
		if cdp.outOfRedraws { // the checks after it did not run
			err = fmt.Errorf("the scene %w", errLostFrames)
		}
	}()
	seedURL := joinQuery(baseURL, fmt.Sprintf("?bench=1&seed=%d", evalSeed))

	cdp.eventMu.Lock()
	cdp.transferBytes = 0
	cdp.countingXfer = true
	cdp.eventMu.Unlock()

	info, gpu, err := navigateAndWaitContract(cdp, seedURL, 15*time.Second)
	cdp.eventMu.Lock()
	cdp.countingXfer = false
	rep.TransferKiB = round1(float64(cdp.transferBytes) / 1024.0)
	cdp.eventMu.Unlock()
	if err != nil {
		return summary, err
	}
	rep.Renderer = info.Renderer
	rep.GPUAdapter = gpu
	rep.SoftwareGL = isSoftwareRenderer(gpu)

	checkpoints := task.Scene.CheckpointsS
	if len(checkpoints) == 0 {
		checkpoints = []float64{
			math.Min(1.0, rail.DurationS*0.2),
			rail.DurationS * 0.5,
			math.Max(0, rail.DurationS-1.0),
		}
	}

	// Probe A: Forward checkpoints + rail conformance + anti-blank
	imgsA := make([]image.Image, len(checkpoints))
	var minNonBlank float64 = 1.0
	for i, t := range checkpoints {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		if _, err := sceneSeek(cdp, t, nil, pol.SeekRandomTimeout); err != nil {
			return summary, fmt.Errorf("seek(%.2f) failed: %w", t, err)
		}
		pose, perr := sceneGetCamera(cdp)
		if isTimeout(perr) {
			return summary, fmt.Errorf("getCamera() at t=%.2f: %w", t, perr)
		} else if perr != nil {
			rep.RailOK = boolPtr(false)
			summary.RailErr = fmt.Sprintf("getCamera() failed at t=%.2f: %v", t, perr)
		} else {
			exp := SampleRail(rail, t)
			if ok, reason := CompareCameraPose(pose.Pos, pose.Target, pose.VFovDeg, exp, pol); !ok {
				rep.RailOK = boolPtr(false)
				if summary.RailErr == "" {
					summary.RailErr = fmt.Sprintf("t=%.2f: %s", t, reason)
				}
			}
		}
		pngBytes, cerr := capturePNG(cdp)
		if cerr != nil {
			return summary, fmt.Errorf("capture checkpoint %.2f: %w", t, cerr)
		}
		img, derr := decodePNGImage(pngBytes)
		if derr != nil {
			return summary, fmt.Errorf("decode checkpoint %.2f: %w", t, derr)
		}
		imgsA[i] = img
		if LumaStdDev(img) < pol.MinLumaStdDev {
			summary.NonBlankOK = false
			rep.FailureReason = fmt.Sprintf("blank or low-contrast frame (luma stddev < %.1f)", pol.MinLumaStdDev)
		}
		if nb := nonBlankPixelRatio(pngBytes); nb < minNonBlank {
			minNonBlank = nb
		}
		if shotDir != "" {
			name := fmt.Sprintf("cp_%d.png", i)
			_ = os.WriteFile(filepath.Join(shotDir, name), pngBytes, 0o644)
			rel := "screenshots/" + name
			rep.CheckpointShots = append(rep.CheckpointShots, rel)
			rep.Screenshots = append(rep.Screenshots, rel)
		}
	}
	passUnlessFailed(&rep.RailOK)
	rep.NonBlankRatio = round3(minNonBlank)

	// Probe B: Motion check (adjacent checkpoints + 1-frame step at mid checkpoint)
	midIdx := len(checkpoints) / 2
	tMid := checkpoints[midIdx]
	for i := 0; i+1 < len(imgsA); i++ {
		st := CompareTiles(imgsA[i], imgsA[i+1], pol.TileSizePx)
		if st.MaxTileMAE < pol.MinMotionMaxTileMAE {
			rep.MotionOK = boolPtr(false)
		}
	}
	fps := float64(task.Scene.Capture.FPS)
	if fps <= 0 {
		fps = 24
	}
	tStep := math.Min(rail.DurationS, tMid+1.0/fps)
	if tStep > tMid {
		if _, err := sceneSeek(cdp, tStep, nil, pol.SeekRandomTimeout); err == nil {
			if pngNext, err := capturePNG(cdp); err == nil {
				if imgNext, err := decodePNGImage(pngNext); err == nil {
					if CompareTiles(imgsA[midIdx], imgNext, pol.TileSizePx).MaxTileMAE < pol.MinMotionMaxTileMAE {
						rep.MotionOK = boolPtr(false)
					}
				}
			}
		}
	}
	if cdp.outOfRedraws {
		return summary, nil
	}
	passUnlessFailed(&rep.MotionOK)

	// Probe C: Order-independence determinism (reverse seek order)
	var worstTileErr float64
	for i := len(checkpoints) - 1; i >= 0; i-- {
		imgB, err := pictureAt(cdp, checkpoints[i], pol)
		if ends(err) {
			return summary, fmt.Errorf("determinism could not be measured: %w", err)
		} else if err != nil {
			rep.DeterminismOK = boolPtr(false)
			break
		}
		diff := CompareTiles(imgsA[i], imgB, pol.TileSizePx)
		if diff.MaxTileMAE > worstTileErr {
			worstTileErr = diff.MaxTileMAE
		}
		if diff.MaxTileMAE > pol.DeterminismMaxTileMAE {
			rep.DeterminismOK = boolPtr(false)
		}
	}
	passUnlessFailed(&rep.DeterminismOK)

	// Probe D: Off-rail 4-angle captures (left, right, high, reverse) + 2D billboard check.
	// getCamera() alone is not trusted: every free-cam frame must also visibly differ from the
	// on-rail checkpoint, and left from right, so a scene that snaps the camera back to the rail
	// inside renderAt (while the contract still reports the requested pose) fails.
	failOffRail := func(reason string) {
		rep.OffRailOK = boolPtr(false)
		if summary.OffRailErr == "" {
			summary.OffRailErr = reason
		}
	}
	for i, t := range checkpoints {
		exp := SampleRail(rail, t)
		if _, err := sceneSeek(cdp, t, nil, pol.SeekRandomTimeout); ends(err) {
			return summary, fmt.Errorf("off-rail probe could not seek to t=%.2f: %w", t, err)
		} else if err != nil {
			failOffRail(fmt.Sprintf("off-rail probe could not seek to t=%.2f", t))
			continue
		}
		poses := ComputeOffRailPoses(exp.Pos, exp.Target, exp.VFovDeg)
		poseImgs := make(map[string]image.Image, len(poses))
		for _, p := range poses {
			if err := sceneSetCamera(cdp, p, pol.SeekRandomTimeout); ends(err) {
				return summary, fmt.Errorf("setCamera failed for off-rail pose %q at t=%.2f: %w", p.Name, t, err)
			} else if err != nil {
				failOffRail(fmt.Sprintf("setCamera failed for off-rail pose %q at t=%.2f", p.Name, t))
				continue
			}
			got, gerr := sceneGetCamera(cdp)
			if ends(gerr) {
				return summary, fmt.Errorf("getCamera failed after off-rail pose %q at t=%.2f: %w", p.Name, t, gerr)
			} else if gerr != nil {
				failOffRail(fmt.Sprintf("getCamera failed after off-rail pose %q at t=%.2f", p.Name, t))
			} else if d := vecDist(got.Pos, p.Pos); d > 0.05 {
				failOffRail(formatOffRailPosMismatch(p.Name, d, t))
			}
			pngOff, cerr := capturePNG(cdp)
			if ends(cerr) {
				return summary, fmt.Errorf("capture failed for off-rail pose %q at t=%.2f: %w", p.Name, t, cerr)
			} else if cerr != nil {
				failOffRail(fmt.Sprintf("capture failed for off-rail pose %q at t=%.2f", p.Name, t))
				continue
			}
			if imgOff, derr := decodePNGImage(pngOff); derr != nil {
				failOffRail(fmt.Sprintf("could not decode off-rail pose %q frame at t=%.2f", p.Name, t))
			} else {
				poseImgs[p.Name] = imgOff
			}
			if offRailDir != "" {
				fname := fmt.Sprintf("cp_%d_%s.png", i, p.Name)
				_ = os.WriteFile(filepath.Join(offRailDir, fname), pngOff, 0o644)
				rep.OffRailShots = append(rep.OffRailShots, "offrail/"+fname)
			}
		}
		if ok, reason := validateOffRailCheckpoint(imgsA[i], poseImgs, poses, pol.TileSizePx, pol.OffRailMinTileMAE, pol.MinLumaStdDev); !ok {
			failOffRail(fmt.Sprintf("%s at t=%.2f", reason, t))
		}
		leftImg, rightImg := poseImgs["left"], poseImgs["right"]
		if leftImg != nil && rightImg != nil && Check2DBillboardFlag(imgsA[i], leftImg, rightImg) {
			rep.ParallaxFlag = true
		}
	}
	passUnlessFailed(&rep.OffRailOK)

	// Probe E: Counterfactual causal intervention (if defined by the task)
	if cf := task.Scene.Counterfactual; cf != nil {
		err := probeCounterfactual(cdp, *cf, rail.DurationS, pol)
		if ends(err) {
			return summary, fmt.Errorf("counterfactual intervention %q failed: %w", cf.Control, err)
		} else if err != nil {
			summary.CounterfactualErr = firstLine(err)
		}
		rep.CounterfactualOK = boolPtr(err == nil)
	}

	// Probe F: Reload stability (same evalSeed after fresh page reload)
	reloadOK := false
	if img, err := pictureAfterLoad(cdp, seedURL, tMid, pol); ends(err) {
		return summary, fmt.Errorf("reload stability could not be measured: %w", err)
	} else if err != nil {
		summary.ReloadErr = firstLine(err)
	} else {
		diff := CompareTiles(imgsA[midIdx], img, pol.TileSizePx)
		worstTileErr = math.Max(worstTileErr, diff.MaxTileMAE)
		reloadOK = diff.MaxTileMAE <= pol.DeterminismMaxTileMAE
	}
	rep.ReloadOK = boolPtr(reloadOK)
	rep.MaxTileError = round3(worstTileErr)

	// Probe G: Hidden Seed Sensitivity (evalSeed vs alternate seed)
	seedOK := false
	altSeed := evalSeed ^ 0x9e3779b9
	if altSeed == 0 || altSeed == evalSeed {
		altSeed = evalSeed + 1337
	}
	altURL := joinQuery(baseURL, fmt.Sprintf("?bench=1&seed=%d", altSeed))
	if img, err := pictureAfterLoad(cdp, altURL, tMid, pol); ends(err) {
		return summary, fmt.Errorf("effect of the seed could not be measured: %w", err)
	} else if err != nil {
		summary.SeedErr = firstLine(err)
	} else {
		seedOK = CompareTiles(imgsA[midIdx], img, pol.TileSizePx).DiffFrac2 >= pol.SeedDiffMinTileFraction
	}
	rep.SeedSensitiveOK = boolPtr(seedOK)

	// Probe H: Live-vs-Seek Parity
	parityOK := false
	if live, err := playAndPause(cdp, seedURL, tMid, pol); ends(err) {
		return summary, fmt.Errorf("live playback against seek(t) could not be measured: %w", err)
	} else if err != nil {
		summary.ParityErr = firstLine(err)
	} else {
		if live.playErr != nil {
			rep.Warnings = append(rep.Warnings, "live playback: play() failed, so the check may have compared a scene that never played: "+firstLine(live.playErr))
		}
		if seek, err := pictureAt(cdp, live.timeS, pol); ends(err) {
			return summary, fmt.Errorf("live playback against seek(t) could not be measured: %w", err)
		} else if err != nil {
			summary.ParityErr = firstLine(err)
		} else {
			parityOK = CompareTiles(live.picture, seek, pol.TileSizePx).P99TileMAE <= pol.ParityP99TileMAE
			if !parityOK && live.lostFrame {
				summary.ParityErr = "Chrome lost a frame of the playback, so its last picture may be an old one"
			}
		}
	}
	rep.ParityOK = boolPtr(parityOK)
	return summary, nil
}

// firstLine is err without a JavaScript stack.
func firstLine(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	return line
}

func pictureAfterLoad(cdp *cdpClient, pageURL string, t float64, pol Policy) (image.Image, error) {
	if _, _, err := navigateAndWaitContract(cdp, pageURL, 15*time.Second); err != nil {
		return nil, fmt.Errorf("load the page: %w", err)
	}
	return pictureAt(cdp, t, pol)
}

func pictureAt(cdp *cdpClient, t float64, pol Policy) (image.Image, error) {
	if _, err := sceneSeek(cdp, t, nil, pol.SeekRandomTimeout); err != nil {
		return nil, fmt.Errorf("seek(%.2f): %w", t, err)
	}
	img, err := captureImage(cdp)
	if err != nil {
		return nil, fmt.Errorf("capture after seek(%.2f): %w", t, err)
	}
	return img, nil
}

func captureImage(cdp *cdpClient) (image.Image, error) {
	raw, err := capturePNG(cdp)
	if err != nil {
		return nil, err
	}
	return decodePNGImage(raw)
}

type livePlayback struct {
	picture   image.Image
	timeS     float64 // where it was paused
	playErr   error
	lostFrame bool
}

// playAndPause plays the scene for a moment, pauses it and takes a picture. It does so once: a scene that
// could get a second playback by losing a frame could wait for a good one. Drawing the paused moment again
// would need a seek, and then the picture would no longer be one of live playback.
func playAndPause(cdp *cdpClient, pageURL string, tMid float64, pol Policy) (live livePlayback, err error) {
	if _, _, err := navigateAndWaitContract(cdp, pageURL, 15*time.Second); err != nil {
		return live, fmt.Errorf("load the page: %w", err)
	}
	tStart := math.Max(0, tMid-1.2)
	if _, err := sceneSeek(cdp, tStart, nil, pol.SeekRandomTimeout); err != nil {
		return live, fmt.Errorf("seek(%.2f): %w", tStart, err)
	}
	cdp.redraw = nil
	lostBefore := cdp.lostFrames.Load()
	live.playErr = cdp.evalJSONTimeout(fmt.Sprintf(`(() => { const a = window.realismBench || window.lmark; a.setMode('rail'); a.play(%f); return true; })()`, tStart), nil, 3*time.Second)
	time.Sleep(1100 * time.Millisecond)
	if err := cdp.evalJSONTimeout(`(async () => {
		const a = window.realismBench || window.lmark;
		a.pause();
		await new Promise(r => requestAnimationFrame(() => r()));
		return a.info().timeS;
	})()`, &live.timeS, 3*time.Second); err != nil {
		return live, fmt.Errorf("pause(): %w", err)
	}
	if live.picture, err = captureImage(cdp); err != nil {
		return live, fmt.Errorf("capture live playback: %w", err)
	}
	_ = cdp.evalJSON("true", nil) // as in capturePNG; lostFrame only explains a failure
	live.lostFrame = cdp.lostFrames.Load() != lostBefore
	return live, nil
}

// probeCounterfactual checks that the control changes nothing before its flip time and something visible
// after it. It returns what failed first: the step with its error, or the measured value with its limit.
func probeCounterfactual(cdp *cdpClient, cf tasks.CounterfactualSpec, durationS float64, pol Policy) error {
	var failure error
	fail := func(format string, args ...any) {
		if failure == nil {
			failure = fmt.Errorf(format, args...)
		}
	}
	// frames captures t under both sets of controls, and compares them unless a step failed.
	frames := func(when string, t float64, a, b map[string]float64) (TileDiffStats, bool) {
		var imgs []image.Image
		failed := false
		for _, controls := range []map[string]float64{a, b} {
			with := ""
			if v, ok := controls[cf.Control]; ok {
				with = fmt.Sprintf(" with value %g", v)
			}
			if _, err := sceneSeek(cdp, t, controls, pol.SeekRandomTimeout); err != nil {
				failed = true
				fail("%s, seek(%.2f)%s: %w", when, t, with, err)
			}
			raw, err := capturePNG(cdp)
			if err != nil {
				failed = true
				fail("%s, capture at t=%.2f%s: %w", when, t, with, err)
			}
			if img, err := decodePNGImage(raw); err == nil {
				imgs = append(imgs, img)
			}
		}
		if failed || len(imgs) != 2 {
			return TileDiffStats{}, false
		}
		return CompareTiles(imgs[0], imgs[1], pol.TileSizePx), true
	}

	const dt = 0.25
	on := map[string]float64{cf.Control: cf.OnValue}
	off := map[string]float64{cf.Control: cf.OffValue}

	// Pre-flip invariance: default rail vs explicit pre-flip on-state must match
	tPre := math.Max(0, cf.FlipTimeS-dt)
	if diff, ok := frames("before the flip", tPre, nil, on); ok && diff.MaxTileMAE > pol.DeterminismMaxTileMAE {
		fail("before the flip, t=%.2f: max tile MAE %.3f, want at most %.3f", tPre, diff.MaxTileMAE, pol.DeterminismMaxTileMAE)
	}
	if isTimeout(failure) {
		return failure // it decides the check, so nothing else needs an answer
	}
	// Post-flip causal divergence: on vs off must visibly change rendered tiles
	tPost := math.Min(durationS, cf.FlipTimeS+dt)
	if diff, ok := frames("after the flip", tPost, on, off); ok && diff.MaxTileMAE < pol.CounterfactualMinTileMAE {
		fail("after the flip, t=%.2f: max tile MAE %.3f, want at least %.3f", tPost, diff.MaxTileMAE, pol.CounterfactualMinTileMAE)
	}
	return failure
}

func captureSeekSteppedVideo(
	ctx context.Context,
	cdp *cdpClient,
	baseURL string,
	evalSeed uint32,
	fps int,
	durS float64,
	pol Policy,
	videoPath string,
	onProgress func(string),
) ([]runstore.TemporalSpike, float64, bool, error) {
	seedURL := joinQuery(baseURL, fmt.Sprintf("?bench=1&seed=%d", evalSeed))
	if _, _, err := navigateAndWaitContract(cdp, seedURL, 15*time.Second); err != nil {
		return nil, 0, false, err
	}

	ff := exec.CommandContext(ctx, "ffmpeg",
		"-y", "-loglevel", "error",
		"-f", "image2pipe", "-vcodec", "png", "-framerate", fmt.Sprintf("%d", fps), "-i", "-",
		"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
		"-c:v", "libx264", "-preset", pol.FFmpegPreset, "-crf", fmt.Sprintf("%d", pol.FFmpegCRF),
		"-pix_fmt", "yuv420p",
		"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
		"-movflags", "+faststart", "-an",
		videoPath,
	)
	stdin, err := ff.StdinPipe()
	if err != nil {
		return nil, 0, false, err
	}
	var ffErr bytes.Buffer
	ff.Stderr = &ffErr
	if err := ff.Start(); err != nil {
		return nil, 0, false, err
	}

	cdp.allowRedraws(filmRedraws)
	totalFrames := int(math.Round(durS * float64(fps)))
	if totalFrames < 12 {
		totalFrames = 12
	}

	var seekMs []float64
	var spikes []runstore.TemporalSpike
	var prevImg image.Image
	written := 0
	capStart := time.Now()
	lastLog := capStart
	for i := 0; i < totalFrames; i++ {
		if ctx.Err() != nil {
			break
		}
		t := float64(i) / float64(fps)
		timeout := pol.SeekStepTimeout
		if i == 0 {
			timeout = pol.SeekRandomTimeout
		}
		_, serr := sceneSeek(cdp, t, nil, timeout)
		if serr != nil {
			_ = stdin.Close()
			_ = ff.Wait()
			return spikes, percentile(seekMs, 0.95), false, fmt.Errorf("seek step frame %d (t=%.3fs): %w", i, t, serr)
		}
		pngBytes, cerr := capturePNG(cdp)
		if cerr != nil {
			_ = stdin.Close()
			_ = ff.Wait()
			return spikes, percentile(seekMs, 0.95), false, fmt.Errorf("capture frame %d: %w", i, cerr)
		}
		seekMs = append(seekMs, float64(cdp.stepTook.Microseconds())/1000.0) // with redraws of lost frames
		if _, werr := stdin.Write(pngBytes); werr != nil {
			break
		}
		written++

		if onProgress != nil && (written == totalFrames || time.Since(lastLog) >= 6*time.Second) {
			elapsed := time.Since(capStart).Seconds()
			pct := (float64(written) / float64(totalFrames)) * 100.0
			msPerFrame := (elapsed * 1000.0) / float64(written)
			remS := (float64(totalFrames-written) * msPerFrame) / 1000.0
			if written < totalFrames {
				onProgress(fmt.Sprintf("Capturing showcase.mp4: %d/%d frames (%.0f%% · %.0fms/frame · ~%.0fs left)", written, totalFrames, pct, msPerFrame, remS))
			} else {
				onProgress(fmt.Sprintf("Captured %d/%d frames in %.1fs (encoding BT.709 H.264…)", written, totalFrames, elapsed))
			}
			lastLog = time.Now()
		}

		// Temporal spike detection (compare every frame for <= 400 frames, else every 2nd frame)
		if totalFrames <= 400 || i%2 == 0 {
			if curImg, derr := decodePNGImage(pngBytes); derr == nil {
				if prevImg != nil {
					diff := CompareTiles(prevImg, curImg, pol.TileSizePx)
					if diff.MaxTileMAE > pol.TemporalSpikeTileMAE && len(spikes) < 32 {
						spikes = append(spikes, runstore.TemporalSpike{
							Frame:   i,
							TimeS:   round3(t),
							TileMAE: round2(diff.MaxTileMAE),
						})
					}
				}
				prevImg = curImg
			}
		}
	}
	_ = stdin.Close()
	waitErr := ff.Wait()
	p95Seek := percentile(seekMs, 0.95)
	if waitErr != nil {
		return spikes, p95Seek, false, fmt.Errorf("ffmpeg: %v (%s)", waitErr, strings.TrimSpace(ffErr.String()))
	}
	st, serr := os.Stat(videoPath)
	ok := serr == nil && st.Size() > 1024 && written == totalFrames
	return spikes, p95Seek, ok, nil
}

func cutArenaSegments(ctx context.Context, masterPath, segDir string, segments [][2]float64, durS float64, pol Policy) []string {
	if len(segments) == 0 {
		segments = [][2]float64{{0, durS}}
	}
	var out []string
	for i, seg := range segments {
		start, end := seg[0], seg[1]
		if start >= durS {
			break
		}
		if end > durS {
			end = durS
		}
		segDur := end - start
		if segDur <= 0.25 {
			continue
		}
		name := fmt.Sprintf("seg_%d.mp4", i)
		dst := filepath.Join(segDir, name)
		if len(segments) == 1 && start <= 0.01 && math.Abs(end-durS) <= 0.1 {
			if raw, err := os.ReadFile(masterPath); err == nil {
				if os.WriteFile(dst, raw, 0o644) == nil {
					out = append(out, "segments/"+name)
				}
			}
			continue
		}
		ff := exec.CommandContext(ctx, "ffmpeg",
			"-y", "-loglevel", "error",
			"-ss", fmt.Sprintf("%.3f", start),
			"-i", masterPath,
			"-t", fmt.Sprintf("%.3f", segDur),
			"-c:v", "libx264", "-preset", pol.FFmpegPreset, "-crf", fmt.Sprintf("%d", pol.FFmpegCRF),
			"-pix_fmt", "yuv420p",
			"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-movflags", "+faststart", "-an",
			dst,
		)
		if ff.Run() == nil {
			if st, err := os.Stat(dst); err == nil && st.Size() > 1024 {
				out = append(out, "segments/"+name)
			}
		}
	}
	return out
}

func measureSceneRealtimeFPS(
	ctx context.Context,
	cdp *cdpClient,
	baseURL string,
	evalSeed uint32,
	task tasks.Task,
	durS float64,
	pol Policy,
	rep *runstore.EvalReport,
) error {
	seedURL := joinQuery(baseURL, fmt.Sprintf("?bench=1&seed=%d", evalSeed))
	// The renderer this attempt saw is only adopted by scoreRealtimeFPS once its samples pass
	// validation, so a failed attempt never changes the report or the scoring of a retry.
	_, measuredGPU, err := navigateAndWaitContract(cdp, seedURL, 15*time.Second)
	if err != nil {
		return fmt.Errorf("navigateAndWaitContract: %w", err)
	}

	// Warm-up shader compilation on checkpoints
	for _, t := range task.Scene.CheckpointsS {
		if t <= durS {
			_, _ = sceneSeek(cdp, t, nil, pol.SeekRandomTimeout)
		}
	}

	// Install uninterrupted rAF frame sampler & play(0). A scene whose info() omits a boolean
	// "playing" is treated as playing until its clock reaches the end, and the sampler stops
	// after the duration plus 8.5s so such a scene never records forever.
	if err := cdp.evalJSONTimeout(fmt.Sprintf(`(() => {
		const a = window.realismBench || window.lmark;
		const durS = %g;
		const stopAt = performance.now() + (durS * 1000) + 8500;
		window.__rbFps = [];
		a.setMode('rail');
		a.play(0);
		let prev = performance.now();
		function tick(now) {
			const info = a.info() || {};
			const isPlaying = (typeof info.playing === "boolean") ? info.playing : (Number(info.timeS) < durS - 0.02);
			window.__rbFps.push([now - prev, Number(info.timeS), now]);
			prev = now;
			if (isPlaying && now < stopAt) {
				requestAnimationFrame(tick);
			}
		}
		requestAnimationFrame(tick);
		return true;
	})()`, durS), nil, 5*time.Second); err != nil {
		return fmt.Errorf("install rAF sampler / play(): %w", err)
	}

	// Sleep uninterrupted for the full target duration (zero CDP interference on the main thread!)
	sleepDur := time.Duration(durS*1000+250) * time.Millisecond
	select {
	case <-ctx.Done():
	case <-time.After(sleepDur):
	}
	// If the scene ran slower than real time, wait up to 8s more (checked every 1s) for completion
	extraDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(extraDeadline) {
		if ctx.Err() != nil {
			break
		}
		var state struct {
			Playing bool    `json:"playing"`
			TimeS   float64 `json:"timeS"`
		}
		if err := cdp.evalJSONTimeout(fmt.Sprintf(`(() => { const i = (window.realismBench || window.lmark).info() || {}; const t = Number(i.timeS); return { playing: (typeof i.playing === "boolean") ? i.playing : (t < %g - 0.02), timeS: Number.isFinite(t) ? t : 0 }; })()`, durS), &state, 3*time.Second); err == nil {
			if !state.Playing || state.TimeS >= durS-0.02 {
				break
			}
		}
		time.Sleep(1 * time.Second)
	}
	_ = cdp.evalJSONTimeout(`(window.realismBench || window.lmark).pause()`, nil, 3*time.Second)
	// A cancelled run stopped sampling early: never score the partial capture.
	if err := ctx.Err(); err != nil {
		return err
	}

	var samples [][3]float64 // [dtMs, simT, wallMs]
	if err := cdp.evalJSONTimeout(`(window.__rbFps || []).map(s => s.map(v => Number.isFinite(v) ? v : 0))`, &samples, 10*time.Second); err != nil {
		return fmt.Errorf("read rAF samples: %w", err)
	}
	return scoreRealtimeFPS(ctx, samples, measuredGPU, task, durS, pol, rep)
}

// scoreRealtimeFPS scores one FPS attempt's samples into rep. When rep has no GPU adapter yet,
// the renderer the attempt measured (measuredGPU) decides whether the scene ran on software GL,
// but GPUAdapter and SoftwareGL are written only after computeRealtimeFPS accepts the samples:
// a failed attempt (cancelled, too few frames, no positive interval) leaves rep untouched.
func scoreRealtimeFPS(ctx context.Context, samples [][3]float64, measuredGPU string, task tasks.Task, durS float64, pol Policy, rep *runstore.EvalReport) error {
	swGL := rep.SoftwareGL
	adopt := rep.GPUAdapter == "" && measuredGPU != ""
	if adopt {
		swGL = isSoftwareRenderer(measuredGPU)
	}
	if err := computeRealtimeFPS(ctx, samples, task, durS, pol, swGL, rep); err != nil {
		return err
	}
	if adopt {
		rep.GPUAdapter = measuredGPU
		rep.SoftwareGL = swGL
	}
	return nil
}

// computeRealtimeFPS scores rAF samples ([dtMs, simT, wallMs] each) into rep's AvgFPS,
// P95FrameMs, FPSWindows and Realtime; softwareGL marks a software renderer, which is never
// real time. It returns an error, leaving rep untouched, when ctx is
// done, when fewer than 4 samples were captured, or when no positive frame interval remains
// after the startup frames, so the caller retries and reports the failure instead of storing a
// zero FPS as a successful measurement.
func computeRealtimeFPS(ctx context.Context, samples [][3]float64, task tasks.Task, durS float64, pol Policy, softwareGL bool, rep *runstore.EvalReport) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(samples) < 4 {
		return fmt.Errorf("%w (got %d)", errTooFewFrames, len(samples))
	}
	baseWallMs := samples[0][2]
	samples = samples[2:] // skip initial startup frames

	const maxStallTimestamps = 20
	var allDt []float64
	stallCount := 0
	var stallTimestamps []float64
	for _, s := range samples {
		if s[0] > 0 {
			allDt = append(allDt, s[0])
			if s[0] > pol.StallThresholdMs {
				stallCount++
				if len(stallTimestamps) < maxStallTimestamps {
					tsMs := s[2] - baseWallMs
					if tsMs <= 0 && s[1] > 0 {
						tsMs = s[1] * 1000.0
					}
					stallTimestamps = append(stallTimestamps, round2(tsMs))
				}
			}
		}
	}
	if len(allDt) == 0 || meanFloat(allDt) <= 0 {
		return fmt.Errorf("no positive frame intervals collected (samples=%d)", len(samples))
	}

	var windows [][2]float64
	if task.Scene != nil {
		windows = task.Scene.FPSWindowsS
	}
	hasMatchingWindow := false
	for _, w := range windows {
		if w[0] < durS {
			hasMatchingWindow = true
			break
		}
	}
	if !hasMatchingWindow {
		windows = [][2]float64{{math.Min(0.25, durS*0.15), math.Max(0.5, durS*0.85)}}
	}
	allRealtime := !softwareGL
	var fpsWindows []runstore.FPSWindow
	windowsCovered := 0
	for _, w := range windows {
		if w[0] >= durS {
			continue
		}
		end := math.Min(w[1], durS)
		var dts []float64
		stalls := 0
		firstIdx, lastIdx := -1, -1
		for idx, s := range samples {
			if s[1] >= w[0] && s[1] <= end {
				if firstIdx < 0 {
					firstIdx = idx
				}
				lastIdx = idx
				if s[0] > 0 {
					dts = append(dts, s[0])
					if s[0] > pol.StallThresholdMs {
						stalls++
					}
				}
			}
		}
		if len(dts) == 0 {
			allRealtime = false
			continue
		}
		windowsCovered++
		meanMs := meanFloat(dts)
		avgFPS := 0.0
		if meanMs > 0 {
			avgFPS = 1000.0 / meanMs
		}
		p95 := percentile(dts, 0.95)
		p99 := percentile(dts, 0.99)
		simPerWall := 1.0
		if firstIdx >= 0 && lastIdx > firstIdx {
			wallSpan := (samples[lastIdx][2] - samples[firstIdx][2]) / 1000.0
			simSpan := samples[lastIdx][1] - samples[firstIdx][1]
			if wallSpan > 0.05 {
				simPerWall = simSpan / wallSpan
			}
		}
		fpsWindows = append(fpsWindows, runstore.FPSWindow{
			StartS:     w[0],
			EndS:       end,
			AvgFPS:     round1(avgFPS),
			P95FrameMs: round2(p95),
			P99FrameMs: round2(p99),
			Delivered:  len(dts),
			Stalls:     stalls,
			SimPerWall: round2(simPerWall),
		})
		if avgFPS < pol.RealtimeMinAvgFPS || p95 > pol.RealtimeMaxP95Ms || stalls > pol.MaxWindowStalls {
			allRealtime = false
		}
	}
	rep.AvgFPS = round1(1000.0 / meanFloat(allDt))
	rep.P95FrameMs = round2(percentile(allDt, 0.95))
	rep.P99FrameMs = round2(percentile(allDt, 0.99))
	rep.StallCount = stallCount
	rep.StallTimestampsMs = stallTimestamps
	rep.WindowsCovered = windowsCovered
	rep.FPSWindows = append(rep.FPSWindows, fpsWindows...)
	rep.Realtime = boolPtr(allRealtime)
	return nil
}

// runRealtimeFPSPass runs the uncapped real-time FPS measurement up to attempts times, waiting
// cooldown between attempts and stopping early when ctx is done. Every failed attempt and every
// retry is reported through logStep; it returns the first successful attempt's FPS or the last
// error. attemptFn receives the 1-based attempt number.
func runRealtimeFPSPass(ctx context.Context, attempts int, cooldown time.Duration, attemptFn func(int) (float64, error), logStep func(string)) (float64, error) {
	if attempts < 1 {
		attempts = 1
	}
	if logStep == nil {
		logStep = func(string) {}
	}
	var lastErr error
	for i := 1; i <= attempts; i++ {
		if err := ctx.Err(); err != nil {
			logStep(fmt.Sprintf("WARN: real-time FPS pass stopped before attempt %d/%d: %v", i, attempts, err))
			if lastErr != nil {
				return 0, fmt.Errorf("%w (last attempt error: %v)", err, lastErr)
			}
			return 0, err
		}
		fps, err := attemptFn(i)
		if err == nil {
			if i > 1 {
				logStep(fmt.Sprintf("real-time FPS pass succeeded on attempt %d/%d (%.1f fps)", i, attempts, fps))
			}
			return fps, nil
		}
		lastErr = err
		if i == attempts {
			logStep(fmt.Sprintf("WARN: real-time FPS attempt %d/%d failed: %v; giving up, FPS left unmeasured", i, attempts, err))
			break
		}
		logStep(fmt.Sprintf("WARN: real-time FPS attempt %d/%d failed: %v; retrying in %s", i, attempts, err, cooldown))
		timer := time.NewTimer(cooldown)
		select {
		case <-ctx.Done():
			timer.Stop()
			logStep(fmt.Sprintf("WARN: real-time FPS retry cancelled: %v", ctx.Err()))
			return 0, fmt.Errorf("%w (last attempt error: %v)", ctx.Err(), lastErr)
		case <-timer.C:
		}
	}
	return 0, lastErr
}

func collectSessionTelemetry(cdp *cdpClient, rep *runstore.EvalReport) error {
	rep.LostFrames += cdp.redraws
	hooks, losses, err := collectHookHits(cdp)
	rep.RuntimeHookHits = mergeUnique(rep.RuntimeHookHits, hooks...)
	cdp.eventMu.Lock()
	rep.ConsoleErrors = mergeUnique(rep.ConsoleErrors, cdp.consoleErrors...)
	rep.PageErrors = mergeUnique(rep.PageErrors, cdp.pageErrors...)
	rep.DisallowedRequests = mergeUnique(rep.DisallowedRequests, cdp.disallowedReqs...)
	cdp.eventMu.Unlock()
	for _, l := range losses {
		rep.PageErrors = mergeUnique(rep.PageErrors, l)
	}
	return err
}

// setGateVerdict sets Passed and the reason. Probes that ended with an error never pass, whatever the checks
// before it found. The error is the reason only if none of them failed.
func setGateVerdict(rep *runstore.EvalReport, task tasks.Task, p probeSummary, probeErr error) {
	if probeErr != nil {
		rep.Passed = false
		rep.FailureReason = cmp.Or(rep.FailureReason, sceneFault(rep, task, p), probeErr.Error())
		return
	}
	rep.Passed = computeScenePass(rep, task, p)
	if !rep.Passed && rep.FailureReason == "" {
		rep.FailureReason = firstSceneFailureReason(rep, task, p)
	}
}

func computeScenePass(rep *runstore.EvalReport, task tasks.Task, p probeSummary) bool {
	if rep.StarterUnmodified {
		return false
	}
	if rep.BuildExit != 0 || rep.TestExit != 0 || rep.HTTPStatus != 200 {
		return false
	}
	if len(rep.PageErrors) > 0 || len(rep.ConsoleErrors) > 0 {
		return false
	}
	if !p.NonBlankOK || rep.NonBlankRatio < 0.01 {
		return false
	}
	if task.Scene.ZeroAsset && (rep.ZeroAssetOK == nil || !*rep.ZeroAssetOK) {
		return false
	}
	for _, b := range []*bool{rep.RailOK, rep.DeterminismOK, rep.ReloadOK, rep.SeedSensitiveOK, rep.ParityOK, rep.MotionOK, rep.OffRailOK} {
		if b == nil || !*b {
			return false
		}
	}
	if task.Scene.Counterfactual != nil && (rep.CounterfactualOK == nil || !*rep.CounterfactualOK) {
		return false
	}
	return true
}

func firstSceneFailureReason(rep *runstore.EvalReport, task tasks.Task, p probeSummary) string {
	return cmp.Or(sceneFault(rep, task, p), "scene failed conformance gate")
}

// sceneFault names the first rule that is broken or check that failed so far, or is empty.
func sceneFault(rep *runstore.EvalReport, task tasks.Task, p probeSummary) string {
	switch {
	case rep.StarterUnmodified:
		return starterUnmodifiedFailureReason
	case rep.BuildExit != 0:
		return fmt.Sprintf("build failed (exit %d)", rep.BuildExit)
	case rep.TestExit != 0:
		return fmt.Sprintf("tests failed (exit %d)", rep.TestExit)
	case rep.HTTPStatus != 200:
		return fmt.Sprintf("serve returned HTTP %d", rep.HTTPStatus)
	case len(rep.DepViolations) > 0:
		return "dependency policy violation: " + rep.DepViolations[0]
	case len(rep.ImportViolations) > 0:
		return "import policy violation: " + rep.ImportViolations[0]
	case len(rep.ZeroAssetViolations) > 0:
		return "zero-asset violation: " + rep.ZeroAssetViolations[0]
	case len(rep.RuntimeHookHits) > 0:
		return "forbidden runtime API called: " + rep.RuntimeHookHits[0]
	case len(rep.DisallowedRequests) > 0:
		return "disallowed network request: " + rep.DisallowedRequests[0]
	case len(rep.PageErrors) > 0:
		return "page error: " + rep.PageErrors[0]
	case len(rep.ConsoleErrors) > 0:
		return "console error: " + rep.ConsoleErrors[0]
	case rep.RailOK != nil && !*rep.RailOK:
		return "camera pose did not follow rail.json"
	case rep.DeterminismOK != nil && !*rep.DeterminismOK:
		return fmt.Sprintf("determinism failed (max tile MAE %.2f)", rep.MaxTileError)
	case rep.ReloadOK != nil && !*rep.ReloadOK:
		if p.ReloadErr != "" {
			return "reload stability could not be measured: " + p.ReloadErr
		}
		return "reload stability check failed"
	case rep.SeedSensitiveOK != nil && !*rep.SeedSensitiveOK:
		if p.SeedErr != "" {
			return "effect of the seed could not be measured: " + p.SeedErr
		}
		return "scene did not visibly change under alternate seed"
	case rep.ParityOK != nil && !*rep.ParityOK:
		if p.ParityErr != "" {
			return "live playback against seek(t) could not be measured: " + p.ParityErr
		}
		return "live playback diverged from seek(t)"
	case task.Scene.Counterfactual != nil && rep.CounterfactualOK != nil && !*rep.CounterfactualOK:
		reason := fmt.Sprintf("counterfactual intervention %q failed", task.Scene.Counterfactual.Control)
		if p.CounterfactualErr != "" {
			reason += ": " + p.CounterfactualErr
		}
		return reason
	case rep.MotionOK != nil && !*rep.MotionOK:
		return "scene appears static across timestamps"
	case rep.OffRailOK != nil && !*rep.OffRailOK:
		if p.OffRailErr != "" {
			return p.OffRailErr
		}
		return "off-rail setCamera/getCamera probe failed"
	case rep.RailOK != nil && rep.NonBlankRatio < 0.01:
		return fmt.Sprintf("blank frame (%.1f%% of the pixels differ from the most frequent color)", rep.NonBlankRatio*100)
	default:
		return ""
	}
}

// --- Developer / Agent Tools: Shot() and Check() ---

type ShotOptions struct {
	TimeS   float64
	Seed    uint32
	OffRail string // "", "left", "right", "high", "reverse"
	Width   int
	Height  int
	NoBuild bool
	OutPath string
}

type ShotResult struct {
	ImagePath     string       `json:"image_path"`
	TimeS         float64      `json:"time_s"`
	Seed          uint32       `json:"seed"`
	OffRail       string       `json:"offrail,omitempty"`
	RenderMs      float64      `json:"render_ms"`
	LumaStdDev    float64      `json:"luma_stddev"`
	GPUAdapter    string       `json:"gpu_adapter,omitempty"`
	Camera        cameraPoseJS `json:"camera"`
	ConsoleErrors []string     `json:"console_errors,omitempty"`
	PageErrors    []string     `json:"page_errors,omitempty"`
	HookHits      []string     `json:"runtime_hook_hits,omitempty"`
}

// Shot renders a single PNG frame of the workspace at a specific timestamp (or off-rail angle)
// so an AI coding agent can visually inspect its own scene during authoring.
func Shot(ctx context.Context, workDir string, opts ShotOptions) (ShotResult, error) {
	if opts.Seed == 0 {
		opts.Seed = 42
	}
	if opts.Width <= 0 {
		opts.Width = 1280
	}
	if opts.Height <= 0 {
		opts.Height = 720
	}
	cfg, _, _, err := loadSceneConfigBounded(workDir)
	if err != nil {
		return ShotResult{}, err
	}
	if !opts.NoBuild {
		if strings.TrimSpace(cfg.Install) != "" {
			if _, err := os.Stat(filepath.Join(workDir, "node_modules")); err != nil {
				if code, out := runShell(ctx, workDir, cfg.Install, 3*time.Minute, nil); code != 0 {
					return ShotResult{}, fmt.Errorf("install failed (%d): %s", code, tailLine(out))
				}
			}
		}
		if strings.TrimSpace(cfg.Build) != "" {
			if code, out := runShell(ctx, workDir, cfg.Build, 3*time.Minute, nil); code != 0 {
				return ShotResult{}, fmt.Errorf("build failed (%d): %s", code, tailLine(out))
			}
		}
	}

	srvCmd, baseURL, _, err := startSubmissionServer(ctx, workDir, cfg)
	if err != nil {
		return ShotResult{}, err
	}
	defer stopProcessGroup(srvCmd)

	sess, err := launchSceneChrome(ctx, opts.Width, opts.Height, false)
	if err != nil {
		return ShotResult{}, err
	}
	defer sess.Close()

	seedURL := joinQuery(baseURL, fmt.Sprintf("?bench=1&seed=%d", opts.Seed))
	_, gpu, err := navigateAndWaitContract(sess.cdp, seedURL, 15*time.Second)
	if err != nil {
		return ShotResult{}, err
	}

	dt, err := sceneSeek(sess.cdp, opts.TimeS, nil, 10*time.Second)
	if err != nil {
		return ShotResult{}, fmt.Errorf("seek(%.2f): %w", opts.TimeS, err)
	}
	if opts.OffRail != "" {
		railRaw, rerr := tasks.ReadBoundedRegularFileInDir(workDir, "rail.json", maxStarterFileBytes)
		if rerr != nil {
			return ShotResult{}, fmt.Errorf("read rail.json for offrail: %w", rerr)
		}
		rail, perr := ParseRail(railRaw)
		if perr != nil {
			return ShotResult{}, perr
		}
		exp := SampleRail(rail, opts.TimeS)
		poses := ComputeOffRailPoses(exp.Pos, exp.Target, exp.VFovDeg)
		matched := false
		for _, p := range poses {
			if p.Name == strings.ToLower(opts.OffRail) {
				if err := sceneSetCamera(sess.cdp, p, 10*time.Second); err != nil {
					return ShotResult{}, err
				}
				matched = true
				break
			}
		}
		if !matched {
			return ShotResult{}, fmt.Errorf("unknown --offrail %q (want left|right|high|reverse)", opts.OffRail)
		}
	}
	sess.cdp.allowRedraws(checkRedraws)
	pngBytes, err := capturePNG(sess.cdp)
	if err != nil {
		return ShotResult{}, err
	}
	if opts.OffRail == "" {
		dt = sess.cdp.stepTook // with redraws of lost frames
	}
	cam, _ := sceneGetCamera(sess.cdp)
	hooks, losses, _ := collectHookHits(sess.cdp)
	var std float64
	if img, derr := decodePNGImage(pngBytes); derr == nil {
		std = round2(LumaStdDev(img))
	}

	outPath := opts.OutPath
	if outPath == "" {
		shotsDir := filepath.Join(workDir, ".realism-bench", "shots")
		_ = os.MkdirAll(shotsDir, 0o755)
		suffix := fmt.Sprintf("t%.2f_s%d", opts.TimeS, opts.Seed)
		if opts.OffRail != "" {
			suffix += "_" + strings.ToLower(opts.OffRail)
		}
		outPath = filepath.Join(shotsDir, "shot_"+suffix+".png")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return ShotResult{}, err
	}
	if err := os.WriteFile(outPath, pngBytes, 0o644); err != nil {
		return ShotResult{}, err
	}

	sess.cdp.eventMu.Lock()
	cErrs := append([]string(nil), sess.cdp.consoleErrors...)
	pErrs := append([]string(nil), sess.cdp.pageErrors...)
	sess.cdp.eventMu.Unlock()
	pErrs = mergeUnique(pErrs, losses...)

	return ShotResult{
		ImagePath:     outPath,
		TimeS:         opts.TimeS,
		Seed:          opts.Seed,
		OffRail:       opts.OffRail,
		RenderMs:      round2(float64(dt.Microseconds()) / 1000.0),
		LumaStdDev:    std,
		GPUAdapter:    gpu,
		Camera:        cam,
		ConsoleErrors: cErrs,
		PageErrors:    pErrs,
		HookHits:      hooks,
	}, nil
}

type CheckOptions struct {
	TaskID       string
	Width        int
	Height       int
	NoBuild      bool
	AllowStarter bool
	Policy       *Policy
}

// Check runs the full Realism-Bench v1.0 static audit + runtime conformance gate on a live workspace
// (without encoding full showcase video), returning the populated EvalReport.
func Check(ctx context.Context, workDir string, opts CheckOptions) (runstore.EvalReport, error) {
	pol := DefaultPolicy()
	if opts.Policy != nil {
		pol = *opts.Policy
	}
	if opts.Width <= 0 {
		opts.Width = 960
	}
	if opts.Height <= 0 {
		opts.Height = 540
	}

	railRaw, err := tasks.ReadBoundedRegularFileInDir(workDir, "rail.json", maxStarterFileBytes)
	if err != nil {
		return runstore.EvalReport{}, fmt.Errorf("read rail.json: %w", err)
	}
	rail, err := ParseRail(railRaw)
	if err != nil {
		return runstore.EvalReport{}, fmt.Errorf("parse rail.json: %w", err)
	}

	taskID := opts.TaskID
	if taskID == "" {
		taskID = rail.Scene
	}
	task, terr := tasks.Load(taskID)
	if terr != nil || !task.IsScene() {
		task = tasks.Task{
			ID:              taskID,
			Kind:            "scene",
			SuiteVersion:    "1.0",
			ProtocolVersion: "1.0",
			RailBytes:       railRaw,
			Scene: &tasks.SceneSpec{
				Tier:         "anchored",
				DurationS:    rail.DurationS,
				Capture:      tasks.CaptureSpec{Width: opts.Width, Height: opts.Height, FPS: rail.FPS},
				CheckpointsS: []float64{math.Min(1.0, rail.DurationS*0.2), rail.DurationS * 0.5, math.Max(0, rail.DurationS-1.0)},
				ZeroAsset:    true,
			},
		}
		// Auto-enable openSignE counterfactual check if the rail carries openSignE control
		for _, k := range rail.Keys {
			if _, ok := k.Controls["openSignE"]; ok {
				task.Scene.Counterfactual = &tasks.CounterfactualSpec{
					Control:   "openSignE",
					FlipTimeS: rail.DurationS * 0.45,
					OnValue:   1,
					OffValue:  0,
				}
				break
			}
		}
	}

	rep := runstore.EvalReport{
		RunID:           "local-check",
		Task:            task.ID,
		SuiteVersion:    task.SuiteVersion,
		ProtocolVersion: task.ProtocolVersion,
		EvaluatedAt:     time.Now().UTC(),
		EvalSeed:        DeriveEvalSeed("local-check:" + filepath.Base(workDir)),
		ConsoleErrors:   []string{},
		PageErrors:      []string{},
	}

	cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
	if err != nil {
		rep.FailureReason = err.Error()
		return rep, nil
	}
	if !opts.AllowStarter {
		unmodified, starterErr := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw)
		if starterErr != nil {
			rep.Passed = false
			rep.FailureReason = fmt.Sprintf("starter verification failed: %v", starterErr)
			return rep, nil
		}
		if unmodified {
			rep.StarterUnmodified = true
			rep.Passed = false
			rep.FailureReason = starterUnmodifiedFailureReason
			return rep, nil
		}
	}
	if !opts.NoBuild {
		if strings.TrimSpace(cfg.Install) != "" {
			if _, err := os.Stat(filepath.Join(workDir, "node_modules")); err != nil {
				code, out := runShell(ctx, workDir, cfg.Install, 3*time.Minute, nil)
				rep.InstallExit = code
				if code != 0 {
					rep.FailureReason = fmt.Sprintf("install failed (%d): %s", code, tailLine(out))
					return rep, nil
				}
			}
		}
		if strings.TrimSpace(cfg.Build) != "" {
			t0 := time.Now()
			code, out := runShell(ctx, workDir, cfg.Build, 3*time.Minute, nil)
			rep.BuildExit = code
			rep.BuildSeconds = round2(time.Since(t0).Seconds())
			if code != 0 {
				rep.FailureReason = fmt.Sprintf("build failed (%d): %s", code, tailLine(out))
				return rep, nil
			}
		}
	}

	audit := AuditScene(workDir, pol)
	rep.ZeroAssetOK = boolPtr(audit.ZeroAssetOK)
	rep.ZeroAssetViolations = audit.ZeroAssetViolations
	rep.DepViolations = audit.DepViolations
	rep.ImportViolations = audit.ImportViolations
	rep.LiteralOpaqueBytes = audit.LiteralOpaqueBytes
	rep.LiteralArrayElements = audit.LiteralArrayElements
	rep.FirstPartySourceBytes = audit.FirstPartySourceBytes
	rep.ThreeVersion = audit.ThreeVersion
	rep.BuildSHA256 = audit.BuildSHA256

	srvCmd, baseURL, httpStatus, srvErr := startSubmissionServer(ctx, workDir, cfg)
	rep.HTTPStatus = httpStatus
	if srvErr != nil {
		rep.FailureReason = srvErr.Error()
		return rep, nil
	}
	defer stopProcessGroup(srvCmd)

	sess, err := launchSceneChrome(ctx, opts.Width, opts.Height, false)
	if err != nil {
		return runstore.EvalReport{}, notChecked(err)
	}
	defer sess.Close()

	probeRes, probeErr := runSceneProbes(ctx, sess.cdp, baseURL, rep.EvalSeed, task, rail, pol, "", "", &rep)
	if err := ctx.Err(); err != nil {
		return runstore.EvalReport{}, notChecked(err)
	}
	if errors.Is(probeErr, errChromeStart) {
		return runstore.EvalReport{}, notChecked(probeErr)
	}
	collectSessionTelemetry(sess.cdp, &rep)
	if len(rep.RuntimeHookHits) > 0 || len(rep.DisallowedRequests) > 0 {
		rep.ZeroAssetOK = boolPtr(false)
	}
	setGateVerdict(&rep, task, probeRes, probeErr)
	return rep, nil
}

func notChecked(err error) error {
	return fmt.Errorf("the scene could not be checked, so this says nothing about it: %w", err)
}

// --- Shared Server & Math Helpers ---

func loadSceneConfigBounded(workDir string) (app.Config, string, []byte, error) {
	var (
		raw          []byte
		selectedName string
	)
	for _, name := range []string{"realism.json", "lmark.json"} {
		b, err := tasks.ReadBoundedRegularFileInDir(workDir, name, maxStarterFileBytes)
		if err == nil {
			raw = b
			selectedName = name
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return app.Config{}, "", nil, fmt.Errorf("read %s: %w", name, err)
		}
	}
	if selectedName == "" {
		return app.Config{}, "", nil, errors.New("workspace has no realism.json (or legacy lmark.json)")
	}
	if cfg, _, err := app.ParseConfig(raw); err == nil {
		return cfg, selectedName, raw, nil
	} else {
		lcfg, lerr := parseLenientConfig(raw)
		if lerr != nil {
			return app.Config{}, selectedName, raw, err
		}
		return lcfg, selectedName, raw, nil
	}
}

func startSubmissionServer(ctx context.Context, workDir string, cfg app.Config) (*exec.Cmd, string, int, error) {
	port := cfg.Port
	if port == 0 {
		p, err := pickPort()
		if err != nil {
			return nil, "", 0, fmt.Errorf("pick port: %w", err)
		}
		port = p
	}
	srvCmd := exec.Command("sh", "-c", cfg.Serve)
	srvCmd.Dir = workDir
	setProcessGroup(srvCmd)
	srvCmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port))
	var srvLog bytes.Buffer
	srvCmd.Stdout = &srvLog
	srvCmd.Stderr = &srvLog
	if err := srvCmd.Start(); err != nil {
		return nil, "", 0, fmt.Errorf("start serve: %w", err)
	}
	entry := cfg.Entry
	if entry == "" {
		entry = "/"
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d%s", port, entry)
	status, err := waitHTTP(ctx, baseURL, 25*time.Second)
	if err != nil || status >= 400 {
		stopProcessGroup(srvCmd)
		return nil, baseURL, status, fmt.Errorf("serve did not reach HTTP 200 (status=%d, err=%v): %s", status, err, tailLine(srvLog.String()))
	}
	return srvCmd, baseURL, status, nil
}

func stopProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	stopProcessGroupWithGrace(cmd, 150*time.Millisecond)
}

func meanFloat(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var s float64
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := append([]float64(nil), xs...)
	sort.Float64s(cp)
	idx := int(math.Ceil(p*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

// Keep unused io import guard clean
var _ = io.EOF
