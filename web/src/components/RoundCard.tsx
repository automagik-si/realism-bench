import { useState } from "react";
import { cardLink, cardPicture, drawCard } from "../card.ts";
import { OPENS, type Kind, type Memory } from "../memory.ts";
import type { Models } from "../models.ts";
import { sameAsJudges } from "../models.ts";
import { Link } from "../nav";
import { SCENES } from "../scenes.ts";
import { againstJudges, ENOUGH, prefers, SURE, type Profile } from "../taste.ts";
import type { LeaderboardRow } from "../types";
import { costText, rowCost } from "../values.ts";
import { Eye } from "./Eye";

/** How sure the site is about somebody's first model, in one sentence. */
export function sureText(p: Profile, name: (id: string) => string): string {
  if (p.favourite) return "Your votes are clear enough to call this your favourite.";
  if (p.games < ENOUGH) return `After ${p.games} ${p.games === 1 ? "vote" : "votes"} this can still turn around.`;
  const [a, b] = p.places;
  if (!b) return "";
  const at = (m: string) => p.taste.models.indexOf(m);
  return prefers(p.taste, at(a.model), at(b.model)) >= SURE ? `Clearly ahead of ${name(b.model)}, but not of every model yet.` : `Close: ${name(b.model)} could still pass it.`;
}

export interface Bargain {
  id: string;
  row: LeaderboardRow;
  usd: number;
}

/** "$0.40 a film", and what the number leaves out. */
export const priceText = (row: LeaderboardRow, usd: number) => `${costText(usd)} a film${row.cost_basis === "electricity" ? " for electricity, without the computer" : ""}`;

/** The liked model that costs least among those the votes do not place clearly below the first one. */
export function bestForMoney(p: Profile, models: Models, allowed: (id: string) => boolean = () => true): Bargain | null {
  if (p.games < ENOUGH || !p.places.length) return null;
  const at = (m: string) => p.taste.models.indexOf(m);
  const first = at(p.places[0].model);
  let best: Bargain | null = null;
  for (const { model } of p.places) {
    if (!allowed(model) || (at(model) !== first && prefers(p.taste, first, at(model)) >= SURE)) continue;
    for (const row of models.rows(model)) {
      const cost = rowCost(row, new Set());
      if (cost && !cost.low && !cost.scenes && (!best || cost.usd < best.usd)) best = { id: model, row, usd: cost.usd };
    }
  }
  return best;
}

export const isLocal = (models: Models, id: string) => models.rows(id).some((r) => r.is_local);

interface Props {
  profile: Profile;
  /** The profile before this round. */
  before: Profile;
  models: Models;
  memory: Memory;
  /** The kind of the round that has just ended. */
  kind: Kind;
  /** The answers of this round. */
  votes: Memory["votes"];
  streak: number;
  dailyOpen: boolean;
  kept: boolean;
  onPlay: (kind: Kind, task?: string) => void;
}

export function RoundCard({ profile, before, models, memory, kind, votes, streak, dailyOpen, kept, onPlay }: Props) {
  const [shared, setShared] = useState("");
  const { places, running, favourite } = profile;
  const top = places.slice(0, 3);
  const spokes = models.ids.map((id) => running.includes(id));
  const judges = sameAsJudges(votes, models);
  const against = againstJudges(profile.taste, models.judges);
  const money = bestForMoney(profile, models);
  const local = places.find((p) => isLocal(models, p.model));
  const opened = OPENS.find((o) => o.after === memory.rounds);
  const same = votes.filter((v) => v.o === "tie").length;
  const title = favourite ? "Your favourite" : "Leading for you so far";

  async function share(how: "picture" | "link") {
    setShared("");
    const url = cardLink(top.map((p) => p.model));
    try {
      if (how === "link") {
        if (navigator.share) await navigator.share({ title: "Realism Mark", url });
        else await navigator.clipboard.writeText(url).then(() => setShared("The link is copied."));
        return;
      }
      const shot = models.rows(top[0].model).flatMap((r) => r.scene_scores ?? []).find((s) => s.screenshot_url)?.screenshot_url;
      const blob = await drawCard({
        title,
        names: top.map((p) => models.name(p.model)),
        line: `${profile.games} blind votes. ${running.length} of ${models.ids.length} models still in the running.`,
        spokes,
        focus: profile.focus,
        picture: cardPicture(shot),
      });
      if (!blob) throw new Error("no picture");
      const file = new File([blob], "my-eye.png", { type: "image/png" });
      if (navigator.canShare?.({ files: [file] })) return await navigator.share({ files: [file] });
      const link = document.createElement("a");
      link.href = URL.createObjectURL(blob);
      link.download = file.name;
      link.click();
      setTimeout(() => URL.revokeObjectURL(link.href), 10_000);
      setShared("The picture is saved.");
    } catch (e) {
      if ((e as Error).name !== "AbortError") setShared(how === "link" ? "The link could not be copied." : "The picture could not be made.");
    }
  }

  return (
    <section className="feed-card" aria-labelledby="card-title">
      <div className="card-head">
        <Eye spokes={spokes} focus={profile.focus} size={112} />
        <div>
          {kind === "versions" ? (
            <>
              <p>Same model, other version</p>
              <h1 id="card-title" tabIndex={-1}>{same} of {votes.length} looked the same to you</h1>
            </>
          ) : top.length ? (
            <>
              <p>{title}</p>
              <h1 id="card-title" tabIndex={-1}>{models.name(top[0].model)}</h1>
              <p>{sureText(profile, models.name)}</p>
            </>
          ) : (
            <h1 id="card-title" tabIndex={-1}>The round is over</h1>
          )}
        </div>
      </div>

      {kind !== "versions" && top.length > 0 && (
        <>
          <p className="card-running">
            <strong>{running.length} of {models.ids.length}</strong> models can still be your first.
            {running.length < before.running.length && ` This round ruled out ${before.running.length - running.length}.`}
          </p>
          <ol className="card-top">
            {top.map((p) => (
              <li key={p.model}>
                <b>{models.name(p.model)}</b>
                <span>{p.met} {p.met === 1 ? "vote" : "votes"}</span>
              </li>
            ))}
          </ol>
          <dl className="card-facts">
            {money && <Fact term="Best for the money" value={models.name(money.id)} note={`${priceText(money.row, money.usd)}. Your votes do not place it clearly below your first.`} />}
            {local && <Fact term="Best on your own computer" value={models.name(local.model)} note={`Number ${places.indexOf(local) + 1} of the ${places.length} models you have seen.`} />}
            {judges.of > 0 && <Fact term="You and the AI judges" value={`Same choice in ${judges.same} of ${judges.of}`} note={against ? `You like ${models.name(against.liked)} better than ${models.name(against.judged)}. They say the opposite.` : "Neither of you is wrong. It is about taste."} />}
          </dl>
        </>
      )}

      {opened && <p className="card-news"><strong>New: {opened.name}.</strong> {opened.note}.</p>}

      <div className="card-next">
        {dailyOpen ? (
          <>
            <button type="button" className="button feed-go" onClick={() => onPlay("daily")}>Play today&apos;s round</button>
            <p>The same ten pairs for everybody, so you can see what others chose.</p>
            <button type="button" className="button quiet" onClick={() => onPlay("free")}>One more round for your eye</button>
          </>
        ) : (
          <>
            <button type="button" className="button feed-go" onClick={() => onPlay("free")}>One more round</button>
            <p>It asks what your votes have not settled yet.</p>
          </>
        )}
        <div className="buttons">
          <Link className="button quiet" href="/choose">Choose a model</Link>
          {top.length > 0 && kind !== "versions" && (
            <>
              <button type="button" className="button quiet" onClick={() => share("picture")}>Share as a picture</button>
              <button type="button" className="button quiet" onClick={() => share("link")}>Share a link</button>
            </>
          )}
          <Link className="button quiet" href="/">Done for today</Link>
        </div>
        <p role="status">{shared}</p>
        {streak > 1 && <p>{streak} days played in this series. A day off does not end it.</p>}
        {!kept && <p>This browser does not let the page store anything, so your votes are forgotten when you leave.</p>}
      </div>

      {memory.rounds > 0 && <MoreRounds rounds={memory.rounds} onPlay={onPlay} />}
    </section>
  );
}

function Fact({ term, value, note }: { term: string; value: string; note: string }) {
  return (
    <div>
      <dt>{term}</dt>
      <dd><b>{value}</b><span>{note}</span></dd>
    </div>
  );
}

/** The other kinds of rounds. The ones that are not open yet say when they will be. */
export function MoreRounds({ rounds, onPlay }: { rounds: number; onPlay: (kind: Kind, task?: string) => void }) {
  return (
    <div className="more-rounds">
      <h2>Other rounds</h2>
      <ul>
        {OPENS.map((o) => (
          <li key={o.kind}>
            <div><b>{o.name}</b><span>{o.note}</span></div>
            {rounds < o.after ? (
              <span className="locked">Opens after {o.after} {o.after === 1 ? "round" : "rounds"}</span>
            ) : o.kind === "scene" ? (
              <select aria-label="Choose a scene" value="" onChange={(e) => e.target.value && onPlay("free", e.target.value)}>
                <option value="">Choose</option>
                {SCENES.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}
              </select>
            ) : (
              <button type="button" className="button quiet" onClick={() => onPlay(o.kind as Kind)}>Play</button>
            )}
          </li>
        ))}
      </ul>
    </div>
  );
}
