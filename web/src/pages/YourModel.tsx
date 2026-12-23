import "../styles/feed.css";
import { useMemo, useState } from "react";
import { NO_FILTERS, useBoard } from "../board.ts";
import { Eye } from "../components/Eye";
import { choices, gamesOf, modelsOf, named, tasteOf, type Choice, type Models } from "../models.ts";
import { Link, runLink, setQuery } from "../nav";
import { LOW_PRICE_USD, underLowPrice } from "../picks.ts";
import { effortText, modelName } from "../plain.ts";
import { useWrongChipRuns } from "../power.ts";
import { sceneName } from "../scenes.ts";
import { ENOUGH, needed, type Game } from "../taste.ts";
import type { LeaderboardRow } from "../types";
import { useMemory } from "../useMemory.ts";
import { costText, rowCost, rowTime, timeText } from "../values.ts";

const ALL = { ...NO_FILTERS, allSetups: true, unfinished: true };
const NEEDS: [string, string][] = [["", "Any model"], ["price", `Under $${LOW_PRICE_USD} a scene by API`], ["local", "Runs on my own computer"]];
const TIME: [string, string][] = [["", "Any time"], ["15", "Up to 15 minutes a scene"], ["30", "Up to 30 minutes a scene"], ["60", "Up to 1 hour a scene"]];

export interface Wishes {
  need: string;
  time: string;
}

function readWishes(): Wishes {
  const q = new URLSearchParams(window.location.search);
  const known = (list: [string, string][], v: string | null) => (list.some(([x]) => x === v) ? v! : "");
  return { need: known(NEEDS, q.get("need")), time: known(TIME, q.get("time")) };
}

/** Does this setup do what the visitor needs? The rules for price and computer are those of the start page. */
export function fits(row: LeaderboardRow, w: Wishes, wrong: ReadonlySet<string>): boolean {
  const time = rowTime(row);
  if (w.time && !(time && time.s <= Number(w.time) * 60)) return false;
  return w.need === "price" ? underLowPrice(row, wrong) : w.need === "local" ? Boolean(row.is_local) : true;
}

/** What the votes say about the first of these models. Only votes on models of the list count. */
export function howSure(games: Game[], list: Choice[], { name, judges }: Pick<Models, "name" | "judges">): { word: string; text: string } {
  const [a, b] = list;
  const missing = list.filter((c) => !c.met).map((c) => name(c.id));
  const judged = list.some((c) => judges[c.id] !== undefined) ? "This is the order of the AI judges." : "There is no score by the AI judges yet.";
  if (!games.length) return { word: "Not your votes yet", text: `${judged} Ten pairs, about two minutes, make it yours.` };
  if (!b) return { word: "The only one", text: "No other model does what you need." };
  const shown = new Set(list.map((c) => c.id));
  const own = games.filter((g) => shown.has(g.a) || shown.has(g.b)).length;
  const votes = `${own} ${own === 1 ? "vote" : "votes"} on these models`;
  if (!own) return { word: "Not judged by you yet", text: `You have not seen these models in a blind pair. ${judged}` };
  if (!a.met) return { word: "Not judged by you yet", text: `You have not seen ${name(a.id)} in a blind pair. It stands first because the others that fit and that you have seen did not win you over.` };
  if (own < ENOUGH) return { word: "Leading for you so far", text: `Only ${votes} so far, so this can still change.` };
  if (missing.length) return { word: "Too early", text: `It leads after your ${votes}, but you have not seen ${named(missing)} in a blind pair yet.` };
  if (a.first >= needed(list.length)) return { word: "Quite sure", text: `By your ${votes}, a ${Math.min(99, Math.round(a.first * 100))}% chance that this is your first among them.` };
  if (a.first >= 0.6) return { word: "Likely", text: `A ${Math.round(a.first * 100)}% chance that this is your first among them, from your ${votes}. ${name(b.id)} is next.` };
  return { word: "Too early", text: `${name(a.id)} and ${name(b.id)} are close for you. One more round would help.` };
}

function facts(row: LeaderboardRow, wrong: ReadonlySet<string>): string {
  const cost = rowCost(row, wrong);
  const price = !cost || cost.low ? "cost not measured" : `${costText(cost)} a scene${row.cost_basis === "electricity" ? " for electricity, without the computer" : ""}`;
  return [`${timeText(rowTime(row)?.s, "time not measured")} a scene`, price, row.is_local ? "can run on your own computer" : "runs at a provider", !(row.rank > 0) && "no rank yet"].filter(Boolean).join(" · ");
}

export function YourModel() {
  const { data, failed, reload } = useBoard(ALL);
  const wrong = useWrongChipRuns(data);
  const { votes } = useMemory();
  const [wishes, setWishes] = useState(readWishes);
  const models = useMemo(() => modelsOf(data, votes), [data, votes]);
  const games = useMemo(() => gamesOf(votes, models), [votes, models]);
  const p = useMemo(() => tasteOf(votes, models), [votes, models]);
  const list = useMemo(() => choices(p, models, (row) => fits(row, wishes, wrong)), [p, models, wishes, wrong]);

  function wish(change: Partial<Wishes>) {
    const w = { ...wishes, ...change };
    setWishes(w);
    setQuery({ need: w.need, time: w.time });
  }

  const [best, ...rest] = list;
  const sure = best && howSure(games, list, models);
  return (
    <div className="page yours">
      <header>
        <h1>Your model, by your own votes</h1>
        <p className="lead">What you liked in blind pairs, among the models that do what you need. This site tests only code that draws film scenes, and no other kind of work.</p>
      </header>
      <form className="yours-wishes" onSubmit={(e) => e.preventDefault()}>
        <label className="field"><span>Need</span>
          <select value={wishes.need} onChange={(e) => wish({ need: e.target.value })}>{NEEDS.map(([v, t]) => <option key={v} value={v}>{t}</option>)}</select>
        </label>
        <label className="field"><span>Time</span>
          <select value={wishes.time} onChange={(e) => wish({ time: e.target.value })}>{TIME.map(([v, t]) => <option key={v} value={v}>{t}</option>)}</select>
        </label>
      </form>

      <div aria-live="polite">
        {failed && !data ? (
          <div className="empty"><p>The list of models could not be loaded.</p><button type="button" className="button" onClick={reload}>Try again</button></div>
        ) : !data ? (
          <div className="empty">Loading</div>
        ) : !best ? (
          <div className="empty"><p>No model does both. Allow more time or another need.</p></div>
        ) : (
          <>
            <section className="yours-best">
              <Eye spokes={models.ids.map((id) => p.running.includes(id))} focus={p.focus} size={132} />
              <div>
                <p className="yours-sure">{sure!.word}</p>
                <h2>{models.name(best.id)}</h2>
                <p>{sure!.text}</p>
                <p>{facts(best.row, wrong)}</p>
                <Setup row={best.row} name={models.name(best.id)} />
                <Films row={best.row} />
                <div className="buttons"><Link className="button" href="/vote">{games.length ? "One more round" : "Play ten pairs"}</Link><Link className="button quiet" href="/#choose">What the scores say</Link></div>
              </div>
            </section>
            {rest.length > 0 && (
              <section>
                <h2>What else fits</h2>
                <ol className="yours-rest" start={2}>
                  {rest.slice(0, 5).map((c) => (
                    <li key={c.id}>
                      <h3>{models.name(c.id)}</h3>
                      <p>{facts(c.row, wrong)}</p>
                      <Setup row={c.row} name={models.name(c.id)} />
                      <Films row={c.row} />
                    </li>
                  ))}
                </ol>
              </section>
            )}
          </>
        )}
      </div>
    </div>
  );
}

/** Which version of the model the facts are about. */
function Setup({ row, name }: { row: LeaderboardRow; name: string }) {
  const exact = modelName(row);
  const gpu = row.is_local && row.recipe?.hardware_gpus;
  const text = [exact !== name && exact, effortText(row.effort), gpu].filter(Boolean).join(", ");
  return text ? <p className="yours-setup">Measured with {text}</p> : null;
}

function Films({ row }: { row: LeaderboardRow }) {
  const runs = (row.scene_scores ?? []).filter((s) => s.run_id);
  return (
    <p className="yours-films">
      Its films: {runs.map((s, i) => <span key={s.id}>{i > 0 && ", "}<Link {...runLink(s.run_id!)}>{sceneName(s.id)}</Link></span>)}
    </p>
  );
}
