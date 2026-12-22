import { useEffect, useState } from "react";
import type { RunBundle } from "../types";
import {
  buildAgentCopyText,
  formatContextSlots,
  formatDetailRealityFooling,
  formatTime,
  formatTokens,
  formatUSD,
  formatWh,
  friendlyModelName,
  sceneFriendlyName,
} from "../types";

interface Props {
  runID: string;
  voteCutoff?: string;
  onBack: () => void;
}

function GatePill({ label, ok }: { label: string; ok?: boolean | null }) {
  if (ok === undefined || ok === null) {
    return <span className="badge">{label}: —</span>;
  }
  return (
    <span className={`badge ${ok ? "good" : "bad"}`}>
      {ok ? "✓" : "✕"} {label}
    </span>
  );
}

export function RunDetail({ runID, voteCutoff, onBack }: Props) {
  const [bundle, setBundle] = useState<RunBundle | null>(null);
  const [err, setErr] = useState("");
  const [copiedWhat, setCopiedWhat] = useState("");

  function copyText(tag: string, text: string) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).catch(() => {});
    }
    setCopiedWhat(tag);
    window.setTimeout(() => {
      setCopiedWhat((cur) => (cur === tag ? "" : cur));
    }, 2000);
  }

  const effectiveVoteCutoff =
    voteCutoff || new URLSearchParams(window.location.search).get("vote_cutoff")?.trim() || "";

  useEffect(() => {
    setBundle(null);
    setErr("");
    const qs = effectiveVoteCutoff ? `?vote_cutoff=${encodeURIComponent(effectiveVoteCutoff)}` : "";
    fetch(`/api/v1/runs/${runID}${qs}`)
      .then(async (r) => {
        const d = await r.json();
        if (!r.ok) throw new Error(d.error || "Not found");
        return d as RunBundle;
      })
      .then(setBundle)
      .catch((e) => setErr(String(e)));
  }, [runID, effectiveVoteCutoff]);

  if (err && !bundle) {
    return (
      <div>
        <button className="btn" onClick={onBack}>← Back to Rankings</button>
        <div className="card" style={{ marginTop: 16 }}>
          <div className="empty-state">{err}</div>
        </div>
      </div>
    );
  }
  if (!bundle) {
    return <div className="empty-state">Loading video…</div>;
  }

  const { meta, eval: ev, judge, score } = bundle;
  const validatedJudgeScore =
    score?.scoring_version === "v2.2"
      ? score.judge_valid && score.judge_score !== null && score.judge_score !== undefined
        ? score.judge_score
        : null
      : judge && typeof judge.overall === "number" && Number.isFinite(judge.overall)
        ? judge.overall
        : null;
  const masterURL = ev?.video_file ? `/media/${meta.id}/${ev.video_file}` : "";
  // Runs without a web copy answer 404 for it, and the browser goes on to the master.
  const webCopyURL = `/media/${meta.id}/web/showcase.mp4`;
  const violations = [
    ...(ev?.dep_violations || []).map((v) => `Dependency: ${v}`),
    ...(ev?.import_violations || []).map((v) => `Import: ${v}`),
    ...(ev?.zero_asset_violations || []).map((v) => `Zero-Asset: ${v}`),
    ...(ev?.runtime_hook_hits || []).map((v) => `Runtime Hook: ${v}`),
    ...(ev?.disallowed_requests || []).map((v) => `Network: ${v}`),
  ];

  return (
    <div>
      <div className="header-row">
        <div>
          <button className="btn" onClick={onBack} style={{ marginBottom: 10 }}>
            ← Back to Rankings
          </button>
          <h1>
            {friendlyModelName(meta.model, meta.effort, meta.recipe?.model)} — {sceneFriendlyName(meta.task)}
          </h1>
          <p className="subtitle">
            Built from pure code in {formatTime(meta.wall_s)}
            {ev?.avg_fps ? ` · Plays at ${Math.round(ev.avg_fps)} fps` : ""}
          </p>
        </div>
        {score && (
          <div className="stat-pill" style={{ fontSize: 15 }}>
            Score <strong>{score.total.toLocaleString()}</strong> / 10,000
          </div>
        )}
      </div>

      <div className="detail-grid">
        <div className="card">
          {masterURL ? (
            <>
              <video
                key={masterURL}
                className="video-el"
                controls
                autoPlay
                loop
                muted
                playsInline
                onError={(e) => {
                  // A copy that breaks after it starts playing does not move on to the next source.
                  if (!e.currentTarget.getAttribute("src")) e.currentTarget.src = masterURL;
                }}
              >
                <source src={webCopyURL} type="video/mp4" />
                <source src={masterURL} />
              </video>
              <p className="muted" style={{ margin: "8px 0 0" }}>
                This page may play a smaller copy.{" "}
                <a href={masterURL} target="_blank" rel="noreferrer">
                  Open the full-quality video
                </a>
              </p>
            </>
          ) : (
            <div className="empty-state">No video recorded for this scene yet.</div>
          )}
        </div>

        <div className="card">
          <div className="video-head">
            <strong>Summary</strong>
            {ev && (
              <span className={`badge ${ev.passed ? "good" : "bad"}`}>
                {ev.passed ? "✓ Passed All Rules" : "✕ Failed Rules"}
              </span>
            )}
          </div>
          <div className="kv-list">
            <div className="kv-item">
              <span className="muted">Overall Score</span>
              <strong>{score ? `${score.total.toLocaleString()} / 10,000` : "—"}</strong>
            </div>
            <div className="kv-item">
              <span className="muted">Human Rating</span>
              <strong>
                {score && (score.tier_votes ?? 0) > 0
                  ? `${score.avg_realism_tier?.toFixed(1)} / 5 (${score.tier_votes} ratings)`
                  : score && score.reality_votes > 0
                    ? formatDetailRealityFooling(score, "human_rating")
                    : "Not rated yet"}
              </strong>
            </div>
            <div className="kv-item">
              <span className="muted">Looked Like Real Camera</span>
              <strong>
                {score && score.reality_votes > 0 ? formatDetailRealityFooling(score, "real_camera") : "0%"}
              </strong>
            </div>
            <div className="kv-item">
              <span className="muted">Time to Build</span>
              <strong>{formatTime(meta.wall_s)}</strong>
            </div>
            <div className="kv-item">
              <span className="muted">{meta.energy?.energy_wh ? "Local Power Used" : "Cost"}</span>
              <strong>
                {meta.energy?.energy_wh
                  ? `⚡ ${formatWh(meta.energy.energy_wh)} (${Math.round(meta.energy.avg_watts ?? 0)}W)`
                  : meta.usage?.cost_usd
                    ? formatUSD(meta.usage.cost_usd)
                    : "—"}
              </strong>
            </div>
            <div className="kv-item">
              <span className="muted">Video Smoothness</span>
              <strong>
                {ev?.avg_fps ? `${Math.round(ev.avg_fps)} fps${ev.realtime ? " (Smooth)" : ""}` : "—"}
              </strong>
            </div>
            {(meta.suite_version === "2.0" || (meta.orchestration?.subagents_spawned ?? 0) > 0) && (
              <div className="kv-item">
                <span className="muted">Parallel Teamwork</span>
                <strong>
                  {(meta.orchestration?.max_parallel_subagents ?? 0) > 0
                    ? `${meta.orchestration?.max_parallel_subagents} parallel helpers · ${meta.orchestration?.modular_files_created ?? 0} modules`
                    : "Single agent"}
                </strong>
              </div>
            )}
          </div>
        </div>
      </div>

      {/* Dedicated Inference Recipe card when a reproducible recipe is attached */}
      {meta.recipe && (
        <div className="card recipe-card">
          <div className="video-head" style={{ flexWrap: "wrap", gap: 10 }}>
            <div>
              <strong>Inference Recipe (Reproduce This Run)</strong>
              <div className="muted" style={{ fontSize: 12.5, marginTop: 2 }}>
                {meta.recipe.badge || meta.recipe.id}
              </div>
            </div>
            <div style={{ display: "flex", gap: 8, flexWrap: "wrap", alignItems: "center" }}>
              <button
                type="button"
                className="btn primary"
                onClick={() => copyText("agent", buildAgentCopyText(meta.recipe!))}
              >
                {copiedWhat === "agent" ? "✓ Copied for Agent" : "Copy Prompt for Agent"}
              </button>
              {meta.recipe.recipe_card_url && (
                <a
                  className="btn"
                  href={meta.recipe.recipe_card_url}
                  target="_blank"
                  rel="noreferrer"
                >
                  Recipe Card ↗
                </a>
              )}
              {meta.recipe.profile_url && (
                <a
                  className="btn"
                  href={meta.recipe.profile_url}
                  target="_blank"
                  rel="noreferrer"
                >
                  Profile .env ↗
                </a>
              )}
            </div>
          </div>
          <div className="kv-list">
            <div className="kv-item">
              <span className="muted">Engine</span>
              <strong>
                {[meta.recipe.engine, meta.recipe.engine_version].filter(Boolean).join(" ") || "—"}
              </strong>
            </div>
            <div className="kv-item">
              <span className="muted">Weights / Quant</span>
              <strong>{meta.recipe.weights_quant || meta.recipe.weights_repo || "—"}</strong>
            </div>
            <div className="kv-item">
              <span className="muted">KV Cache &amp; Slots</span>
              <strong>
                {[
                  meta.recipe.kv_quant ? meta.recipe.kv_quant.toUpperCase() + " KV" : "",
                  formatContextSlots(meta.recipe.context_window, meta.recipe.parallel_slots),
                ]
                  .filter((v) => v && v !== "—")
                  .join(" · ") || "—"}
              </strong>
            </div>
            <div className="kv-item">
              <span className="muted">Hardware GPUs</span>
              <strong>
                {meta.recipe.hardware_gpus || "—"}
                {meta.recipe.hardware_arch ? ` (${meta.recipe.hardware_arch})` : ""}
              </strong>
            </div>
            {meta.recipe.spec_decode && (
              <div className="kv-item" style={{ gridColumn: "1 / -1" }}>
                <span className="muted">Speculative Decode</span>
                <strong style={{ fontSize: 13 }}>{meta.recipe.spec_decode}</strong>
              </div>
            )}
            {meta.recipe.client_harness && (
              <div className="kv-item" style={{ gridColumn: "1 / -1" }}>
                <span className="muted">Client Harness</span>
                <strong style={{ fontSize: 13 }}>{meta.recipe.client_harness}</strong>
              </div>
            )}
          </div>
          {meta.recipe.deploy_cmd && (
            <div className="recipe-cmd-box">
              <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", marginBottom: 6 }}>
                <span className="muted" style={{ fontSize: 12 }}>Deploy Command</span>
                <button
                  type="button"
                  className="recipe-mini-btn"
                  onClick={() => copyText("deploy", meta.recipe!.deploy_cmd!)}
                >
                  {copiedWhat === "deploy" ? "✓ Copied" : "Copy"}
                </button>
              </div>
              <code className="mono">{meta.recipe.deploy_cmd}</code>
            </div>
          )}
        </div>
      )}

      {/* Automated Visual Rubric Breakdown card (Suite 2.0: feeds Visual Craft points; Suite 1.0: separate from the human score) */}
      {judge && validatedJudgeScore !== null && (
        <div className="card rubric-card">
          <div className="video-head" style={{ flexWrap: "wrap", gap: 10 }}>
            <div>
              <strong>Visual Rubric Evaluation</strong>
              <div className="muted" style={{ fontSize: 12.5, marginTop: 2 }}>
                Automated visual inspection by{" "}
                {judge.judge_model ? friendlyModelName(judge.judge_model) : judge.judge_harness || "AI judge"}
                {score?.scoring_version === "v2.2"
                  ? " · scores Visual Craft; verified human ratings blend in when they exist"
                  : " · separate from human realism score"}
              </div>
            </div>
            <div className="stat-pill" style={{ fontSize: 15 }}>
              Rubric <strong>{validatedJudgeScore.toFixed(1)}</strong> / 100
            </div>
          </div>

          <div className="rubric-body">
            {judge.summary && <p className="rubric-summary">{judge.summary}</p>}

            {judge.criteria && judge.criteria.length > 0 && (
              <div className="rubric-criteria">
                {judge.criteria.map((c) => {
                  const pct = Math.max(0, Math.min(100, (c.score / 10) * 100));
                  return (
                    <div key={c.id} className="rubric-crit-row">
                      <div className="rubric-crit-head">
                        <span className="rubric-crit-id">{c.id.replace(/[_-]+/g, " ")}</span>
                        <strong className="mono">{c.score.toFixed(1)} / 10</strong>
                      </div>
                      <div className="axis-track">
                        <div
                          className="axis-fill"
                          style={{
                            width: `${pct}%`,
                            background: pct >= 70 ? "var(--good)" : pct >= 40 ? "var(--accent)" : "var(--bad)",
                          }}
                        />
                      </div>
                      {c.notes && <div className="muted" style={{ fontSize: 12.5 }}>{c.notes}</div>}
                    </div>
                  );
                })}
              </div>
            )}

            {((judge.strengths && judge.strengths.length > 0) || (judge.issues && judge.issues.length > 0)) && (
              <div className="rubric-lists">
                {judge.strengths && judge.strengths.length > 0 && (
                  <div>
                    <strong style={{ color: "var(--good)", fontSize: 13 }}>Strengths</strong>
                    <ul className="rubric-ul">
                      {judge.strengths.map((s, i) => <li key={i}>{s}</li>)}
                    </ul>
                  </div>
                )}
                {judge.issues && judge.issues.length > 0 && (
                  <div>
                    <strong style={{ color: "var(--bad)", fontSize: 13 }}>Issues to Refine</strong>
                    <ul className="rubric-ul">
                      {judge.issues.map((s, i) => <li key={i}>{s}</li>)}
                    </ul>
                  </div>
                )}
              </div>
            )}
          </div>
        </div>
      )}

      {/* Deep technical verification tucked away cleanly for researchers & engineers */}
      <details className="tech-drawer">
        <summary>Technical Details &amp; Verification Proof</summary>
        <div className="tech-drawer-body">
          <div className="kv-list">
            <div className="kv-item">
              <span className="muted">Run ID</span>
              <strong className="mono" style={{ fontSize: 12 }}>{meta.id}</strong>
            </div>
            <div className="kv-item">
              <span className="muted">Harness / Model</span>
              <strong className="mono" style={{ fontSize: 12 }}>{meta.harness} / {meta.model}</strong>
            </div>
            <div className="kv-item">
              <span className="muted">Files / Source LOC</span>
              <strong className="mono">{meta.files_changed} / {meta.source_loc}</strong>
            </div>
            <div className="kv-item">
              <span className="muted">Tokens</span>
              <strong className="mono">{formatTokens(meta.usage?.total_tokens)}</strong>
            </div>
            {meta.orchestration && (
              <>
                <div className="kv-item">
                  <span className="muted">Subagents (Peak)</span>
                  <strong className="mono">
                    {meta.orchestration.subagents_spawned ?? 0} ({meta.orchestration.max_parallel_subagents ?? 0})
                  </strong>
                </div>
                <div className="kv-item">
                  <span className="muted">Modules / Tok/s</span>
                  <strong className="mono">
                    {meta.orchestration.modular_files_created ?? 0} /{" "}
                    {meta.orchestration.effective_tok_per_s ? `${meta.orchestration.effective_tok_per_s.toFixed(1)}` : "—"}
                  </strong>
                </div>
              </>
            )}
            <div className="kv-item" style={{ gridColumn: "1 / -1" }}>
              <span className="muted">Hardware</span>
              <strong className="mono" style={{ fontSize: 12 }}>
                {ev?.gpu_adapter || meta.hardware.gpu || `${meta.hardware.os}/${meta.hardware.arch}`}
              </strong>
            </div>
            {ev?.build_sha256 && (
              <div className="kv-item" style={{ gridColumn: "1 / -1" }}>
                <span className="muted">Build SHA-256 / Seed</span>
                <strong className="mono" style={{ fontSize: 11.5 }}>
                  {ev.build_sha256.slice(0, 24)}… · seed={ev.eval_seed}
                </strong>
              </div>
            )}
          </div>

          {ev && (
            <div className="gate-grid" style={{ borderTop: "1px solid var(--border)" }}>
              <GatePill label="Zero-Asset" ok={ev.zero_asset_ok} />
              <GatePill label="Camera Rail" ok={ev.rail_ok} />
              <GatePill label="Determinism" ok={ev.determinism_ok} />
              <GatePill label="Reload Stable" ok={ev.reload_ok} />
              <GatePill label="Seed Sensitive" ok={ev.seed_sensitive_ok} />
              <GatePill label="Live Parity" ok={ev.parity_ok} />
              {ev.counterfactual_ok !== undefined && ev.counterfactual_ok !== null && (
                <GatePill label="Counterfactual" ok={ev.counterfactual_ok} />
              )}
              <GatePill label="Motion" ok={ev.motion_ok} />
              <GatePill label="Off-Rail 3D" ok={ev.offrail_ok} />
            </div>
          )}

          {violations.length > 0 && (
            <div style={{ padding: "12px 16px", borderTop: "1px solid var(--border)" }}>
              <strong style={{ color: "var(--bad)" }}>Policy Violations ({violations.length})</strong>
              <ul style={{ margin: "6px 0 0", paddingLeft: 20, color: "var(--bad)", fontFamily: "var(--mono)", fontSize: 12 }}>
                {violations.map((v, i) => <li key={i}>{v}</li>)}
              </ul>
            </div>
          )}

          {ev?.offrail_shots && ev.offrail_shots.length > 0 && (
            <div style={{ borderTop: "1px solid var(--border)" }}>
              <div className="video-head">
                <strong>Extra Camera Angles (3D Proof)</strong>
              </div>
              <div className="shots-grid">
                {ev.offrail_shots.map((rel) => (
                  <div key={rel}>
                    <img className="shot-img" src={`/media/${meta.id}/${rel}`} alt={rel} />
                  </div>
                ))}
              </div>
            </div>
          )}
        </div>
      </details>
    </div>
  );
}
