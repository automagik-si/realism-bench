import { useEffect, useMemo, useRef, useState } from "react";
import { AnalyticsCharts } from "../components/AnalyticsCharts";
import type { LeaderboardResponse, LeaderboardRow, OutlierCategory, OutlierCategoryWinner, TaskItem } from "../types";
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
  localHardwareComparePerSceneUSD,
  resolveEffectiveVoteCutoff,
  resolveEngineFilter,
  sceneFriendlyName,
  sceneFriendlyShort,
} from "../types";

interface Props {
  voteCutoff?: string;
  onOpenRun: (id: string, voteCutoff?: string) => void;
  onOpenArena: (task: string) => void;
}

type SortKey = "score" | "automation" | "arena" | "craft" | "rubric" | "speed" | "fps" | "efficiency" | "energy";

function sortRows(rows: LeaderboardRow[], sortBy: SortKey, automationOnly: boolean): LeaderboardRow[] {
  const effectiveSort: SortKey = automationOnly && sortBy === "score" ? "automation" : sortBy;
  if (effectiveSort === "score") return rows;
  return [...rows].sort((a, b) => {
    if (Boolean(a.is_reality) !== Boolean(b.is_reality)) return a.is_reality ? -1 : 1;
    switch (effectiveSort) {
      case "automation": {
        const av = a.score_automation ?? a.score;
        const bv = b.score_automation ?? b.score;
        if (bv !== av) return bv - av;
        return a.system_key.localeCompare(b.system_key);
      }
      case "arena": {
        const aHas = (a.votes ?? 0) > 0;
        const bHas = (b.votes ?? 0) > 0;
        if (aHas !== bHas) return aHas ? -1 : 1;
        if (b.rating !== a.rating) return b.rating - a.rating;
        if ((b.votes ?? 0) !== (a.votes ?? 0)) return (b.votes ?? 0) - (a.votes ?? 0);
        return a.system_key.localeCompare(b.system_key);
      }
      case "craft": {
        const av = automationOnly ? (a.score_craft_cold ?? a.score_craft ?? -1) : (a.score_craft ?? -1);
        const bv = automationOnly ? (b.score_craft_cold ?? b.score_craft ?? -1) : (b.score_craft ?? -1);
        if (bv !== av) return bv - av;
        return b.score - a.score;
      }
      case "rubric": {
        const av = a.avg_judge_score !== null && a.avg_judge_score !== undefined ? a.avg_judge_score : -1;
        const bv = b.avg_judge_score !== null && b.avg_judge_score !== undefined ? b.avg_judge_score : -1;
        if (bv !== av) return bv - av;
        return b.score - a.score;
      }
      case "speed": {
        const av = (a.avg_wall_s ?? 0) > 0 ? a.avg_wall_s! : Number.POSITIVE_INFINITY;
        const bv = (b.avg_wall_s ?? 0) > 0 ? b.avg_wall_s! : Number.POSITIVE_INFINITY;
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
        // Strictly USD spend — NEVER mix USD with Wh!
        const av = a.has_cost && a.avg_cost_usd && a.avg_cost_usd > 0 ? a.avg_cost_usd : Number.POSITIVE_INFINITY;
        const bv = b.has_cost && b.avg_cost_usd && b.avg_cost_usd > 0 ? b.avg_cost_usd : Number.POSITIVE_INFINITY;
        if (av !== bv) return av - bv;
        return b.score - a.score;
      }
      case "energy": {
        // Strictly Wh electrical energy — separate from USD spend!
        const av = a.has_energy && a.avg_energy_wh && a.avg_energy_wh > 0 ? a.avg_energy_wh : Number.POSITIVE_INFINITY;
        const bv = b.has_energy && b.avg_energy_wh && b.avg_energy_wh > 0 ? b.avg_energy_wh : Number.POSITIVE_INFINITY;
        if (av !== bv) return av - bv;
        return b.score - a.score;
      }
      default:
        return b.score - a.score;
    }
  });
}

function formatWinnerHardwareMeta(w: OutlierCategoryWinner): string {
  const parts: string[] = [];
  if (w.recipe_badge) parts.push(w.recipe_badge);
  if (w.hardware_gpu) parts.push(w.hardware_gpu);
  const ctxSlots = formatContextSlots(w.context_window, w.parallel_slots);
  if (ctxSlots !== "—") parts.push(ctxSlots);
  return parts.join(" · ");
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

export function Leaderboard({ voteCutoff, onOpenRun, onOpenArena }: Props) {
  const [tasks, setTasks] = useState<TaskItem[]>([]);
  const [task, setTask] = useState("");
  const [engineFilter, setEngineFilter] = useState("");
  const [sortBy, setSortBy] = useState<SortKey>("score");
  const [valuePreset, setValuePreset] = useState<40 | 55 | 75>(55);
  const [spendBasis, setSpendBasis] = useState<"all" | "electricity" | "billed" | "hybrid">("all");
  const [allStacks, setAllStacks] = useState(false);
  const [includeIncomplete, setIncludeIncomplete] = useState(false);
  const [realtimeOnly, setRealtimeOnly] = useState(false);
  const [batchOnly, setBatchOnly] = useState(false);
  const [automationOnly, setAutomationOnly] = useState(false);
  const [showPareto, setShowPareto] = useState(false);
  const [hwRateUSDPerHr, setHwRateUSDPerHr] = useState<number>(0);
  const [search, setSearch] = useState("");
  const [data, setData] = useState<LeaderboardResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [copiedKey, setCopiedKey] = useState("");
  const [pinnedVoteCutoff, setPinnedVoteCutoff] = useState<string>(() =>
    resolveEffectiveVoteCutoff(voteCutoff, window.location.search, ""),
  );
  const [refreshNonce, setRefreshNonce] = useState(0);
  const pinnedVoteCutoffRef = useRef(pinnedVoteCutoff);
  pinnedVoteCutoffRef.current = pinnedVoteCutoff;
  const leaderboardReqSeqRef = useRef(0);

  useEffect(() => {
    const explicit = resolveEffectiveVoteCutoff(voteCutoff, window.location.search, "");
    if (explicit && explicit !== pinnedVoteCutoffRef.current) {
      pinnedVoteCutoffRef.current = explicit;
      setPinnedVoteCutoff(explicit);
    }
  }, [voteCutoff]);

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
    if (realtimeOnly) params.set("realtime", "1");
    if (batchOnly) params.set("batch_only", "1");
    const effectiveCutoff = resolveEffectiveVoteCutoff(
      voteCutoff,
      window.location.search,
      pinnedVoteCutoffRef.current,
    );
    if (effectiveCutoff) params.set("vote_cutoff", effectiveCutoff);
    fetch(`/api/v1/leaderboard?${params.toString()}`, { signal: controller.signal })
      .then((r) => r.json())
      .then((d: LeaderboardResponse) => {
        if (isCurrent()) {
          if (!effectiveCutoff && d?.vote_cutoff_at) {
            pinnedVoteCutoffRef.current = d.vote_cutoff_at;
            setPinnedVoteCutoff(d.vote_cutoff_at);
          }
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
  }, [task, allStacks, includeIncomplete, realtimeOnly, batchOnly, voteCutoff, refreshNonce]);

  const activeVoteCutoff = resolveEffectiveVoteCutoff(
    voteCutoff,
    window.location.search,
    pinnedVoteCutoff || data?.vote_cutoff_at || "",
  );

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
        (r.hardware_gpu || "").toLowerCase().includes(q) ||
        (r.recipe?.badge || "").toLowerCase().includes(q) ||
        (r.recipe?.engine || "").toLowerCase().includes(q) ||
        (r.recipe?.weights_quant || "").toLowerCase().includes(q) ||
        (r.recipe?.kv_quant || "").toLowerCase().includes(q) ||
        (r.recipe?.hardware_gpus || "").toLowerCase().includes(q)
      );
    });
    return sortRows(filtered, sortBy, automationOnly);
  }, [rawRows, effectiveEngineFilter, search, sortBy, automationOnly]);

  const isMultiScene = task === "";
  const scenesDenom = data?.scenes_total ?? 5;
  const hasAnyRecipe = rows.some((r) => Boolean(r.recipe) || Boolean(r.hardware_gpu));
  const hasAnyJudge = rows.some(
    (r) => (r.avg_judge_score !== null && r.avg_judge_score !== undefined) || (r.judge_count ?? 0) > 0,
  );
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

  const paretoConfigs = data?.pareto_frontier_configs || [];
  const hasCategories = (data?.categories || []).some((c) => (c.winners || []).length > 0) || paretoConfigs.length > 0;

  // Alternate-sort rank map strictly excluding Reality reference row so AI rows start at #1!
  const altRankByRowKey = useMemo(() => {
    const map = new Map<string, number>();
    let seq = 0;
    for (const r of rows) {
      if (r.is_reality) continue;
      seq += 1;
      map.set(`${r.system_key}:${r.suite_version || ""}:${r.task}`, seq);
    }
    return map;
  }, [rows]);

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

      {!loading && (data?.provisional || (data?.real_control_votes ?? 0) > 0 || data?.vote_cutoff_at) && (
        <div className={data?.provisional ? "provisional-banner" : "evidence-meta-bar"} role="status">
          <div>
            {data?.provisional ? (
              <>
                <strong>Provisional Leaderboard</strong>
                {" — "}
                {data.provisional_reason || "Scores reflect partial judging or uncalibrated cross-judge cohorts."}
              </>
            ) : (
              <strong>Audited Suite 2.0 Snapshot</strong>
            )}
          </div>
          <div className="muted mono" style={{ fontSize: 11.5, display: "flex", gap: 12, flexWrap: "wrap" }}>
            {data?.judge_models && data.judge_models.length > 0 && (
              <span>Judges: {data.judge_models.map((jm) => friendlyModelName(jm)).join(" · ")}</span>
            )}
            {(data?.real_control_votes ?? 0) > 0 && (
              <span>
                Real controls: {(data?.real_control_rate ?? 0).toFixed(0)}% called real ({data?.real_control_votes} verified)
              </span>
            )}
            {data?.vote_cutoff_at && (
              <span style={{ display: "inline-flex", alignItems: "center", gap: 6 }}>
                <span>Vote cutoff: {data.vote_cutoff_at}</span>
                {!voteCutoff && (
                  <button
                    type="button"
                    className="btn-link"
                    style={{ fontSize: 11, padding: "1px 6px" }}
                    onClick={() => {
                      pinnedVoteCutoffRef.current = "";
                      setPinnedVoteCutoff("");
                      setRefreshNonce((n) => n + 1);
                    }}
                    title="Fetch a fresh live vote cutoff snapshot"
                  >
                    Refresh
                  </button>
                )}
              </span>
            )}
          </div>
        </div>
      )}

      {!loading && hasCategories && (
        <div className="outlier-strip-wrap">
          <div className="outlier-strip-head">
            <div>
              <strong style={{ fontSize: 13 }}>Outlier Category Winners</strong>
              <span className="muted" style={{ fontSize: 11.5, marginLeft: 8 }}>
                Zero extra index points · computed across all configurations before best-per-model collapse · requires 5/5 canonical passes
              </span>
            </div>
            {paretoConfigs.length > 0 && (
              <button
                type="button"
                className={`toggle-pill ${showPareto ? "active" : ""}`}
                onClick={() => setShowPareto((v) => !v)}
              >
                <span>{showPareto ? "▾" : "▸"}</span>
                <span>Full Pareto Frontier ({paretoConfigs.length})</span>
              </button>
            )}
          </div>

          {showPareto && paretoConfigs.length > 0 && (
            <div className="pareto-drawer">
              <div className="pareto-drawer-head">
                <strong>Non-Dominated Cost–Craft Pareto Frontier (All Stacks, Including Collapsed)</strong>
                <span className="muted" style={{ fontSize: 11.5 }}>
                  Sorted by documented 5-scene spend ASC · cold Craft shown alongside blended Craft
                </span>
              </div>
              <div className="pareto-list">
                {paretoConfigs.map((w) => {
                  const hwMeta = formatWinnerHardwareMeta(w);
                  const hwEstPerScene = localHardwareComparePerSceneUSD(
                    w.is_local,
                    hwRateUSDPerHr,
                    w.avg_cost_usd || 0,
                    w.avg_wall_s,
                    w.suite_wall_verified,
                    w.suite_wall_s,
                    w.amortized_s,
                  );
                  return (
                    <button
                      key={w.system_key}
                      type="button"
                      className="pareto-item-btn"
                      onClick={() => w.latest_run_id && onOpenRun(w.latest_run_id, activeVoteCutoff || undefined)}
                    >
                      <div className="outlier-winner-name">
                        {friendlyModelName(w.model, w.effort)}
                        {w.cost_basis && <span className="badge" style={{ marginLeft: 6 }}>{w.cost_basis}</span>}
                      </div>
                      <div className="outlier-winner-metric">
                        {formatUSD(w.total_cost_usd)} suite ({formatUSD(w.avg_cost_usd)}/sc) · Craft {w.score_craft.toLocaleString()}
                        {w.score_craft_cold !== undefined && w.score_craft_cold !== w.score_craft
                          ? ` (cold ${w.score_craft_cold.toLocaleString()})`
                          : ""}
                      </div>
                      <div className="outlier-winner-sub">
                        {[
                          w.mean_craft_q !== undefined ? `q ${w.mean_craft_q.toFixed(1)}%` : "",
                          w.avg_judge_score !== null && w.avg_judge_score !== undefined
                            ? `Rubric ${w.avg_judge_score.toFixed(1)}/100`
                            : "",
                          hwMeta,
                          hwEstPerScene > 0 ? `est. ${formatUSD(hwEstPerScene)}/sc @ $${hwRateUSDPerHr}/hr` : "",
                        ]
                          .filter(Boolean)
                          .join(" · ")}
                      </div>
                    </button>
                  );
                })}
              </div>
            </div>
          )}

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
                    : spendBasis === "hybrid"
                      ? "lowest_spend_hybrid"
                      : "lowest_spend";
              const spendCat = categoryById.get(spendId);
              const fastScene = categoryById.get("fastest_scene");
              const fastSuite = categoryById.get("fastest_suite");
              const bestLocal = categoryById.get("best_local");
              const bestOpen = categoryById.get("best_open_weights");

              // Render ALL tied winners (never hide ties behind "+N tied"!)
              const renderWinners = (
                cat: OutlierCategory | undefined,
                fmtMetric: (w: OutlierCategoryWinner) => string,
                fmtSub: (w: OutlierCategoryWinner) => string,
              ) => {
                const winners = cat?.winners || [];
                if (winners.length === 0) return <span className="muted">No eligible 5/5 winner yet</span>;
                return (
                  <div className="outlier-winner-list">
                    {winners.map((w, idx) => {
                      const hwMeta = formatWinnerHardwareMeta(w);
                      const sub = [fmtSub(w), hwMeta].filter(Boolean).join(" · ");
                      return (
                        <button
                          key={`${w.system_key}-${idx}`}
                          type="button"
                          className="outlier-winner-btn"
                          onClick={() => w.latest_run_id && onOpenRun(w.latest_run_id, activeVoteCutoff || undefined)}
                        >
                          <div className="outlier-winner-name">
                            {winners.length > 1 && <span className="badge" style={{ marginRight: 5 }}>TIE</span>}
                            {friendlyModelName(w.model, w.effort)}
                          </div>
                          <div className="outlier-winner-metric">{fmtMetric(w)}</div>
                          {sub && <div className="outlier-winner-sub">{sub}</div>}
                        </button>
                      );
                    })}
                  </div>
                );
              };

              return (
                <>
                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Overall</span>
                      {overall?.provisional && <span className="badge warn">Provisional</span>}
                    </div>
                    {renderWinners(
                      overall,
                      (w) => `${w.score.toLocaleString()} / 10,000`,
                      (w) =>
                        [
                          w.harness,
                          w.score_craft_cold !== undefined ? `Cold Craft ${w.score_craft_cold.toLocaleString()}` : "",
                          w.avg_cost_usd ? `${formatUSD(w.avg_cost_usd)}/sc` : "",
                        ]
                          .filter(Boolean)
                          .join(" · "),
                    )}
                  </div>

                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Visual Craft</span>
                      {craft?.provisional && <span className="badge warn">Provisional</span>}
                    </div>
                    {renderWinners(
                      craft,
                      (w) =>
                        `${w.score_craft.toLocaleString()} / 6,200` +
                        (w.score_craft_cold !== undefined && w.score_craft_cold !== w.score_craft
                          ? ` (cold ${w.score_craft_cold.toLocaleString()})`
                          : ""),
                      (w) =>
                        [
                          w.mean_craft_q !== undefined ? `q ${w.mean_craft_q.toFixed(1)}%` : "",
                          w.avg_judge_score !== null && w.avg_judge_score !== undefined
                            ? `Rubric ${w.avg_judge_score.toFixed(1)}/100`
                            : "",
                          w.harness,
                        ]
                          .filter(Boolean)
                          .join(" · "),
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
                    {renderWinners(
                      valueCat,
                      (w) => `${formatUSD(w.avg_cost_usd)}/sc (${formatUSD(w.total_cost_usd)} suite)`,
                      (w) =>
                        [
                          w.mean_craft_q !== undefined ? `q ${w.mean_craft_q.toFixed(1)}%` : "",
                          w.score_craft_cold !== undefined ? `Cold ${w.score_craft_cold.toLocaleString()}` : "",
                          `${valueCat?.pareto_count ?? paretoConfigs.length} on Pareto`,
                        ]
                          .filter(Boolean)
                          .join(" · "),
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
                            ["billed", "Billed"],
                            ["hybrid", "Hybrid"],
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
                    {renderWinners(
                      spendCat,
                      (w) => `${formatUSD(w.avg_cost_usd)}/sc (${formatUSD(w.total_cost_usd)} suite)`,
                      (w) => {
                        const estRate = localHardwareComparePerSceneUSD(
                          w.is_local,
                          hwRateUSDPerHr,
                          w.avg_cost_usd || 0,
                          w.avg_wall_s,
                          w.suite_wall_verified,
                          w.suite_wall_s,
                          w.amortized_s,
                        );
                        return [
                          w.cost_basis || "",
                          w.total_energy_wh ? `⚡ ${formatWh(w.total_energy_wh)}` : "",
                          w.mean_craft_q !== undefined ? `q ${w.mean_craft_q.toFixed(1)}%` : "",
                          estRate > 0 ? `est. ${formatUSD(estRate)}/sc @ $${hwRateUSDPerHr}/hr` : "",
                        ]
                          .filter(Boolean)
                          .join(" · ");
                      },
                    )}
                  </div>

                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Fastest Scene / Suite</span>
                    </div>
                    {renderWinners(
                      fastScene,
                      (w) => `${formatMinutes(w.avg_wall_s || 0)}/scene`,
                      (w) =>
                        [
                          w.max_wall_s ? `slowest ${formatMinutes(w.max_wall_s)}` : "",
                          w.mean_craft_q !== undefined ? `q ${w.mean_craft_q.toFixed(1)}%` : "",
                        ]
                          .filter(Boolean)
                          .join(" · "),
                    )}
                    {fastSuite && fastSuite.winners.length > 0 && (
                      <div style={{ marginTop: 6, paddingTop: 6, borderTop: "1px solid var(--border)" }}>
                        <div className="muted" style={{ fontSize: 10.5, marginBottom: 3 }}>
                          Verified Batch Suite
                        </div>
                        {renderWinners(
                          fastSuite,
                          (w) =>
                            `${formatMinutes(w.suite_wall_s || 0)} batch · ${w.throughput_per_hour?.toFixed(1) ?? "—"} sc/hr`,
                          (w) =>
                            [
                              w.overlap ? `${w.overlap.toFixed(2)}× overlap` : "",
                              w.amortized_s ? `${formatMinutes(w.amortized_s)}/sc amort` : "",
                            ]
                              .filter(Boolean)
                              .join(" · "),
                        )}
                      </div>
                    )}
                  </div>

                  <div className="outlier-card">
                    <div className="outlier-card-head">
                      <span>Best Local / Open Weights</span>
                    </div>
                    {bestLocal?.winners?.length || bestOpen?.winners?.length ? (
                      <div>
                        {bestLocal && bestLocal.winners.length > 0 && (
                          <div>
                            <div className="muted" style={{ fontSize: 10.5, marginBottom: 2 }}>
                              Verified Local
                            </div>
                            {renderWinners(
                              bestLocal,
                              (w) => `${w.score.toLocaleString()} pts · ${formatUSD(w.avg_cost_usd)}/sc`,
                              (w) =>
                                [
                                  w.score_craft_cold !== undefined ? `Cold Craft ${w.score_craft_cold.toLocaleString()}` : "",
                                  w.total_energy_wh ? `⚡ ${formatWh(w.total_energy_wh)}` : "",
                                ]
                                  .filter(Boolean)
                                  .join(" · "),
                            )}
                          </div>
                        )}
                        {bestOpen && bestOpen.winners.length > 0 && (
                          <div
                            style={{
                              marginTop: bestLocal?.winners?.length ? 6 : 0,
                              paddingTop: bestLocal?.winners?.length ? 6 : 0,
                              borderTop: bestLocal?.winners?.length ? "1px solid var(--border)" : undefined,
                            }}
                          >
                            <div className="muted" style={{ fontSize: 10.5, marginBottom: 2 }}>
                              Verified Open Weights
                            </div>
                            {renderWinners(
                              bestOpen,
                              (w) => `${w.score.toLocaleString()} pts`,
                              (w) => (w.mean_craft_q !== undefined ? `q ${w.mean_craft_q.toFixed(1)}%` : w.harness),
                            )}
                          </div>
                        )}
                      </div>
                    ) : (
                      <span className="muted">No eligible 5/5 winner yet</span>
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
          <option value="score">Rank: Official v2.2 Index</option>
          <option value="automation">Sort: Automation-Only (Cold)</option>
          <option value="arena">Sort: Arena Rating (A/B)</option>
          <option value="craft">Sort: Visual Craft (/6,200)</option>
          <option value="rubric">Sort: Visual Rubric (/100)</option>
          <option value="speed">Sort: Fastest Scene</option>
          <option value="fps">Sort: Highest FPS</option>
          <option value="efficiency">Sort: Lowest Spend (USD)</option>
          <option value="energy">Sort: Lowest Energy (Wh)</option>
        </select>

        <input
          className="input"
          placeholder="Search model, engine, quant, KV, GPU…"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />

        <button
          type="button"
          className={`toggle-pill ${automationOnly ? "active" : ""}`}
          onClick={() => setAutomationOnly((v) => !v)}
          title="View pure cold-start automation scores (judge + gate + perf + speed + cost, excluding human votes)"
        >
          <span>{automationOnly ? "✓" : "○"}</span>
          <span>Automation-only</span>
        </button>

        <button
          type="button"
          className={`toggle-pill ${realtimeOnly ? "active" : ""}`}
          onClick={() => setRealtimeOnly((v) => !v)}
          title="Filter to configurations whose pinned attempts are real-time (never swaps selected attempts)"
        >
          <span>{realtimeOnly ? "✓" : "○"}</span>
          <span>RT only</span>
        </button>

        <button
          type="button"
          className={`toggle-pill ${batchOnly ? "active" : ""}`}
          onClick={() => setBatchOnly((v) => !v)}
          title="Filter to configurations with a verified 5-scene parallel batch manifest"
        >
          <span>{batchOnly ? "✓" : "○"}</span>
          <span>Verified batch</span>
        </button>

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
          title="Include partial (<5/5), pending, or non-passing preview configurations"
        >
          <span>{includeIncomplete ? "✓" : "○"}</span>
          <span>Include incomplete</span>
        </button>

        <select
          className="select"
          value={hwRateUSDPerHr}
          onChange={(e) => setHwRateUSDPerHr(Number(e.target.value))}
          title="Optional client-side local GPU $/hr comparison (illustrative only; never alters frozen v2.2 score)"
        >
          <option value={0}>Local cost: Electricity only ($0.15/kWh)</option>
          <option value={0.5}>+ Local HW compare: $0.50/hr</option>
          <option value={1.5}>+ Local HW compare: $1.50/hr</option>
          <option value={3}>+ Local HW compare: $3.00/hr</option>
        </select>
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
                  {hasAnyRecipe && <th>Inference Stack · HW</th>}
                  <th>{automationOnly ? "Automation Score" : "Score"}</th>
                  {hasAnyJudge && <th>Visual Rubric</th>}
                  {isMultiScene && <th>{hasAnyScreenshots ? "Scenes & Previews" : "Scenes"}</th>}
                  {!isMultiScene && hasAnyScreenshots && <th>Preview</th>}
                  <th>Human & Arena</th>
                  <th>Time · Spend · Power</th>
                  <th>Batch · Concurrency</th>
                  <th>Smoothness</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {rows.map((r, idx) => {
                  const isV22 = r.scoring_version === "v2.2";
                  const score = automationOnly && isV22 ? (r.score_automation ?? r.score) : (r.score ?? 0);
                  const sHuman = automationOnly ? 0 : (r.score_human ?? 0);
                  const sCraft = automationOnly && isV22 ? (r.score_craft_cold ?? r.score_craft ?? 0) : (r.score_craft ?? 0);
                  const sTuring = automationOnly ? 0 : (r.score_turing ?? 0);
                  const sGate = r.score_gate ?? 0;
                  const sPerf = r.score_perf ?? 0;
                  const sSpeed = r.score_speed ?? 0;
                  const sEff = r.score_efficiency ?? 0;
                  const craftSrcText = automationOnly ? "cold judge" : craftSourceLabel(r.craft_source);
                  const craftLabel = craftSrcText ? `Craft (${craftSrcText})` : "Craft";
                  const scoreTip = isV22
                    ? [
                        automationOnly ? "scoring v2.2 (automation-only cold)" : "scoring v2.2",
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
                  const fooledN = r.fooled_count ?? 0;
                  const scDone = r.scenes_completed ?? 0;
                  const scTotal = r.scenes_total ?? scenesDenom;
                  const scPassed = r.scenes_passed ?? (r.scene_scores || []).filter((sc) => sc.completed && sc.passed).length;
                  const scPendingEval = (r.scene_scores || []).filter((sc) => sc.completed && !sc.evaluated).length;
                  const scJudged = r.judge_count ?? 0;
                  const rowKey = `${r.system_key}:${r.suite_version || ""}:${r.task}`;
                  const dotColor = inferenceColor(r, colorByStack, idx);
                  const isOfficialRankSort = sortBy === "score" && !automationOnly;
                  const altRank = altRankByRowKey.get(rowKey) ?? 0;
                  const isPreviewRow = isOfficialRankSort && !r.is_reality && r.rank === 0;
                  const isTiedRank = isOfficialRankSort && r.rank > 0 && (r.rank_worst ?? r.rank) > (r.rank_best ?? r.rank);
                  const hasBounds =
                    !automationOnly &&
                    isV22 &&
                    r.score_high !== undefined &&
                    r.score_low !== undefined &&
                    r.score_high > r.score_low;
                  const visibleBadges = (r.badges || []).filter(
                    (b) =>
                      b === "overall" ||
                      b === "visual_craft" ||
                      b === "value_55" ||
                      b === "lowest_spend" ||
                      b === "fastest_scene" ||
                      b === "fastest_suite" ||
                      b === "best_local" ||
                      b === "best_open_weights" ||
                      b === "pareto_frontier",
                  );
                  const hasMeasuredJudge =
                    r.avg_judge_score !== null && r.avg_judge_score !== undefined;
                  const localHwCompareUSD = localHardwareComparePerSceneUSD(
                    r.is_local,
                    hwRateUSDPerHr,
                    r.has_cost && r.avg_cost_usd ? r.avg_cost_usd : 0,
                    r.avg_wall_s,
                    r.suite_wall_verified,
                    r.suite_wall_s,
                    r.amortized_s,
                  );

                  return (
                    <tr key={rowKey} className={r.is_reality ? "reality-row" : ""}>
                      <td className="mono">
                        {r.is_reality ? (
                          <span className="badge accent">REAL</span>
                        ) : isPreviewRow ? (
                          <span
                            className="badge"
                            title={(r.exclusion_reasons || []).join(", ") || "Non-competitive preview row"}
                          >
                            Preview
                          </span>
                        ) : isOfficialRankSort ? (
                          <strong title={isTiedRank ? `Tied rank #${r.rank_best}–#${r.rank_worst}` : undefined}>
                            {isTiedRank ? `T#${r.rank}` : `#${r.rank}`}
                          </strong>
                        ) : (
                          <strong>#{altRank}</strong>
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
                          {!r.is_reality && r.is_open_weights && <span className="badge cyan">Open Weights</span>}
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
                            : [r.provider || "AI", r.harness, r.hardware_gpu && !r.recipe ? r.hardware_gpu : ""]
                                .filter(Boolean)
                                .join(" · ")}
                        </div>
                        {!r.is_reality && visibleBadges.length > 0 && (
                          <div className="row-badges">
                            {visibleBadges.slice(0, 5).map((b) => (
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
                                  [
                                    r.recipe.engine,
                                    r.recipe.weights_quant,
                                    r.recipe.kv_quant ? `${r.recipe.kv_quant.toUpperCase()} KV` : "",
                                  ]
                                    .filter(Boolean)
                                    .join(" · ") ||
                                  r.recipe.id}
                              </div>
                              <div className="muted" style={{ fontSize: 11.5 }}>
                                {[
                                  r.hardware_gpu || r.recipe.hardware_gpus,
                                  formatContextSlots(r.recipe.context_window, r.recipe.parallel_slots) !== "—"
                                    ? formatContextSlots(r.recipe.context_window, r.recipe.parallel_slots)
                                    : "",
                                  r.recipe.weights_license || "",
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
                          ) : r.hardware_gpu ? (
                            <span className="muted">{r.hardware_gpu}</span>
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
                          <span className="score-max">/ {automationOnly ? "9,600" : "10,000"}</span>
                        </div>
                        <div className="score-bar" title={scoreTip}>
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
                              !automationOnly && r.score_craft_cold !== undefined && r.score_craft_cold !== sCraft
                                ? `cold ${r.score_craft_cold}`
                                : "",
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
                          ) : hasMeasuredJudge ? (
                            <div>
                              <strong className="mono" style={{ fontSize: 15 }}>
                                {r.avg_judge_score!.toFixed(1)}
                              </strong>
                              <span className="muted"> / 100</span>
                              <div className="muted" style={{ fontSize: 11 }}>
                                {r.judge_models && r.judge_models.length > 1
                                  ? `${r.judge_models.length} judges (mixed)`
                                  : r.judge_model
                                    ? friendlyModelName(r.judge_model)
                                    : "AI Rubric"}
                                {isV22 && scTotal > 0 ? ` · ${scJudged}/${scTotal}` : ""}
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
                                const hasSceneJudge = sc.judge_score !== null && sc.judge_score !== undefined;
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
                                  if (hasSceneJudge) tipParts.push(`Rubric ${sc.judge_score!.toFixed(1)}/100`);
                                  if (sc.avg_fps) tipParts.push(`${Math.round(sc.avg_fps)} fps`);
                                  if (sc.wall_s) tipParts.push(formatMinutes(sc.wall_s));
                                  if (!sc.evaluated) tipParts.push("Pending evaluation");
                                  else if (!sc.passed) tipParts.push(sc.failure_reason ? `Failed: ${sc.failure_reason}` : "Failed checks");
                                } else {
                                  tipParts.push("not tested yet");
                                }
                                const fallback = (
                                  <span className="scene-thumb-placeholder">
                                    {sc.completed ? (!sc.evaluated ? "…" : sc.passed ? "✓" : "✕") : "—"}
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
                                        onOpenRun(sc.run_id, activeVoteCutoff || undefined);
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
                                      {hasSceneJudge && (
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
                                const hasSceneJudge = sc.judge_score !== null && sc.judge_score !== undefined;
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
                                  if (hasSceneJudge) tipParts.push(`Rubric ${sc.judge_score!.toFixed(1)}/100`);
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
                                        onOpenRun(sc.run_id, activeVoteCutoff || undefined);
                                      } else {
                                        setTask(sc.id);
                                      }
                                    }}
                                  >
                                    <span>{sceneFriendlyShort(sc.id, sc.label)}</span>
                                    {!r.is_reality && hasSceneJudge && (
                                      <span className="scene-chip-pts">{Math.round(sc.judge_score!)}</span>
                                    )}
                                  </button>
                                );
                              })}
                            </div>
                          )}
                          {!r.is_reality && scTotal > 0 && (
                            <div className="muted" style={{ marginTop: 4, fontSize: 11.5 }}>
                              {scDone}/{scTotal} attempted · {scPassed} passed · {scJudged}/{scTotal} judged
                              {scPendingEval > 0 ? ` · ${scPendingEval} pending eval` : ""}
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
                                onClick={() => sc.run_id && onOpenRun(sc.run_id, activeVoteCutoff || undefined)}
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
                          <div>
                            <span className="badge accent">5.0 / 5</span>
                            {r.reality_votes > 0 && (
                              <div className="muted" style={{ fontSize: 11 }}>
                                {r.fooling_rate.toFixed(0)}% [{r.fooling_ci_low.toFixed(0)}–{r.fooling_ci_high.toFixed(0)}%] real ({r.reality_votes})
                              </div>
                            )}
                          </div>
                        ) : (r.tier_votes ?? 0) > 0 || foolN > 0 || r.votes > 0 ? (
                          <div>
                            {(r.tier_votes ?? 0) > 0 ? (
                              <strong>{(r.avg_realism_tier ?? 0).toFixed(1)} / 5</strong>
                            ) : foolN > 0 ? (
                              <strong>
                                {fooledN}/{foolN} fooled
                              </strong>
                            ) : (
                              <strong>
                                Elo {Math.round(r.rating)}
                                {r.ci_half_width > 0 ? ` ±${Math.round(r.ci_half_width)}` : ""}
                              </strong>
                            )}
                            {foolN > 0 && (
                              <div className="muted" style={{ fontSize: 11 }}>
                                {fooledN}/{foolN} ({foolRate.toFixed(0)}% [{r.fooling_ci_low.toFixed(0)}–{r.fooling_ci_high.toFixed(0)}%])
                                {(r.distinct_voters ?? 0) > 0 ? ` · ${r.distinct_voters}v` : ""}
                              </div>
                            )}
                            {r.votes > 0 && (
                              <div className="muted" style={{ fontSize: 11 }}>
                                Arena {Math.round(r.rating)} ({r.wins}W–{r.losses}L · {r.votes} A/B
                                {(r.arena_opponents ?? 0) > 0 ? ` · ${r.arena_opponents} opp` : ""})
                              </div>
                            )}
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
                              <strong>{(r.avg_wall_s ?? 0) > 0 ? formatMinutes(r.avg_wall_s) : "—"}</strong>
                              {r.wall_coverage && isV22 && (
                                <span className="muted" style={{ fontSize: 10.5, marginLeft: 4 }}>
                                  ({r.wall_coverage})
                                </span>
                              )}
                            </div>
                            <div className="muted" style={{ fontSize: 11.5 }}>
                              {r.has_cost && r.avg_cost_usd
                                ? `${formatUSD(r.avg_cost_usd)}/sc${r.cost_basis ? ` (${r.cost_basis})` : ""}`
                                : r.cost_basis && r.cost_basis !== "missing"
                                  ? `Spend: ${r.cost_basis}`
                                  : "Spend: —"}
                            </div>
                            {r.has_energy && r.avg_energy_wh ? (
                              <div className="muted" style={{ fontSize: 11 }}>
                                ⚡ {formatWh(r.avg_energy_wh)}/sc
                                {r.total_energy_wh ? ` (${formatWh(r.total_energy_wh)} total)` : ""}
                              </div>
                            ) : null}
                            {localHwCompareUSD > 0 && (
                              <div className="muted" style={{ fontSize: 10.5 }}>
                                est. {formatUSD(localHwCompareUSD)}/sc @ ${hwRateUSDPerHr}/hr
                              </div>
                            )}
                            {(r.retry_runs_count ?? 0) > 0 && r.total_attempted_cost_usd ? (
                              <div className="muted" style={{ fontSize: 10.5 }}>
                                +{r.retry_runs_count} retries ({formatUSD(r.total_attempted_cost_usd)} total att.)
                              </div>
                            ) : null}
                          </div>
                        )}
                      </td>

                      <td>
                        {r.is_reality ? (
                          <span className="muted">—</span>
                        ) : isV22 && r.suite_wall_verified && r.overlap ? (
                          <div>
                            <strong>{r.overlap.toFixed(2)}× overlap</strong>
                            <div className="muted" style={{ fontSize: 11 }}>
                              {r.throughput_per_hour ? `${r.throughput_per_hour.toFixed(1)} sc/hr` : ""}
                              {r.amortized_s ? ` · ${formatMinutes(r.amortized_s)}/sc` : ""}
                            </div>
                          </div>
                        ) : (r.max_parallel_subagents ?? 0) > 0 ? (
                          <div>
                            <strong>{r.max_parallel_subagents} helpers</strong>
                            <div className="muted" style={{ fontSize: 11 }}>
                              {r.avg_modular_files ? `${Math.round(r.avg_modular_files)} modules` : "modular"}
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
                          <button className="btn" onClick={() => onOpenRun(r.latest_run_id, activeVoteCutoff || undefined)}>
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
