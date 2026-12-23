import { useEffect, useRef, useState } from "react";
import { bestStill, cardLink, drawCard } from "../card.ts";
import { OPENS, type Kind, type Memory } from "../memory.ts";
import { choices, named, sameAsJudges, type Models } from "../models.ts";
import { Link } from "../nav";
import { LOW_PRICE_USD, underLowPrice } from "../picks.ts";
import { SCENES } from "../scenes.ts";
import { againstJudges, ENOUGH, leaders, type Profile } from "../taste.ts";
import type { LeaderboardRow } from "../types";
import { Eye } from "./Eye";

/** How sure the site is about somebody's first model, in one sentence. */
export function sureText(p: Profile, name: (id: string) => string): string {
  if (p.favourite) return "Your votes are clear enough to call this your favourite.";
  if (p.games < ENOUGH) return `After ${p.games} ${p.games === 1 ? "vote" : "votes"} this can still turn around.`;
  const missing = p.places.filter((m) => !m.met).map((m) => name(m.model));
  if (missing.length) return `It is too early to call it your favourite. You have not seen ${named(missing)} yet.`;
  const rival = p.running.find((m) => m !== p.places[0].model);
  return `It is too early to call it your favourite.${rival ? ` ${name(rival)} could still be it.` : ""}`;
}

/** The best model of a kind for this visitor: the first one that /your-model shows for the same need. */
export function bestOf(p: Profile, models: Models, fits: (row: LeaderboardRow) => boolean): { id: string; note: string } | null {
  const list = choices(p, models, fits);
  if (!list.length) return null;
  const [{ id, met }] = list;
  const judged = p.places.filter((m) => m.met);
  if (met) return { id, note: `Number ${judged.findIndex((m) => m.model === id) + 1} of the ${judged.length} ${judged.length === 1 ? "model" : "models"} you have judged.` };
  if (list.some((c) => c.met)) return { id, note: "You have not seen it yet. The ones you have seen did not win you over." };
  return { id, note: `You have not seen any of these yet.${models.judges[id] === undefined ? "" : " The AI judges put it first."}` };
}

interface Props {
  profile: Profile;
  /** The profile before this round. */
  before: Profile;
  models: Models;
  /** Runs whose power was read from the wrong chip. */
  wrong: ReadonlySet<string>;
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

export function RoundCard({ profile, before, models, wrong, memory, kind, votes, streak, dailyOpen, kept, onPlay }: Props) {
  const [shared, setShared] = useState("");
  const { running, favourite } = profile;
  const top = leaders(profile).slice(0, 3);
  const spokes = models.ids.map((id) => running.includes(id));
  const judges = sameAsJudges(votes, models);
  const against = againstJudges(profile.taste, models.judges);
  const money = bestOf(profile, models, (r) => underLowPrice(r, wrong));
  const local = bestOf(profile, models, (r) => Boolean(r.is_local));
  const opened = OPENS.find((o) => o.after === memory.rounds);
  const same = votes.filter((v) => v.o === "tie").length;
  const title = favourite ? "Your favourite" : "Leading for you so far";

  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => heading.current?.focus({ preventScroll: true }), []);

  const favouriteShots = (models.rows(top[0]?.model ?? "").find((r) => r.scene_scores?.some((s) => s.screenshot_url))?.scene_scores ?? []).flatMap((s) => s.screenshot_url ?? []);
  const shots = favouriteShots.join("\n");
  // Drawn while the visitor reads: a phone lets a page share only right after the touch.
  const [picture, setPicture] = useState<File | null>(null);
  const names = top.map((p) => models.name(p.model));
  const facts = JSON.stringify({ title, names, line: `${profile.games} blind votes. ${favourite ? "One model is" : `${running.length} of ${models.ids.length} models are`} left.`, spokes, focus: profile.focus });
  useEffect(() => {
    let gone = false;
    setPicture(null);
    if (!names.length) return;
    void (async () => {
      const blob = await drawCard({ ...JSON.parse(facts), picture: shots ? await bestStill(shots.split("\n")) : undefined });
      if (blob && !gone) setPicture(new File([blob], "my-eye.png", { type: "image/png" }));
    })();
    return () => void (gone = true);
  }, [facts, shots]);

  async function share(how: "picture" | "link") {
    setShared("");
    const url = cardLink(top.map((p) => p.model));
    try {
      if (how === "link") {
        if (navigator.share) await navigator.share({ title: "Realism Mark", url });
        else await navigator.clipboard.writeText(url).then(() => setShared("The link is copied."));
        return;
      }
      const file = picture!;
      if (navigator.canShare?.({ files: [file] })) return await navigator.share({ files: [file], text: "Which one is yours?" });
      const link = document.createElement("a");
      link.href = URL.createObjectURL(file);
      link.download = file.name;
      link.click();
      setTimeout(() => URL.revokeObjectURL(link.href), 10_000);
      setShared("The picture is saved.");
    } catch (e) {
      if ((e as Error).name !== "AbortError") setShared(how === "link" ? "The link could not be copied." : "The picture could not be shared.");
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
              <h1 ref={heading} id="card-title" tabIndex={-1}>{same} of {votes.length} looked the same to you</h1>
            </>
          ) : top.length ? (
            <>
              <p>{title}</p>
              <h1 ref={heading} id="card-title" tabIndex={-1}>{models.name(top[0].model)}</h1>
              <p>{sureText(profile, models.name)}</p>
            </>
          ) : (
            <h1 ref={heading} id="card-title" tabIndex={-1}>The round is over</h1>
          )}
        </div>
      </div>

      {kind !== "versions" && top.length > 0 && (
        <>
          <p className="card-running">
            {favourite ? "One model is left. " : <>Your favourite: <strong>{running.length} of {models.ids.length}</strong> models left. </>}
            {running.length < before.running.length && `This round ruled out ${before.running.length - running.length}.`}
          </p>
          {memory.rounds === 1 && <p>The round picture above is your eye. Each line is a model. When your votes rule one out, its line goes dark.</p>}
          <ol className="card-top">
            {top.map((p) => (
              <li key={p.model}>
                <b>{models.name(p.model)}</b>
                <span>{p.met} {p.met === 1 ? "vote" : "votes"}</span>
              </li>
            ))}
          </ol>
          <dl className="card-facts">
            {money && <Fact term={`Best under $${LOW_PRICE_USD} a scene by API`} value={models.name(money.id)} note={money.note} />}
            {local && <Fact term="Best on your own computer" value={models.name(local.id)} note={local.note} />}
            {judges.of > 0 && <Fact term="You and the AI judges" value={`Same choice in ${judges.same} of ${judges.of} this round`} note={against ? `Over all your votes you like ${models.name(against.liked)} better than ${models.name(against.judged)}. They say the opposite.` : "Neither of you is wrong. It is about taste."} />}
          </dl>
        </>
      )}

      {opened && <p className="card-news"><strong>New: {opened.name}.</strong> {opened.note}.</p>}

      <div className="card-next">
        {dailyOpen ? (
          <>
            <button type="button" className="button feed-go" onClick={() => onPlay("daily")}>Play today&apos;s round</button>
            <p>The same ten pairs for everybody, so you can see what others chose. They do not count in the public rating.</p>
            <button type="button" className="button quiet" onClick={() => onPlay("free")}>One more round for your eye</button>
          </>
        ) : (
          <>
            <button type="button" className="button feed-go" onClick={() => onPlay("free")}>One more round</button>
            <p>It asks what your votes have not settled yet.</p>
          </>
        )}
        <div className="buttons">
          <Link className="button quiet" href="/your-model">Find your model</Link>
          {top.length > 0 && kind !== "versions" && (
            <>
              <button type="button" className="button quiet" disabled={!picture} onClick={() => share("picture")}>Share as a picture</button>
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
