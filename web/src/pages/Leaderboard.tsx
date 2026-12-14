import { useEffect, useMemo, useRef, useState } from "react";
import { AnalyticsCharts } from "../components/AnalyticsCharts";
import type { LeaderboardResponse, LeaderboardRow, OutlierCategory, TaskItem } from "../types";
import {
  buildAgentCopyText,
  craftSourceLabel,
  engineGroupKey,
  formatBadgeLabel,
  formatContextSlots,
  formatMinutes,
  formatUSD,
  formatWh,
  friendlyModelName,
  inferenceColor,
  resolveEngineFilter,
  sceneFriendlyName,
  sceneFriendlyShort,
} from "../types";

interface Props {
  onOpenRun: (id: string) => void;
  onOpenArena: (task: string) => void;
}

type SortKey = "score" | "craft" | "rubric" | "speed" | "fps" | "efficiency";

function sortRows(rows: LeaderboardRow[], sortBy: SortKey): LeaderboardRow[] {
  if (sortBy === "score") return rows;
  return [...rows].sort((a, b) => {
    if (Boolean(a.is_reality) !== Boolean(b.is_reality)) return a.is_reality ? -1 : 1;
    switch (sortBy) {
      case "craft": {
        const av = a.score_craft ?? -1;
        const bv = b.score_craft ?? -1;
        if (bv !== av) return bv - av;
        return b.score - a.score;
      }
      case "rubric": {
        const av = a.avg_judge_score ?? -1;
        const bv = b.avg_judge_score ?? -1;
        if (bv !== av) return bv - av;
        return b.score - a.score;
      }
      case "speed": {
        const av = a.avg_wall_s > 0 ? a.avg_wall_s : Number.POSITIVE_INFINITY;
        const bv = b.avg_wall_s > 0 ? b.avg_wall_s : Number.POSITIVE_INFINITY;
        if (av !== bv) return av - bv;
        return b.score - a.score;
      }
      case "fps": {
        const av = a.avg_fps ?? -1;
        const bv = b.avg_fps ?? -1;
        if (bv !== av) return bv - av;
        return b.score - a.score;
      }
      case "efficiency": {
        const av = a.avg_cost_usd && a.avg_cost_usd > 0 ? a.avg_cost_usd : a.avg_energy_wh || Number.POSITIVE_INFINITY;
        const bv = b.avg_cost_usd && b.avg_cost_usd > 0 ? b.avg_cost_usd : b.avg_energy_wh || Number.POSITIVE_INFINITY;
        if (av !== bv) return av - bv;
        return b.score - a.score;
      }
      default:
        return b.score - a.score;
    }
  });
}

function SceneThumbImg({
  src,
  alt,
  fallback,
}: {
  src: string;
  alt: string;
  fallback: React.ReactNode;
}) {
  const [broken, setBroken] = useState(false);
  if (broken) return <>{fallback}</>;
  return (
    <img
      className="scene-thumb-img"
      src={src}
      alt={alt}
      loading="lazy"
      decoding="async"
      onError={() => setBroken(true)}
    />
  );
}

export function Leaderboard({ onOpenRun, onOpenArena }: Props) {
  const [tasks, setTasks] = useState<TaskItem[]>([]);
  const [task, setTask] = useState("");
  const [engineFilter, setEngineFilter] = useState("");
  const [sortBy, setSortBy] = useState<SortKey>("score");
  const [valuePreset, setValuePreset] = useState<40 | 55 | 75>(55);
  const [spendBasis, setSpendBasis] = useState<"all" | "electricity" | "billed">("all");
  const [allStacks, setAllStacks] = useState(false);
  const [includeIncomplete, setIncludeIncomplete] = useState(false);
  const [search, setSearch] = useState("");
  const [data, setData] = useState<LeaderboardResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [copiedKey, setCopiedKey] = useState("");
  const leaderboardReqSeqRef = useRef(0);

  function copyRecipeForAgent(key: string, text: string) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).catch(() => {});
    }
    setCopiedKey(key);
    window.setTimeout(() => {
      setCopiedKey((cur) => (cur === key ? "" : cur));
    }, 2000);
  }

  useEffect(() => {
    fetch("/api/v1/tasks?suite=2.0")
      .then((r) => r.json())
      .then((d) => setTasks(d.tasks || []))
      .catch(() => {});
  }, []);

  useEffect(() => {
    const reqSeq = ++leaderboardReqSeqRef.current;
    const controller = new AbortController();
    let cancelled = false;
    const isCurrent = () => !cancelled && reqSeq === leaderboardReqSeqRef.current;

    setLoading(true);
    const params = new URLSearchParams();
    params.set("suite", "2.0");
    if (task) params.set("task", task);
    if (!allStacks) params.set("best_per_model", "1");
    if (!includeIncomplete) params.set("complete", "1");
    fetch(`/api/v1/leaderboard?${params.toString()}`, { signal: controller.signal })
      .then((r) => r.json())
      .then((d: LeaderboardResponse) => {
        if (isCurrent()) {
          const nextEngines = new Set(
            (d?.rows || [])
              .filter((r) => !r.is_reality)
              .map((r) => (r.recipe?.engine || "").trim().toLowerCase())
              .filter(Boolean),
          );
          setEngineFilter((cur) => (cur && !nextEngines.has(cur.toLowerCase()) ? "" : cur));
          setData(d);
        }
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (isCurrent()) {
          setData(null);
        }
      })
      .finally(() => {
        if (isCurrent()) {
          setLoading(false);
        }
      });

    return () => {
      cancelled = true;
      controller.abort();
    };
  }, [task, allStacks, includeIncomplete]);

  const rawRows = data?.rows || [];

  const availableEngines = useMemo(() => {
    const set = new Set<string>();
    for (const r of rawRows) {
      if (r.is_reality) continue;
      const eng = (r.recipe?.engine || "").trim();
      if (eng) set.add(eng);
    }
    return Array.from(set).sort();
  }, [rawRows]);

  const effectiveEngineFilter = useMemo(
    () => resolveEngineFilter(engineFilter, availableEngines),
    [engineFilter, availableEngines],
  );

  const colorByStack = useMemo(() => {
    const aiRows = rawRows.filter((r) => !r.is_reality);
    const providers = new Set(aiRows.map((r) => r.provider || "Other"));
    const withRecipe = aiRows.filter((r) => Boolean(r.recipe)).length;
    return withRecipe > 0 && (providers.size <= 1 || withRecipe >= aiRows.length / 2);
  }, [rawRows]);

  const rows = useMemo(() => {
    const filtered = rawRows.filter((r) => {
      if (effectiveEngineFilter && !r.is_reality) {
        if ((r.recipe?.engine || "").trim().toLowerCase() !== effectiveEngineFilter.toLowerCase()) {
          return false;
        }
      }
      if (!search.trim()) return true;
      const q = search.toLowerCase();
      return (
        friendlyModelName(r.model, r.effort, r.recipe?.model).toLowerCase().includes(q) ||
        r.model.toLowerCase().includes(q) ||
        (r.provider || "").toLowerCase().includes(q) ||
        (r.harness || "").toLowerCase().includes(q) ||
        (r.recipe?.badge || "").toLowerCase().includes(q) ||
        (r.recipe?.engine || "").toLowerCase().includes(q) ||
        (r.recipe?.weights_quant || "").toLowerCase().includes(q) ||
        (r.recipe?.kv_quant || "").toLowerCase().includes(q) ||
        (r.recipe?.hardware_gpus || "").toLowerCase().includes(q)
      );
    });
    return sortRows(filtered, sortBy);
  }, [rawRows, effectiveEngineFilter, search, sortBy]);

  const isMultiScene = task === "";
  const scenesDenom = data?.scenes_total ?? 5;
  const hasAnyRecipe = rows.some((r) => Boolean(r.recipe));
  const hasAnyJudge = rows.some((r) => (r.avg_judge_score ?? 0) > 0 || (r.judge_count ?? 0) > 0);
  const hasAnyScreenshots = rows.some(
    (r) => !r.is_reality && (r.scene_scores || []).some((sc) => Boolean(sc.screenshot_url)),
  );
  const hasAnyAIRows = rows.some((r) => !r.is_reality);

  const categoryById = useMemo(() => {
    const m = new Map<string, OutlierCategory>();
    for (const c of data?.categories || []) {
      m.set(c.id, c);
    }
    return m;
  }, [data?.categories]);

  const hasCategories = (data?.categories || []).some((c) => (c.winners || []).length > 0);

  return (
    <div>
      <div className="header-row">
        <div>
          <h1>Can AI Code Look Like Real Video?</h1>
          <p className="subtitle">
            Suite v2.0 (scoring v2.2) ranks models and open-weight stacks across 5 zero-asset 3D cinema scenes — Gate 1,600 · Rendering 400 · Visual Craft 6,200 · Reality Test 400 · Delivery Speed 600 · Cost Efficiency 800.
          </p>
        </div>
        <button className="btn primary" onClick={() => onOpenArena(task)}>
          Compare Two Videos →
        </button>
      </div>

      {!loading && data?.provisional && (
        <div className="provisional-banner" role="status">
          <div>
            <strong>Provisional Leaderboard</strong>
            {" — "}
            {data.provisional_reason || "Scores reflect partial judging or uncalibrated cross-judge cohorts."}
          </div>
          {data.judge_models && data.judge_models.length > 0 && (
            <div className="muted mono" style={{ fontSize: 11.5 }}>
              Judges: {data.judge_models.map((jm) => friendlyModelName(jm)).join(" · ")}
            </div>
          )}
        </div>
      )}

      {!loading && hasCategories && (
        <div className="outlier-strip-wrap">
          <div className="outlier-strip-head">
            <strong style={{ fontSize: 13 }}>Outlier Category Winners</strong>
            <span className="muted" style={{ fontSize: 11.5 }}>
              Zero extra index points · computed across all configurations before best-per-model collapse
            </span>
          </div>
          <div className="outlier-strip">
            {(() => {
              const overall = categoryById.get("overall");
              const craft = categoryById.get("visual_craft");
              const valueCat = categoryById.get(`value_${valuePreset}`);
              const spendId =
                spendBasis === "electricity"
                  ? "lowest_spend_electricity"
                  : spendBasis === "billed"
                    ? "lowest_spend_billed"
                    : "lowest_spend";
              const spendCat = categoryById.get(spendId);
              const fastScene = categoryById.get("fastest_scene");
              const fastSuite = categoryById.get("fastest_suite");
              const bestLocal = categoryById.get("best_local");
              const bestOpen = categoryById.get("best_open_weights");

              const renderWinner = (
                cat: OutlierCategory | undefined,
                fmtMetric: (w: OutlierCategory["winners"][number]) => string,
                fmtSub: (w: OutlierCategory["winners"][number]) => string,
              ) => {
                const w = cat?.winners?.[0];
                if (!w) return <span className="muted">No eligible winner yet</span>;
                const extraTies = (cat?.winners?.length || 0) - 1;
                return (
                  <button
                    type="button"
                    className="outlier-winner-btn"
                    onClick={() => w.latest_run_id && onOpenRun(w.latest_run_id)}
                  >
                    <div className="outlier-winner-name">
                      {friendlyModelName(w.model, w.effort)}
                      {extraTies > 0 && <span className="muted"> +{extraTies} tied</span>}
                    </div>
                    <div className="outlier-winner-metric">{fmtMetric(w)}</div>
                    <div className="outlier-winner-sub">{fmtSub(w)}</div>
                  </button>
                );
              };

              return (
                <>
                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Overall</span>
                      {overall?.provisional && <span className="badge warn">Provisional</span>}
                    </div>
                    {renderWinner(
                      overall,
                      (w) => `${w.score.toLocaleString()} / 10,000`,
                      (w) => [w.harness, w.avg_cost_usd ? `${formatUSD(w.avg_cost_usd)}/scene` : ""].filter(Boolean).join(" · "),
                    )}
                  </div>

                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Visual Craft</span>
                      {craft?.provisional && <span className="badge warn">Provisional</span>}
                    </div>
                    {renderWinner(
                      craft,
                      (w) => `${w.score_craft.toLocaleString()} / 6,200`,
                      (w) => (w.avg_judge_score !== undefined ? `Rubric ${w.avg_judge_score.toFixed(1)}/100 · ${w.harness}` : w.harness),
                    )}
                  </div>

                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Best Value</span>
                      <div className="outlier-preset-row" aria-label="Value quality presets">
                        {([40, 55, 75] as const).map((p) => (
                          <button
                            key={p}
                            type="button"
                            className={`outlier-preset-btn ${valuePreset === p ? "active" : ""}`}
                            onClick={() => setValuePreset(p)}
                          >
                            ≥{p}
                          </button>
                        ))}
                      </div>
                    </div>
                    {renderWinner(
                      valueCat,
                      (w) => `${formatUSD(w.avg_cost_usd)}/scene (${formatUSD(w.total_cost_usd)} suite)`,
                      (w) =>
                        `Craft ${(w.mean_craft_q ?? w.avg_judge_score ?? 0).toFixed(1)} · ${valueCat?.pareto_count ?? 0} on Pareto`,
                    )}
                  </div>

                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Lowest Spend</span>
                      <div className="outlier-preset-row" aria-label="Spend basis">
                        {(
                          [
                            ["all", "All"],
                            ["electricity", "Elec"],
                            ["billed", "API"],
                          ] as const
                        ).map(([k, lbl]) => (
                          <button
                            key={k}
                            type="button"
                            className={`outlier-preset-btn ${spendBasis === k ? "active" : ""}`}
                            onClick={() => setSpendBasis(k)}
                          >
                            {lbl}
                          </button>
                        ))}
                      </div>
                    </div>
                    {renderWinner(
                      spendCat,
                      (w) => `${formatUSD(w.avg_cost_usd)}/scene (${formatUSD(w.total_cost_usd)} total)`,
                      (w) =>
                        [
                          w.total_energy_wh ? `⚡ ${formatWh(w.total_energy_wh)}` : w.cost_basis || "",
                          w.mean_craft_q ? `Craft ${w.mean_craft_q.toFixed(1)}` : "",
                        ]
                          .filter(Boolean)
                          .join(" · "),
                    )}
                  </div>

                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Fastest Scene / Suite</span>
                    </div>
                    {renderWinner(
                      fastScene,
                      (w) => `${formatMinutes(w.avg_wall_s || 0)}/scene`,
                      (w) =>
                        fastSuite?.winners?.[0]
                          ? `Suite: ${friendlyModelName(fastSuite.winners[0].model)} (${formatMinutes(fastSuite.winners[0].suite_wall_s || 0)} · ${fastSuite.winners[0].throughput_per_hour?.toFixed(1)}/hr)`
                          : [w.max_wall_s ? `slowest ${formatMinutes(w.max_wall_s)}` : "", w.mean_craft_q ? `Craft ${w.mean_craft_q.toFixed(1)}` : ""]
                              .filter(Boolean)
                              .join(" · "),
                    )}
                  </div>

                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Best Local / Open Weights</span>
                    </div>
                    {bestLocal?.winners?.[0] || bestOpen?.winners?.[0] ? (
                      <div>
                        {bestLocal?.winners?.[0] && (
                          <button
                            type="button"
                            className="outlier-winner-btn"
                            onClick={() => bestLocal.winners[0].latest_run_id && onOpenRun(bestLocal.winners[0].latest_run_id)}
                          >
                            <div className="outlier-winner-name">
                              Local: {friendlyModelName(bestLocal.winners[0].model, bestLocal.winners[0].effort)}
                            </div>
                            <div className="outlier-winner-metric">
                              {bestLocal.winners[0].score.toLocaleString()} pts · {formatUSD(bestLocal.winners[0].avg_cost_usd)}/scene
                            </div>
                          </button>
                        )}
                        {bestOpen?.winners?.[0] && (
                          <div className="outlier-winner-sub" style={{ marginTop: bestLocal?.winners?.[0] ? 4 : 0 }}>
                            Open: {friendlyModelName(bestOpen.winners[0].model, bestOpen.winners[0].effort)} (
                            {bestOpen.winners[0].score.toLocaleString()} pts)
                          </div>
                        )}
                      </div>
                    ) : (
                      <span className="muted">No eligible winner yet</span>
                    )}
                  </div>
                </>
              );
            })()}
          </div>
        </div>
      )}

      <div className="filters">
        <select className="select" value={task} onChange={(e) => setTask(e.target.value)}>
          <option value="">All 5 Scenes (Overall)</option>
          {tasks
            .filter((t) => t.kind === "scene")
            .map((t) => (
              <option key={t.id} value={t.id}>
                {sceneFriendlyName(t.id)}
              </option>
            ))}
        </select>

        {availableEngines.length > 0 && (
          <select className="select" value={effectiveEngineFilter} onChange={(e) => setEngineFilter(e.target.value)}>
            <option value="">All Inference Engines</option>
            {availableEngines.map((eng) => (
              <option key={eng} value={eng}>
                {eng}
              </option>
            ))}
          </select>
        )}

        <select className="select" value={sortBy} onChange={(e) => setSortBy(e.target.value as SortKey)}>
          <option value="score">Rank: Overall Score</option>
          <option value="craft">Sort: Visual Craft (/6,200)</option>
          <option value="rubric">Sort: Visual Rubric (/100)</option>
          <option value="speed">Sort: Fastest Scene</option>
          <option value="fps">Sort: Highest FPS</option>
          <option value="efficiency">Sort: Lowest Spend / Power</option>
        </select>

        <input
          className="input"
          placeholder="Search model, engine, quant, KV, GPU…"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />

        <button
          type="button"
          className={`toggle-pill ${allStacks ? "active" : ""}`}
          onClick={() => setAllStacks((v) => !v)}
          title="Reveal every inference stack and recipe instead of only the top run per model"
        >
          <span>{allStacks ? "✓" : "○"}</span>
          <span>All stacks/recipes</span>
        </button>

        <button
          type="button"
          className={`toggle-pill ${includeIncomplete ? "active" : ""}`}
          onClick={() => setIncludeIncomplete((v) => !v)}
          title="Include partial (<5/5) or non-passing runs"
        >
          <span>{includeIncomplete ? "✓" : "○"}</span>
          <span>Include incomplete</span>
        </button>
      </div>

      {!loading && rows.length > 0 && (
        <AnalyticsCharts rows={rows} isMultiScene={isMultiScene} onOpenRun={onOpenRun} />
      )}

      <div className="card">
        {loading ? (
          <div className="empty-state">Loading Suite v2.0 rankings…</div>
        ) : rows.length === 0 ? (
          <div className="empty-state">
            <div>No Suite v2.0 runs match this filter yet.</div>
            {!includeIncomplete && (
              <button
                type="button"
                className="btn"
                style={{ marginTop: 12 }}
                onClick={() => setIncludeIncomplete(true)}
              >
                Include incomplete runs
              </button>
            )}
          </div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>#</th>
                  <th>Model</th>
                  {hasAnyRecipe && <th>Inference Stack</th>}
                  <th>Score</th>
                  {hasAnyJudge && <th>Visual Rubric</th>}
                  {isMultiScene && <th>{hasAnyScreenshots ? "Scenes & Previews" : "Scenes"}</th>}
                  {!isMultiScene && hasAnyScreenshots && <th>Preview</th>}
                  <th>Human Rating</th>
                  <th>Time · Power</th>
                  <th>Teamwork</th>
                  <th>Smoothness</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {rows.map((r, idx) => {
                  const isV22 = r.scoring_version === "v2.2";
                  const score = r.score ?? 0;
                  const sHuman = r.score_human ?? 0;
                  const sCraft = r.score_craft ?? 0;
                  const sTuring = r.score_turing ?? 0;
                  const sGate = r.score_gate ?? 0;
                  const sPerf = r.score_perf ?? 0;
                  const sSpeed = r.score_speed ?? 0;
                  const sEff = r.score_efficiency ?? 0;
                  const craftSrcText = craftSourceLabel(r.craft_source);
                  const craftLabel = craftSrcText ? `Craft (${craftSrcText})` : "Craft";
                  const scoreTip = isV22
                    ? [
                        "scoring v2.2",
                        `Gate ${sGate.toLocaleString()}/1,600`,
                        `Perf ${sPerf.toLocaleString()}/400`,
                        `${craftLabel} ${sCraft.toLocaleString()}/6,200`,
                        `Reality ${sTuring.toLocaleString()}/400`,
                        `Speed ${sSpeed.toLocaleString()}/600`,
                        `Cost ${sEff.toLocaleString()}/800`,
                      ].join(" · ")
                    : [
                        "scoring v1.0",
                        `Gate ${sGate.toLocaleString()}/2,500`,
                        `Perf ${sPerf.toLocaleString()}/1,500`,
                        `Craft ${sCraft.toLocaleString()}/3,000`,
                        `Turing ${sTuring.toLocaleString()}/3,000`,
                      ].join(" · ");
                  const foolRate = r.fooling_rate ?? 0;
                  const foolN = r.fooling_total ?? r.reality_votes ?? 0;
                  const scDone = r.scenes_completed ?? 0;
                  const scTotal = r.scenes_total ?? scenesDenom;
                  const scPassed = r.scenes_passed ?? (r.scene_scores || []).filter((sc) => sc.completed && sc.passed).length;
                  const timePowerParts: string[] = [];
                  if (r.has_cost && r.avg_cost_usd) {
                    timePowerParts.push(`${formatUSD(r.avg_cost_usd)}/scene`);
                  }
                  if (r.has_energy && r.avg_energy_wh) timePowerParts.push(`⚡ ${formatWh(r.avg_energy_wh)}`);
                  if (r.suite_wall_verified && r.throughput_per_hour) {
                    timePowerParts.push(`${r.throughput_per_hour.toFixed(1)}/hr batch`);
                  }
                  const dotColor = inferenceColor(r, colorByStack, idx);
                  const displayRank = sortBy === "score" ? r.rank : idx + 1;
                  const isTiedRank = sortBy === "score" && (r.rank_worst ?? r.rank) > (r.rank_best ?? r.rank);
                  const hasBounds = isV22 && r.score_high !== undefined && r.score_low !== undefined && r.score_high > r.score_low;
                  const visibleBadges = (r.badges || []).filter(
                    (b) => b === "overall" || b === "visual_craft" || b === "value_55" || b === "lowest_spend" || b === "fastest_scene" || b === "fastest_suite" || b === "best_local" || b === "pareto_frontier",
                  );

                  return (
                    <tr key={`${r.system_key}:${r.suite_version || ""}:${r.task}`} className={r.is_reality ? "reality-row" : ""}>
                      <td className="mono">
                        {r.is_reality ? (
                          <span className="badge accent">REAL</span>
                        ) : (
                          <strong title={isTiedRank ? `Tied rank #${r.rank_best}–#${r.rank_worst}` : undefined}>
                            {isTiedRank ? `T#${displayRank}` : `#${displayRank}`}
                          </strong>
                        )}
                      </td>

                      <td>
                        <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap" }}>
                          <span
                            className="aa-dot"
                            style={{ background: dotColor }}
                            title={colorByStack ? engineGroupKey(r) : r.provider || "AI"}
                          />
                          <strong>
                            {r.is_reality ? "Real Camera Video" : friendlyModelName(r.model, r.effort, r.recipe?.model)}
                          </strong>
                          {r.is_local && <span className="badge good">Local</span>}
                          {!r.is_reality && r.is_open_weights && !r.is_local && <span className="badge cyan">Open Weights</span>}
                          {!r.is_reality && isV22 && r.provisional && (
                            <span
                              className="badge warn"
                              title={
                                (r.exclusion_reasons || []).length > 0
                                  ? `Provisional (${r.exclusion_reasons!.join(", ")})`
                                  : "Provisional cross-judge panel"
                              }
                            >
                              Provisional
                            </span>
                          )}
                        </div>
                        <div className="muted">
                          {r.is_reality
                            ? "Ground truth (outside competition)"
                            : [r.provider || "AI", r.harness].filter(Boolean).join(" · ")}
                        </div>
                        {!r.is_reality && visibleBadges.length > 0 && (
                          <div className="row-badges">
                            {visibleBadges.slice(0, 4).map((b) => (
                              <span key={b} className={`row-badge-pill ${b === "pareto_frontier" ? "pareto" : ""}`}>
                                {formatBadgeLabel(b)}
                              </span>
                            ))}
                          </div>
                        )}
                      </td>

                      {hasAnyRecipe && (
                        <td className="recipe-cell">
                          {r.recipe ? (
                            <div>
                              <div className="recipe-badge-line" title={r.recipe.id}>
                                {r.recipe.badge ||
                                  [r.recipe.engine, r.recipe.weights_quant, r.recipe.kv_quant ? `${r.recipe.kv_quant.toUpperCase()} KV` : ""]
                                    .filter(Boolean)
                                    .join(" · ") ||
                                  r.recipe.id}
                              </div>
                              <div className="muted" style={{ fontSize: 11.5 }}>
                                {[
                                  r.recipe.hardware_gpus,
                                  formatContextSlots(r.recipe.context_window, r.recipe.parallel_slots) !== "—"
                                    ? formatContextSlots(r.recipe.context_window, r.recipe.parallel_slots)
                                    : "",
                                ]
                                  .filter(Boolean)
                                  .join(" · ")}
                              </div>
                              <div className="recipe-actions">
                                <button
                                  type="button"
                                  className="recipe-mini-btn"
                                  onClick={() => copyRecipeForAgent(r.system_key, buildAgentCopyText(r.recipe!))}
                                  title="Copy reproducible setup prompt for your coding agent"
                                >
                                  {copiedKey === r.system_key ? "✓ Copied" : "Copy Prompt"}
                                </button>
                                {r.recipe.recipe_card_url && (
                                  <a
                                    className="recipe-mini-link"
                                    href={r.recipe.recipe_card_url}
                                    target="_blank"
                                    rel="noreferrer"
                                  >
                                    Card ↗
                                  </a>
                                )}
                              </div>
                            </div>
                          ) : (
                            <span className="muted">—</span>
                          )}
                        </td>
                      )}

                      <td className="score-cell">
                        <div className="score-main">
                          <span className="score-num" style={r.is_reality ? { color: "var(--accent)" } : undefined}>
                            {score.toLocaleString()}
                          </span>
                          <span className="score-max">/ 10,000</span>
                        </div>
                        <div
                          className="score-bar"
                          title={scoreTip}
                        >
                          {isV22 ? (
                            <>
                              <div className="seg-gate" style={{ width: `${(sGate / 10000) * 100}%` }} />
                              <div className="seg-perf" style={{ width: `${(sPerf / 10000) * 100}%` }} />
                              <div className="seg-craft" style={{ width: `${(sCraft / 10000) * 100}%` }} />
                              {sTuring > 0 && (
                                <div className="seg-turing" style={{ width: `${(sTuring / 10000) * 100}%` }} />
                              )}
                              {sSpeed > 0 && (
                                <div className="seg-speed" style={{ width: `${(sSpeed / 10000) * 100}%` }} />
                              )}
                              {sEff > 0 && (
                                <div className="seg-eff" style={{ width: `${(sEff / 10000) * 100}%` }} />
                              )}
                            </>
                          ) : (
                            <>
                              <div className="seg-human" style={{ width: `${(sHuman / 10000) * 100}%` }} />
                              <div className="seg-gate" style={{ width: `${(sGate / 10000) * 100}%` }} />
                              <div className="seg-perf" style={{ width: `${(sPerf / 10000) * 100}%` }} />
                            </>
                          )}
                        </div>
                        {!r.is_reality && isV22 && (
                          <div className="muted" style={{ fontSize: 10.5, marginTop: 3 }}>
                            {[
                              `G ${sGate}`,
                              `P ${sPerf}`,
                              `C ${sCraft}${craftSrcText ? ` (${craftSrcText})` : ""}`,
                              sTuring > 0 ? `T ${sTuring}` : "",
                              `S ${sSpeed}`,
                              `E ${sEff}`,
                            ]
                              .filter(Boolean)
                              .join(" · ")}
                            {hasBounds && (
                              <span className="mono" style={{ display: "block", color: "var(--warn)" }}>
                                Bounds {r.score_low!.toLocaleString()}–{r.score_high!.toLocaleString()}
                              </span>
                            )}
                          </div>
                        )}
                      </td>

                      {hasAnyJudge && (
                        <td>
                          {r.is_reality ? (
                            <span className="badge accent">100 / 100</span>
                          ) : (r.judge_count ?? 0) > 0 || (r.avg_judge_score ?? 0) > 0 ? (
                            <div>
                              <strong className="mono" style={{ fontSize: 15 }}>
                                {(r.avg_judge_score ?? 0).toFixed(1)}
                              </strong>
                              <span className="muted"> / 100</span>
                              <div className="muted" style={{ fontSize: 11 }}>
                                {r.judge_models && r.judge_models.length > 1
                                  ? `${r.judge_models.length} judges (mixed)`
                                  : r.judge_model
                                    ? friendlyModelName(r.judge_model)
                                    : "AI Rubric"}
                                {isV22 && r.judge_count !== undefined && scTotal > 0 ? ` · ${r.judge_count}/${scTotal}` : ""}
                              </div>
                            </div>
                          ) : (
                            <span className="muted">{isV22 && r.judge_status === "pending" ? "Pending" : "—"}</span>
                          )}
                        </td>
                      )}

                      {isMultiScene && (
                        <td className="coverage-cell">
                          {hasAnyScreenshots && !r.is_reality ? (
                            <div className="scene-strip">
                              {(r.scene_scores || []).map((sc) => {
                                const cls = !sc.completed
                                  ? "missing"
                                  : !sc.evaluated
                                    ? "pending"
                                    : sc.passed
                                      ? "done"
                                      : "fail";
                                const tipParts = [sceneFriendlyName(sc.id)];
                                if (sc.completed) {
                                  tipParts.push(`${sc.score.toLocaleString()} pts`);
                                  if ((sc.score_craft ?? 0) > 0 || sc.craft_source) {
                                    const srcNote = craftSourceLabel(sc.craft_source);
                                    tipParts.push(`Craft ${(sc.score_craft ?? 0).toLocaleString()}${srcNote ? ` (${srcNote})` : ""}`);
                                  }
                                  if ((sc.score_speed ?? 0) > 0 || (sc.score_efficiency ?? 0) > 0) {
                                    tipParts.push(`Speed ${(sc.score_speed ?? 0).toLocaleString()} · Cost ${(sc.score_efficiency ?? 0).toLocaleString()}`);
                                  }
                                  if ((sc.judge_score ?? 0) > 0) tipParts.push(`Rubric ${sc.judge_score!.toFixed(1)}/100`);
                                  if (sc.avg_fps) tipParts.push(`${Math.round(sc.avg_fps)} fps`);
                                  if (sc.wall_s) tipParts.push(formatMinutes(sc.wall_s));
                                  if (!sc.evaluated) tipParts.push("Pending evaluation");
                                  else if (!sc.passed) tipParts.push(sc.failure_reason ? `Failed: ${sc.failure_reason}` : "Failed checks");
                                } else {
                                  tipParts.push("not tested yet");
                                }
                                const fallback = (
                                  <span className="scene-thumb-placeholder">
                                    {sc.completed ? (sc.passed ? "✓" : "✕") : "—"}
                                  </span>
                                );
                                return (
                                  <button
                                    key={sc.id}
                                    type="button"
                                    className={`scene-thumb-card ${cls}`}
                                    title={tipParts.join(" · ")}
                                    onClick={() => {
                                      if (sc.completed && sc.run_id) {
                                        onOpenRun(sc.run_id);
                                      } else {
                                        setTask(sc.id);
                                      }
                                    }}
                                  >
                                    <span className="scene-thumb-frame">
                                      {sc.screenshot_url ? (
                                        <SceneThumbImg
                                          src={sc.screenshot_url}
                                          alt={`${friendlyModelName(r.model, r.effort, r.recipe?.model)} — ${sceneFriendlyName(sc.id)}`}
                                          fallback={fallback}
                                        />
                                      ) : (
                                        fallback
                                      )}
                                    </span>
                                    <span className="scene-thumb-foot">
                                      <span>{sceneFriendlyShort(sc.id, sc.label)}</span>
                                      {(sc.judge_score ?? 0) > 0 && (
                                        <span className="scene-chip-pts">{Math.round(sc.judge_score!)}</span>
                                      )}
                                    </span>
                                  </button>
                                );
                              })}
                            </div>
                          ) : (
                            <div className="scene-chips">
                              {(r.scene_scores || []).map((sc) => {
                                const cls = r.is_reality
                                  ? "reality"
                                  : !sc.completed
                                    ? "missing"
                                    : !sc.evaluated
                                      ? "pending"
                                      : sc.passed
                                        ? "done"
                                        : "fail";
                                const tipParts = [sceneFriendlyName(sc.id)];
                                if (sc.completed) {
                                  tipParts.push(`${sc.score.toLocaleString()} pts`);
                                  if (!r.is_reality && ((sc.score_craft ?? 0) > 0 || sc.craft_source)) {
                                    const srcNote = craftSourceLabel(sc.craft_source);
                                    tipParts.push(`Craft ${(sc.score_craft ?? 0).toLocaleString()}${srcNote ? ` (${srcNote})` : ""}`);
                                  }
                                  if (!r.is_reality && ((sc.score_speed ?? 0) > 0 || (sc.score_efficiency ?? 0) > 0)) {
                                    tipParts.push(`Speed ${(sc.score_speed ?? 0).toLocaleString()} · Cost ${(sc.score_efficiency ?? 0).toLocaleString()}`);
                                  }
                                  if ((sc.judge_score ?? 0) > 0) tipParts.push(`Rubric ${sc.judge_score!.toFixed(1)}/100`);
                                  if (sc.avg_fps) tipParts.push(`${Math.round(sc.avg_fps)} fps`);
                                  if (sc.wall_s) tipParts.push(formatMinutes(sc.wall_s));
                                  if (!r.is_reality) {
                                    if (!sc.evaluated) tipParts.push("Pending evaluation");
                                    else if (!sc.passed) tipParts.push(sc.failure_reason ? `Failed: ${sc.failure_reason}` : "Failed checks");
                                  }
                                } else {
                                  tipParts.push("not tested yet");
                                }
                                return (
                                  <button
                                    key={sc.id}
                                    type="button"
                                    className={`scene-chip ${cls}`}
                                    title={tipParts.join(" · ")}
                                    onClick={() => {
                                      if (r.is_reality) return;
                                      if (sc.completed && sc.run_id) {
                                        onOpenRun(sc.run_id);
                                      } else {
                                        setTask(sc.id);
                                      }
                                    }}
                                  >
                                    <span>{sceneFriendlyShort(sc.id, sc.label)}</span>
                                    {!r.is_reality && (sc.judge_score ?? 0) > 0 && (
                                      <span className="scene-chip-pts">{Math.round(sc.judge_score!)}</span>
                                    )}
                                  </button>
                                );
                              })}
                            </div>
                          )}
                          {!r.is_reality && scTotal > 0 && (
                            <div className="muted" style={{ marginTop: 4 }}>
                              {scPassed} passed · {scDone}/{scTotal} completed
                            </div>
                          )}
                        </td>
                      )}

                      {!isMultiScene && hasAnyScreenshots && (
                        <td>
                          {(() => {
                            const sc = (r.scene_scores || [])[0];
                            if (r.is_reality || !sc?.screenshot_url) {
                              return <span className="muted">—</span>;
                            }
                            return (
                              <button
                                type="button"
                                className="single-scene-thumb"
                                title={`Open ${friendlyModelName(r.model, r.effort, r.recipe?.model)} — ${sceneFriendlyName(sc.id)}`}
                                onClick={() => sc.run_id && onOpenRun(sc.run_id)}
                              >
                                <SceneThumbImg
                                  src={sc.screenshot_url}
                                  alt={`${friendlyModelName(r.model, r.effort, r.recipe?.model)} — ${sceneFriendlyName(sc.id)}`}
                                  fallback={<span className="scene-thumb-placeholder">—</span>}
                                />
                              </button>
                            );
                          })()}
                        </td>
                      )}

                      <td>
                        {r.is_reality ? (
                          <span className="badge accent">5.0 / 5</span>
                        ) : (r.tier_votes ?? 0) > 0 ? (
                          <div>
                            <strong>{(r.avg_realism_tier ?? 0).toFixed(1)} / 5</strong>
                            <div className="muted">
                              {foolN > 0 ? `${foolRate.toFixed(0)}% real` : `${r.tier_votes} ratings`}
                            </div>
                          </div>
                        ) : r.votes > 0 ? (
                          <div>
                            <strong>{r.wins}W–{r.losses}L</strong>
                            <div className="muted">head-to-head</div>
                          </div>
                        ) : (
                          <span className="muted">Not rated yet</span>
                        )}
                      </td>

                      <td>
                        {r.is_reality ? (
                          <span className="muted">—</span>
                        ) : (
                          <div>
                            <div>
                              <strong>{formatMinutes(r.avg_wall_s)}</strong>
                            </div>
                            <div className="muted">
                              {timePowerParts.length > 0 ? timePowerParts.join(" · ") : "—"}
                            </div>
                          </div>
                        )}
                      </td>

                      <td>
                        {r.is_reality ? (
                          <span className="muted">—</span>
                        ) : (r.max_parallel_subagents ?? 0) > 0 ? (
                          <div>
                            <strong>{r.max_parallel_subagents} helpers</strong>
                            <div className="muted">
                              {r.parallel_speedup && r.parallel_speedup > 1.15
                                ? `${r.parallel_speedup.toFixed(1)}× speedup`
                                : r.avg_modular_files
                                  ? `${Math.round(r.avg_modular_files)} modules`
                                  : "modular"}
                            </div>
                          </div>
                        ) : (
                          <span className="muted">Single agent</span>
                        )}
                      </td>

                      <td>
                        {r.is_reality ? (
                          <span className="badge good">Smooth</span>
                        ) : r.avg_fps ? (
                          <span className={`badge ${r.is_realtime ? "good" : ""}`}>
                            {Math.round(r.avg_fps)} fps
                          </span>
                        ) : (
                          <span className="muted">—</span>
                        )}
                      </td>

                      <td>
                        {!r.is_reality && r.latest_run_id && (
                          <button className="btn" onClick={() => onOpenRun(r.latest_run_id)}>
                            Watch →
                          </button>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
        {!loading && rows.length > 0 && !hasAnyAIRows && !includeIncomplete && (
          <div className="empty-state" style={{ padding: "18px 24px", borderTop: "1px solid var(--border)" }}>
            <div className="muted">No complete 5/5 passing AI runs match this filter yet.</div>
            <button
              type="button"
              className="btn"
              style={{ marginTop: 10 }}
              onClick={() => setIncludeIncomplete(true)}
            >
              Include incomplete runs
            </button>
          </div>
        )}
      </div>
    </div>
  );
}
