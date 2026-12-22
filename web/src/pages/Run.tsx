import "../styles/run.css";
import { useEffect, useRef, useState } from "react";
import { NO_FILTERS, useBoard } from "../board";
import { Frame } from "../components/Frame";
import { CopyButton, Facts, Parts } from "../components/Parts";
import { Link, runLink } from "../nav";
import {
  costKind, criterionText, effortText, idText, isSuite2Scoring, judgeScore, modelName, notCountedText, plainCost, plainTime, points, programText, scoreParts, withoutReferences,
} from "../plain.ts";
import { findScene, sceneName, sceneOf, timecode, type Scene } from "../scenes.ts";
import type { EvalReport, JudgeReport, PanelReport, RunBundle, RunScoreSummary } from "../types";
import { buildAgentCopyText, formatContextSlots, formatDetailRealityFooling, formatTokens, formatUSD, formatWh, friendlyModelName } from "../types";

interface Props {
  id: string;
  voteCutoff?: string;
}

export function Run({ id, voteCutoff }: Props) {
  const [run, setRun] = useState<RunBundle | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    let stale = false;
    setRun(null);
    setError("");
    const query = voteCutoff ? `?vote_cutoff=${encodeURIComponent(voteCutoff)}` : "";
    fetch(`/api/v1/runs/${id}${query}`)
      .then(async (r) => {
        if (r.status === 404) throw new Error("There is no published run at this address.");
        if (!r.ok) throw new Error("The run could not be loaded. Reload the page to try again.");
        return (await r.json()) as RunBundle;
      })
      .then((b) => !stale && setRun(b))
      .catch((e: Error) => !stale && setError(e instanceof TypeError ? "The run could not be loaded. Check your connection and reload the page." : e.message));
    return () => {
      stale = true;
    };
  }, [id, voteCutoff]);

  useEffect(() => {
    if (run) document.title = `${modelName(run.meta)}, ${sceneName(run.meta.task)} · Realism Mark`;
  }, [run]);

  if (error) {
    return (
      <div className="page">
        <div className="empty">
          <p>{error}</p>
          <Link className="button" href="/">See all models</Link>
        </div>
      </div>
    );
  }
  if (!run) {
    return <div className="room film" aria-busy="true"><div className="film-box"><span className="frame" /></div></div>;
  }

  const { meta, eval: ev, score } = run;
  const scene = findScene(meta.task);
  const mark = judgeScore(run);

  return (
    <>
      <Film run={run} scene={scene} />
      <div className="page run">
        <header className="run-head">
          <dl className="run-marks">
            <div>
              <dt>Score</dt>
              <dd>{points(score?.total)}<small>of 10,000</small></dd>
            </div>
            <div>
              <dt>AI judges</dt>
              <dd>{mark === null ? <span className="none">Not finished</span> : <>{Math.round(mark)}<small>of 100</small></>}</dd>
            </div>
            <div>
              <dt>Build time</dt>
              <dd>{plainTime(meta.wall_s)}</dd>
            </div>
            <div>
              <dt>Cost</dt>
              <dd>
                {plainCost(score ? score.cost_effective_usd : meta.usage?.cost_usd)}
                <small>{costKind(score?.cost_basis)}</small>
              </dd>
            </div>
          </dl>
        </header>
        <RunNotes run={run} />
        <Judging run={run} mark={mark} />
        <Making run={run} />
        {ev && <Checks run={run} ev={ev} scene={scene} />}
      </div>
      {scene && meta.suite_version === "2.0" && <Others scene={scene} current={meta.id} voteCutoff={voteCutoff} />}
    </>
  );
}

/* The film */

function Film({ run, scene }: { run: RunBundle; scene?: Scene }) {
  const { meta, eval: ev } = run;
  const video = useRef<HTMLVideoElement>(null);
  const base = `/media/${meta.id}/`;
  const master = ev?.video_file ? base + ev.video_file : "";
  // Runs without the small copy answer 404 for it, and the browser goes on to the master.
  const copy = `${base}web/showcase.mp4`;
  const stills = ev?.checkpoint_shots ?? [];
  const poster = stills[Math.floor(stills.length / 2)];

  // Masters can be over 100 MB. They start by themselves only on a large window, and never when
  // the visitor asks for less motion or less data.
  function start() {
    const v = video.current;
    if (!v || !v.paused) return;
    const saveData = (navigator as { connection?: { saveData?: boolean } }).connection?.saveData;
    const calm = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    const small = v.currentSrc.endsWith("/web/showcase.mp4");
    if (!calm && !saveData && (small || window.matchMedia("(min-width: 900px)").matches)) v.play().catch(() => {});
  }

  return (
    <div className="room film">
      <div className="film-box">
        {master ? (
          <video
            ref={video}
            controls
            loop
            muted
            playsInline
            preload="metadata"
            poster={poster && `${base}${poster}?w=1280`}
            aria-label={`${sceneName(meta.task)} by ${modelName(meta)}. The film has no sound.`}
            onLoadedMetadata={start}
          >
            <source src={copy} type="video/mp4" />
            <source src={master} />
          </video>
        ) : (
          <div className="empty">{meta.failure ? "This attempt failed, so there is no film." : "No film was recorded."}</div>
        )}
      </div>
      <div className="film-foot">
        <div className="film-title">
          <h1>{sceneName(meta.task)}</h1>
          <p>
            by <strong>{modelName(meta)}</strong>
            {meta.effort ? `, ${effortText(meta.effort)}` : ""}
          </p>
        </div>
        {master && scene && stills.length === scene.stops.length && (
          <ul className="chapters">
            {scene.stops.map((t, i) => (
              <li key={t}>
                <button
                  type="button"
                  onClick={() => {
                    const v = video.current;
                    if (!v) return;
                    v.pause();
                    v.currentTime = t;
                  }}
                >
                  <Frame src={base + stills[i]} alt="" sizes="120px" />
                  <span><span className="sr">Go to </span>{timecode(t)}</span>
                </button>
              </li>
            ))}
          </ul>
        )}
        {master && <a href={master} target="_blank" rel="noreferrer">Open the full-quality film</a>}
      </div>
    </div>
  );
}

function RunNotes({ run: { meta, score, eval: ev } }: { run: RunBundle }) {
  const notes: string[] = [];
  if (meta.failure) notes.push(`This attempt failed${meta.failure.reason ? `: ${meta.failure.reason}` : ""}.`);
  else if (ev && !ev.passed) notes.push(`This scene failed the checks${ev.failure_reason ? `: ${ev.failure_reason}` : ""}. It scores zero.`);
  if (score?.energy_status === "not_measured") {
    notes.push("Energy counts as not measured, because the stored reading cannot be trusted.");
  }
  for (const c of score?.corrections ?? []) notes.push(`Corrected on ${c.date}: ${c.reason} (source: ${c.source}).`);
  if (!notes.length) return null;
  return <ul className="notes">{notes.map((n) => <li key={n}>{n}</li>)}</ul>;
}

/* What the judges said */

function Judging({ run, mark }: { run: RunBundle; mark: number | null }) {
  const { judge, judges, score } = run;
  const [full, setFull] = useState(false);
  const say = (t: string) => (full ? t : withoutReferences(t));

  if (judges) {
    const counted = judges.filter((j) => j.counted);
    const others = judges.filter((j) => !j.counted);
    return (
      <section aria-labelledby="judges">
        <h2 id="judges">What the judges said</h2>
        <p className="lead">
          {mark === null
            ? counted.length
              ? `${counted.length} judges have finished, others have not. There is no picture score until all of them have.`
              : "This scene has not been judged yet."
            : `The picture score is the mean of ${counted.length} AI judges. They were not told who made the scene.`}{" "}
          {score?.judge_panel && `Judge panel: ${idText(score.judge_panel)}.`}
        </p>
        <div className="panel">
          {counted.map((j) => <Seat key={j.judge_model} report={j} say={say} />)}
        </div>
        {others.length > 0 && (
          <details className="more">
            <summary>{others.length === 1 ? "1 report that does not count" : `${others.length} reports that do not count`}</summary>
            <div className="panel">{others.map((j, i) => <Seat key={i} report={j} say={say} />)}</div>
          </details>
        )}
      </section>
    );
  }

  if (!judge || mark === null) {
    return (
      <section aria-labelledby="judges">
        <h2 id="judges">What the judge said</h2>
        <p className="lead">This scene has not been judged yet.</p>
      </section>
    );
  }
  return (
    <section aria-labelledby="judges">
      <h2 id="judges">What the judge said</h2>
      <p className="lead">
        {judge.judge_model ? friendlyModelName(judge.judge_model) : "An AI judge"} looked at the film, the stills and the code, and gave the
        picture {mark.toFixed(1)} of 100. This is an AI&apos;s opinion, not a measurement.
      </p>
      <div className="prose">
          {judge.summary && <p className="summary">{say(judge.summary)}</p>}
          <button type="button" className="linklike" aria-pressed={full} onClick={() => setFull((f) => !f)}>
            {full ? "Hide file references" : "Show file references"}
          </button>
      </div>
      <Criteria judge={judge} say={say} />
      <div className="verdict points-made">
        <Points title="What works" items={judge.strengths} say={say} />
        <Points title="What gives it away" items={judge.issues} say={say} />
      </div>
    </section>
  );
}

function Seat({ report: j, say }: { report: PanelReport; say: (t: string) => string }) {
  return (
    <article className="seat">
      <h3>{friendlyModelName(j.judge_model)}</h3>
      <p className="seat-mark">
        {j.overall.toFixed(1)}
        <small>
          of 100
          {j.counted && j.correction ? `, corrected by ${j.correction > 0 ? "+" : ""}${j.correction} because judges use the scale differently` : ""}
        </small>
      </p>
      {!j.counted && <p className="none">{notCountedText(j.reason)}</p>}
      {j.summary && <p>{say(j.summary)}</p>}
    </article>
  );
}

function Criteria({ judge, say }: { judge: JudgeReport; say: (t: string) => string }) {
  if (!judge.criteria?.length) return null;
  return (
    <ul className="criteria">
      {judge.criteria.map((c) => (
        <li key={c.id}>
          <h3>{criterionText(c.id)}</h3>
          <span className="num">{c.score.toFixed(1)}<small> of 10</small></span>
          <span className="meter" aria-hidden="true"><i style={{ width: `${Math.min(100, Math.max(0, c.score * 10))}%` }} /></span>
          {c.notes && <p>{say(c.notes)}</p>}
        </li>
      ))}
    </ul>
  );
}

function Points({ title, items, say }: { title: string; items?: string[]; say: (t: string) => string }) {
  if (!items?.length) return null;
  return (
    <div className="prose">
      <h3>{title}</h3>
      <ul>{items.map((s, i) => <li key={i}>{say(s)}</li>)}</ul>
    </div>
  );
}

/* How it was made */

function parts(score: RunScoreSummary) {
  return scoreParts(
    {
      score_gate: score.score_gate ?? score.gate,
      score_perf: score.score_perf ?? score.perf,
      score_craft: score.score_craft ?? score.craft,
      score_turing: score.score_turing ?? score.turing,
      score_speed: score.score_speed ?? score.speed,
      score_efficiency: score.score_efficiency ?? score.efficiency,
    },
    score.scoring_version,
  );
}

function Making({ run }: { run: RunBundle }) {
  const { meta, score, eval: ev } = run;
  const usage = score?.usage ?? meta.usage;
  const team = meta.orchestration;
  const recipe = meta.recipe;
  // From v2.3 on the server says whether a stored energy reading can be trusted.
  const energy = score?.energy_status && score.energy_status !== "measured" ? null : meta.energy;
  const served = Object.entries(meta.models_served ?? {});
  return (
    <section aria-labelledby="made">
      <h2 id="made">How it was made</h2>
      <div className="made">
        {score && <Parts parts={parts(score)} total={score.total} />}
        <Facts
          items={[
            ["Agent program", programText(meta.harness, meta.harness_version)],
            ["Code written", meta.source_loc ? `${points(meta.source_loc)} lines, ${meta.files_changed} files changed` : ""],
            ["Tokens", usage?.total_tokens ? `${formatTokens(usage.total_tokens)} in total, ${formatTokens(usage.output_tokens)} written` : ""],
            ["Exact cost", score?.cost_effective_usd ? `${formatUSD(score.cost_effective_usd)}, ${costKind(score.cost_basis)}` : "Not measured"],
            ["Energy", energy?.energy_wh ? `${formatWh(energy.energy_wh)}, ${Math.round(energy.avg_watts ?? 0)} W on average` : "Not measured"],
            ["Helpers", team?.subagents_spawned ? `${team.subagents_spawned} started, ${team.max_parallel_subagents ?? 0} at once` : "Worked alone"],
            ["Speed of writing", team?.effective_tok_per_s ? `${team.effective_tok_per_s.toFixed(1)} tokens a second` : ""],
            ["Models that answered", served.map(([m, n]) => `${friendlyModelName(m)} (${formatTokens(n)} tokens)`).join(", ")],
            ["Sandbox", meta.sandbox === "none" ? "Not used" : meta.sandbox],
            ["Plays at", ev?.avg_fps ? `${Math.round(ev.avg_fps)} fps${ev.realtime ? ", real time" : ""}` : ""],
            [
              "Human ratings",
              score && (score.tier_votes ?? 0) > 0
                ? `${score.avg_realism_tier?.toFixed(1)} of 5, ${score.tier_votes} ratings`
                : score && score.reality_votes > 0
                  ? formatDetailRealityFooling(score, "human_rating")
                  : "None verified",
            ],
            ["Taken for real", score && score.reality_votes > 0 ? formatDetailRealityFooling(score, "real_camera") : ""],
          ]}
        />
      </div>

      {recipe && (
        <details className="more">
          <summary>The setup, to run it yourself</summary>
          <Facts
            items={[
              ["Setup", recipe.badge || recipe.id],
              ["Server software", [recipe.engine, recipe.engine_version].filter(Boolean).join(" ")],
              ["Weights", recipe.weights_quant || recipe.weights_repo],
              ["Licence", recipe.weights_license],
              ["Cache", recipe.kv_quant?.toUpperCase()],
              ["Context", formatContextSlots(recipe.context_window, recipe.parallel_slots).replace("—", "")],
              ["Hardware", [recipe.hardware_gpus, recipe.hardware_arch && `(${recipe.hardware_arch})`].filter(Boolean).join(" ")],
              ["Speculative decoding", recipe.spec_decode],
              ["Agent setup", recipe.client_harness],
            ]}
          />
          {recipe.deploy_cmd && <pre tabIndex={0}><code>{recipe.deploy_cmd}</code></pre>}
          <div className="buttons">
            <CopyButton text={buildAgentCopyText(recipe)} label="Copy setup prompt" />
            {recipe.deploy_cmd && <CopyButton text={recipe.deploy_cmd} label="Copy start command" />}
            {recipe.recipe_card_url && <a className="button quiet" href={recipe.recipe_card_url} target="_blank" rel="noreferrer">Open setup card</a>}
            {recipe.profile_url && <a className="button quiet" href={recipe.profile_url} target="_blank" rel="noreferrer">Open settings file</a>}
          </div>
        </details>
      )}
    </section>
  );
}

/* The checks */

const CHECKS: [keyof EvalReport, string][] = [
  ["zero_asset_ok", "Uses no photos, models or fonts from outside"],
  ["rail_ok", "Follows the set camera path"],
  ["determinism_ok", "Draws the same picture every time"],
  ["reload_ok", "Looks the same after a reload"],
  ["seed_sensitive_ok", "Changes when the random seed changes"],
  ["parity_ok", "Plays live as it was filmed"],
  ["counterfactual_ok", "The light changes when the sign is switched off"],
  ["motion_ok", "Moves"],
  ["offrail_ok", "Is solid 3D from other angles"],
];

const ANGLES: [string, string][] = [["left", "From the left"], ["right", "From the right"], ["high", "From above"], ["reverse", "From behind"]];

function Checks({ run, ev, scene }: { run: RunBundle; ev: EvalReport; scene?: Scene }) {
  const { meta } = run;
  const base = `/media/${meta.id}/`;
  const broken = [
    ...(ev.dep_violations ?? []), ...(ev.import_violations ?? []), ...(ev.zero_asset_violations ?? []),
    ...(ev.runtime_hook_hits ?? []), ...(ev.disallowed_requests ?? []),
  ];
  const stills = ev.checkpoint_shots ?? [];
  const offrail = ev.offrail_shots ?? [];
  return (
    <section aria-labelledby="checks">
      <h2 id="checks">How it was checked</h2>
      <ul className="checks">
        {CHECKS.filter(([k]) => typeof ev[k] === "boolean").map(([k, label]) => (
          <li key={k} className={ev[k] ? "pass" : "fail"}>
            <strong>{ev[k] ? "Passed" : "Failed"}</strong> {label}
          </li>
        ))}
      </ul>
      {broken.length > 0 && (
        <>
          <h3>Broken rules</h3>
          <ul className="plain-list">{broken.map((v, i) => <li key={i}><code>{v}</code></li>)}</ul>
        </>
      )}

      {offrail.length > 0 && (
        <>
          <h3>The same moment from other angles</h3>
          <p className="lead">
            A model could paint a flat picture that only works from one side, so the check moves the camera off its path. The film never
            shows these views.
          </p>
          <div className="angles">
            {stills.map((still, i) => (
              <ul key={still} tabIndex={0} aria-label={`Moment ${i + 1}, five views`}>
                <li>
                  <Frame src={base + still} alt={`The film at ${scene ? timecode(scene.stops[i]) : i + 1}`} sizes="(max-width: 639px) 46vw, 260px" />
                  <span>In the film, {scene ? timecode(scene.stops[i]) : i + 1}</span>
                </li>
                {ANGLES.map(([key, label]) => {
                  const shot = offrail.find((s) => s.endsWith(`cp_${i}_${key}.png`));
                  return shot ? (
                    <li key={key}>
                      <Frame src={base + shot} alt={`${label}, same moment`} sizes="(max-width: 639px) 46vw, 260px" />
                      <span>{label}</span>
                    </li>
                  ) : null;
                })}
              </ul>
            ))}
          </div>
        </>
      )}

      <details className="more">
        <summary>Every technical detail</summary>
        <Facts
          items={[
            ["Run", <code>{meta.id}</code>],
            ["Model id", <code>{meta.model}</code>],
            ["Suite and scoring", [meta.suite_version, run.score?.scoring_version].filter(Boolean).join(", ")],
            ["Judge program", run.judge?.judge_harness],
            ["Score without human votes", run.score?.score_automation !== undefined && isSuite2Scoring(run.score.scoring_version) ? points(run.score.score_automation) : ""],
            ["Graphics card used for the film", ev.gpu_adapter || meta.hardware.gpu || `${meta.hardware.os}/${meta.hardware.arch}`],
            ["Frame time, slowest 5%", ev.p95_frame_ms ? `${ev.p95_frame_ms} ms or more` : ""],
            ["Build fingerprint", ev.build_sha256 && <code>{ev.build_sha256}</code>],
            ["Random seed", ev.eval_seed],
            ["Input tokens", formatTokens(meta.usage?.input_tokens).replace("—", "")],
            ["Files made by helpers", meta.orchestration?.modular_files_created],
            ["Download size", ev.transfer_kib ? `${Math.round(ev.transfer_kib)} KiB` : ""],
          ]}
        />
      </details>
    </section>
  );
}

/* The same scene by the other models */

function Others({ scene, current, voteCutoff }: { scene: Scene; current: string; voteCutoff?: string }) {
  const { data, cutoff } = useBoard(NO_FILTERS, voteCutoff && window.location.search.includes("vote_cutoff") ? voteCutoff : undefined);
  const rows = (data?.rows ?? []).filter((r) => !r.is_reality && sceneOf(r, scene.id)?.screenshot_url);
  if (!rows.length) return null;
  return (
    <section className="room others" aria-labelledby="others">
      <h2 id="others">{scene.name}, by every model</h2>
      <ul className="wall small">
        {rows.map((r) => {
          const s = sceneOf(r, scene.id)!;
          const here = s.run_id === current;
          return (
            <li key={r.system_key} className={here ? "tile here" : "tile"}>
              <Link {...runLink(s.run_id!, cutoff)} aria-current={here ? "page" : undefined}>
                <Frame src={s.screenshot_url!} alt={`${scene.name} by ${modelName(r)}`} sizes="(max-width: 639px) 46vw, 200px" />
                <span className="tile-foot">
                  <span className="tile-name">{modelName(r)}</span>
                  <span className="tile-score">{typeof s.judge_score === "number" ? Math.round(s.judge_score) : ""}</span>
                </span>
              </Link>
            </li>
          );
        })}
      </ul>
      <p className="others-note">The numbers are the AI judges&apos; scores for this scene, out of 100. <Link href={`/?scene=${scene.id}`}>Compare them at any moment</Link></p>
    </section>
  );
}
