import "../styles/feed.css";
import { useCallback, useEffect, useMemo, useRef, useState, type PointerEvent, type RefObject } from "react";
import { NO_FILTERS, useBoard } from "../board.ts";
import { readCard } from "../card.ts";
import { Eye } from "../components/Eye";
import { MoreRounds, RoundCard, sureText } from "../components/RoundCard";
import { startFeed, type Answer, type Feed, type FeedState } from "../feed.ts";
import { dropFilm, loadFilm, preloadFilms } from "../filmLoads.ts";
import { dayOf, forget, isKept, remember, streak, update, withRound, withVote, type Kind, type Memory, type Outcome } from "../memory.ts";
import { apiPrice, difference, modelsOf, ratioText, tasteOf, type Film, type Models } from "../models.ts";
import { Link, useOver } from "../nav";
import { modelName } from "../plain.ts";
import { useWrongChipRuns } from "../power.ts";
import { sceneName } from "../scenes.ts";
import { leaders, type Profile } from "../taste.ts";
import type { LeaderboardResponse, RunBundle } from "../types";
import { useMemory, useVoterID } from "../useMemory.ts";
import { useTogether } from "../useTogether.ts";
import { costText, timeText } from "../values.ts";
import { getVoterID } from "../voter";

const SIDE = "(orientation: landscape), (min-width: 900px)";
/** So far must a finger move before letting go chooses a film. */
const SWIPE_PX = 48;
/** So long do the names stay before the next pair comes by itself. */
export const NAMES_MS = 2400;
/** A second tap that belonged to the first one must not skip the names. */
const DOUBLE_TAP_MS = 350;
/** A longer touch is a hold and not a tap. */
const HOLD_MS = 300;
const ALL = { ...NO_FILTERS, allSetups: true, unfinished: true };

const REDUCED = "(prefers-reduced-motion: reduce)";
const calm = () => window.matchMedia(REDUCED).matches;
const saver = () => Boolean((navigator as { connection?: { saveData?: boolean } }).connection?.saveData);
const buzz = (pattern: number | number[]) => {
  if (!calm()) navigator.vibrate?.(pattern);
};

/**
 * A real finger or mouse. Screen readers and switches send taps without a contact area or pressure;
 * for them, as for the keyboard, nothing moves on by itself. In doubt the answer is no.
 */
export function isHand(e: { pointerType: string; width: number; height: number; pressure: number }): boolean {
  return e.pointerType === "mouse" ? e.pressure > 0 : (e.pointerType === "touch" || e.pointerType === "pen") && (e.width > 1 || e.height > 1 || e.pressure > 0);
}

function useMedia(query: string): boolean {
  const [on, setOn] = useState(() => window.matchMedia(query).matches);
  useEffect(() => {
    const m = window.matchMedia(query);
    const look = () => setOn(m.matches);
    m.addEventListener("change", look);
    return () => m.removeEventListener("change", look);
  }, [query]);
  return on;
}

/** Loads the public list of models. It is asked for after the films, which matter more. */
function LoadBoard({ give }: { give: (b: LeaderboardResponse) => void }) {
  const { data } = useBoard(ALL);
  useEffect(() => {
    if (data) give(data);
  }, [data, give]);
  return null;
}

export function Vote() {
  const side = useMedia(SIDE);
  const layout = useRef(side);
  layout.current = side;
  const memory = useMemory();
  const kept = isKept(); // after useMemory, which finds out
  const [board, setBoard] = useState<LeaderboardResponse | null>(null);
  const [wantBoard, setWantBoard] = useState(false);
  const menu = useOver("menu");
  const [state, setState] = useState<FeedState | null>(null);
  // What the round started with, and where its votes begin.
  const [start, setStart] = useState({ votes: memory.votes, kind: "free" as Kind });
  // Nobody has asked for this daily round. If nothing of it is left, another round is as good.
  const unasked = useRef(false);

  const feed = useMemo<Feed>(() => {
    const f: Feed = startFeed({
      voter: getVoterID,
      layout: () => (layout.current ? "side" : "stacked"),
      show: setState,
      saved(pair, pick, answer, round) {
        const [a, b] = [answer.reveal_a?.meta, answer.reveal_b?.meta];
        if (!a || !b) return;
        update((m) => withVote(m, { t: Math.round(Date.now() / 1000), kind: round.kind, scene: pair.task, a: a.id, b: b.id, ma: a.model, mb: b.model, o: pick }));
      },
      empty(round) {
        if (round.kind !== "daily") return;
        // All of its pairs were judged in other rounds, so today's round is behind this visitor.
        if (round.done && round.day) update((m) => ({ ...m, daily: round.day! }));
        if (!unasked.current) return;
        setStart({ votes: remember().votes, kind: "free" });
        f.begin("free");
      },
      finished: (round) => update((m) => withRound(m, dayOf(new Date()), round.kind === "daily" ? round.day : "")),
    });
    return f;
  }, []);

  const begin = useCallback(
    (kind: Kind, task = "") => {
      unasked.current = false;
      setStart({ votes: remember().votes, kind });
      feed.begin(kind, task);
    },
    [feed],
  );
  const play = useCallback(
    (kind: Kind, task = "") => {
      menu.close();
      begin(kind, task);
    },
    [begin, menu.close],
  );
  useEffect(() => {
    // Somebody who has finished a round before starts with the round of the day.
    const { rounds, daily } = remember();
    begin(rounds > 0 && daily !== new Date().toISOString().slice(0, 10) ? "daily" : "free");
    unasked.current = true;
    return feed.stop;
  }, [feed, begin]);

  // A new ID means that somebody has pressed "Forget everything", here or in another tab. The round
  // belongs to the ID that is gone.
  const voter = useVoterID();
  const playing = useRef(voter);
  useEffect(() => {
    if (playing.current === voter) return;
    playing.current = voter;
    play("free");
  }, [voter, play]);

  const wrong = useWrongChipRuns(board);
  const models = useMemo(() => modelsOf(board, memory.votes), [board, memory.votes]);
  const now = useMemo(() => tasteOf(memory.votes, models), [models, memory.votes]);
  const before = useMemo(() => tasteOf(start.votes, models), [models, start.votes]);
  const last = useMemo(() => tasteOf(memory.votes.slice(0, -1), models), [models, memory.votes]);
  const days = streak(memory.days, dayOf(new Date()));
  const friend = useMemo(() => readCard(window.location.hash, models.ids), [models]);

  if (!state) return null;
  const { phase, round } = state;
  const dailyOpen = memory.daily !== (round?.day ?? new Date().toISOString().slice(0, 10));
  const total = (round?.done ?? 0) + (round?.pairs.length ?? 10);

  let body;
  if (phase === "end") {
    body = (
      <div className="feed-scroll">
        <RoundCard
          profile={now} before={before} models={models} wrong={wrong} memory={memory} kind={start.kind} votes={memory.votes.slice(start.votes.length)}
          streak={days} dailyOpen={dailyOpen} kept={kept} onPlay={play}
        />
        {friend.length > 0 && (
          <p className="feed-friend">The link you opened says that somebody&apos;s first models are {friend.map(models.name).join(", ")}. Nobody has checked that.</p>
        )}
      </div>
    );
  } else if (phase === "offline" || phase === "empty") {
    const daily = round?.kind === "daily";
    body = (
      <div className="feed-notice" role="status">
        <h1>{phase === "offline" ? "The films could not be loaded" : daily ? "You have played today's round" : "No new pairs of this kind"}</h1>
        <p>{phase === "offline" ? "Check your connection and try again." : daily ? "The next one starts at midnight UTC. Your own rounds go on." : "You have judged all of them, or there are none yet."}</p>
        <div className="buttons">
          {phase === "offline" && <button type="button" className="button" onClick={feed.retry}>Try again</button>}
          {phase === "empty" && start.kind !== "free" && <button type="button" className="button" onClick={() => play("free")}>Play another round</button>}
          <Link className="button quiet" href="/your-model">Find your model</Link>
        </div>
      </div>
    );
  } else {
    body = <Stage state={state} feed={feed} side={side} paused={menu.on} models={models} now={now} last={last} first={!memory.votes.length} onSeen={() => setWantBoard(true)} />;
  }

  return (
    <div className="room feed" data-phase={phase}>
      <header className="feed-top">
        <Link className="round" href="/" aria-label="Leave the voting">
          <svg viewBox="0 0 20 20" width="20" height="20" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round"><path d="M5 5l10 10M15 5L5 15" /></svg>
        </Link>
        <Steps state={state} total={total} />
        <button type="button" className="feed-eye" onClick={menu.open} aria-label={`Your eye: ${now.games} ${now.games === 1 ? "vote" : "votes"}. Open`}>
          <Eye spokes={models.ids.map((id) => now.running.includes(id))} focus={now.focus} size={34} />
        </button>
      </header>
      {body}
      {menu.on && (
        <Menu
          now={now} models={models} memory={memory} kept={kept} days={days} dailyOpen={dailyOpen} onPlay={play} onClose={menu.close}
          onForget={forget}
        />
      )}
      {wantBoard && <LoadBoard give={setBoard} />}
    </div>
  );
}

function Steps({ state, total }: { state: FeedState; total: number }) {
  const done = state.round?.done ?? 0;
  const at = done + state.at + (state.phase === "end" ? 1 : 0);
  return (
    <div className="feed-steps" role="img" aria-label={state.round ? `Pair ${Math.min(at + 1, total)} of ${total}` : "Loading"}>
      {Array.from({ length: total }, (_, i) => {
        const mark = i < done ? "voted" : state.marks[i - done] || (i === at ? "now" : "");
        return <span key={i} className={mark} />;
      })}
    </div>
  );
}

interface StageProps {
  state: FeedState;
  feed: Feed;
  side: boolean;
  paused: boolean;
  models: Models;
  now: Profile;
  last: Profile;
  /** This visitor has not voted yet. */
  first: boolean;
  /** The first films play. */
  onSeen: () => void;
}

const LEAVE_MS = 150;
/** This much of both films must be there to wait for the rest. */
const NEARLY = 0.6;

function Stage({ state, feed, side, paused, models, now, last, first, onSeen }: StageProps) {
  const { phase, pair, pick, answer, problem, round } = state;
  const [autoplay] = useState(() => !calm() && !saver());
  const [turn, setTurn] = useState<"" | "leaving">("");
  const [drag, setDrag] = useState(0);
  const heading = useRef<HTMLHeadingElement>(null);
  const forward = useRef<HTMLButtonElement>(null);
  const before = useRef(0);
  // A touch belongs to the pair, and to the moment before or after the names, in which it began.
  const finger = useRef<{ id: number; x: number; y: number; pair: string; named: boolean; hand: boolean } | null>(null);
  const press = useRef({ pair: "", hand: false }); // the same for the small buttons
  const stage = useRef<HTMLDivElement>(null);
  // The next pair comes by itself only if the last touch that made this answer was one by hand.
  const byHand = useRef(false);
  const still = useMedia(REDUCED);
  const [held, setHeld] = useState(false);
  const shownAt = useRef(0);
  const downAt = useRef(0);

  // The first pair plays while it loads: on a phone connection it starts after 2 seconds instead of 6.
  // The following ones have been loaded ahead. One that is not nearly there yet plays while it loads, too.
  const whole = useMemo(() => {
    if (!pair?.light || !state.at || saver()) return false;
    const urls = [pair.side_a.video_url, pair.side_b.video_url];
    const loads = urls.map((u) => loadFilm(u, false));
    if (loads.every((l) => l.size > 0 && l.got >= l.size * NEARLY)) return true;
    urls.forEach(dropFilm);
    return false;
  }, [pair]);

  const show = useTogether([pair?.side_a.video_url ?? "", pair?.side_b.video_url ?? ""], {
    autoplay,
    whole,
    onTime(at) {
      const step = at - before.current;
      before.current = at;
      // A jump is a seek or the start of the next time round, not watching.
      if (step > 0 && step < 0.5) feed.look(step * 1000);
    },
  });
  const id = pair?.pair_id ?? "";
  useEffect(() => void (before.current = 0), [id]);

  const playing = show.state === "playing";
  useEffect(() => {
    if (playing) onSeen();
  }, [playing]);

  // The menu covers the films, so they wait.
  const wasPlaying = useRef(false);
  useEffect(() => {
    if (paused) {
      wasPlaying.current = playing;
      show.pause();
    } else if (wasPlaying.current) {
      wasPlaying.current = false;
      show.play();
    }
  }, [paused]);

  // The next films are fetched while these play. With data saver nothing is loaded that may not be seen.
  const coming = round?.pairs[state.at + 1];
  useEffect(() => {
    if (!coming?.light || !playing || saver()) return;
    preloadFilms([coming.side_a.video_url, coming.side_b.video_url]);
  }, [coming, playing]);
  const waiting = useRef<string[]>([]);
  waiting.current = coming ? [coming.side_a.video_url, coming.side_b.video_url] : [];
  useEffect(() => () => waiting.current.forEach(dropFilm), []);

  const named = phase === "names";
  useEffect(() => {
    if (named) {
      shownAt.current = performance.now();
      buzz([8, 40, 14]);
      forward.current?.focus({ preventScroll: true });
    }
  }, [named]);
  const flows = named && byHand.current && !still && !saver();

  const leaving = useRef(0);
  const next = useCallback(() => {
    if (leaving.current) return;
    setHeld(false);
    if (calm()) return feed.next(id);
    setTurn("leaving");
    leaving.current = window.setTimeout(() => {
      leaving.current = 0;
      setTurn("");
      feed.next(id);
    }, LEAVE_MS);
  }, [feed, id]);
  // Nothing that began with one pair may reach the next one, or the next round.
  useEffect(
    () => () => {
      window.clearTimeout(leaving.current);
      leaving.current = 0;
      finger.current = null;
      setTurn("");
      setDrag(0);
      setHeld(false);
    },
    [id],
  );
  useEffect(() => {
    // The button that was pressed is gone.
    if (document.activeElement === document.body) heading.current?.focus({ preventScroll: true });
  }, [id]);

  const choose = useCallback(
    (o: Outcome, hand: boolean) => {
      if (phase !== "watch" || leaving.current) return;
      if (o !== pick) buzz(12);
      byHand.current = hand;
      feed.pick(id, o);
      // Without autoplay the films must play before the answer counts.
      if (show.state === "ready" || show.state === "blocked" || show.state === "paused") show.play();
    },
    [feed, id, phase, pick, show.state],
  );

  useEffect(() => {
    function press(e: KeyboardEvent) {
      if (paused || e.defaultPrevented || e.repeat || e.ctrlKey || e.metaKey || e.altKey) return;
      if (document.documentElement.classList.contains("is-family-open")) return;
      const at = e.target instanceof Element ? e.target : null;
      const control = at?.closest("a, button, select");
      if (control && (e.key === " " || e.key === "Enter")) return;
      const key = e.key.toLowerCase();
      if (key === " ") show.toggle();
      else if (key === "arrowleft" || key === "a") choose("A", false);
      else if (key === "arrowright" || key === "b") choose("B", false);
      else if (key === "arrowup") choose(side ? "tie" : "A", false);
      else if (key === "arrowdown") choose(side ? "tie" : "B", false);
      else if (key === "t") choose("tie", false);
      else if ((key === "enter" || key === "n") && named) next();
      else return;
      e.preventDefault();
    }
    window.addEventListener("keydown", press);
    return () => window.removeEventListener("keydown", press);
  }, [paused, choose, next, named, phase, side, show.toggle]);

  const along = (e: PointerEvent) => (finger.current ? (side ? e.clientX - finger.current.x : e.clientY - finger.current.y) : 0);
  function down(e: PointerEvent) {
    if (leaving.current || e.button !== 0 || (e.target as Element).closest("button, a")) return;
    finger.current = { id: e.pointerId, x: e.clientX, y: e.clientY, pair: id, named, hand: isHand(e) };
    downAt.current = e.timeStamp;
    e.currentTarget.setPointerCapture(e.pointerId);
    if (named) setHeld(true);
  }
  function move(e: PointerEvent) {
    if (finger.current?.id === e.pointerId && phase === "watch") setDrag(along(e));
  }
  function up(e: PointerEvent, film?: "A" | "B") {
    const began = finger.current;
    if (began?.id !== e.pointerId) return;
    const way = along(e);
    const across = side ? Math.abs(e.clientY - began.y) : Math.abs(e.clientX - began.x);
    finger.current = null;
    setDrag(0);
    if (began.pair !== id || began.named !== named) return;
    if (named) {
      // Holding only stops the clock. Letting go starts it again.
      const wasHeld = e.timeStamp - downAt.current > HOLD_MS;
      setHeld(false);
      const tap = Math.abs(way) < SWIPE_PX && across < SWIPE_PX && performance.now() - shownAt.current > DOUBLE_TAP_MS;
      if (!wasHeld && (tap || way <= -SWIPE_PX)) next(); // a swipe goes on when it pushes the films away: up, or to the left
      return;
    }
    if (Math.abs(way) >= SWIPE_PX && Math.abs(way) > across) choose(way < 0 ? "A" : "B", began.hand);
    else if (film && Math.abs(way) < 10 && across < 10) choose(film, began.hand);
  }
  /** A click on a small button. The keyboard sends one without a touch before it. */
  function click(o: Outcome, detail: number) {
    const { pair, hand } = press.current;
    press.current = { pair: "", hand: false };
    if (detail && pair && pair !== id) return; // it began on the last pair
    choose(o, detail > 0 && hand);
  }
  /** The film under the finger. The stage has captured the pointer, so the event does not say it. */
  function under(e: PointerEvent): "A" | "B" | undefined {
    const at = document.elementsFromPoint(e.clientX, e.clientY).find((x) => x.classList.contains("feed-film"));
    return (at as HTMLElement | undefined)?.dataset.film as "A" | "B" | undefined;
  }

  const lean = Math.max(-1, Math.min(1, drag / SWIPE_PX));
  const words = side ? { A: "Left", B: "Right" } : { A: "Top", B: "Bottom" };
  const films = { A: models.film(answer?.reveal_a?.meta.id ?? ""), B: models.film(answer?.reveal_b?.meta.id ?? "") };
  const loading = phase === "loading" || show.state === "loading";
  const stuck = show.failed.length > 0;
  // After a restart the server knows none of its pairs. Nobody has to do anything about that.
  const fresh = state.note === "renewed" && !state.at;
  useEffect(() => {
    if (!stuck || !pair || named || fresh) return;
    let gone = false;
    fetch(pair.side_a.video_url, { method: "HEAD" }).then((r) => !gone && r.status === 404 && feed.renew(), () => {});
    return () => void (gone = true);
  }, [stuck, pair, named]);
  const fact = named ? factOf(pick!, films, words) : null;
  const left = named && now.running.length !== last.running.length ? leftText(now) : "";
  const status = named
    ? `${pick === "tie" ? "About the same" : `Your pick: ${words[pick as "A" | "B"]}`}. ${words.A}: ${nameOf(answer?.reveal_a)}. ${words.B}: ${nameOf(answer?.reveal_b)}. ${fact ? `${fact.who} ${fact.ratio ? `${ratioText(fact.ratio)} times ` : ""}${fact.words}. ` : ""}${othersText(answer!, pick!)}. ${left}`
    : phase === "sending" ? "Sending your answer" : "";

  return (
    <>
      <div className="feed-ask">
        <div>
          <h1 ref={heading} tabIndex={-1}>Which looks more real?</h1>
          <p>
            {left ? (
              <strong className="feed-left">{left}</strong>
            ) : (
              <>
                {state.note === "renewed" ? "The last round is no longer open, so this is a new one. Your votes are kept. " : state.note === "already" ? "You had judged the last pair before. " : ""}
                {round?.kind === "daily" ? "Today's round. " : ""}
                {pair ? sceneName(pair.task) : "\u00a0"}
              </>
            )}
          </p>
        </div>
        <button type="button" className="round" onClick={show.toggle} aria-label={playing ? "Pause the films" : "Play the films"}>
          <svg viewBox="0 0 20 20" width="18" height="18" aria-hidden="true"><path d={playing ? "M5 4h3.5v12H5zM11.5 4H15v12h-3.5z" : "M6 3.5v13l10.5-6.5z"} fill="currentColor" /></svg>
        </button>
      </div>

      <Glow stage={stage} side={side} on={playing && autoplay && !still} />
      <div
        ref={stage} className={`feed-stage ${side ? "side" : "stacked"} ${turn}`}
        data-named={named || undefined} data-pick={named ? pick! : undefined} data-ready={(!loading && !turn) || undefined}
        onPointerDown={down} onPointerMove={move} onPointerUp={(e) => up(e, under(e))} onPointerCancel={() => ((finger.current = null), setDrag(0), setHeld(false))}
      >
        {(["A", "B"] as const).map((f, i) => (
          <figure
            key={f} className="feed-film" data-film={f} data-chosen={pick === f || pick === "tie" || undefined} data-other={(pick && pick !== f && pick !== "tie") || undefined}
            style={{ "--lean": Math.max(0, f === "A" ? -lean : lean) } as React.CSSProperties}
          >
            <video ref={show.hold(i)} muted playsInline aria-label={`${words[f]} film. It has no sound.`} />
            {named && <Name run={i ? answer?.reveal_b : answer?.reveal_a} film={films[f]} mark={pick === f ? `Your pick · ${othersText(answer!, pick)}` : ""} />}
          </figure>
        ))}
        {named && pick === "tie" && <p className="feed-tie"><em>About the same · {othersText(answer!, pick)}</em></p>}
        {first && phase === "watch" && !pick && playing && <p className="feed-hint">{window.matchMedia("(hover: hover)").matches ? "Click" : "Tap"} the one that looks more real</p>}
        {loading && !stuck && (
          <div className="feed-loading" role="status">
            <span className="sr">Loading the films</span>
            <i style={{ transform: `scaleX(${show.loaded})` }} />
          </div>
        )}
        {(show.state === "blocked" || (show.state === "ready" && !autoplay)) && phase === "watch" && (
          <button type="button" className="feed-play" onClick={() => show.play()}>
            <svg viewBox="0 0 20 20" width="26" height="26" aria-hidden="true"><path d="M6 3.5v13l10.5-6.5z" fill="currentColor" /></svg>
            Play
          </button>
        )}
      </div>

      <div className="feed-pad">
        {stuck && !named ? (
          <div className="feed-trouble" role="alert">
            <p>{show.failed.length > 1 ? "These films did not load." : `The ${words[show.failed[0] ? "B" : "A"].toLowerCase()} film did not load.`}</p>
            <div className="buttons">
              <button type="button" className="button" onClick={show.retry}>Try again</button>
              <button type="button" className="button quiet" onClick={next}>Next pair</button>
              <button type="button" className="button quiet" onClick={feed.renew}>New round</button>
            </div>
          </div>
        ) : problem ? (
          <div className="feed-trouble" role="alert">
            <p>
              {problem === "failed" ? "Your answer did not get through. Check your connection." : "This server accepts answers only from people who are signed in."}
            </p>
            <div className="buttons">
              {problem === "failed" && <button type="button" className="button" onClick={() => ((byHand.current = false), feed.retry())}>Send again</button>}
              <button type="button" className="button quiet" onClick={next}>Next pair</button>
            </div>
          </div>
        ) : named && answer ? (
          <div className="feed-reveal" onPointerDown={down} onPointerUp={(e) => up(e)} onPointerCancel={() => ((finger.current = null), setHeld(false))}>
            <p className="feed-fact" aria-hidden="true">
              {fact ? <>{fact.who} {fact.ratio && <><CountUp to={fact.ratio} />× </>}{fact.words}</> : "Saved"}
            </p>
            {flows ? (
              <span className="feed-clock"><i style={{ animationDuration: `${NAMES_MS}ms`, animationPlayState: held || paused || !playing ? "paused" : "running" }} onAnimationEnd={next} /></span>
            ) : (
              <button ref={forward} type="button" className="button feed-go" onClick={next}>{coming ? "Next" : "See your card"}</button>
            )}
          </div>
        ) : (
          <div className="feed-choices" role="group" aria-label="Your answer" onPointerDown={(e) => (press.current = { pair: id, hand: isHand(e) })}>
            <Choice o="A" pick={pick} phase={phase} onPick={click}>
              <svg viewBox="0 0 20 20" width="22" height="22" aria-hidden="true"><path d={side ? "M12.5 4 6.5 10l6 6" : "M4 12.5 10 6.5l6 6"} /></svg>
              {words.A}
            </Choice>
            <Choice o="tie" pick={pick} phase={phase} onPick={click}>About the same</Choice>
            <Choice o="B" pick={pick} phase={phase} onPick={click}>
              <svg viewBox="0 0 20 20" width="22" height="22" aria-hidden="true"><path d={side ? "m7.5 4 6 6-6 6" : "m4 7.5 6 6 6-6"} /></svg>
              {words.B}
            </Choice>
          </div>
        )}
      </div>
      <p className="sr" aria-live="polite">{status}</p>
    </>
  );
}

function Choice({ o, pick, phase, onPick, children }: { o: Outcome; pick: Outcome | null; phase: string; onPick: (o: Outcome, detail: number) => void; children: React.ReactNode }) {
  return (
    <button
      type="button" className="feed-choice" aria-pressed={pick === o} disabled={phase === "loading" || phase === "sending"} onClick={(e) => onPick(o, e.detail)}
    >
      {children}
    </button>
  );
}

const nameOf = (run?: RunBundle | null) => (run ? modelName(run.meta) : "Unknown");

function Name({ run, film, mark }: { run?: RunBundle | null; film: Film | null; mark: string }) {
  if (!run) return null;
  const price = apiPrice(film);
  const facts = [timeText(film?.seconds ?? run.meta.wall_s, ""), film && (film.row.is_local ? "runs on one computer" : price ? costText(price) : "price unknown"), film?.scene.mixed_models && "other models helped"];
  return (
    <figcaption className="feed-name">
      {mark && <em>{mark}</em>}
      <strong>{modelName(run.meta)}</strong>
      <span>{facts.filter(Boolean).join(" · ")}</span>
    </figcaption>
  );
}

/** What other people chose on this pair, or that there are too few of them. */
export function othersText(answer: Pick<Answer, "others">, pick: Outcome): string {
  const o = answer.others;
  if (!o?.people) return "first vote on this pair";
  const split = { A: o.a ?? 0, B: o.b ?? 0, tie: o.same ?? 0 };
  return split.A + split.B + split.tie === 0 ? "one of the first votes" : `${split[pick]} of ${o.people} others said so too`;
}

/** How far the search for the visitor's favourite is. */
export function leftText(p: Profile): string {
  return p.favourite ? "Your favourite: found" : `Your favourite: ${p.running.length} left`;
}

/** The line under the films. After "about the same" it speaks of the cheaper or faster one. */
export function factOf(pick: Outcome, films: { A: Film | null; B: Film | null }, words: { A: string; B: string }) {
  if (pick !== "tie") {
    const d = pick === "A" ? difference(films.A, films.B) : difference(films.B, films.A);
    return d && { who: "Your pick:", ...d };
  }
  const [a, b] = [difference(films.A, films.B), difference(films.B, films.A)];
  const better = a?.words === "cheaper" || a?.words === "faster" || !a?.ratio ? "A" : "B";
  const d = better === "A" ? a : b;
  return d && { who: d.ratio ? `${words[better]} one:` : "Both:", ...d };
}

/** Counts from 1 up to the number in half a second. */
function CountUp({ to }: { to: number }) {
  const [n, setN] = useState(calm() ? to : 1);
  useEffect(() => {
    if (calm()) return;
    let frame = 0;
    const start = performance.now();
    const step = (t: number) => {
      const x = Math.min(1, Math.max(0, (t - start) / 500));
      setN(x === 1 ? to : 1 + (to - 1) * (1 - (1 - x) ** 3));
      if (x < 1) frame = requestAnimationFrame(step);
    };
    frame = requestAnimationFrame(step);
    return () => cancelAnimationFrame(frame);
  }, [to]);
  return <b>{ratioText(n)}</b>;
}

/** The light of the films on the wall behind them: a few pixels of each, stretched over the page. */
function Glow({ stage, side, on }: { stage: RefObject<HTMLDivElement | null>; side: boolean; on: boolean }) {
  const canvas = useRef<HTMLCanvasElement>(null);
  useEffect(() => {
    const c = canvas.current?.getContext("2d");
    if (!c || !on) return;
    const draw = () => {
      c.globalAlpha = 0.25; // soft changes, whatever the films do
      stage.current?.querySelectorAll("video").forEach((v, i) => {
        if (v.readyState >= 2) side ? c.drawImage(v, i * 5, 0, 5, 10) : c.drawImage(v, 0, i * 5, 10, 5);
      });
    };
    draw();
    const timer = window.setInterval(draw, 160);
    return () => window.clearInterval(timer);
  }, [on, side]);
  return <canvas ref={canvas} className="feed-glow" width="10" height="10" aria-hidden="true" />;
}

interface MenuProps {
  now: Profile;
  models: Models;
  memory: Memory;
  kept: boolean;
  days: number;
  dailyOpen: boolean;
  onPlay: (kind: Kind, task?: string) => void;
  onClose: () => void;
  onForget: () => void;
}

function Menu({ now, models, memory, kept, days, dailyOpen, onPlay, onClose, onForget }: MenuProps) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [sure, setSure] = useState(false);
  const top = leaders(now).slice(0, 5);
  useEffect(() => dialog.current?.showModal(), []);
  return (
    <dialog ref={dialog} className="room feed-menu" aria-labelledby="menu-title" onClose={onClose} onClick={(e) => e.target === dialog.current && dialog.current.close()}>
      <div>
        <div className="card-head">
          <Eye spokes={models.ids.map((id) => now.running.includes(id))} focus={now.focus} size={84} />
          <div>
            <h1 id="menu-title">Your eye</h1>
            <p>{now.games ? `${now.games} ${now.games === 1 ? "vote" : "votes"} between different models` : "No votes yet"}{days > 1 ? `, ${days} days played in this series` : ""}</p>
          </div>
          <button type="button" className="round" aria-label="Close" onClick={() => dialog.current?.close()}>
            <svg viewBox="0 0 20 20" width="20" height="20" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round"><path d="M5 5l10 10M15 5L5 15" /></svg>
          </button>
        </div>
        {top.length > 0 && (
          <>
            <ol className="card-top">
              {top.map((p) => (
                <li key={p.model} data-out={!now.running.includes(p.model) || undefined}>
                  <b>{models.name(p.model)}</b>
                  <span>{p.met} {p.met === 1 ? "vote" : "votes"}</span>
                </li>
              ))}
            </ol>
            <p>{sureText(now, models.name)}</p>
          </>
        )}
        <p className="menu-key">Each line of the eye is a model. When your votes rule one out, its line goes dark.</p>
        <div className="buttons">
          {dailyOpen && <button type="button" className="button" onClick={() => onPlay("daily")}>Today&apos;s round</button>}
          <button type="button" className="button quiet" onClick={() => onPlay("free")}>New round</button>
          <Link className="button quiet" href="/your-model">Find your model</Link>
        </div>
        <MoreRounds rounds={memory.rounds} onPlay={onPlay} />
        <h2>Your votes</h2>
        <p>
          Votes in rounds of your own count, without your name, in the public side-by-side rating. Votes in today&apos;s round do not count there: everybody gets the same pairs, so one could find out the names first. No vote here changes a model&apos;s score.
        </p>
        <p>
          {kept ? "Your own list stays on this device." : "This browser does not let the page store them, so they are forgotten when you leave."}{" "}
          Once the names are shown, an answer cannot be changed: it would no longer be blind.
        </p>
        <div className="buttons">
          {sure ? (
            <>
              <button type="button" className="button" onClick={onForget}>Yes, forget everything</button>
              <button type="button" className="button quiet" onClick={() => setSure(false)}>Keep it</button>
            </>
          ) : (
            <button type="button" className="button quiet" onClick={() => setSure(true)}>Forget everything on this device</button>
          )}
        </div>
        {sure && <p>This deletes your profile, your days and the random ID of your votes. Votes that you have sent stay counted, and nothing connects them to you any more.</p>}
        <p className="menu-links">
          <Link href="/compare">Compare with more detail</Link> <Link href="/rate">Rate single films</Link> <Link href="/about">How it works</Link>{" "}
          <a href="https://automagik.si/privacy/">Privacy</a>
        </p>
      </div>
    </dialog>
  );
}
