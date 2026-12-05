import { useEffect, useMemo, useState } from "react";
import {
  DEFAULT_ECONOMICS,
  WORKLOAD_PRESETS,
  evaluateGPUEconomics,
  parseWorthitExport,
  type GPUEconomicsCatalog,
  type WorthitWorkloadInput,
} from "../lib/gpuEconomics";
import type { RecipeInfo } from "../types";
import { buildAgentCopyText, formatTokens, formatUSD, formatWh } from "../types";

interface RecipesCatalogResp {
  recipes?: RecipeInfo[];
}

function fmtMoney(v: number): string {
  if (!Number.isFinite(v)) return "—";
  if (v < 10) return `$${v.toFixed(2)}`;
  return `$${Math.round(v).toLocaleString()}`;
}

function fmtPer1M(v: number): string {
  if (!Number.isFinite(v) || v <= 0) return "—";
  if (v < 1) return `$${v.toFixed(2)}`;
  if (v < 10) return `$${v.toFixed(2)}`;
  return `$${v.toFixed(1)}`;
}

function fmtPayback(m: number | null): string {
  if (m === null || !Number.isFinite(m) || m <= 0) return "Never";
  if (m > 36) return ">36 mo";
  if (m < 10) return `${m.toFixed(1)} mo`;
  return `${Math.round(m)} mo`;
}

export function GPUEconomics() {
  const [catalog, setCatalog] = useState<GPUEconomicsCatalog | null>(null);
  const [recipesByID, setRecipesByID] = useState<Record<string, RecipeInfo>>({});
  const [loading, setLoading] = useState(true);
  const [err, setErr] = useState("");

  const [presetKey, setPresetKey] = useState<string>("power");
  const [workload, setWorkload] = useState<WorthitWorkloadInput>(WORKLOAD_PRESETS.power.input);
  const [sharePct, setSharePct] = useState<number>(80);
  const [alwaysOn, setAlwaysOn] = useState<boolean>(false);
  const [needHostRig, setNeedHostRig] = useState<boolean>(true);
  const [kwhRate, setKwhRate] = useState<number>(DEFAULT_ECONOMICS.kwh_rate_usd);
  const [missRatePct, setMissRatePct] = useState<number>(5);

  const [showImport, setShowImport] = useState<boolean>(false);
  const [pasteText, setPasteText] = useState<string>("");
  const [importMsg, setImportMsg] = useState<string>("");
  const [importWarnings, setImportWarnings] = useState<string[]>([]);
  const [importErr, setImportErr] = useState<string>("");
  const [copiedID, setCopiedID] = useState<string>("");
  const [showIncompatible, setShowIncompatible] = useState<boolean>(true);

  useEffect(() => {
    setLoading(true);
    Promise.all([
      fetch("/api/v1/gpu-economics").then((r) => {
        if (!r.ok) throw new Error(`HTTP ${r.status}`);
        return r.json() as Promise<GPUEconomicsCatalog>;
      }),
      fetch("/api/v1/recipes")
        .then((r) => (r.ok ? (r.json() as Promise<RecipesCatalogResp>) : { recipes: [] }))
        .catch(() => ({ recipes: [] as RecipeInfo[] })),
    ])
      .then(([econ, recCat]) => {
        setCatalog(econ);
        if (econ.defaults?.kwh_rate_usd) setKwhRate(econ.defaults.kwh_rate_usd);
        if (econ.defaults?.local_cache_miss_rate) {
          setMissRatePct(Math.round(econ.defaults.local_cache_miss_rate * 100));
        }
        const map: Record<string, RecipeInfo> = {};
        for (const r of recCat.recipes || []) {
          if (r.id) map[r.id] = r;
        }
        setRecipesByID(map);
      })
      .catch((e) => setErr(String(e)))
      .finally(() => setLoading(false));
  }, []);

  const summary = useMemo(() => {
    if (!catalog) return null;
    return evaluateGPUEconomics(catalog, workload, {
      replaceable_share: sharePct / 100,
      always_on: alwaysOn,
      need_host_rig: needHostRig,
      kwh_rate_usd: kwhRate,
      local_cache_miss_rate: missRatePct / 100,
    });
  }, [catalog, workload, sharePct, alwaysOn, needHostRig, kwhRate, missRatePct]);

  function applyPreset(key: string) {
    const p = WORKLOAD_PRESETS[key];
    if (!p) return;
    setPresetKey(key);
    setWorkload(p.input);
    setImportMsg("");
    setImportWarnings([]);
    setImportErr("");
  }

  function handleImport() {
    const res = parseWorthitExport(pasteText);
    if (!res.ok) {
      setImportErr(res.error);
      setImportMsg("");
      setImportWarnings([]);
      return;
    }
    setPresetKey("custom");
    setWorkload(res.data);
    setImportErr("");
    setImportWarnings(res.warnings);
    const spendTag =
      res.data.subscription_usd != null && res.data.subscription_usd > 0
        ? `${fmtMoney(res.data.subscription_usd)}/mo plan`
        : `${fmtMoney(res.data.spend_usd)} ${res.data.spend_basis === "list_equivalent" ? "list-equiv" : "billed"}`;
    setImportMsg(
      `Imported ${res.data.period_days}-day worthit profile (${formatTokens(res.data.tokens.output_total)} output tok · ${spendTag}${res.data.proof === "floor" ? " · floor sample" : ""}).`
    );
    setShowImport(false);
  }

  function copyRecipe(recipeID: string, fallbackBadge: string) {
    const rec = recipesByID[recipeID] || { id: recipeID, badge: fallbackBadge };
    const txt = buildAgentCopyText(rec);
    if (navigator.clipboard?.writeText) {
      navigator.clipboard.writeText(txt).catch(() => {});
    }
    setCopiedID(recipeID);
    window.setTimeout(() => setCopiedID((cur) => (cur === recipeID ? "" : cur)), 2000);
  }

  if (loading) {
    return <div className="empty-state">Loading measured GPU benchmarks…</div>;
  }
  if (err || !catalog || !summary) {
    return (
      <div className="card">
        <div className="empty-state">
          Could not load measured GPU economics ({err || "unavailable"}).
        </div>
      </div>
    );
  }

  const best = summary.best_overall;
  const bestRent = summary.best_rent;
  const bestBuy = summary.best_buy;
  const visibleRows = showIncompatible ? summary.rows : summary.rows.filter((r) => r.fits);

  let verdictTitle = "Keep your cloud API for now";
  let verdictBadge = "KEEP CLOUD API";
  let verdictTone = "warn";
  let verdictSub =
    "At this usage level, renting or buying GPUs does not save at least 20% over your replaceable API spend.";

  if (summary.verdict === "buy" && bestBuy) {
    verdictBadge = "BUY HARDWARE";
    verdictTone = "good";
    verdictTitle = `Buy ${bestBuy.rigs_needed > 1 ? `${bestBuy.rigs_needed}× ` : ""}${bestBuy.gpu.name} — pays back in ${fmtPayback(bestBuy.cash_payback_months)}`;
    verdictSub = `Rent it for a week first (about ${fmtMoney(bestBuy.week_trial_rent_usd)}) to confirm the open model handles your real workload before buying hardware (${fmtMoney(bestBuy.capex_usd)} upfront).`;
  } else if (summary.verdict === "rent" && bestRent) {
    verdictBadge = "START BY RENTING";
    verdictTone = "accent";
    verdictTitle = `Rent ${bestRent.rigs_needed > 1 ? `${bestRent.rigs_needed}× ` : ""}${bestRent.gpu.name} — ${fmtMoney(bestRent.monthly_rent_usd)}/mo`;
    verdictSub = `Cloud GPU rental saves ${fmtMoney(Math.max(0, summary.replaceable_api_usd - bestRent.monthly_rent_usd))}/mo with zero hardware lock-in (${bestRent.entry.engine} · ${bestRent.entry.weights_quant}).`;
  }

  return (
    <div>
      <div className="header-row">
        <div>
          <h1>GPU Rent vs Buy &amp; Payback Calculator</h1>
          <p className="subtitle">
            Measured cost of <strong>Open Tokens</strong> (tokens produced by open-weight models — never a tradable or crypto token) across{" "}
            {Object.keys(catalog.gpus).length} GPUs running <strong>{catalog.model || "open-weight models"}</strong>. Paste your local usage from{" "}
            <code className="mono">npx worthit workload</code> to see whether to keep your API, start by renting, or buy hardware.
          </p>
        </div>
        <button type="button" className="btn primary" onClick={() => setShowImport((v) => !v)}>
          {showImport ? "Close Import" : "Paste npx worthit JSON"}
        </button>
      </div>

      {/* Workload Presets & Optional worthit JSON Import */}
      <div className="filters" style={{ marginBottom: 14 }}>
        {Object.entries(WORKLOAD_PRESETS).map(([k, p]) => (
          <button
            key={k}
            type="button"
            className={`toggle-pill ${presetKey === k ? "active" : ""}`}
            onClick={() => applyPreset(k)}
            title={p.desc}
          >
            {p.label}
          </button>
        ))}
        {importMsg && <span className="badge good">✓ {importMsg}</span>}
      </div>

      {showImport && (
        <div className="card" style={{ padding: 18, marginBottom: 18 }}>
          <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", gap: 12, flexWrap: "wrap" }}>
            <div>
              <strong>Import your real token consumption from npx worthit</strong>
              <div className="muted" style={{ fontSize: 13 }}>
                Run <code className="mono">npx worthit workload --days 30</code> (or add <code className="mono">--hosts all</code>) and paste the JSON below.{" "}
                <strong>Runs 100% locally in your browser</strong> — your usage data never leaves your device.
              </div>
            </div>
            <button type="button" className="btn primary" onClick={handleImport}>
              Apply Usage
            </button>
          </div>
          <textarea
            className="worthit-textarea mono"
            rows={7}
            placeholder={'{\n  "schema_version": "1.1", "source": "worthit", "period_days": 30, "currency": "USD",\n  "subscription_usd": 200, "list_equivalent_usd": 310.40, "has_unpriced": false, "proof": "floor",\n  "machines": { "read": 1, "missing": 0, "left_out": 0 }, "days_with_logs": 22,\n  "tokens": { "input_uncached": 18500000, "cache_read": 340000000, "cache_write": 22000000, "output_total": 9200000, "output_reasoning": null },\n  "workload": { "active_hours": 140, "p95_sessions_per_hour": 3, "p95_context_tokens": 48000, "max_context_tokens": 120000 }\n}'}
            value={pasteText}
            onChange={(e) => setPasteText(e.target.value)}
          />
          {importErr && <div style={{ color: "var(--bad)", fontSize: 13, marginTop: 8 }}>{importErr}</div>}
        </div>
      )}

      {/* Front Verdict Card — Dead Simple (Fable-audited contract: 3 monthly numbers, 1 verdict, 2 controls) */}
      <div className="card econ-hero-card">
        <div className="econ-verdict-head">
          <span className={`badge ${verdictTone}`}>{verdictBadge}</span>
          {summary.spend_basis === "list_equivalent" && (
            <span className="badge warn">
              API list-equivalent — verify against your actual monthly bill
            </span>
          )}
          {workload.proof === "floor" && (
            <span className="badge">
              Floor sample{workload.days_with_logs != null ? ` (${workload.days_with_logs}/${workload.period_days}d logged` : ""}
              {workload.machines ? ` · ${workload.machines.read} host${workload.machines.read === 1 ? "" : "s"}${workload.machines.missing ? `, ${workload.machines.missing} missing` : ""}` : ""}
              {workload.days_with_logs != null ? ")" : ""} — real usage may be higher
            </span>
          )}
          {workload.has_unpriced && (
            <span className="badge warn">Includes unpriced model usage</span>
          )}
        </div>
        <h2 className="econ-verdict-title">{verdictTitle}</h2>
        <p className="muted" style={{ margin: "4px 0 18px", maxWidth: "74ch" }}>
          {verdictSub}
        </p>
        {workload.subscription_usd != null && workload.subscription_usd > 0 && sharePct < 100 && (
          <p className="muted" style={{ fontSize: 12.5, margin: "-10px 0 14px" }}>
            Note: declared flat subscriptions ({fmtMoney(workload.subscription_usd)}/mo
            {summary.monthly_list_equivalent_usd != null ? ` · ~${fmtMoney(summary.monthly_list_equivalent_usd)}/mo API list value` : ""}) only save cash if you downgrade or cancel a plan tier.
          </p>
        )}
        {importWarnings.length > 0 && (
          <div className="econ-sensitivity-note" style={{ marginTop: 0, marginBottom: 14 }}>
            {importWarnings.join(" ")}
          </div>
        )}

        <div className="econ-trio">
          <div className="econ-stat-box">
            <span className="muted">Replaceable Cloud API ({sharePct}%)</span>
            <strong className="econ-big-num">{fmtMoney(summary.replaceable_api_usd)}<small>/mo</small></strong>
            <span className="muted" style={{ fontSize: 12 }}>
              {fmtMoney(summary.monthly_api_usd)}/mo total · {fmtPer1M(summary.api_usd_per_1m_out)}/1M out
            </span>
          </div>

          <div className={`econ-stat-box ${summary.verdict === "rent" ? "is-winner" : ""}`}>
            <span className="muted">Best Cloud GPU Rent</span>
            <strong className="econ-big-num">
              {bestRent ? fmtMoney(bestRent.monthly_rent_usd) : "—"}
              {bestRent && <small>/mo</small>}
            </strong>
            <span className="muted" style={{ fontSize: 12 }}>
              {bestRent
                ? `${bestRent.rigs_needed}× ${bestRent.gpu.name} · ${fmtPer1M(bestRent.rent_usd_per_1m_out)}/1M out`
                : "No GPU fits context / vision"}
            </span>
          </div>

          <div className={`econ-stat-box ${summary.verdict === "buy" ? "is-winner" : ""}`}>
            <span className="muted">Best Buy GPU (24-mo TCO)</span>
            <strong className="econ-big-num">
              {bestBuy ? fmtMoney(bestBuy.monthly_buy_usd) : "—"}
              {bestBuy && <small>/mo</small>}
            </strong>
            <span className="muted" style={{ fontSize: 12 }}>
              {bestBuy
                ? `${bestBuy.rigs_needed}× ${bestBuy.gpu.name} · payback ${fmtPayback(bestBuy.cash_payback_months)}`
                : "No GPU fits context / vision"}
            </span>
          </div>
        </div>

        {/* Only 2 simple controls on the front card */}
        <div className="econ-front-controls">
          <label className="econ-slider-field">
            <div style={{ display: "flex", justifyContent: "space-between", gap: 12 }}>
              <span>Share of work this open model can handle</span>
              <strong className="mono">{sharePct}%</strong>
            </div>
            <input
              type="range"
              min={20}
              max={100}
              step={5}
              value={sharePct}
              onChange={(e) => setSharePct(Number(e.target.value))}
            />
          </label>

          <div className="econ-duty-toggle">
            <button
              type="button"
              className={`toggle-pill ${!alwaysOn ? "active" : ""}`}
              onClick={() => setAlwaysOn(false)}
            >
              Active Hours Only (Stop / Sleep)
            </button>
            <button
              type="button"
              className={`toggle-pill ${alwaysOn ? "active" : ""}`}
              onClick={() => setAlwaysOn(true)}
            >
              Left On 24/7
            </button>
          </div>
        </div>

        {summary.duty_sensitive && (
          <div className="econ-sensitivity-note">
            <strong>Heads-up:</strong> Switching between <em>Active Hours Only</em> and <em>Left On 24/7</em> flips this recommendation between{" "}
            <strong>{summary.verdict.replace("_", " ").toUpperCase()}</strong> and{" "}
            <strong>{summary.verdict_if_toggled_duty.replace("_", " ").toUpperCase()}</strong>.
          </div>
        )}
      </div>

      {/* Collapsible Customize Usage & Full Math Assumptions */}
      <details className="tech-drawer" style={{ marginBottom: 20 }}>
        <summary>Customize Workload, Electricity Rate &amp; Full Payback Math</summary>
        <div className="tech-drawer-body" style={{ padding: 18 }}>
          <div className="econ-inputs-grid">
            <label className="econ-input-field">
              <span className="muted">Monthly Spend (USD)</span>
              <input
                type="number"
                className="input"
                min={0}
                step={10}
                value={Math.round(summary.monthly_api_usd)}
                onChange={(e) => {
                  setPresetKey("custom");
                  setWorkload({
                    ...workload,
                    spend_usd: Math.max(0, Number(e.target.value) || 0),
                    spend_is_monthly: true,
                    spend_basis: "billed",
                  });
                }}
              />
            </label>
            <label className="econ-input-field">
              <span className="muted">Output Tokens / Period (M)</span>
              <input
                type="number"
                className="input"
                min={0.1}
                step={0.5}
                value={Number((workload.tokens.output_total / 1e6).toFixed(2))}
                onChange={(e) => {
                  setPresetKey("custom");
                  setWorkload({
                    ...workload,
                    tokens: { ...workload.tokens, output_total: Math.max(0.1, Number(e.target.value) || 0) * 1e6 },
                  });
                }}
              />
            </label>
            <label className="econ-input-field">
              <span className="muted">Active Hours / Period</span>
              <input
                type="number"
                className="input"
                min={5}
                max={730}
                step={10}
                value={workload.workload.active_hours}
                onChange={(e) => {
                  setPresetKey("custom");
                  setWorkload({
                    ...workload,
                    workload: { ...workload.workload, active_hours: Math.max(1, Number(e.target.value) || 1) },
                  });
                }}
              />
            </label>
            <label className="econ-input-field">
              <span className="muted">Parallel Agents (p95)</span>
              <input
                type="number"
                className="input"
                min={1}
                max={64}
                value={workload.workload.p95_concurrency}
                onChange={(e) => {
                  setPresetKey("custom");
                  setWorkload({
                    ...workload,
                    workload: { ...workload.workload, p95_concurrency: Math.max(1, Math.round(Number(e.target.value) || 1)) },
                  });
                }}
              />
            </label>
            <label className="econ-input-field">
              <span className="muted">Max Context Needed (K)</span>
              <input
                type="number"
                className="input"
                min={4}
                max={262}
                step={8}
                value={Math.round(workload.workload.max_context_tokens / 1024)}
                onChange={(e) => {
                  setPresetKey("custom");
                  const ctx = Math.max(4, Number(e.target.value) || 16) * 1024;
                  setWorkload({
                    ...workload,
                    workload: { ...workload.workload, max_context_tokens: ctx, p95_context_tokens: Math.min(ctx, workload.workload.p95_context_tokens) },
                  });
                }}
              />
            </label>
            <label className="econ-input-field">
              <span className="muted">Electricity ($/kWh)</span>
              <input
                type="number"
                className="input"
                min={0.02}
                max={0.8}
                step={0.01}
                value={kwhRate}
                onChange={(e) => setKwhRate(Math.max(0.01, Number(e.target.value) || 0.15))}
              />
            </label>
            <label className="econ-input-field">
              <span className="muted">Local Cache Miss (%)</span>
              <input
                type="number"
                className="input"
                min={0}
                max={100}
                step={1}
                value={missRatePct}
                onChange={(e) => setMissRatePct(Math.max(0, Math.min(100, Number(e.target.value) || 0)))}
              />
            </label>
            <div className="econ-input-field" style={{ justifyContent: "flex-end", flexDirection: "row", alignItems: "flex-end", gap: 8, flexWrap: "wrap" }}>
              <button
                type="button"
                className={`toggle-pill ${needHostRig ? "active" : ""}`}
                onClick={() => setNeedHostRig((v) => !v)}
              >
                {needHostRig ? "✓ Include Host PC Cost" : "○ GPU Only (Have PC)"}
              </button>
              <button
                type="button"
                className={`toggle-pill ${workload.workload.needs_vision ? "active" : ""}`}
                onClick={() => {
                  setPresetKey("custom");
                  setWorkload({
                    ...workload,
                    workload: { ...workload.workload, needs_vision: !workload.workload.needs_vision },
                  });
                }}
              >
                {workload.workload.needs_vision ? "✓ Native Vision Required" : "○ Text / Code Only"}
              </button>
            </div>
          </div>

          {best && (
            <div className="kv-list" style={{ marginTop: 14, borderTop: "1px solid var(--border)" }}>
              <div className="kv-item">
                <span className="muted">Rigs Needed (N)</span>
                <strong className="mono">{best.rigs_needed}</strong>
              </div>
              <div className="kv-item">
                <span className="muted">Busy GPU Hours / mo</span>
                <strong className="mono">{best.busy_hours_month.toFixed(1)} h</strong>
              </div>
              <div className="kv-item">
                <span className="muted">Worst-Case Cold Cache Wait</span>
                <strong className="mono">{best.worst_case_wait_s.toFixed(1)} s</strong>
              </div>
              <div className="kv-item">
                <span className="muted">Monthly Power (incl. host &amp; 1.1× PSU)</span>
                <strong className="mono">
                  {best.monthly_kwh.toFixed(0)} kWh ({fmtMoney(best.monthly_power_usd)}/mo · {formatWh(best.wh_per_1m_out)}/1M out)
                </strong>
              </div>
              <div className="kv-item">
                <span className="muted">24-mo Horizon / 30% Residual</span>
                <strong className="mono">
                  CAPEX {fmtMoney(best.capex_usd)} · Cash Payback (no resale) {fmtPayback(best.cash_payback_months)}
                </strong>
              </div>
              <div className="kv-item">
                <span className="muted">Decode Ceiling (100% util reference)</span>
                <strong className="mono">
                  Solo {fmtPer1M(best.ceiling_rent_usd_per_1m_solo)} · Sat {fmtPer1M(best.ceiling_rent_usd_per_1m_sat)}/1M out
                </strong>
              </div>
            </div>
          )}
        </div>
      </details>

      {/* Live GPU Rent-vs-Buy Ranking Table */}
      <div className="card">
        <div className="video-head" style={{ flexWrap: "wrap", gap: 10 }}>
          <div>
            <strong>Measured GPU Rent-vs-Buy Ranking ({catalog.model || "Open-Weight"})</strong>
            <div className="muted" style={{ fontSize: 12.5 }}>
              All $/1M output figures include prefill, cache misses, idle time, and storage — identical math across API, Rent, and Buy.
            </div>
          </div>
          <button
            type="button"
            className={`toggle-pill ${!showIncompatible ? "active" : ""}`}
            onClick={() => setShowIncompatible((v) => !v)}
          >
            {showIncompatible ? "Hide Incompatible" : "✓ Fitting GPUs Only"}
          </button>
        </div>

        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>#</th>
                <th>GPU &amp; VRAM</th>
                <th>Recipe</th>
                <th>Rent / mo</th>
                <th>Buy / mo</th>
                <th>Payback</th>
                <th>Real $/1M Out</th>
                <th>Speed (Solo / Peak)</th>
                <th>Reproduce</th>
              </tr>
            </thead>
            <tbody>
              {visibleRows.map((r, idx) => {
                const rec = recipesByID[r.entry.recipe_id];
                const slotCtxK = Math.round(r.entry.fit.context_tokens_per_slot / 1024);
                return (
                  <tr key={r.entry.recipe_id} style={!r.fits ? { opacity: 0.55 } : undefined}>
                    <td className="mono">
                      <strong>{r.fits ? `#${idx + 1}` : "—"}</strong>
                    </td>
                    <td>
                      <div style={{ display: "flex", alignItems: "center", gap: 6, flexWrap: "wrap" }}>
                        <strong>{r.gpu.name}</strong>
                        <span className="badge">{r.gpu.vram_gib_total} GB</span>
                        {r.rigs_needed > 1 && r.fits && (
                          <span className="badge accent">×{r.rigs_needed} rigs</span>
                        )}
                      </div>
                      <div className="muted" style={{ fontSize: 12 }}>
                        {formatUSD(r.gpu.rent_usd_per_hr)}/h cloud · {fmtMoney(r.gpu.config_price_usd)} buy
                      </div>
                      {!r.fits && (
                        <div style={{ color: "var(--bad)", fontSize: 11.5, marginTop: 3 }}>
                          ✕ {r.fit_failures.join(" · ")}
                        </div>
                      )}
                    </td>
                    <td>
                      <div>
                        <strong>{r.entry.engine || "Engine"}</strong>{" "}
                        <span className="muted">{r.entry.weights_quant}</span>
                      </div>
                      <div className="muted" style={{ fontSize: 12 }}>
                        {(r.entry.kv_quant || "").toUpperCase()} KV · {r.entry.fit.parallel_slots}×{slotCtxK}K
                        {r.entry.bench?.passed && r.bench_rent_usd !== null && (
                          <span> · Bench {formatUSD(r.bench_rent_usd)}</span>
                        )}
                      </div>
                    </td>
                    <td className="mono">
                      <strong>{fmtMoney(r.monthly_rent_usd)}</strong>
                      <div className="muted" style={{ fontSize: 11.5 }}>
                        1 wk ≈ {fmtMoney(r.week_trial_rent_usd)}
                      </div>
                    </td>
                    <td className="mono">
                      <strong>{fmtMoney(r.monthly_buy_usd)}</strong>
                      <div className="muted" style={{ fontSize: 11.5 }}>
                        ⚡ {fmtMoney(r.monthly_power_usd)}/mo
                      </div>
                    </td>
                    <td className="mono">
                      <span
                        className={`badge ${
                          r.verdict === "buy" ? "good" : r.verdict === "rent" ? "accent" : ""
                        }`}
                      >
                        {fmtPayback(r.cash_payback_months)}
                      </span>
                    </td>
                    <td className="mono">
                      <div>
                        <strong>{fmtPer1M(Math.min(r.rent_usd_per_1m_out, r.buy_usd_per_1m_out))}</strong>
                      </div>
                      <div className="muted" style={{ fontSize: 11.5 }}>
                        {formatWh(r.wh_per_1m_out)}/1M
                      </div>
                    </td>
                    <td className="mono">
                      <div>
                        <strong>{Math.round(r.solo_decode_tps)}</strong> / {Math.round(r.saturated_decode_tps)} t/s
                      </div>
                      <div className="muted" style={{ fontSize: 11.5 }}>
                        c={r.saturated_concurrency} · prefill {Math.round(r.entry.measured.prefill_tps)} t/s
                      </div>
                    </td>
                    <td>
                      <div className="recipe-actions">
                        <button
                          type="button"
                          className="recipe-mini-btn"
                          onClick={() => copyRecipe(r.entry.recipe_id, `${r.entry.engine} ${r.gpu.name}`)}
                        >
                          {copiedID === r.entry.recipe_id ? "✓ Copied" : "Copy for Agent"}
                        </button>
                        {rec?.recipe_card_url && (
                          <a
                            className="recipe-mini-link"
                            href={rec.recipe_card_url}
                            target="_blank"
                            rel="noreferrer"
                          >
                            Card ↗
                          </a>
                        )}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </div>

      {catalog.methodology_note && (
        <p className="muted" style={{ fontSize: 12.5, marginTop: 14, lineHeight: 1.55 }}>
          <strong>Receipts &amp; Open Economy:</strong> Idle capacity still costs money — test on rented GPUs first, measure real demand, then decide whether to own.{" "}
          {catalog.methodology_note} (Updated {catalog.updated_at || "live"} ·{" "}
          <a
            href="https://github.com/namastex888/inference-recipes"
            target="_blank"
            rel="noreferrer"
            style={{ color: "var(--accent)" }}
          >
            inference-recipes ↗
          </a>
          )
        </p>
      )}
    </div>
  );
}
