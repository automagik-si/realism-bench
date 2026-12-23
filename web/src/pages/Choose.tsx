import "../styles/feed.css";
import { useMemo, useState } from "react";
import { NO_FILTERS, useBoard } from "../board.ts";
import { Eye } from "../components/Eye";
import { bestForMoney, priceText } from "../components/RoundCard";
import { remember } from "../memory.ts";
import { gamesOf, modelsOf, type Models } from "../models.ts";
import { Link, runLink, setQuery } from "../nav";
import { effortText, modelName } from "../plain.ts";
import { sceneName } from "../scenes.ts";
import { chancesToBeFirst, ENOUGH, judgesStart, profile, SURE, type Profile } from "../taste.ts";
import type { LeaderboardRow } from "../types";
import { rowCost, rowTime, timeText } from "../values.ts";

const ALL = { ...NO_FILTERS, allSetups: true, unfinished: true };
const MONEY: [string, string][] = [["", "Any price"], ["5", "Up to $5 a film"], ["1", "Up to $1 a film"], ["0.1", "Up to 10 cents a film"]];
const TIME: [string, string][] = [["", "Any time"], ["15", "Up to 15 minutes a film"], ["30", "Up to 30 minutes a film"], ["60", "Up to 1 hour a film"]];

export interface Wishes {
  money: string;
  time: string;
  local: boolean;
}

function readWishes(): Wishes {
  const q = new URLSearchParams(window.location.search);
  const known = (list: [string, string][], v: string | null) => (list.some(([x]) => x === v) ? v! : "");
  return { money: known(MONEY, q.get("money")), time: known(TIME, q.get("time")), local: q.get("local") === "1" };
}

const none: ReadonlySet<string> = new Set();

/** Does this setup do what the visitor wants? A cost or a time that nobody measured cannot promise it. */
export function fits(row: LeaderboardRow, w: Wishes): boolean {
  const cost = rowCost(row, none);
  const time = rowTime(row);
  return (!w.money || (cost !== null && !cost.low && !cost.scenes && cost.usd <= Number(w.money))) && (!w.time || (time !== null && time.s <= Number(w.time) * 60)) && (!w.local || Boolean(row.is_local));
}

export interface Choice {
  id: string;
  /** The setup of this model that the site scored best among those that fit. */
  row: LeaderboardRow;
  first: number;
}

/** The models that fit, best for this visitor first, and how likely each is the first of them. */
export function choices(p: Profile, models: Models, w: Wishes): Choice[] {
  const fit = models.ids.flatMap((id, i) => {
    const row = models.rows(id).find((r) => fits(r, w));
    return row ? [{ id, row, i }] : [];
  });
  const firsts = chancesToBeFirst(p.taste, fit.map((f) => f.i));
  return fit.map(({ id, row, i }, k) => ({ id, row, first: firsts[k], mean: p.taste.mean[i] })).sort((a, b) => b.mean - a.mean).map(({ mean: _, ...c }) => c);
}

export function howSure(own: number, list: Choice[], name: (id: string) => string): { word: string; text: string } {
  const [a, b] = list;
  if (!own) return { word: "Not your votes yet", text: "This is the order of the AI judges. Ten pairs, about two minutes, make it yours." };
  const votes = `${own} ${own === 1 ? "vote" : "votes"}`;
  if (own < ENOUGH) return { word: "Mostly the AI judges", text: `You have ${votes}, too few to stand alone, so this still leans on the AI judges.` };
  if (!b) return { word: "The only one", text: "No other model fits these wishes." };
  if (a.first >= SURE) return { word: "Quite sure", text: `Your ${votes} and the AI judges together leave a ${Math.round(a.first * 100)}% chance that this is your first.` };
  if (a.first >= 0.6) return { word: "Likely", text: `A ${Math.round(a.first * 100)}% chance, from your ${votes} and the AI judges. ${name(b.id)} is next.` };
  return { word: "Open", text: `${name(a.id)} and ${name(b.id)} are close for you. One more round would help.` };
}

function facts(row: LeaderboardRow): string {
  const cost = rowCost(row, none);
  const c = cost && !cost.low ? priceText(row, cost.usd) : "cost not measured";
  return [timeText(rowTime(row)?.s, "time not measured") + " a film", c, row.is_local ? "can run on your own computer" : "runs at a provider"].join(" · ");
}

export function Choose() {
  const { data, failed, reload } = useBoard(ALL);
  const [votes] = useState(() => remember().votes);
  const [wishes, setWishes] = useState(readWishes);
  const models = useMemo(() => modelsOf(data, votes), [data, votes]);
  const games = useMemo(() => gamesOf(votes, models), [votes, models]);
  const p = useMemo(() => profile(models.ids, games, judgesStart(models.judges)), [models, games]);
  const list = useMemo(() => choices(p, models, wishes), [p, models, wishes]);
  const money = bestForMoney(p, models, (id) => list.some((c) => c.id === id));
  const unknown = wishes.money ? models.ids.filter((id) => !list.some((c) => c.id === id) && models.rows(id).length > 0 && models.rows(id).every((r) => !rowCost(r, none))).length : 0;

  function wish(change: Partial<Wishes>) {
    const w = { ...wishes, ...change };
    setWishes(w);
    setQuery({ money: w.money, time: w.time, local: w.local ? "1" : "" });
  }

  const [best, ...rest] = list;
  const sure = best && howSure(games.length, list, models.name);
  return (
    <div className="page choose">
      <header>
        <h1>Which model fits you?</h1>
        <p className="lead">Your own blind votes, your budget and your computer. For code that draws realistic scenes, which is all this site tests.</p>
      </header>
      <form className="choose-wishes" onSubmit={(e) => e.preventDefault()}>
        <label className="field"><span>Budget</span>
          <select value={wishes.money} onChange={(e) => wish({ money: e.target.value })}>{MONEY.map(([v, t]) => <option key={v} value={v}>{t}</option>)}</select>
        </label>
        <label className="field"><span>Time</span>
          <select value={wishes.time} onChange={(e) => wish({ time: e.target.value })}>{TIME.map(([v, t]) => <option key={v} value={v}>{t}</option>)}</select>
        </label>
        <label className="check"><input type="checkbox" checked={wishes.local} onChange={(e) => wish({ local: e.target.checked })} /><span>It must run on my own computer</span></label>
      </form>

      <div aria-live="polite">
        {failed && !data ? (
          <div className="empty"><p>The list of models could not be loaded.</p><button type="button" className="button" onClick={reload}>Try again</button></div>
        ) : !data ? (
          <div className="empty">Loading</div>
        ) : !best ? (
          <div className="empty"><p>No model fits all of these wishes. Loosen one of them.</p></div>
        ) : (
          <>
            <section className="choose-best">
              <Eye spokes={models.ids.map((id) => p.running.includes(id))} focus={games.length ? p.focus : 0} size={132} />
              <div>
                <p className="choose-sure">{sure!.word}</p>
                <h2>{models.name(best.id)}</h2>
                <p>{sure!.text}</p>
                <p>{facts(best.row)}</p>
                <Setup row={best.row} name={models.name(best.id)} />
                <Films row={best.row} />
                <div className="buttons"><Link className="button" href="/vote">{games.length ? "One more round" : "Play ten pairs"}</Link></div>
              </div>
            </section>
            {money && money.id !== best.id && games.length >= ENOUGH && (
              <p className="choose-money"><strong>Best for the money: {models.name(money.id)}</strong>, {priceText(money.row, money.usd)}. Your votes do not place it clearly below {models.name(p.places[0].model)}.</p>
            )}
            {rest.length > 0 && (
              <section>
                <h2>What else fits</h2>
                <ol className="choose-rest" start={2}>
                  {rest.slice(0, 5).map((c) => (
                    <li key={c.id}>
                      <h3>{models.name(c.id)}</h3>
                      <p>{facts(c.row)}</p>
                      <Setup row={c.row} name={models.name(c.id)} />
                      <Films row={c.row} />
                    </li>
                  ))}
                </ol>
              </section>
            )}
            {unknown > 0 && <p className="notes">{unknown} more {unknown === 1 ? "model has" : "models have"} no measured cost, so nobody can say whether {unknown === 1 ? "it fits" : "they fit"} the budget.</p>}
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
  return text ? <p className="choose-setup">Measured with {text}</p> : null;
}

function Films({ row }: { row: LeaderboardRow }) {
  const runs = (row.scene_scores ?? []).filter((s) => s.run_id);
  return (
    <p className="choose-films">
      Its films: {runs.map((s, i) => <span key={s.id}>{i > 0 && ", "}<Link {...runLink(s.run_id!)}>{sceneName(s.id)}</Link></span>)}
    </p>
  );
}
