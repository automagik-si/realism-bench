import { useId, useMemo, useRef, useState } from "react";
import { SCENES, sceneName } from "../scenes.ts";
import { buildAgentCopyText, formatContextSlots, localHardwareComparePerSceneUSD } from "../types";
import type { LeaderboardRow } from "../types";
import {
  badgeText, countText, effortText, exclusions, FAILURES_AND_SCORES, idText, isSuite2Scoring, judgeNames, listed, missingPicture, modelName, points, programText, rankText, reasonText,
  newestGate, rowTags, sceneNotes, scoreParts, severalJudges,
} from "../plain.ts";
import { Link, runLink } from "../nav";
import { useWrongRuns, WRONG_CHIP, WRONG_CHIP_ENERGY } from "../power.ts";
import { rowScore } from "../order";
import {
  amount, attemptsText, costText, energyText, failuresText, fpsText, hasFailures, join, NOT_MEASURED, pairsText, ratingsText, rowCost, rowEnergy, rowFilesText,
  rowFpsText, rowHelpersText, rowJudge, rowSpeedText, rowTime, rowTokensText, sceneCost, sceneEnergy, sceneJudge, takenForRealText, timeText,
} from "../values.ts";
import { foldVariants } from "../variants.ts";
import { Frame } from "./Frame";
import { CopyButton, Facts, Parts } from "./Parts";

interface Props {
  rows: LeaderboardRow[];
  /** False while the list is in another order than the score: then the server's ranks do not apply. */
  official: boolean;
  /** Variants without a rank wait behind a button when a better one of the same model is listed. */
  fold?: boolean;
  withoutVotes: boolean;
  hardwareRate: number;
  cutoff: string;
}

export function Ranking({ rows, official, fold = false, withoutVotes, hardwareRate, cutoff }: Props) {
  const ranked = official && rows.some((r) => r.rank > 0);
  const [all, setAll] = useState(false);
  const board = useRef<HTMLDivElement>(null);
  const { hidden, bases } = useMemo(() => foldVariants(rows), [rows]);
  const newest = newestGate(rows);
  const folded = fold && ranked && !all && hidden.size > 0;
  const shown = folded ? rows.filter((r) => !hidden.has(r.system_key)) : rows;
  // The server puts every model with a rank before the others.
  const others = ranked ? rows.filter((r) => !r.is_reality && !(r.rank > 0)) : [];
  const from = others.length > 0 ? shown.findIndex((r) => others.includes(r)) : -1;
  const list = (part: LeaderboardRow[]) => (
    <ol>
      {part.map((row) => (
        <Row key={`${row.system_key}:${row.task}`} row={row} ranked={ranked} newest={newest} withoutVotes={withoutVotes} hardwareRate={hardwareRate} cutoff={cutoff} />
      ))}
    </ol>
  );

  function unfold() {
    setAll(true);
    // The button is gone, so the first new row takes the focus.
    const first = rows.findIndex((r) => hidden.has(r.system_key));
    requestAnimationFrame(() => board.current?.querySelectorAll<HTMLElement>(".row .round")[first]?.focus({ preventScroll: true }));
  }

  return (
    <div className={ranked ? "board ranked" : "board"} ref={board}>
      <div className="board-head" aria-hidden="true">
        {ranked && <span>Rank</span>}
        <span>Model</span>
        <span>Its {rows[0]?.scene_scores?.length === 1 ? "scene" : "five scenes"}</span>
        <span className="end">{withoutVotes ? "Score without votes" : "Score"}</span>
        <span className="end">Time per scene</span>
        <span className="end">Cost per scene</span>
        <span />
      </div>
      {list(from < 0 ? shown : shown.slice(0, from))}
      {others.length > 0 && <Unranked rows={others} visible={from < 0 ? [] : shown.slice(from)} above={rows.filter((r) => r.rank > 0)} />}
      {from >= 0 && list(shown.slice(from))}
      {folded && (
        <button type="button" className="unfold" onClick={unfold}>
          Show {countText(hidden.size, "more variant")} of {listed(bases.map(modelName))}
        </button>
      )}
    </div>
  );
}

/** Where the ranks end, and why. visible are those of the rows that do not wait behind the button. */
function Unranked({ rows, visible, above }: { rows: LeaderboardRow[]; visible: LeaderboardRow[]; above: LeaderboardRow[] }) {
  const reasons = new Map<string, number>();
  for (const r of rows) for (const code of new Set(exclusions(r))) reasons.set(code, (reasons.get(code) ?? 0) + 1);
  const known = [...reasons].sort((a, b) => b[1] - a[1]);
  const lowest = Math.min(...above.map((r) => r.score));
  const higher = rows.filter((r) => r.score > lowest);
  return (
    <div className="unranked">
      <h3>{countText(rows.length, "model or variant", "models and variants")} without a rank</h3>
      <p>
        {known.length > 0 && <>Why: {known.map(([code, n]) => `${reasonText(code)}${n < rows.length ? ` (${n})` : ""}`).join("; ")}. </>}
        {/* Only where the list shows it: a sentence about rows that wait would contradict those in sight. */}
        {higher.some((r) => visible.includes(r)) && `${rows.length === 1 ? "It stands" : higher.length === 1 ? "One of them stands" : "Some of them stand"} below a ranked model with a lower score. `}
        {known.length > 1 && "Open a model to see its own reason."}
      </p>
    </div>
  );
}

interface RowProps {
  row: LeaderboardRow;
  ranked: boolean;
  newest: number;
  withoutVotes: boolean;
  hardwareRate: number;
  cutoff: string;
}

function Row({ row, ranked, newest, withoutVotes, hardwareRate, cutoff }: RowProps) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const cost = rowCost(row, useWrongRuns());
  const time = rowTime(row);
  const name = row.is_reality ? "Real camera footage" : modelName(row);
  const scenes = SCENES.map((s) => row.scene_scores?.find((x) => x.id === s.id)).filter((s) => s !== undefined);
  const score = rowScore(row, withoutVotes);

  return (
    <li className={`row${open ? " open" : ""}${ranked && !row.is_reality && !(row.rank > 0) ? " no-rank" : ""}`}>
      <div className="row-main">
        {ranked && (
          <span className="row-rank">
            {rankText(row) ? (
              <>
                <span className="sr">Rank </span>
                {rankText(row)}
              </>
            ) : (
              <span className="sr">No rank</span>
            )}
          </span>
        )}
        <div className="row-name">
          <h3>{name}</h3>
          <p>
            {row.is_reality
              ? "Shown for comparison. It does not compete."
              : [effortText(row.effort), row.provider, row.is_local ? "run locally" : ""].filter(Boolean).join(" · ")}
          </p>
          <Tags row={row} newest={newest} />
        </div>

        <ul className={scenes.length === 1 ? "strip one" : "strip"}>
          {!row.is_reality &&
            scenes.map((s) => {
              const picture = (
                <Frame
                  src={s.screenshot_url ?? ""}
                  alt={`${sceneName(s.id)} by ${name}`}
                  sizes={scenes.length === 1 ? "240px" : "(max-width: 899px) 19vw, 128px"}
                  missing={missingPicture(s)}
                />
              );
              return <li key={s.id}>{s.run_id && s.completed ? <Link {...runLink(s.run_id, cutoff)}>{picture}</Link> : picture}</li>;
            })}
        </ul>

        <div className="row-score">
          <span className="sr">Score </span>
          {points(score)}
        </div>
        <div className={time && !row.is_reality ? "row-num time" : "row-num"}>
          {row.is_reality ? "" : <Measure value={timeText(time?.s)} note={time?.cover} />}
        </div>
        <div className="row-num">
          {row.is_reality ? "" : <Measure value={costText(cost)} note={cost?.note} />}
        </div>
        <button type="button" className="round" aria-expanded={open} aria-controls={id} onClick={() => setOpen((o) => !o)}>
          <span className="sr">
            {open ? "Hide" : "Show"} the details of {name}
          </span>
          <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
            <path d="m3 6 5 5 5-5" strokeLinecap="round" strokeLinejoin="round" />
          </svg>
        </button>
      </div>
      <div id={id} hidden={!open}>
        {open && <Details row={row} newest={newest} withoutVotes={withoutVotes} hardwareRate={hardwareRate} cutoff={cutoff} score={score} />}
      </div>
    </li>
  );
}

function Measure({ value, note }: { value: string; note?: string }) {
  return (
    <>
      <span className={value === NOT_MEASURED ? "none" : undefined}>{value}</span>
      {note && <small>{note}</small>}
    </>
  );
}

function Tags({ row, newest }: { row: LeaderboardRow; newest: number }) {
  const tags = [...rowTags(row, newest), failuresText(row)].filter(Boolean);
  if (!tags.length) return null;
  return (
    <ul className="tags">
      {tags.map((t) => (
        <li key={t}>{t}</li>
      ))}
    </ul>
  );
}

export function Details({ row: r, newest, withoutVotes, hardwareRate, cutoff, score }: Omit<RowProps, "ranked"> & { score: number | null }) {
  const v2 = isSuite2Scoring(r.scoring_version);
  const wrong = useWrongRuns();
  const cost = rowCost(r, wrong);
  const energy = rowEnergy(r, wrong);
  const judge = rowJudge(r);
  const time = rowTime(r);
  const attempts = amount(r.total_attempted_cost_usd);
  const parts = scoreParts(
    withoutVotes ? { ...r, score_craft: r.score_craft_cold, score_turing: 0 } : r,
    r.scoring_version,
    { judging: !judge, cost: !cost, time: !time, frames: amount(r.avg_fps) === null },
  );
  const withHardware = cost ? localHardwareComparePerSceneUSD(r.is_local, hardwareRate, cost.usd, r.avg_wall_s, r.suite_wall_verified, r.suite_wall_s, r.amortized_s) : 0;
  const range = r.score_low !== undefined && r.score_high !== undefined && r.score_high > r.score_low;
  const recipe = r.recipe;

  return (
    <div className="details">
      <div>
      <section>
        <h4>Where the points come from</h4>
        <Parts parts={parts} total={score} />
        <Facts
          items={[
            ["Judged by", judgeNames(r.judge_models) || "Not judged yet"],
            [severalJudges(r) ? "Judges' mean score" : "Judge's mean score", judge ? `${judge.mean.toFixed(1)} of 100, ${judge.have} of ${r.scenes_total} scenes` : ""],
            ["Judge panel", idText(r.judge_panel)],
            ["Picture quality with votes", typeof r.mean_craft_q === "number" && r.score_craft_cold !== undefined && r.score_craft_cold !== r.score_craft ? `${r.mean_craft_q.toFixed(1)} of 100` : ""],
            ["Picture points without votes", r.score_craft_cold !== undefined && r.score_craft_cold !== r.score_craft ? points(r.score_craft_cold) : ""],
            ["Score without human votes", v2 && r.score_automation !== undefined ? points(r.score_automation) : ""],
            ["Possible range", range ? `${points(r.score_low)} to ${points(r.score_high)}, until the judging is finished` : ""],
            ["Why it has no rank", exclusions(r).map(reasonText).join("; ")],
          ]}
        />
      </section>
      <section>
        <h4>Time, cost and energy</h4>
        <Facts
          items={[
            ["Slowest scene", timeText(r.max_wall_s, "")],
            ["Scenes timed", time && `${time.have} of ${r.scenes_total}`],
            ["Cost per scene", costText(cost)],
            ["Cost of all scenes", cost && costText(cost.total, "")],
            ["Kind of cost", cost?.note],
            ["Why it is too low", cost?.low ? WRONG_CHIP : energy?.low && WRONG_CHIP_ENERGY],
            ["Scenes with a cost", r.cost_coverage?.replace("/", " of ")],
            [`With hardware at $${hardwareRate.toFixed(2)} an hour`, withHardware > 0 ? `${costText(withHardware)} per scene, an estimate` : ""],
            ["Energy per scene", join(energyText(energy), energy?.cover, energy?.low && "too low")],
            ["Energy of all scenes", energy?.total && join(energyText(energy.total), energy.low && "too low")],
            ["Mean power", energy?.watts && join(`${Math.round(energy.watts)} W`, energy.cover, energy.low && "of the wrong chip")],
            ["Extra attempts", amount(r.retry_runs_count) && join(String(r.retry_runs_count), attempts && `${costText(attempts)} for every attempt with a known cost`, attempts && cost?.low && "too low")],
            ["Five scenes at once", r.suite_wall_verified && amount(r.suite_wall_s) && join(
              `${timeText(r.suite_wall_s)} in total`,
              amount(r.throughput_per_hour) && `${r.throughput_per_hour!.toFixed(1)} scenes an hour`,
              amount(r.overlap) && `${r.overlap!.toFixed(2)}× overlap`,
              amount(r.amortized_s) && `${timeText(r.amortized_s)} each`,
            )],
          ]}
        />
      </section>
      </div>
      <section>
        <h4>How it was run</h4>
        <Facts
          items={[
            ["Attempts", attemptsText(r)],
            ["Failures and scores", hasFailures(r) && FAILURES_AND_SCORES],
            ["Agent program", programText(r.harness, r.harness_version)],
            ["Model id", r.model],
            ["Open weights", r.is_open_weights ? "Yes" : ""],
            ["Hardware", r.hardware_gpu || recipe?.hardware_gpus],
            ["Setup", recipe?.badge || recipe?.id],
            ["Context", recipe ? formatContextSlots(recipe.context_window, recipe.parallel_slots).replace("—", "") : ""],
            ["Weights licence", recipe?.weights_license],
            ["Helpers at once", rowHelpersText(r)],
            ["Added source files per scene", rowFilesText(r)],
            ["Tokens written per scene", rowTokensText(r)],
            ["Tokens per second", rowSpeedText(r)],
            ["Frame rate", rowFpsText(r)],
            ["Human ratings", ratingsText(r)],
            ["Taken for real", join(takenForRealText(r), takenForRealText(r) && amount(r.distinct_voters) && `${r.distinct_voters} voters`)],
            ["Side-by-side votes", pairsText(r)],
            ["Best at one thing", r.badges?.length ? r.badges.map(badgeText).join("; ") : ""],
          ]}
        />
        {recipe && (
          <div className="buttons">
            <CopyButton text={buildAgentCopyText(recipe)} label="Copy setup prompt" />
            {recipe.recipe_card_url && (
              <a className="button quiet" href={recipe.recipe_card_url} target="_blank" rel="noreferrer">
                Open setup card
              </a>
            )}
          </div>
        )}
      </section>
      <section className="wide">
        <h4>Scene by scene</h4>
        <div className="scroll" tabIndex={0} role="region" aria-label="Scene by scene, scrolls sideways">
          <table className="grid">
            <thead>
              <tr>
                {["Scene", "Score", severalJudges(r) ? "Judges" : "Judge", "Picture", "Speed", "Cost", "Build time", "Spend", "Energy", "Frame rate"].map((h) => (
                  <th key={h} scope="col">{h}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {(r.scene_scores ?? []).map((s) => {
                const [spend, used, judged] = [sceneCost(r, s, wrong), sceneEnergy(s, wrong), sceneJudge(s)];
                return (
                <tr key={s.id}>
                  <th scope="row">
                    {s.run_id && s.completed ? <Link {...runLink(s.run_id, cutoff)}>{sceneName(s.id)}</Link> : sceneName(s.id)}
                    {sceneNotes(s, newest).map((n) => <small key={n}>{n}</small>)}
                  </th>
                  <td>{points(s.score)}</td>
                  <td>{judged === null ? "–" : judged.toFixed(1)}</td>
                  <td>{judged === null && !s.score_craft ? "–" : points(s.score_craft)}</td>
                  <td>{points(s.score_speed)}</td>
                  <td>{points(s.score_efficiency)}</td>
                  <td>{timeText(s.wall_s, "–")}</td>
                  <td>{costText(spend, "–")}{spend?.low && <small>too low</small>}</td>
                  <td>{energyText(used, "–")}{used?.low && <small>too low</small>}</td>
                  <td>{fpsText(s.avg_fps, "–")}</td>
                </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </section>
    </div>
  );
}
