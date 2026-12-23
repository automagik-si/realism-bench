import { useState } from "react";
import "../styles/about.css";
import { NO_FILTERS, useBoard } from "../board";
import { Frame } from "../components/Frame";
import { Facts } from "../components/Parts";
import { Link, runLink } from "../nav";
import { exclusions, isSuite2Scoring, judgeNames, listJudges, modelName, points, scoreParts, standingText } from "../plain.ts";
import { useWrongChipRuns, WRONG_CHIP } from "../power.ts";
import { rowCost } from "../values.ts";
import { EARNING, RULES } from "../rules.ts";
import { angleOf, ANGLES, CHECKS, SCENES, sceneOf } from "../scenes.ts";
import type { LeaderboardResponse } from "../types";

const DOCS = "https://github.com/automagik-si/realism-bench/blob/dev/docs/";
const ANGLE_SCENE = SCENES[0];

export function About() {
  const { data } = useBoard(NO_FILTERS);
  return <AboutView data={data} wrong={useWrongChipRuns(data)} />;
}

/** The gate of Season 1, for the authors of scenes. The scoring document has the same rules in full. */
function NewChecks() {
  return (
    <>
      A run that starts when Season 1 opens or later must also pass these checks. Earlier runs keep their result.
      <ul>
        <li>A moment gives the same picture, however many frames were drawn before it. An effect that mixes in the previous picture, such as a trail, fails.</li>
        <li><code>play()</code> works without an error.</li>
        <li><code>seek()</code> to the next frame of the film works without an error.</li>
        <li>The built scene has no code of other packages than <code>three</code>, however it is imported, and <code>package.json</code> lists <code>three</code>.</li>
      </ul>
    </>
  );
}

/** Without data, for example while it loads, the page says only what is true for every version. */
export function AboutView({ data, wrong }: { data: LeaderboardResponse | null; wrong: ReadonlySet<string> }) {
  const [flat, setFlat] = useState(false); // no pictures from other angles
  const version = data?.scoring_version ?? "";
  const panel = isSuite2Scoring(version) && version !== "v2.2"; // from v2.3 on
  const single = version === "v2.2";
  // Pictures that carry the name of a model must be its own work.
  const example = data?.rows.find((r) => !r.is_reality && !r.mixed_models && !exclusions(r).includes("mixed_models") && SCENES.every((s) => sceneOf(r, s.id)?.screenshot_url));
  const angled = example && sceneOf(example, ANGLE_SCENE.id)?.screenshot_url;
  const parts = scoreParts({}, version || "v2.2");
  const low = data?.rows.filter((r) => rowCost(r, wrong)?.low).length ?? 0;
  const total = parts.reduce((sum, p) => sum + p.max, 0);
  const judges = listJudges(data?.rows ?? []);
  const judgesText = judges.length > 0 && `In this list, the ${judges.length > 1 ? "judges are" : "judge is"} ${judgeNames(judges)}.`;
  const standing = data?.provisional ? standingText(data) : null;

  return (
    <div className="about">
      <header className="page about-head">
        <h1>How it works</h1>
        <p className="lead">
          Every AI model gets the same five scenes in writing. For each one it must write a program that draws the scene as if a camera had
          filmed it. We check the program and film what it draws. Then AI scores the film.
        </p>
      </header>

      <section className="room about-scenes" aria-labelledby="scenes">
        <h2 id="scenes">Five scenes, only code</h2>
        <ul>
          {SCENES.map((s) => {
            const shot = example && sceneOf(example, s.id);
            const text = <span className="tile-foot"><span className="tile-name">{s.name}</span><span>{s.length} s</span></span>;
            return (
              <li className="tile" key={s.id}>
                {shot?.run_id ? (
                  <Link {...runLink(shot.run_id)}>
                    <Frame src={shot.screenshot_url ?? ""} alt="" sizes="(max-width: 639px) 64vw, 20vw" eager />
                    {text}
                  </Link>
                ) : (
                  <div><span className="frame" />{text}</div>
                )}
              </li>
            );
          })}
        </ul>
        <p>
          Photos, 3D files, fonts and downloads are not allowed. The camera path is fixed, so every model films the same shot.
          {example ? ` These pictures were coded by ${modelName(example)}.` : !data && <span className="waiting" aria-hidden="true"> These pictures were coded by one model.</span>}
        </p>
      </section>

      <div className="page about-body">
        <section aria-labelledby="checks">
          <h2 id="checks">First, the program must pass every check</h2>
          <p className="lead">The checks run by themselves, without a judge. Only a scene that passes all of them gets points.</p>
          <ul className="checks">{CHECKS.map(([key, label, where]) => <li key={key}>{where ?? label}</li>)}</ul>
        </section>
      </div>

      {angled && !flat && (
        <section className="room about-angles" aria-labelledby="angles">
          <h2 id="angles">Is it really 3D?</h2>
          <p>A flat painting works only from the front. So the check also looks from four places that the film never shows.</p>
          <ul tabIndex={0} aria-label="One moment, five views">
            <li><Frame src={angled} alt="The parking lot as the film shows it" sizes="(max-width: 639px) 64vw, 20vw" /><span>In the film</span></li>
            {ANGLES.map(([key, label]) => (
              <li key={key}><Frame src={angleOf(angled, key)} alt={`The same moment: ${label.toLowerCase()}`} onMissing={() => setFlat(true)} sizes="(max-width: 639px) 64vw, 20vw" /><span>{label}</span></li>
            ))}
          </ul>
        </section>
      )}

      <div className="page about-body">
        <section aria-labelledby="score">
          <h2 id="score">Then it gets up to {points(total)} points</h2>
          <p className="lead">A model&apos;s score is the average of its five scenes. The picture counts most.</p>
          <div className="score-strip" aria-hidden="true">
            {parts.map((p) => (
              <div key={p.key} style={{ flexGrow: p.max }}><b>{points(p.max)}</b><span>{p.label}</span></div>
            ))}
          </div>
          <table className="earning">
            <thead><tr><th scope="col">Part</th><th scope="col" className="num">Points</th><th scope="col">All points</th><th scope="col">No points</th></tr></thead>
            <tbody>
              {parts.map((p) => (
                <tr key={p.key}>
                  <th scope="row">{p.label}</th>
                  <td className="num">{points(p.max)}</td>
                  <td data-label="All points">{EARNING[p.key].full}</td>
                  <td data-label="No points">{EARNING[p.key].none}{EARNING[p.key].between && <small>{EARNING[p.key].between}</small>}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </section>

        <section className="about-split" aria-labelledby="judging">
          <div>
            <h2 id="judging">AI models are the judges</h2>
            <p className="lead">
              A judge gets the film, still pictures, the program and the results of the checks. It scores the points on a fixed list for each scene,
              then gives the picture 0 to 100. That is an opinion, not a measurement.
            </p>
          </div>
          <ul className="points-list">
            <li>
              <strong>No model judges itself.</strong> {panel && "A score from a judge of the model's own company does not count either."}
            </li>
            {single && (
              <>
                <li>
                  <strong>One judge for each scene.</strong> {judges.length > 1 && "Not every scene had the same one. "}{judgesText}
                </li>
                <li><strong>The judge can find out who made the scene.</strong> Scoring v2.2 does not ask for the name of the model to be hidden from it.</li>
              </>
            )}
            {panel && (
              <>
                <li>
                  <strong>The judges are a fixed panel.</strong> The judging result is the mean of their scores, after a fixed correction for how strict each judge is. If a
                  report is missing, there is no result yet. {judgesText}
                </li>
                <li><strong>The judges are not told who made the scene.</strong> They may still recognise the style of a model.</li>
              </>
            )}
            <li>
              <strong>People can count too.</strong> Everyone can <Link href="/rate">rate a film</Link>, but only verified ratings change a score.
              {data && data.verified_reality_votes === 0 && " There are none yet, so today the picture score comes only from AI, and nobody has points for Taken for real."} With
              verified ratings, the AI judging weighs as much as {RULES.judgeWeight} people. <Link href="/compare">Comparing two films</Link> never changes a score.
            </li>
          </ul>
        </section>

        <section className="about-split" aria-labelledby="provisional">
          <h2 id="provisional">What the scores cannot tell you yet</h2>
          <ul className="points-list">
            {standing && <li><strong>{standing.title}</strong> {standing.body}</li>}
            <li><strong>One attempt counts.</strong> For each scene it is the first one, not the best one. Published failures from before Season 1 are passed over. Another attempt could score higher or lower.</li>
            <li>
              <strong>A published failure from before Season 1 does not change a score.</strong> From the opening of Season 1 on, a first attempt that fails counts as 0 for its scene,
              with a few exceptions, for example when it never reached the model. Nobody can know of a failure that was not published. Scoring v2.3 shows how many known attempts
              of a model passed; v2.2 does not.
            </li>
            <li><strong>Local models look cheap.</strong> Where the cost is the electricity, it is counted at ${RULES.electricityUSDPerKWh.toFixed(2)} per kilowatt hour, without the price of the computer.</li>
            {low > 0 && (
              <li>
                <strong>Some local costs are too low: {low} in this list.</strong> {WRONG_CHIP} They are marked wherever the site shows them.
              </li>
            )}
            <li><strong>One model can have several setups.</strong> The same open model can run with other software, or in a smaller and less exact form. That changes the result. The list shows the best setup under each model name, and all of them on request.</li>
          </ul>
        </section>

        <details className="more">
          <summary>Technical details</summary>
          <Facts
            items={[
              ["Allowed library", <><code>three@{RULES.three}</code>, without its loaders, ready-made objects and other parts that contain finished pictures or shapes</>],
              ["Blocked while it runs", "Loading pictures, media, fonts or any file from another address, and drawing text with fonts"],
              ["Camera path", `One position for every frame, followed to within ${RULES.pathTolerance}`],
              ["Same picture every time", `The same moments are drawn in different orders and after a reload, then compared in squares of ${RULES.tilePx} by ${RULES.tilePx} pixels`],
              ["Random seed", "The check uses a seed that the model does not know. The picture must change with it"],
              ["Cause and effect", "In the four scenes with a neon sign, the check switches off one letter. The picture must change with it"],
              ["From Season 1 on", <NewChecks key="new" />],
              ["Film", `1920 by 1080, H.264 (CRF ${RULES.filmQuality}, BT.709), recorded frame by frame, so that a slow computer does not spoil it`],
              ["Smooth playback", `Measured separately, live. No stutter means at least ${RULES.realTimeFPS} frames a second, 95% of frames within ${RULES.realTimeSlowMs} ms and at most ${RULES.stalls} pause over ${RULES.stallMs} ms in each measured part`],
              ["Tokens and helpers", "Read from the log files of the agent program, or from the local model server. Helpers earn no points"],
              ["Energy", "For new runs: read from the graphics cards named in the setup, from a meter that the operator connects, or entered by hand"],
              ["Suite", "2.0. Results of suite 1.0 are archived and not in these lists"],
              ["Scoring", version],
              [
                "Every rule in full",
                <>
                  <a href={`${DOCS}rfc-v2.2-outcome-first-scoring.md`}>The scoring rules</a>
                  {panel && <> and <a href={`${DOCS}rfc-v2.3-scoring-evidence.md`}>the rules for judges and evidence</a></>}
                </>,
              ],
            ]}
          />
        </details>
        <div className="buttons">
          <Link className="button" href="/">See the results</Link>
          <Link className="button quiet" href="/rate">Rate a film</Link>
        </div>
      </div>
    </div>
  );
}
