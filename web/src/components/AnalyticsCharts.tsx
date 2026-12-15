import { useMemo, useState } from "react";
import type { LeaderboardRow } from "../types";
import {
  engineGroupKey,
  formatMinutes,
  formatTime,
  formatUSD,
  formatWh,
  friendlyModelName,
  inferenceColor,
  inferenceShortTag,
  providerColor,
  rowChartLabel,
} from "../types";

interface Props {
  rows: LeaderboardRow[];
  isMultiScene: boolean;
  onOpenRun: (id: string) => void;
}

type QualityMetric = "score" | "rubric";
type CostMetric = "cloud_usd" | "local_wh";
type ScatterXAxis = "time" | "cost" | "energy";

interface BarPoint {
  row: LeaderboardRow;
  value: number;
  label: string;
  displayVal: string;
  color: string;
  isElectricity?: boolean;
}

function BarCard({
  title,
  swatch,
  subtitle,
  points,
  emptyHint,
  headerExtra,
  onSelect,
}: {
  title: string;
  swatch: string;
  subtitle: string;
  points: BarPoint[];
  emptyHint?: string;
  headerExtra?: React.ReactNode;
  onSelect: (r: LeaderboardRow) => void;
}) {
  const maxVal = points.reduce((m, p) => Math.max(m, p.value), 0) || 1;
  const visible = points.slice(0, 10);

  return (
    <div className="aa-card">
      <div className="aa-card-head">
        <div>
          <div className="aa-card-title">
            <span className="aa-swatch" style={{ background: swatch }} />
            <span>{title}</span>
          </div>
          <div className="aa-card-sub">{subtitle}</div>
        </div>
        {headerExtra}
      </div>

      {visible.length === 0 ? (
        <div className="aa-empty">
          <div>{emptyHint || "Waiting for data."}</div>
        </div>
      ) : (
        <div className="aa-bars-stage">
          <div className="aa-bars-gridlines">
            <span />
            <span />
            <span />
            <span />
          </div>
          <div className="aa-bars-row">
            {visible.map((p) => {
              const pct = Math.max(8, Math.min(100, (p.value / maxVal) * 100));
              const putInside = pct >= 28;
              return (
                <button
                  key={`${p.row.system_key}:${p.row.task}`}
                  type="button"
                  className="aa-bar-col"
                  title={`${p.label} · ${p.row.recipe?.badge || p.row.provider || "AI"} · ${p.displayVal}`}
                  onClick={() => p.row.latest_run_id && onSelect(p.row)}
                >
                  <div className="aa-bar-track">
                    {!putInside && (
                      <span className="aa-bar-val outside">{p.displayVal}</span>
                    )}
                    <div
                      className={`aa-bar-fill ${p.isElectricity ? "striped" : ""}`}
                      style={{
                        height: `${pct}%`,
                        backgroundColor: p.color,
                      }}
                    >
                      {putInside && (
                        <span className="aa-bar-val inside">{p.displayVal}</span>
                      )}
                    </div>
                  </div>
                  <div className="aa-bar-provider">
                    <span className="aa-dot" style={{ background: p.color }} />
                  </div>
                  <div className="aa-bar-label">{p.label}</div>
                </button>
              );
            })}
          </div>
        </div>
      )}
    </div>
  );
}

export function AnalyticsCharts({ rows, isMultiScene, onOpenRun }: Props) {
  const aiRows = useMemo(() => rows.filter((r) => !r.is_reality), [rows]);

  const hasCloudCost = useMemo(
    () => aiRows.some((r) => !r.is_local && (r.avg_cost_usd ?? 0) > 0),
    [aiRows]
  );
  const hasLocalEnergy = useMemo(
    () => aiRows.some((r) => (r.avg_energy_wh ?? 0) > 0),
    [aiRows]
  );
  const hasAnyCost = useMemo(
    () => aiRows.some((r) => (r.avg_cost_usd ?? 0) > 0 || (r.electricity_usd ?? 0) > 0),
    [aiRows]
  );
  const hasRubric = useMemo(
    () => aiRows.some((r) => (r.avg_judge_score ?? 0) > 0),
    [aiRows]
  );
  const hasHumanVotes = useMemo(
    () => aiRows.some((r) => (r.score_human ?? 0) > 0),
    [aiRows]
  );

  // Color & group by inference engine/stack whenever comparing open-weight recipes
  const colorByStack = useMemo(() => {
    const provs = new Set(aiRows.map((r) => r.provider || "Other"));
    const withRecipe = aiRows.filter((r) => Boolean(r.recipe)).length;
    return withRecipe > 0 && (provs.size <= 1 || withRecipe >= aiRows.length / 2);
  }, [aiRows]);

  const colorMap = useMemo(() => {
    const m = new Map<string, string>();
    aiRows.forEach((r, idx) => {
      m.set(r.system_key, inferenceColor(r, colorByStack, idx));
    });
    return m;
  }, [aiRows, colorByStack]);

  const [qualityMetric, setQualityMetric] = useState<QualityMetric | "auto">("auto");
  const [costMetric, setCostMetric] = useState<CostMetric | "auto">("auto");
  const [xAxis, setXAxis] = useState<ScatterXAxis | "auto">("auto");
  const [activeGroup, setActiveGroup] = useState<string>("");
  const [hovered, setHovered] = useState<LeaderboardRow | null>(null);

  // Default to Visual Rubric (/100) when judge scores exist and human votes haven't separated stacks yet
  const effectiveQuality: QualityMetric =
    qualityMetric !== "auto"
      ? qualityMetric
      : hasRubric && !hasHumanVotes
        ? "rubric"
        : "score";

  const effectiveCostMetric: CostMetric =
    costMetric !== "auto"
      ? costMetric
      : hasLocalEnergy && !hasCloudCost
        ? "local_wh"
        : hasCloudCost
          ? "cloud_usd"
          : hasLocalEnergy
            ? "local_wh"
            : "local_wh";

  const effectiveXAxis: ScatterXAxis =
    xAxis !== "auto"
      ? xAxis
      : hasLocalEnergy && aiRows.filter((r) => (r.avg_energy_wh ?? 0) > 0).length >= 2
        ? "energy"
        : hasAnyCost && aiRows.filter((r) => (r.avg_cost_usd ?? r.electricity_usd ?? 0) > 0).length >= 2
          ? "cost"
          : "time";

  const qualityPoints: BarPoint[] = useMemo(() => {
    if (effectiveQuality === "rubric") {
      return [...aiRows]
        .filter((r) => (r.avg_judge_score ?? 0) > 0)
        .sort((a, b) => (b.avg_judge_score ?? 0) - (a.avg_judge_score ?? 0))
        .map((r) => ({
          row: r,
          value: r.avg_judge_score ?? 0,
          label: rowChartLabel(r, colorByStack),
          displayVal: `${(r.avg_judge_score ?? 0).toFixed(1)}`,
          color: colorMap.get(r.system_key) || providerColor(r.provider),
        }));
    }
    return [...aiRows]
      .sort((a, b) => b.score - a.score)
      .map((r) => ({
        row: r,
        value: r.score,
        label: rowChartLabel(r, colorByStack),
        displayVal: r.score.toLocaleString(),
        color: colorMap.get(r.system_key) || providerColor(r.provider),
      }));
  }, [aiRows, effectiveQuality, colorByStack, colorMap]);

  const timePoints: BarPoint[] = useMemo(() => {
    return [...aiRows]
      .filter((r) => (r.avg_wall_s ?? 0) > 0)
      .sort((a, b) => (a.avg_wall_s ?? 0) - (b.avg_wall_s ?? 0))
      .map((r) => ({
        row: r,
        value: (r.avg_wall_s ?? 0) / 60,
        label: rowChartLabel(r, colorByStack),
        displayVal: formatMinutes(r.avg_wall_s),
        color: colorMap.get(r.system_key) || providerColor(r.provider),
      }));
  }, [aiRows, colorByStack, colorMap]);

  const costPoints: BarPoint[] = useMemo(() => {
    const out: BarPoint[] = [];
    for (const r of aiRows) {
      if (effectiveCostMetric === "local_wh") {
        if ((r.avg_energy_wh ?? 0) > 0) {
          out.push({
            row: r,
            value: r.avg_energy_wh!,
            label: rowChartLabel(r, colorByStack),
            displayVal: formatWh(r.avg_energy_wh),
            color: colorMap.get(r.system_key) || providerColor(r.provider),
            isElectricity: true,
          });
        }
      } else {
        const usd = r.avg_cost_usd || r.electricity_usd || 0;
        if (usd > 0) {
          out.push({
            row: r,
            value: usd,
            label: rowChartLabel(r, colorByStack),
            displayVal: formatUSD(usd),
            color: colorMap.get(r.system_key) || providerColor(r.provider),
            isElectricity: Boolean(r.is_local || r.cost_source === "electricity"),
          });
        }
      }
    }
    out.sort((a, b) => a.value - b.value);
    return out;
  }, [aiRows, effectiveCostMetric, colorByStack, colorMap]);

  const legendGroups = useMemo(() => {
    const map = new Map<string, string>();
    aiRows.forEach((r) => {
      const key = colorByStack ? engineGroupKey(r) : r.provider || "Other";
      if (!map.has(key)) {
        map.set(key, colorMap.get(r.system_key) || providerColor(r.provider));
      }
    });
    return Array.from(map.entries()).sort((a, b) => a[0].localeCompare(b[0]));
  }, [aiRows, colorByStack, colorMap]);

  const scatter = useMemo(() => {
    const pts: { row: LeaderboardRow; x: number; y: number; color: string; label: string }[] = [];
    for (const r of aiRows) {
      let x = 0;
      if (effectiveXAxis === "time") {
        x = (r.avg_wall_s ?? 0) / 60;
      } else if (effectiveXAxis === "cost") {
        x = r.avg_cost_usd || r.electricity_usd || 0;
      } else {
        x = r.avg_energy_wh || 0;
      }
      if (!Number.isFinite(x) || x <= 0) continue;

      const y = effectiveQuality === "rubric" ? (r.avg_judge_score ?? 0) : r.score;
      if (effectiveQuality === "rubric" && y <= 0) continue;

      pts.push({
        row: r,
        x,
        y,
        color: colorMap.get(r.system_key) || providerColor(r.provider),
        label: rowChartLabel(r, colorByStack),
      });
    }
    if (pts.length === 0) return null;

    const useLog = effectiveXAxis === "cost" || effectiveXAxis === "energy";
    const xs = pts.map((p) => p.x);
    const ys = pts.map((p) => p.y);
    let minX = Math.min(...xs);
    let maxX = Math.max(...xs);
    if (useLog) {
      minX = minX * 0.72;
      maxX = maxX * 1.45;
      if (maxX <= minX * 1.1) {
        minX = minX * 0.5;
        maxX = maxX * 2.0;
      }
    } else {
      minX = Math.max(0, minX * 0.75);
      maxX = Math.max(minX + 5, maxX * 1.12);
    }

    const minY = 0;
    const rawMaxY = Math.max(...ys, 1);
    const maxY =
      effectiveQuality === "rubric"
        ? Math.min(100, Math.max(50, Math.ceil((rawMaxY * 1.25) / 10) * 10))
        : Math.min(10000, Math.max(5000, Math.ceil((rawMaxY * 1.18) / 1000) * 1000));

    const W = 960;
    const H = 330;
    const padL = 66;
    const padR = 32;
    const padT = 22;
    const padB = 46;
    const plotW = W - padL - padR;
    const plotH = H - padT - padB;

    const toSvgX = (val: number) => {
      if (useLog) {
        const lMin = Math.log10(Math.max(1e-6, minX));
        const lMax = Math.log10(Math.max(1e-5, maxX));
        const frac = (Math.log10(Math.max(1e-6, val)) - lMin) / Math.max(1e-6, lMax - lMin);
        return padL + frac * plotW;
      }
      const frac = (val - minX) / Math.max(1e-6, maxX - minX);
      return padL + frac * plotW;
    };
    const toSvgY = (val: number) => {
      const frac = (val - minY) / Math.max(1e-6, maxY - minY);
      return padT + (1 - Math.max(0, Math.min(1, frac))) * plotH;
    };

    const sorted = [...pts].sort((a, b) => a.x - b.x || b.y - a.y);
    const pareto: typeof pts = [];
    let bestY = -Infinity;
    for (const p of sorted) {
      if (p.y > bestY) {
        pareto.push(p);
        bestY = p.y;
      }
    }

    const xTicks: { val: number; text: string; sx: number }[] = [];
    if (useLog) {
      const candidates =
        effectiveXAxis === "cost"
          ? [0.005, 0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 20, 50]
          : [0.5, 1, 2, 5, 10, 20, 50, 100, 250, 500, 1000];
      for (const c of candidates) {
        if (c >= minX && c <= maxX) {
          xTicks.push({
            val: c,
            text: effectiveXAxis === "cost" ? formatUSD(c) : formatWh(c),
            sx: toSvgX(c),
          });
        }
      }
      if (xTicks.length < 2) {
        for (const frac of [0, 0.5, 1]) {
          const val = Math.pow(
            10,
            Math.log10(minX) + frac * (Math.log10(maxX) - Math.log10(minX))
          );
          xTicks.push({
            val,
            text: effectiveXAxis === "cost" ? formatUSD(val) : formatWh(val),
            sx: toSvgX(val),
          });
        }
      }
    } else {
      const step = maxX <= 20 ? 5 : maxX <= 60 ? 10 : 15;
      const start = Math.ceil(minX / step) * step;
      for (let v = start; v <= maxX; v += step) {
        xTicks.push({ val: v, text: `${v.toFixed(0)}m`, sx: toSvgX(v) });
      }
    }

    const yTicks: { val: number; text: string; sy: number }[] = [];
    const ySteps = 5;
    for (let i = 0; i <= ySteps; i++) {
      const val = (maxY / ySteps) * i;
      yTicks.push({
        val,
        text: `${Math.round(val).toLocaleString()}`,
        sy: toSvgY(val),
      });
    }

    const sortedX = [...xs].sort((a, b) => a - b);
    const sortedY = [...ys].sort((a, b) => a - b);
    const medX = sortedX[Math.floor(sortedX.length / 2)];
    const medY = sortedY[Math.floor(sortedY.length / 2)];
    const quadXEnd = Math.max(padL + plotW * 0.28, Math.min(padL + plotW * 0.65, toSvgX(medX)));
    const quadYEnd = Math.max(padT + plotH * 0.25, Math.min(padT + plotH * 0.65, toSvgY(medY)));

    const positioned = pts.map((p) => ({
      ...p,
      sx: toSvgX(p.x),
      sy: toSvgY(p.y),
    }));

    return {
      W,
      H,
      padL,
      padR,
      padT,
      padB,
      plotW,
      plotH,
      points: positioned,
      pareto: pareto.map((p) => ({ sx: toSvgX(p.x), sy: toSvgY(p.y) })),
      xTicks,
      yTicks,
      quadXEnd,
      quadYEnd,
    };
  }, [aiRows, effectiveXAxis, effectiveQuality, colorByStack, colorMap]);

  if (aiRows.length === 0) return null;

  return (
    <div className="aa-section">
      {/* Row 1: 3 Core Inference Comparison Charts */}
      <div className="aa-tri-grid">
        <BarCard
          title={effectiveQuality === "rubric" ? "Visual Rubric" : "Realism Score"}
          swatch="#8b5cf6"
          subtitle={
            effectiveQuality === "rubric"
              ? "AI visual rubric out of 100 · Higher is better"
              : "Suite v2.0 score out of 10,000 · Higher is better"
          }
          points={qualityPoints}
          headerExtra={
            hasRubric ? (
              <div className="aa-mini-tabs">
                <button
                  type="button"
                  className={`aa-mini-tab ${effectiveQuality === "rubric" ? "active" : ""}`}
                  onClick={() => setQualityMetric("rubric")}
                >
                  Rubric (/100)
                </button>
                <button
                  type="button"
                  className={`aa-mini-tab ${effectiveQuality === "score" ? "active" : ""}`}
                  onClick={() => setQualityMetric("score")}
                >
                  Score (/10k)
                </button>
              </div>
            ) : undefined
          }
          onSelect={(r) => onOpenRun(r.latest_run_id)}
        />

        <BarCard
          title="Speed"
          swatch="#eab308"
          subtitle="Minutes per scene · Faster is better"
          points={timePoints}
          onSelect={(r) => onOpenRun(r.latest_run_id)}
        />

        <BarCard
          title={effectiveCostMetric === "local_wh" ? "Power Used" : "Cost"}
          swatch="#f97316"
          subtitle={
            effectiveCostMetric === "local_wh"
              ? "Local electricity per scene · Lower is better"
              : "Average cost per scene · Cheaper is better"
          }
          points={costPoints}
          emptyHint={
            effectiveCostMetric === "local_wh"
              ? "Local power measurements (Wh) appear here on runs with GPU energy telemetry."
              : "Cost per scene will appear here on runs with API billing or electricity telemetry."
          }
          headerExtra={
            <div className="aa-mini-tabs">
              <button
                type="button"
                className={`aa-mini-tab ${effectiveCostMetric === "local_wh" ? "active" : ""}`}
                onClick={() => setCostMetric("local_wh")}
              >
                Power (Wh)
              </button>
              <button
                type="button"
                className={`aa-mini-tab ${effectiveCostMetric === "cloud_usd" ? "active" : ""}`}
                onClick={() => setCostMetric("cloud_usd")}
              >
                Cost ($)
              </button>
            </div>
          }
          onSelect={(r) => onOpenRun(r.latest_run_id)}
        />
      </div>

      {/* Row 2: Quality vs Speed/Power/Cost Pareto Scatter */}
      <div className="aa-card aa-pareto-card">
        <div className="aa-pareto-head">
          <div>
            <div className="aa-card-title">
              <span className="aa-swatch" style={{ background: "var(--good)" }} />
              <span>
                {effectiveQuality === "rubric" ? "Visual Rubric" : "Realism Score"} vs.{" "}
                {effectiveXAxis === "time" ? "Speed" : effectiveXAxis === "cost" ? "Cost" : "Power Used"}
              </span>
            </div>
            <div className="aa-card-sub">
              Higher and further left is best — click any inference stack to inspect its scenes and rubric notes.
            </div>
          </div>
          <div style={{ display: "flex", gap: 8, flexWrap: "wrap" }}>
            {hasRubric && (
              <div className="aa-mini-tabs">
                <button
                  type="button"
                  className={`aa-mini-tab ${effectiveQuality === "rubric" ? "active" : ""}`}
                  onClick={() => setQualityMetric("rubric")}
                >
                  Rubric
                </button>
                <button
                  type="button"
                  className={`aa-mini-tab ${effectiveQuality === "score" ? "active" : ""}`}
                  onClick={() => setQualityMetric("score")}
                >
                  Score
                </button>
              </div>
            )}
            <div className="aa-mini-tabs">
              <button
                type="button"
                className={`aa-mini-tab ${effectiveXAxis === "time" ? "active" : ""}`}
                onClick={() => setXAxis("time")}
              >
                Speed
              </button>
              <button
                type="button"
                className={`aa-mini-tab ${effectiveXAxis === "energy" ? "active" : ""}`}
                onClick={() => setXAxis("energy")}
              >
                Power
              </button>
              <button
                type="button"
                className={`aa-mini-tab ${effectiveXAxis === "cost" ? "active" : ""}`}
                onClick={() => setXAxis("cost")}
              >
                Cost
              </button>
            </div>
          </div>
        </div>

        <div className="aa-legend">
          <span className="aa-legend-item">
            <span className="aa-quad-swatch" />
            Best value zone
          </span>
          <span className="aa-legend-item">
            <span className="aa-pareto-dash" />
            Best trade-off line
          </span>
          <span className="aa-legend-sep" />
          {legendGroups.map(([grp, col]) => (
            <button
              key={grp}
              type="button"
              className={`aa-legend-prov ${activeGroup === grp ? "active" : ""}`}
              onClick={() => setActiveGroup((cur) => (cur === grp ? "" : grp))}
            >
              <span className="aa-dot" style={{ background: col }} />
              <span>{grp}</span>
            </button>
          ))}
        </div>

        {!scatter ? (
          <div className="aa-empty" style={{ minHeight: 170 }}>
            <div>
              {effectiveXAxis === "cost"
                ? "Cost data will appear on upcoming runs — switch to Speed to view current stacks."
                : "Local power data will appear as GPU power telemetry is recorded — switch to Speed to view current stacks."}
            </div>
          </div>
        ) : (
          <div className="aa-svg-wrap">
            <svg viewBox={`0 0 ${scatter.W} ${scatter.H}`} className="aa-svg">
              <rect
                x={scatter.padL}
                y={scatter.padT}
                width={Math.max(0, scatter.quadXEnd - scatter.padL)}
                height={Math.max(0, scatter.quadYEnd - scatter.padT)}
                fill="rgba(52, 211, 153, 0.08)"
              />

              {scatter.yTicks.map((t) => (
                <g key={`y-${t.val}`}>
                  <line
                    x1={scatter.padL}
                    x2={scatter.W - scatter.padR}
                    y1={t.sy}
                    y2={t.sy}
                    stroke="var(--border-2)"
                    strokeDasharray="2 4"
                  />
                  <text x={scatter.padL - 10} y={t.sy + 4} textAnchor="end" className="aa-axis-tick">
                    {t.text}
                  </text>
                </g>
              ))}

              {scatter.xTicks.map((t) => (
                <g key={`x-${t.val}`}>
                  <line
                    x1={t.sx}
                    x2={t.sx}
                    y1={scatter.padT}
                    y2={scatter.H - scatter.padB}
                    stroke="var(--border)"
                  />
                  <text x={t.sx} y={scatter.H - scatter.padB + 18} textAnchor="middle" className="aa-axis-tick">
                    {t.text}
                  </text>
                </g>
              ))}

              <text x={scatter.padL + scatter.plotW / 2} y={scatter.H - 6} textAnchor="middle" className="aa-axis-title">
                {effectiveXAxis === "time"
                  ? "Minutes per Scene (Faster ←)"
                  : effectiveXAxis === "cost"
                    ? "Cost per Scene in USD (Cheaper ←)"
                    : "Local Power per Scene in Wh (Less Power ←)"}
              </text>
              <text
                x={16}
                y={scatter.padT + scatter.plotH / 2}
                textAnchor="middle"
                transform={`rotate(-90 16 ${scatter.padT + scatter.plotH / 2})`}
                className="aa-axis-title"
              >
                {effectiveQuality === "rubric" ? "Visual Rubric / 100 (Higher ↑)" : "Realism Score (Higher ↑)"}
              </text>

              {scatter.pareto.length >= 2 && (
                <polyline
                  fill="none"
                  stroke="var(--text)"
                  strokeOpacity={0.45}
                  strokeWidth={2}
                  strokeDasharray="3 5"
                  points={scatter.pareto.map((p) => `${p.sx},${p.sy}`).join(" ")}
                />
              )}

              {scatter.points.map((p, idx) => {
                const grp = colorByStack ? engineGroupKey(p.row) : p.row.provider || "Other";
                const dimmed = Boolean(activeGroup && grp !== activeGroup);
                const isComplete =
                  !isMultiScene || (p.row.scenes_total > 0 && p.row.scenes_completed >= p.row.scenes_total);
                const labelRight = p.sx < scatter.W - 210;
                const yNudge = idx % 2 === 0 ? -12 : 18;
                return (
                  <g
                    key={`${p.row.system_key}:${p.row.task}`}
                    className="aa-point"
                    style={{ opacity: dimmed ? 0.2 : 1, cursor: "pointer" }}
                    onMouseEnter={() => setHovered(p.row)}
                    onMouseLeave={() => setHovered((cur) => (cur === p.row ? null : cur))}
                    onClick={() => p.row.latest_run_id && onOpenRun(p.row.latest_run_id)}
                  >
                    <circle
                      cx={p.sx}
                      cy={p.sy}
                      r={isComplete ? 7.5 : 6}
                      fill={isComplete ? p.color : "var(--panel)"}
                      stroke={p.color}
                      strokeWidth={isComplete ? 2 : 2.5}
                      strokeDasharray={isComplete ? undefined : "3 2"}
                    />
                    <text
                      x={labelRight ? p.sx + 11 : p.sx - 11}
                      y={p.sy + (p.sy < scatter.padT + 28 ? 16 : yNudge)}
                      textAnchor={labelRight ? "start" : "end"}
                      className="aa-point-label"
                    >
                      {p.label}
                    </text>
                  </g>
                );
              })}
            </svg>

            {hovered && (
              <div className="aa-tooltip">
                <div style={{ display: "flex", alignItems: "center", gap: 8, marginBottom: 4, flexWrap: "wrap" }}>
                  <span
                    className="aa-dot"
                    style={{ background: colorMap.get(hovered.system_key) || providerColor(hovered.provider) }}
                  />
                  <strong>{friendlyModelName(hovered.model, hovered.effort, hovered.recipe?.model)}</strong>
                  {hovered.recipe && (
                    <span className="badge">{inferenceShortTag(hovered.recipe)}</span>
                  )}
                </div>
                <div className="aa-tooltip-grid">
                  {(hovered.avg_judge_score ?? 0) > 0 && (
                    <span>Rubric: <strong>{hovered.avg_judge_score!.toFixed(1)}</strong> / 100</span>
                  )}
                  <span>Score: <strong>{hovered.score.toLocaleString()}</strong> / 10,000</span>
                  <span>Time: <strong>{formatTime(hovered.avg_wall_s)}</strong> / scene</span>
                  <span>Scenes: <strong>{hovered.scenes_completed}/{hovered.scenes_total}</strong></span>
                  {hovered.effective_tok_per_s ? (
                    <span>Speed: <strong>{hovered.effective_tok_per_s.toFixed(1)} tok/s</strong></span>
                  ) : null}
                  {hovered.has_cost && <span>Cost: <strong>{formatUSD(hovered.avg_cost_usd)}</strong></span>}
                  {hovered.has_energy && (
                    <span>
                      Power: <strong>{formatWh(hovered.avg_energy_wh)}</strong>
                      {hovered.avg_watts ? ` (${Math.round(hovered.avg_watts)}W)` : ""}
                    </span>
                  )}
                </div>
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
