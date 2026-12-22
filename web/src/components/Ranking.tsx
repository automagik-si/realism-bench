import { useId, useState } from "react";
import { SCENES, sceneName } from "../scenes.ts";
import { buildAgentCopyText, formatContextSlots, formatTokens, formatWh, localHardwareComparePerSceneUSD } from "../types";
import type { LeaderboardRow } from "../types";
import {
  badgeText, costKind, countText, effortText, idText, isSuite2Scoring, judgeNames, missingPicture, modelName, plainCost, plainTime, points, programText, rankText, reasonText,
  rowTags, sceneNotes, scoreParts, severalJudges,
} from "../plain.ts";
import { Link, runLink } from "../nav";
import { costTooLow, energyTooLow, useWrongRuns, WRONG_CHIP } from "../power.ts";
import { Frame } from "./Frame";
import { CopyButton, Facts, Parts } from "./Parts";

interface Props {
  rows: LeaderboardRow[];
  /** False while the list is in another order than the score: then the server's ranks do not apply. */
  official: boolean;
  withoutVotes: boolean;
  hardwareRate: number;
  cutoff: string;
}

export function Ranking({ rows, official, withoutVotes, hardwareRate, cutoff }: Props) {
  const ranked = official && rows.some((r) => r.rank > 0);
  return (
    <div className={ranked ? "board ranked" : "board"}>
      <div className="board-head" aria-hidden="true">
        {ranked && <span>Rank</span>}
        <span>Model</span>
        <span>Its {rows[0]?.scene_scores?.length === 1 ? "scene" : "five scenes"}</span>
        <span className="end">{withoutVotes ? "Score without votes" : "Score"}</span>
        <span className="end">Time per scene</span>
        <span className="end">Cost per scene</span>
        <span />
      </div>
      <ol>
        {rows.map((row) => (
          <Row
            key={`${row.system_key}:${row.task}`}
            row={row}
            ranked={ranked}
            withoutVotes={withoutVotes}
            hardwareRate={hardwareRate}
            cutoff={cutoff}
          />
        ))}
      </ol>
    </div>
  );
}

interface RowProps {
  row: LeaderboardRow;
  ranked: boolean;
  withoutVotes: boolean;
  hardwareRate: number;
  cutoff: string;
}

function Row({ row, ranked, withoutVotes, hardwareRate, cutoff }: RowProps) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const tooLow = costTooLow(row, useWrongRuns());
  const name = row.is_reality ? "Real camera footage" : modelName(row);
  const scenes = SCENES.map((s) => row.scene_scores?.find((x) => x.id === s.id)).filter((s) => s !== undefined);
  const score = withoutVotes ? row.score_automation ?? row.score : row.score;

  return (
    <li className={open ? "row open" : "row"}>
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
          <Tags row={row} />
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
        <div className="row-num time">
          {row.is_reality ? "" : <Measure value={plainTime(row.avg_wall_s)} note={coverage(row.wall_coverage)} />}
        </div>
        <div className="row-num">
          {row.is_reality ? "" : <Measure value={row.has_cost ? plainCost(row.avg_cost_usd) : plainCost()} note={costKind(row.cost_basis, tooLow)} />}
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
        {open && <Details row={row} withoutVotes={withoutVotes} hardwareRate={hardwareRate} cutoff={cutoff} score={score} />}
      </div>
    </li>
  );
}

/** "4/5" matters, "5/5" does not. */
function coverage(text?: string): string {
  const [have, all] = (text ?? "").split("/");
  return have && all && have !== all ? `${have} of ${all} scenes measured` : "";
}

function Measure({ value, note }: { value: string; note: string }) {
  return (
    <>
      <span className={value === "Not measured" ? "none" : undefined}>{value}</span>
      {note && value !== "Not measured" && <small>{note}</small>}
    </>
  );
}

function Tags({ row }: { row: LeaderboardRow }) {
  const tags = rowTags(row);
  if (!tags.length) return null;
  return (
    <ul className="tags">
      {tags.map((t) => (
        <li key={t}>{t}</li>
      ))}
    </ul>
  );
}

export function Details({ row: r, withoutVotes, hardwareRate, cutoff, score }: Omit<RowProps, "ranked"> & { score: number }) {
  const v2 = isSuite2Scoring(r.scoring_version);
  const wrong = useWrongRuns();
  const low = costTooLow(r, wrong);
  const lowEnergy = energyTooLow(r, wrong);
  const parts = scoreParts(
    withoutVotes ? { ...r, score_craft: r.score_craft_cold ?? r.score_craft, score_turing: 0 } : r,
    r.scoring_version,
  );
  const withHardware = localHardwareComparePerSceneUSD(
    r.is_local, hardwareRate, r.has_cost && r.avg_cost_usd ? r.avg_cost_usd : 0, r.avg_wall_s, r.suite_wall_verified, r.suite_wall_s, r.amortized_s,
  );
  const range = r.score_low !== undefined && r.score_high !== undefined && r.score_high > r.score_low;
  const percent = (n?: number) => `${(n ?? 0).toFixed(0)}%`;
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
            [severalJudges(r) ? "Judges' mean score" : "Judge's mean score", typeof r.avg_judge_score === "number" ? `${r.avg_judge_score.toFixed(1)} of 100, ${r.judge_count ?? 0} of ${r.scenes_total} scenes` : ""],
            ["Judge panel", idText(r.judge_panel)],
            ["Picture quality with votes", typeof r.mean_craft_q === "number" && r.score_craft_cold !== undefined && r.score_craft_cold !== r.score_craft ? `${r.mean_craft_q.toFixed(1)} of 100` : ""],
            ["Picture points without votes", r.score_craft_cold !== undefined && r.score_craft_cold !== r.score_craft ? points(r.score_craft_cold) : ""],
            ["Score without human votes", v2 && r.score_automation !== undefined ? points(r.score_automation) : ""],
            ["Possible range", range ? `${points(r.score_low)} to ${points(r.score_high)}, until the judging is finished` : ""],
            ["Why it has no rank", r.exclusion_reasons?.length ? r.exclusion_reasons.map(reasonText).join("; ") : ""],
          ]}
        />
      </section>
      <section>
        <h4>Time, cost and energy</h4>
        <Facts
          items={[
            ["Slowest scene", r.max_wall_s ? plainTime(r.max_wall_s) : ""],
            ["Scenes timed", r.wall_coverage],
            ["Cost per scene", plainCost(r.has_cost ? r.avg_cost_usd : 0)],
            ["Cost of all scenes", r.total_cost_usd ? plainCost(r.total_cost_usd) : ""],
            ["Kind of cost", costKind(r.cost_basis, low)],
            ["Why it is too low", (low || lowEnergy) && WRONG_CHIP],
            ["Scenes with a cost", r.cost_coverage],
            [`With hardware at $${hardwareRate.toFixed(2)} an hour`, withHardware > 0 ? `${plainCost(withHardware)} per scene, an estimate` : ""],
            ["Energy per scene", r.has_energy ? `${formatWh(r.avg_energy_wh)}${lowEnergy ? ", too low" : ""}` : "Not measured"],
            ["Energy of all scenes", r.has_energy && r.total_energy_wh ? `${formatWh(r.total_energy_wh)}${lowEnergy ? ", too low" : ""}` : ""],
            ["Mean power", r.has_energy && r.avg_watts ? `${Math.round(r.avg_watts)} W${lowEnergy ? ", of the wrong chip" : ""}` : ""],
            ["Extra attempts", (r.retry_runs_count ?? 0) > 0 ? `${r.retry_runs_count}, ${plainCost(r.total_attempted_cost_usd)} for all attempts` : ""],
            ["Attempts that passed", r.attempts ? `${r.attempts_passed ?? 0} of ${r.attempts}` : ""],
            ["Not explained yet", r.unclassified_failures ? `${countText(r.unclassified_failures, "failed attempt")}. Nobody has decided yet why.` : ""],
            ["Never reached a model", r.infrastructure_failures ? `${countText(r.infrastructure_failures, "attempt")}, not counted` : ""],
            ["Five scenes at once", r.suite_wall_verified && r.suite_wall_s ? `${plainTime(r.suite_wall_s)} in total, ${r.throughput_per_hour?.toFixed(1)} scenes an hour, ${r.overlap?.toFixed(2)}× overlap, ${plainTime(r.amortized_s)} each` : ""],
          ]}
        />
      </section>
      </div>
      <section>
        <h4>How it was run</h4>
        <Facts
          items={[
            ["Agent program", programText(r.harness, r.harness_version)],
            ["Model id", r.model],
            ["Open weights", r.is_open_weights ? "Yes" : ""],
            ["Hardware", r.hardware_gpu || recipe?.hardware_gpus],
            ["Setup", recipe?.badge || recipe?.id],
            ["Context", recipe ? formatContextSlots(recipe.context_window, recipe.parallel_slots).replace("—", "") : ""],
            ["Weights licence", recipe?.weights_license],
            ["Helpers at once", r.max_parallel_subagents ? `up to ${r.max_parallel_subagents}, who wrote ${Math.round(r.avg_modular_files ?? 0)} files per scene` : "None"],
            ["Tokens written per scene", formatTokens(r.avg_output_tokens).replace("—", "")],
            ["Tokens per second", r.effective_tok_per_s ? r.effective_tok_per_s.toFixed(1) : ""],
            ["Frame rate", r.avg_fps ? `${Math.round(r.avg_fps)} fps${r.is_realtime ? ", real time in every scene" : ""}` : ""],
            ["Human ratings", (r.tier_votes ?? 0) > 0 ? `${r.avg_realism_tier?.toFixed(1)} of 5, ${r.tier_votes} ratings` : "None verified"],
            ["Taken for real", (r.fooling_total ?? 0) > 0 ? `${r.fooled_count} of ${r.fooling_total}, ${percent(r.fooling_rate)} (95% interval ${percent(r.fooling_ci_low)} to ${percent(r.fooling_ci_high)}), ${r.distinct_voters ?? 0} voters` : ""],
            ["Side-by-side votes", r.votes > 0 ? `rating ${Math.round(r.rating)} ± ${Math.round(r.ci_half_width)}, ${r.wins} won, ${r.losses} lost, ${r.arena_opponents ?? 0} opponents` : "None"],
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
              {(r.scene_scores ?? []).map((s) => (
                <tr key={s.id}>
                  <th scope="row">
                    {s.run_id && s.completed ? <Link {...runLink(s.run_id, cutoff)}>{sceneName(s.id)}</Link> : sceneName(s.id)}
                    {sceneNotes(s).map((n) => <small key={n}>{n}</small>)}
                  </th>
                  <td>{points(s.score)}</td>
                  <td>{typeof s.judge_score === "number" ? s.judge_score.toFixed(1) : "–"}</td>
                  <td>{points(s.score_craft)}</td>
                  <td>{points(s.score_speed)}</td>
                  <td>{points(s.score_efficiency)}</td>
                  <td>{plainTime(s.wall_s).replace("Not measured", "–")}</td>
                  <td>
                    {plainCost(s.cost_effective_usd ?? s.cost_usd).replace("Not measured", "–")}
                    {costTooLow({ scene_scores: [s] }, wrong) && <small>too low</small>}
                  </td>
                  <td>
                    {formatWh(s.energy_wh).replace("—", "–")}
                    {energyTooLow({ scene_scores: [s] }, wrong) && <small>too low</small>}
                  </td>
                  <td>{s.avg_fps ? `${Math.round(s.avg_fps)} fps` : "–"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </section>
    </div>
  );
}
