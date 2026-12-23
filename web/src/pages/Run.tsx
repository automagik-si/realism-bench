import "../styles/run.css";
import { useEffect, useRef, useState } from "react";
import { NO_FILTERS, useBoard, type Filters } from "../board";
import { Frame } from "../components/Frame";
import { CopyButton, Facts, Parts, TooLow } from "../components/Parts";
import { Link, runLink } from "../nav";
import { WRONG_CHIP_ENERGY } from "../power.ts";
import {
  costText, failureCounts, fpsText, helpersText, join, mark as given, NOT_MEASURED, ratingsText, runCost, runEnergy, runEnergyText, runFailure, runJudge, runServed, runTokens, sceneJudge, takenForRealText, timeText, tokensText,
} from "../values.ts";
import {
  countText, criterionName, criterionText, effortText, failureFacts, failureNotes, idText, isSuite2Scoring, judgePrograms, judgeWord, modelName, notCountedText, points,
  orderText, programText, rankText, runNotes, scoreParts, servedText, severalJudges, withoutReferences,
} from "../plain.ts";
import { ANGLES, CHECKS, findScene, SCENES, sceneName, sceneOf, timecode, type Scene } from "../scenes.ts";
import type { EvalReport, LeaderboardRow, PanelReport, RunBundle, RunScoreSummary } from "../types";
import { buildAgentCopyText, formatContextSlots, formatTokens, friendlyModelName } from "../types";

const EVERY_SETUP: Filters = { ...NO_FILTERS, allSetups: true, unfinished: true };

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
        if (r.status === 404 || r.status === 400) throw new Error("There is no published run at this address.");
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
    if (run) document.title = `${run.meta.failure ? "Failed attempt: " : ""}${modelName(run.meta)}, ${sceneName(run.meta.task)} · Realism Mark`;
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
    return <Waiting />;
  }

  return runFailure(run) && isSuite2Scoring(run.score?.scoring_version) ? <FailedRun run={run} voteCutoff={voteCutoff} /> : <RunView run={run} voteCutoff={voteCutoff} />;
}

/** Asks the list of this scene whether the failure counts, before it shows a score. */
function FailedRun({ run, voteCutoff }: { run: RunBundle; voteCutoff?: string }) {
  const { data, failed } = useBoard({ ...NO_FILTERS, task: run.meta.task, allSetups: true, unfinished: true }, askedCutoff(voteCutoff));
  if (!data && !failed) return <Waiting />;
  const counts = failureCounts(run.meta.id, data);
  return run.meta.failure ? <FailedAttempt run={run} counts={counts} /> : <RunView run={run} voteCutoff={voteCutoff} counts={counts} />;
}

/** A published failure is a record without a film or an evaluation. */
export function FailedAttempt({ run, counts }: { run: RunBundle; counts: boolean | null }) {
  const { meta } = run;
  const failure = runFailure(run);
  if (!failure) return null;
  const notes = failureNotes(run);
  return (
    <div className="page failed">
      <h1>Failed attempt: {sceneName(meta.task)}</h1>
      <p className="lead">
        by {modelName(meta)}{meta.effort ? `, ${effortText(meta.effort)}` : ""}. There is no film{counts === false && " and no score"}.
      </p>
      <Facts
        items={[
          ...failureFacts(run, failure, counts),
          ["Agent program", programText(meta.harness, meta.harness_version)],
          ["Setup", meta.recipe?.badge || meta.recipe?.id],
        ]}
      />
      {notes.length > 0 && <ul className="notes">{notes.map((n) => <li key={n}>{n}</li>)}</ul>}
      <div className="buttons">
        <Link className="button" href={findScene(meta.task) ? `/?scene=${meta.task}` : "/"}>See this scene by other models</Link>
        <Link className="button quiet" href="/about">How it works</Link>
      </div>
    </div>
  );
}

function Waiting() {
  return <div className="room film" aria-busy="true"><div className="film-box"><span className="frame" /></div></div>;
}

/** The votes up to an instant, only when the address of the page asks for it. */
function askedCutoff(voteCutoff?: string): string | undefined {
  return voteCutoff && window.location.search.includes("vote_cutoff") ? voteCutoff : undefined;
}

/** counts says whether a failure counts as 0 for its scene; null when the server's list did not say. */
export function RunView({ run, voteCutoff, counts }: { run: RunBundle; voteCutoff?: string; counts?: boolean | null }) {
  const { meta, eval: ev, score } = run;
  const scene = findScene(meta.task);
  const mark = runJudge(run);
  const failure = runFailure(run);
  const failed = failure !== null;
  const notes = runNotes(run, failure, runServed(run), counts);
  const cost = runCost(run);
  const costNote = cost && join(!cost.low && cost.note, cost.before && `corrected from ${costText(cost.before)}`);
  // The total of a failure is always 0. Only one that counts has a score.
  const scored = !failed || counts === true || !isSuite2Scoring(score?.scoring_version);
  const total = scored ? given(score?.total) : null;
  const inSuite = Boolean(scene) && meta.suite_version === "2.0";
  const board = useBoard(NO_FILTERS, askedCutoff(voteCutoff));
  const has = (r: LeaderboardRow) => r.scene_scores?.some((s) => s.run_id === meta.id);
  const listed = board.data?.rows.find(has);
  // The ranking holds the best complete setup of each model. The long list knows the others.
  const long = useBoard(inSuite && board.data && !listed ? EVERY_SETUP : NO_FILTERS, askedCutoff(voteCutoff));
  const mine = listed ?? (long.loading ? undefined : long.data?.rows.find(has));
  const looking = !mine && !board.failed && !long.failed && (!board.data || long.loading);
  const passed = mine?.scenes_passed ?? 0;

  return (
    <>
      {scene && inSuite && <Scenes run={run} scene={scene} mine={mine} cutoff={board.cutoff} />}
      <Film run={run} scene={scene} />
      <div className="page run">
        <header className="run-head">
          <dl className="run-marks">
            <div>
              <dt>Score for this scene</dt>
              <dd>{total === null ? <span className="none">{failed && counts === null ? "Not known" : "No score"}</span> : points(total)}{total !== null && <small>of 10,000{ev?.passed && isSuite2Scoring(score?.scoring_version) && mark === null ? ", still without the picture score" : ""}</small>}</dd>
            </div>
            <div>
              <dt>{judgeWord(score)}</dt>
              <dd>{mark === null ? <span className="none">{score?.judge_status === "error" || failed ? "No score" : "Not finished"}</span> : <>{Math.round(mark)}<small>of 100</small></>}</dd>
            </div>
            <div>
              <dt>Build time</dt>
              <dd>{timeText(meta.wall_s)}</dd>
            </div>
            <div>
              <dt>Cost</dt>
              <dd>
                {costText(cost)}
                {cost?.low && <TooLow>{cost.note}</TooLow>}
                {costNote && <small>{costNote}</small>}
              </dd>
            </div>
            {looking && inSuite && !failed && (
              <div className="run-overall" aria-hidden="true"><dt>&nbsp;</dt><dd>&nbsp;</dd></div>
            )}
            {mine && given(mine.score) !== null && (
              <div className="run-overall">
                <dt>{modelName(mine)}, {passed < SCENES.length ? `${passed} of five scenes passed` : listed ? "all five scenes" : "all five scenes, in this setup"}</dt>
                <dd>{points(mine.score)}<small><Link href="/#ranking">{listed ? (rankText(mine) ? `rank ${rankText(mine)}` : "no rank") : "not in the ranking"}</Link></small></dd>
              </div>
            )}
          </dl>
        </header>
        {notes.length > 0 && <ul className="notes">{notes.map((n) => <li key={n}>{n}</li>)}</ul>}
        <Judging run={run} mark={mark} failed={failed} />
        <Making run={run} scored={scored} />
        {ev && <Checks run={run} ev={ev} scene={scene} scored={scored} />}
      </div>
      {scene && inSuite && <Others scene={scene} current={meta.id} voteCutoff={voteCutoff} />}
    </>
  );
}

/** The five scenes of this model, with the same look as the choice of a scene on the home page. */
function Scenes({ run, scene, mine, cutoff }: { run: RunBundle; scene: Scene; mine?: LeaderboardRow; cutoff: string }) {
  return (
    <nav className="room run-scenes" aria-label={`Scenes by ${modelName(run.meta)}`}>
      <ul className="scenes">
        {SCENES.map((s) => {
          const id = s.id === scene.id ? run.meta.id : mine && sceneOf(mine, s.id)?.run_id;
          const name = <><span className="scene-long">{s.name}</span><span className="scene-short" aria-hidden="true">{s.short}</span></>;
          return (
            <li key={s.id}>
              {id ? <Link className="scene-choice" {...runLink(id, cutoff)} aria-current={s.id === scene.id ? "page" : undefined}>{name}</Link> : <span className="scene-choice off">{name}</span>}
            </li>
          );
        })}
      </ul>
    </nav>
  );
}

/* The film */

function Film({ run, scene }: { run: RunBundle; scene?: Scene }) {
  const { meta, eval: ev } = run;
  const video = useRef<HTMLVideoElement>(null);
  const resume = useRef<{ at: number; playing: boolean } | null>(null);
  const [broken, setBroken] = useState(false);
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
    const left = resume.current;
    resume.current = null;
    if (left?.at) v.currentTime = left.at;
    if (left?.playing) v.play().catch(() => {});
    if (left?.at || left?.playing) return;
    const saveData = (navigator as { connection?: { saveData?: boolean } }).connection?.saveData;
    const calm = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    const small = v.currentSrc.endsWith("/web/showcase.mp4");
    if (!calm && !saveData && (small || window.matchMedia("(min-width: 900px)").matches)) v.play().catch(() => {});
  }

  // The browser goes on to the master when the copy cannot be opened, but not when it breaks later,
  // so the page does it in both cases. The film goes on where it stopped.
  function recover(e: React.SyntheticEvent<HTMLVideoElement>) {
    const v = e.currentTarget;
    if (!v.getAttribute("src")) {
      resume.current = { at: v.currentTime, playing: !v.paused };
      v.src = master;
    } else if (e.target === v) {
      setBroken(true);
    }
  }

  return (
    <div className="room film">
      <div className="film-box">
        {broken ? (
          <div className="empty film-gone" role="alert">
            <p>The film could not be played.</p>
            <button type="button" className="button" onClick={() => setBroken(false)}>Try again</button>
          </div>
        ) : master ? (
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
            onError={recover}
          >
            <source src={copy} type="video/mp4" />
            <source src={master} />
          </video>
        ) : (
          <div className="empty">{runFailure(run) ? "This attempt failed, so there is no film." : "No film was recorded."}</div>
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

/* What the judges said */

type Notes = Pick<PanelReport, "judge_model" | "summary" | "strengths" | "issues" | "criteria">;

/** A judge writes long and technical text. This shows how it begins, never other words. */
function Beginnings({ title, items, most = 3, as: Title = "h3" }: { title: string; items?: string[]; most?: number; as?: "h3" | "h4" }) {
  if (!items?.length) return null;
  return (
    <div className="prose">
      <Title>{title}</Title>
      <ul>{items.slice(0, most).map((s, i) => <li key={i}><span className="cut">{withoutReferences(s)}</span></li>)}</ul>
    </div>
  );
}

/** Every criterion once. With several judges, one bar for each, so that it shows where they differ. */
function Criteria({ judges }: { judges: Notes[] }) {
  const ids = [...new Set(judges.flatMap((j) => j.criteria?.map((c) => c.id) ?? []))];
  if (!ids.length) return null;
  const scoring = judges.filter((j) => j.criteria?.length);
  return (
    <ul className="criteria">
      {ids.map((id) => (
        <li key={id}>
          <h3>{criterionText(id)}</h3>
          <dl className={judges.length > 1 ? "marks several" : "marks"}>
            {scoring.map((j) => {
              const score = j.criteria?.find((c) => c.id === id)?.score;
              return (
                <div key={j.judge_model}>
                  <dt className={judges.length > 1 ? undefined : "sr"}>{j.judge_model ? friendlyModelName(j.judge_model) : "AI judge"}</dt>
                  <dd>
                    <span className="meter" aria-hidden="true"><i style={{ width: `${Math.min(100, Math.max(0, (score ?? 0) * 10))}%` }} /></span>
                    <span className="num">{typeof score !== "number" ? "No score" : <>{score.toFixed(1)}<small> of 10</small></>}</span>
                  </dd>
                </div>
              );
            })}
          </dl>
        </li>
      ))}
    </ul>
  );
}

function FullReport({ judge, named }: { judge: Notes; named?: boolean }) {
  return (
    <div className="report">
      {named && <h3>{friendlyModelName(judge.judge_model)}</h3>}
      {judge.summary && <p className="summary">{judge.summary}</p>}
      {judge.criteria?.map((c) => c.notes && (
        <div key={c.id}>
          <h4>{criterionText(c.id)}{criterionText(c.id) !== criterionName(c.id) && <small>The judge was asked about: {criterionName(c.id)}</small>}</h4>
          <p>{c.notes}</p>
        </div>
      ))}
      {([["What works", judge.strengths], ["What gives it away", judge.issues]] as const).map(([title, items]) => items?.length ? (
        <div key={title}>
          <h4>{title}</h4>
          <ul>{items.map((s, i) => <li key={i}>{s}</li>)}</ul>
        </div>
      ) : null)}
    </div>
  );
}

function hasPoints(j: Notes): boolean {
  return Boolean(j.strengths?.length || j.issues?.length);
}

function Judging({ run, mark, failed }: { run: RunBundle; mark: number | null; failed: boolean }) {
  const { judge, judges, score } = run;
  const reports = judges ? judges.length > 0 : Boolean(judge);
  if (failed && !reports) return null; // failed scenes are not judged, and the note above says that it failed

  if (judges) {
    const counted = judges.filter((j) => j.counted);
    const others = judges.filter((j) => !j.counted);
    const lead =
      score?.judge_status === "error"
        ? "The stored reports of the judges cannot be read. Until that is repaired there is no picture score."
        : mark !== null
          ? `The picture score is the mean of ${countText(counted.length, "AI judge")}${counted.some((j) => j.correction) ? ", after the corrections below" : ""}. They were not told which model made the scene. This is an opinion, not a measurement.`
          : counted.length
            ? `${countText(counted.length, "judge has", "judges have")} finished, the others have not. There is no picture score until all of them have.`
            : failed
              ? "A scene that failed gets no picture score."
              : "This scene has not been judged yet.";
    return (
      <section aria-labelledby="judges">
        <h2 id="judges">What the judges said</h2>
        <p className="lead">{lead} {score?.judge_panel && `Judge panel: ${idText(score.judge_panel)}.`}</p>
        <Agreement judges={counted} mark={mark} />
        {counted.some((j) => j.summary && !hasPoints(j)) && (
          <div className="panel">
            {counted.filter((j) => j.summary && !hasPoints(j)).map((j) => (
              <article key={j.judge_model}>
                <h3>{friendlyModelName(j.judge_model)}</h3>
                <p className="cut">{withoutReferences(j.summary!)}</p>
              </article>
            ))}
          </div>
        )}
        <Criteria judges={counted} />
        {counted.some(hasPoints) && (
          <div className="panel points">
            {counted.filter(hasPoints).map((j) => (
              <article key={j.judge_model}>
                <h3>{friendlyModelName(j.judge_model)}</h3>
                <Beginnings title="What works" items={j.strengths} most={2} as="h4" />
                <Beginnings title="What gives it away" items={j.issues} most={2} as="h4" />
              </article>
            ))}
          </div>
        )}
        {counted.some((j) => j.summary || hasPoints(j)) && (
          <details className="more">
            <summary>The full reports, word for word</summary>
            {counted.map((j) => <FullReport key={j.judge_model} judge={j} named />)}
          </details>
        )}
        {others.length > 0 && (
          <details className="more">
            <summary>{countText(others.length, "report that does", "reports that do")} not count</summary>
            <div className="panel">{others.map((j, i) => <Seat key={i} report={j} />)}</div>
          </details>
        )}
      </section>
    );
  }

  if (!judge || mark === null) {
    return (
      <section aria-labelledby="judges">
        <h2 id="judges">What the judge said</h2>
        <p className="lead">{failed ? "A scene that failed gets no picture score." : "This scene has not been judged yet."}</p>
      </section>
    );
  }
  return (
    <section aria-labelledby="judges">
      <h2 id="judges">What the judge said</h2>
      <p className="lead">
        {judge.judge_model ? friendlyModelName(judge.judge_model) : "An AI judge"} gave the picture {mark.toFixed(1)} of 100. This is one AI&apos;s
        opinion, not a measurement.
      </p>
      <Criteria judges={[judge]} />
      <div className="verdict">
        <Beginnings title="What works" items={judge.strengths} />
        <Beginnings title="What gives it away" items={judge.issues} />
      </div>
      <details className="more">
        <summary>The full report, word for word</summary>
        <FullReport judge={judge} />
      </details>
    </section>
  );
}

/** What each judge gave after correction, on one scale, so that it shows at a glance how far they agree. */
function Agreement({ judges, mark }: { judges: PanelReport[]; mark: number | null }) {
  const rows = judges.flatMap((j) => {
    const raw = given(j.overall);
    if (raw === null) return [];
    const full = raw + (j.correction ?? 0);
    // To one decimal, as it is shown, so that the distance below is that of the numbers on the page.
    const value = Number(Math.min(100, Math.max(0, full)).toFixed(1));
    return [{ j, raw, value, limited: full < 0 || full > 100 }];
  });
  if (!rows.length) return null;
  const values = rows.map((r) => r.value);
  const apart = Number((Math.max(...values) - Math.min(...values)).toFixed(1));
  const corrected = rows.some(({ j }) => j.correction);
  const which = rows.length > 2 ? "the highest and the lowest score" : "the two scores";
  const gap = `${corrected ? "After correction, " : ""}${apart ? `${which} are ${countText(apart, "point")} apart.` : `${rows.length > 2 ? "all scores" : which} are the same.`}`;
  const at = (v: number) => ({ left: `${v}%` });
  return (
    <div className="agreement">
      {rows.length > 1 && (
        <p className="agreement-gap">{gap[0].toUpperCase() + gap.slice(1)}</p>
      )}
      {corrected && (
        <p className="agreement-why">
          Judges use the scale differently, so each has a fixed correction.
          {rows.some((r) => r.limited) && " A corrected score is shown as at least 0 and at most 100. The mean counts the correction in full."}
        </p>
      )}
      <dl>
        {rows.map(({ j, raw, value }) => (
          <div key={j.judge_model}>
            <dt>
              {friendlyModelName(j.judge_model)}
              {j.correction ? <small>gave {raw.toFixed(1)}, corrected by {j.correction > 0 ? "+" : ""}{j.correction}</small> : null}
            </dt>
            <dd>
              <span className="scale" aria-hidden="true">
                {mark !== null && <i className="scale-mean" style={at(mark)} />}
                <i className="scale-dot" style={at(value)} />
              </span>
              <span className="num">{value.toFixed(1)}<small> of 100</small></span>
            </dd>
          </div>
        ))}
        {mark !== null && rows.length > 1 && (
          <div className="agreement-mean">
            <dt>Mean, the picture score</dt>
            <dd>
              <span className="scale" aria-hidden="true"><i className="scale-mean" style={at(mark)} /></span>
              <span className="num">{mark.toFixed(1)}<small> of 100</small></span>
            </dd>
          </div>
        )}
      </dl>
    </div>
  );
}

/** A report that does not count, and why. */
function Seat({ report: j }: { report: PanelReport }) {
  return (
    <article className="seat">
      <h3>{friendlyModelName(j.judge_model)}</h3>
      <p className="seat-mark">
        {given(j.overall) === null ? "No score" : j.overall.toFixed(1)}
        <small>{given(j.overall) !== null && "of 100"}</small>
      </p>
      <p className="none">{notCountedText(j.reason)}</p>
    </article>
  );
}

/* How it was made */

function parts(run: RunBundle, score: RunScoreSummary) {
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
    { judging: runJudge(run) === null, cost: !runCost(run), time: timeText(run.meta.wall_s) === NOT_MEASURED, frames: fpsText(run.eval?.avg_fps) === NOT_MEASURED },
  );
}

function Making({ run, scored }: { run: RunBundle; scored: boolean }) {
  const { meta, score, eval: ev } = run;
  const { speed } = runTokens(run);
  const recipe = meta.recipe;
  return (
    <section aria-labelledby="made">
      <h2 id="made">How it was made</h2>
      <div className="made">
        {score && scored && <Parts parts={parts(run, score)} total={given(score.total)} />}
        <Facts
          items={[
            ["Agent program", programText(meta.harness, meta.harness_version)],
            ["Code written", meta.source_loc ? `${points(meta.source_loc)} lines${meta.files_changed ? `, ${countText(meta.files_changed, "file")} changed` : ""}` : ""],
            ["Tokens", tokensText(run)],
            ["Energy", runEnergyText(run)],
            ["Why it is too low", runEnergy(run)?.low && !runCost(run)?.low && WRONG_CHIP_ENERGY],
            ["Helpers", helpersText(meta.orchestration)],
            ["Speed of writing", speed && `${speed.toFixed(1)} tokens a second`],
            ["AI models that answered", servedText(runServed(run), run)],
            ["Sandbox", meta.sandbox ? (meta.sandbox === "none" ? "No" : "Yes, the agent was closed off from the rest of the computer") : ""],
            ["Plays at", ev?.avg_fps ? `${fpsText(ev.avg_fps)}${ev.realtime ? ", real time" : ""}` : ""],
            ["Human ratings", ratingsText(score)],
            ["Taken for real", takenForRealText(score && { ...score, fooling_total: score.fooling_total ?? score.reality_votes })],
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

function Checks({ run, ev, scene, scored }: { run: RunBundle; ev: EvalReport; scene?: Scene; scored: boolean }) {
  const { meta } = run;
  const cost = runCost(run);
  const { input } = runTokens(run);
  const base = `/media/${meta.id}/`;
  const broken = [
    ...(ev.dep_violations ?? []), ...(ev.import_violations ?? []), ...(ev.zero_asset_violations ?? []),
    ...(ev.runtime_hook_hits ?? []), ...(ev.disallowed_requests ?? []),
  ];
  const done = CHECKS.filter(([k]) => typeof ev[k] === "boolean");
  const stills = ev.checkpoint_shots ?? [];
  const offrail = ev.offrail_shots ?? [];
  return (
    <section aria-labelledby="checks">
      <h2 id="checks">{done.length ? "How it was checked" : "Details"}</h2>
      {ev.passed && done.length > 0 && done.every(([k]) => ev[k]) && <p className="lead">This scene passed all {done.length} checks. They run by themselves, without a judge.</p>}
      <ul className="checks">
        {done.map(([k, label]) => (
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
            ["Judge program", judgePrograms(run)],
            ["Cost, not rounded", cost && `$${cost.usd}`],
            ["Sandbox program", meta.sandbox && meta.sandbox !== "none" ? meta.sandbox : ""],
            ["Score without human votes", scored && run.score?.score_automation !== undefined && isSuite2Scoring(run.score.scoring_version) ? points(run.score.score_automation) : ""],
            ["Graphics card used for the film", ev.gpu_adapter || meta.hardware.gpu || `${meta.hardware.os}/${meta.hardware.arch}`],
            ["Frame time, slowest 5%", ev.p95_frame_ms ? `${ev.p95_frame_ms} ms or more` : ""],
            ["Build fingerprint", ev.build_sha256 && <code>{ev.build_sha256}</code>],
            ["Random seed", ev.eval_seed],
            ["Input tokens", input && formatTokens(input)],
            ["Added source files", meta.orchestration?.modular_files_created || ""],
            ["Download size", ev.transfer_kib ? `${Math.round(ev.transfer_kib)} KiB` : ""],
          ]}
        />
      </details>
    </section>
  );
}

/* The same scene by the other models */

function Others({ scene, current, voteCutoff }: { scene: Scene; current: string; voteCutoff?: string }) {
  const { data, cutoff } = useBoard(NO_FILTERS, askedCutoff(voteCutoff));
  const rows = (data?.rows ?? []).filter((r) => !r.is_reality && sceneOf(r, scene.id)?.screenshot_url);
  if (!rows.length) return null;
  return (
    <section className="room others" aria-labelledby="others">
      <h2 id="others">{scene.name}, by every model</h2>
      <ul className="wall small">
        {rows.map((r) => {
          const s = sceneOf(r, scene.id)!;
          const here = s.run_id === current;
          const judged = sceneJudge(s);
          return (
            <li key={r.system_key} className={here ? "tile here" : "tile"}>
              <Link {...runLink(s.run_id!, cutoff)} aria-current={here ? "page" : undefined}>
                <Frame src={s.screenshot_url!} alt={`${scene.name} by ${modelName(r)}`} sizes="(max-width: 639px) 46vw, 200px" />
                <span className="tile-foot">
                  <span className="tile-name">{modelName(r)}</span>
                  <span className="tile-score">{judged === null ? "" : Math.round(judged)}</span>
                </span>
              </Link>
            </li>
          );
        })}
      </ul>
      <p className="others-note">{orderText(rows)} The number is {severalJudges({ judge_panel: data?.judge_panel }) ? "the AI judges' mean score" : "an AI judge's score"} for this scene, out of 100. <Link href={`/?scene=${scene.id}`}>Compare them at any moment</Link></p>
    </section>
  );
}
