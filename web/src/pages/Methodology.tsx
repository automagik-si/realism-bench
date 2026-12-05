export function Methodology() {
  return (
    <div>
      <div className="header-row">
        <div>
          <h1>How Realism Mark Works</h1>
          <p className="subtitle">
            Suite v2.0 tests both models and inference stacks on the same 5 zero-asset 3D cinema scenes — measuring which systems deliver the highest-quality tokens in real agentic workflows.
          </p>
        </div>
      </div>

      <div className="proto-grid">
        <div className="proto-card">
          <h3>1. No Photos, No Downloads, No Shortcuts</h3>
          <p>
            Every AI starts with a blank canvas and must build 5 short scenes — a rainy window, a whiskey glass, a wet parking lot, a sunset sailboat, and a midnight diner — using <strong>only math and code</strong>.
          </p>
          <ul>
            <li>No stock photos, AI-generated images, or downloaded 3D models allowed.</li>
            <li>Every run follows the exact same locked camera rail so comparisons across models and inference engines are 100% fair.</li>
            <li>We automatically verify genuine 3D geometry by moving the camera to 4 off-rail angles and testing causal lighting interventions.</li>
          </ul>
        </div>

        <div className="proto-card">
          <h3>2. Suite v2.0 Scoring (0 – 10,000)</h3>
          <p>
            Every scene is scored out of <strong>10,000 points</strong> (real camera footage = 10,000), equal-weighted across all 5 scenes:
          </p>
          <ul>
            <li><strong>Human Visual Quality (up to 2,500 pts):</strong> 1-to-5 human ratings and blind side-by-side comparisons.</li>
            <li><strong>&ldquo;Fooled Me&rdquo; Bonus (up to 2,500 pts):</strong> only earned when a human genuinely thinks an AI video looks like a real camera.</li>
            <li><strong>Conformance Gate (2,000 pts):</strong> verified 3D geometry, determinism, causality, and zero external assets.</li>
            <li><strong>Smooth Playback (up to 1,500 pts):</strong> uncapped browser frame rate on hardware GPU (up to 60 fps).</li>
            <li><strong>Speed &amp; Parallel Teamwork (up to 1,500 pts):</strong> fast delivery (900 pts) + real parallel subagent orchestration (600 pts), awarded strictly when all rules pass.</li>
          </ul>
        </div>

        <div className="proto-card">
          <h3>3. Inference Stack Quality Loop</h3>
          <p>
            The same open-weight model can produce dramatically different coding quality depending on engine, weight quantization, KV cache precision, and speculative decoding.
          </p>
          <ul>
            <li><strong>Side-by-Side Stacks:</strong> Every reproducible inference recipe competes as its own row on the leaderboard so engines (Strata, SGLang, vLLM, llama.cpp, tqLLM) can be compared head-to-head.</li>
            <li><strong>Visual Rubric (0–100):</strong> Independent automated visual rubric inspection scores each scene&apos;s lighting, materials, physics, and artifacts — tracked separately so it never inflates human realism scores.</li>
            <li><strong>Real Telemetry:</strong> Build time, effective tokens/sec, cloud cost, and local GPU Watt-hours measured on every run.</li>
          </ul>
        </div>
      </div>

      <details className="tech-drawer" style={{ marginTop: 20 }}>
        <summary>Full Technical Specification (For Researchers &amp; Developers)</summary>
        <div className="tech-drawer-body" style={{ padding: 18 }}>
          <ul style={{ margin: 0, paddingLeft: 20, color: "var(--muted)", fontSize: 13.5, lineHeight: 1.7 }}>
            <li><strong>Pinned Runtime Allowlist:</strong> <span className="mono">three@0.187.0</span> only; asset-embedding addons (<span className="mono">SMAAPass</span>, <span className="mono">loaders/</span>, <span className="mono">objects/</span>) banned; runtime CDP + JS hooks block <span className="mono">Image.src</span>, <span className="mono">FontFace</span>, <span className="mono">fetch</span>, and non-loopback requests.</li>
            <li><strong>4-Probe Tile Determinism &amp; Causality:</strong> dense 1-key-per-frame <span className="mono">rail.json</span> verified across forward/reverse seek order, fresh reload, hidden eval seed sensitivity, live-vs-seek parity, counterfactual <span className="mono">openSignE</span> lighting intervention, and 4 off-rail angles.</li>
            <li><strong>Hardware-Fair Capture:</strong> frame-by-frame deterministic <span className="mono">seek(i / fps)</span> BT.709 H.264 (<span className="mono">crf 16</span>) paired with a separate uncapped hardware FPS pass.</li>
            <li><strong>Suite v2.0 Scenes:</strong> <span className="mono">r-rain-window</span>, <span className="mono">r-glass-counter</span>, <span className="mono">r-wet-lot</span>, <span className="mono">dusk-regatta</span>, <span className="mono">last-call</span>. (Suite v1.0 is retired from the website; historical data remains archived.)</li>
            <li><strong>CLI Telemetry:</strong> cloud usage and parallel subagent spawns parsed from native session logs (<span className="mono">claude</span>, <span className="mono">omp</span>, <span className="mono">codex</span>, <span className="mono">agy</span>); local energy integrated via <span className="mono">nvidia-smi</span>, Linux RAPL, or <span className="mono">--power-cmd</span> plus Prometheus <span className="mono">/metrics</span> token deltas (vLLM, SGLang, Strata, llama.cpp).</li>
          </ul>
        </div>
      </details>
    </div>
  );
}
