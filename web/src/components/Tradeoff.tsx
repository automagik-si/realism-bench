import { useEffect, useMemo, useRef, useState } from "react";
import { DOT_RADIUS, linearTicks, logScale, placeLabels, ticksWithin } from "../chart.ts";
import { attemptLinkText, judgeWord, missingPicture, modelName, plainTime, points } from "../plain.ts";
import { Link, runLink } from "../nav";
import { useWrongRuns } from "../power.ts";
import { rowScore } from "../order";
import { sceneOf, type Scene } from "../scenes.ts";
import type { LeaderboardRow } from "../types";
import { costText, energyText, join, rowCost, rowEnergy, rowJudge, rowTime, timeText } from "../values.ts";
import { Frame } from "./Frame";
import { TooLow } from "./Parts";

type X = "time" | "cost" | "energy";
type Y = "score" | "judges";

const AXES: Record<X, { label: string; title: string; ticks: number[]; tick: (v: number) => string; value: (r: LeaderboardRow, wrong: ReadonlySet<string>) => { n: number; low?: boolean; cover?: string } | null }> = {
  time: {
    label: "Build time",
    title: "Time to build one scene. Further left is faster.",
    ticks: [60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400, 28800],
    tick: plainTime,
    value: (r) => { const t = rowTime(r); return t && { n: t.s, cover: t.cover }; },
  },
  cost: {
    label: "Cost",
    title: "Cost of one scene. Further left is cheaper.",
    ticks: [0.0001, 0.001, 0.01, 0.1, 1, 10],
    tick: (v) => `$${v}`,
    value: (r, wrong) => { const c = rowCost(r, wrong); return c && { ...c, n: c.usd, cover: c.scenes }; },
  },
  energy: {
    label: "Energy",
    title: "Energy for one scene. Further left uses less.",
    ticks: [1, 2, 5, 10, 20, 50, 100, 200, 500],
    tick: (v) => `${v} Wh`,
    value: (r, wrong) => { const e = rowEnergy(r, wrong); return e && { ...e, n: e.wh }; },
  },
};

const measure = (() => {
  let ctx: CanvasRenderingContext2D | null | undefined;
  return (text: string) => {
    ctx ??= document.createElement("canvas").getContext("2d");
    if (!ctx) return text.length * 7;
    ctx.font = '500 13px "DM Sans", sans-serif';
    return Math.ceil(ctx.measureText(text).width) + 2;
  };
})();

interface Props {
  rows: LeaderboardRow[];
  scene: Scene;
  cutoff: string;
  /** The score is then the one without human votes, as in the list. */
  withoutVotes?: boolean;
}

/** Quality against time, cost or energy, with the picture of the chosen model beside it. */
export function Tradeoff({ rows, scene, cutoff, withoutVotes = false }: Props) {
  const [x, setX] = useState<X>("time");
  const [y, setY] = useState<Y>("score");
  const [picked, setPicked] = useState("");
  const [hover, setHover] = useState("");
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const watch = new ResizeObserver(([entry]) => setWidth(Math.floor(entry.contentRect.width)));
    watch.observe(el);
    return () => watch.disconnect();
  }, []);

  const axis = AXES[x];
  const wrong = useWrongRuns();
  const quality = (r: LeaderboardRow) => (y === "score" ? rowScore(r, withoutVotes) : rowJudge(r)?.mean) ?? NaN;
  const across = (r: LeaderboardRow) => axis.value(r, wrong)?.n ?? NaN;
  const models = rows.filter((r) => !r.is_reality);
  const measured = models.filter((r) => Number.isFinite(across(r)));
  const usable = measured.filter((r) => Number.isFinite(quality(r)));
  const low = usable.filter((r) => axis.value(r, wrong)?.low).length;
  const partly = usable.filter((r) => axis.value(r, wrong)?.cover || (y === "judges" && rowJudge(r)?.cover)).length;

  const narrow = width < 620;
  const height = narrow ? 380 : 500;
  const area = { x: 52, y: 14, w: Math.max(0, width - 64), h: height - 14 - 34 };

  const chart = useMemo(() => {
    if (!usable.length || width < 200) return null;
    const sx = logScale(usable.map(across), area.x, area.x + area.w);
    const q = linearTicks(Math.min(...usable.map(quality)), Math.max(...usable.map(quality)));
    const sy = (v: number) => area.y + area.h - ((v - q.lo) / (q.hi - q.lo)) * area.h;
    const dots = [...usable]
      .sort((a, b) => quality(b) - quality(a))
      .map((r) => ({ id: r.system_key, row: r, x: sx(across(r)), y: sy(quality(r)), labelWidth: measure(modelName(r)) }));
    const labels = placeLabels(dots, area, narrow ? [11, 22] : undefined);
    const xTicks = ticksWithin(axis.ticks, sx, area.x, area.x + area.w, narrow ? 48 : 60);
    return { sx, sy, q, dots, labels, xTicks };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rows, x, y, width, withoutVotes]);

  const current = hover || picked || chart?.dots[0]?.id || "";
  const chosen = usable.find((r) => r.system_key === current) ?? usable[0];
  const shot = chosen && sceneOf(chosen, scene.id);
  const of = chosen && { judge: rowJudge(chosen), time: rowTime(chosen), cost: rowCost(chosen, wrong), energy: rowEnergy(chosen, wrong) };

  function nearest(e: React.PointerEvent<SVGSVGElement>): string {
    if (!chart) return "";
    const r = e.currentTarget.getBoundingClientRect();
    const px = e.clientX - r.left;
    const py = e.clientY - r.top;
    const label = chart.labels.find((l) => px >= l.x && px <= l.x + l.w && py >= l.y && py <= l.y + l.h);
    if (label) return label.id;
    let best = "";
    let far = 36;
    for (const d of chart.dots) {
      const distance = Math.hypot(d.x - px, d.y - py);
      if (distance < far) {
        far = distance;
        best = d.id;
      }
    }
    return best;
  }

  return (
    <section className="tradeoff" aria-labelledby="tradeoff-title">
      <div className="section-head">
        <h2 id="tradeoff-title">Quality against {axis.label.toLowerCase()}</h2>
        <div className="choices">
          <Choice legend="Up the side" name="chart-y" value={y} onChange={setY} options={[["score", "Score"], ["judges", `${judgeWord({ judge_panel: models[0]?.judge_panel })} only`]]} />
          <Choice
            legend="Along the bottom"
            name="chart-x"
            value={x}
            onChange={setX}
            options={(["time", "cost", "energy"] as const).map((k) => [k, AXES[k].label] as const)}
          />
        </div>
      </div>

      <div className="tradeoff-in">
        <div>
          <div className="plot" ref={box} style={{ height }}>
            {chart ? (
              <svg
                width={width}
                height={height}
                role="img"
                aria-label={`${usable.length} models by ${y === "score" ? "score" : "AI judging"} and ${axis.label.toLowerCase()}. The list above has the same numbers.`}
                onPointerMove={(e) => e.pointerType === "mouse" && setHover(nearest(e))}
                onPointerLeave={() => setHover("")}
                onClick={(e) => {
                  const hit = nearest(e as unknown as React.PointerEvent<SVGSVGElement>);
                  if (hit) setPicked(hit);
                }}
              >
                {chart.q.ticks.map((t) => (
                  <g key={t}>
                    <line className="rule" x1={area.x} x2={area.x + area.w} y1={chart.sy(t)} y2={chart.sy(t)} />
                    <text className="tick" x={area.x - 8} y={chart.sy(t)} dy="0.35em" textAnchor="end">{points(t)}</text>
                  </g>
                ))}
                {chart.xTicks.map((t) => (
                  <text key={t} className="tick" x={chart.sx(t)} y={height - 12} textAnchor="middle">{axis.tick(t)}</text>
                ))}
                {chart.labels.map((l) => l.leader && <line key={l.id} className="leader" {...l.leader} />)}
                {chart.dots.map((d) => (
                  <circle
                    key={d.id}
                    className={`dot${d.row.is_local ? " local" : ""}${d.id === current ? " on" : ""}`}
                    cx={d.x}
                    cy={d.y}
                    r={d.id === current ? DOT_RADIUS + 2 : DOT_RADIUS}
                  />
                ))}
                {chart.labels.map((l) => (
                  <text key={l.id} className={l.id === current ? "label on" : "label"} x={l.x + 1} y={l.y + l.h / 2} dy="0.35em">
                    {modelName(chart.dots.find((d) => d.id === l.id)!.row)}
                  </text>
                ))}
              </svg>
            ) : (
              width > 0 && <p className="empty">{axis.label} was not measured for these models.</p>
            )}
          </div>
          <p className="axis-title">{axis.title}</p>
          <ul className="legend">
            <li><span className="key" aria-hidden="true" />Used through an API{x === "cost" ? ", cost is the API price" : ""}</li>
            <li><span className="key local" aria-hidden="true" />Run locally{x === "cost" ? ", cost is electricity without the hardware" : ""}</li>
            {measured.length < models.length && <li>{models.length - measured.length} not shown: {axis.label.toLowerCase()} not measured</li>}
            {usable.length < measured.length && <li>{measured.length - usable.length} not shown: {y === "score" ? "no score" : "not judged"}</li>}
            {partly > 0 && <li>{partly} with some scenes missing</li>}
            {chart && chart.labels.length < chart.dots.length && <li>Tap a dot without a name to see it</li>}
          </ul>
          {low > 0 && <TooLow energy={x === "energy"}>{low} of these {x === "cost" ? "costs" : "readings"} {low === 1 ? "is" : "are"} too low</TooLow>}
        </div>

        {chosen && of && (
          <div className="readout">
            <Frame
              src={shot?.screenshot_url ?? ""}
              alt={`${scene.name} by ${modelName(chosen)}`}
              sizes="(max-width: 999px) 94vw, 340px"
              missing={missingPicture(shot)}
            />
            <label className="field">
              <span className="sr">Model shown</span>
              <select value={chosen.system_key} onChange={(e) => setPicked(e.target.value)}>
                {usable.map((r) => (
                  <option key={r.system_key} value={r.system_key}>
                    {modelName(r)}
                    {r.effort ? `, ${r.effort}` : ""}
                  </option>
                ))}
              </select>
            </label>
            <dl className="readout-facts">
              <div><dt>{withoutVotes ? "Score without votes" : "Score"}</dt><dd>{points(rowScore(chosen, withoutVotes))}</dd></div>
              <div><dt>{judgeWord(chosen)}</dt><dd>{of.judge ? `${of.judge.mean.toFixed(1)} of 100` : "Not judged"}{of.judge?.cover && <small>{of.judge.cover}</small>}</dd></div>
              <div><dt>Build time</dt><dd>{timeText(of.time?.s)}{of.time?.cover && <small>{of.time.cover}</small>}</dd></div>
              <div><dt>Cost</dt><dd>{costText(of.cost)}{of.cost?.note && <small>{of.cost.note}</small>}</dd></div>
              <div><dt>Energy</dt><dd>{energyText(of.energy)}{(of.energy?.cover || of.energy?.low) && <small>{join(of.energy.cover, of.energy.low && "too low")}</small>}</dd></div>
            </dl>
            {shot?.run_id && <Link className="button" {...runLink(shot.run_id, cutoff)}>{attemptLinkText(shot)}</Link>}
          </div>
        )}
      </div>
    </section>
  );
}

function Choice<T extends string>({ legend, name, value, options, onChange }: {
  legend: string;
  name: string;
  value: T;
  options: readonly (readonly [T, string])[];
  onChange: (v: T) => void;
}) {
  return (
    <fieldset className="choice">
      <legend className="sr">{legend}</legend>
      {options.map(([v, label]) => (
        <label key={v}>
          <input type="radio" name={name} checked={v === value} onChange={() => onChange(v)} />
          <span>{label}</span>
        </label>
      ))}
    </fieldset>
  );
}
