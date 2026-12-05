export function Methodology() {
  return (
    <div>
      <div className="header-row">
        <div>
          <h1>How Realism Mark Works</h1>
          <p className="subtitle">
            A simple test: can an AI write code from scratch that looks like a real video camera?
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
            <li>Every AI uses the exact same camera path so comparisons are 100% fair.</li>
            <li>We automatically verify the scene is genuinely 3D by moving the camera to new angles.</li>
          </ul>
        </div>

        <div className="proto-card">
          <h3>2. Honest Human Scoring (0 – 10,000)</h3>
          <p>
            Every scene is scored out of <strong>10,000 points</strong> (real camera footage = 10,000), averaged across all 5 scenes:
          </p>
          <ul>
            <li><strong>Human Visual Quality (up to 3,000 pts):</strong> 1-to-5 human ratings and blind side-by-side comparisons.</li>
            <li><strong>&ldquo;Fooled Me&rdquo; Bonus (up to 3,000 pts):</strong> only earned when a human genuinely thinks an AI video looks like a real camera — never just for winning a comparison.</li>
            <li><strong>Follows All Rules (2,500 pts):</strong> verified 3D geometry, physics, and zero external assets.</li>
            <li><strong>Smooth Playback (up to 1,500 pts):</strong> how smoothly it runs live in a browser (up to 60 fps).</li>
          </ul>
        </div>

        <div className="proto-card">
          <h3>3. Speed, Cost &amp; Local Power</h3>
          <p>
            A great score isn&apos;t the whole story — we also track how practical each AI is to run:
          </p>
          <ul>
            <li><strong>Speed:</strong> average minutes the AI took to build each scene.</li>
            <li><strong>Cloud Cost:</strong> real dollar cost per scene for cloud AI models.</li>
            <li><strong>Local Power:</strong> real electricity used (Watt-hours) when running an open-weight AI on your own computer.</li>
            <li><strong>v2.0 Parallel Mode:</strong> optional suite where AIs split each scene across parallel helper agents and run all 5 scenes together — awarding up to <strong>1,500 points</strong> for fast delivery and real teamwork (only when all rules pass).</li>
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
            <li><strong>Suite v1.0 &amp; v2.0 Scenes:</strong> <span className="mono">r-rain-window</span>, <span className="mono">r-glass-counter</span>, <span className="mono">r-wet-lot</span>, <span className="mono">dusk-regatta</span>, <span className="mono">last-call</span>. Suite v2.0 preserves the exact same rails and verification gates while grading parallel swarm delegation (<span className="mono">600 pts</span>) and fast delivery (<span className="mono">900 pts</span>) strictly on passing runs.</li>
            <li><strong>CLI Telemetry:</strong> cloud usage and parallel subagent spawns parsed from native session logs (<span className="mono">claude</span>, <span className="mono">omp</span>, <span className="mono">codex</span>, <span className="mono">agy</span>); local energy integrated via <span className="mono">nvidia-smi</span>, Linux RAPL, or <span className="mono">--power-cmd</span> plus Prometheus <span className="mono">/metrics</span> token deltas (vLLM, SGLang, llama.cpp).</li>
          </ul>
        </div>
      </details>
    </div>
  );
}
