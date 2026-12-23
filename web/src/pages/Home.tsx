import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { NO_FILTERS, useBoard, type Filters } from "../board";
import { BestAt } from "../components/BestAt";
import { Choose } from "../components/Choose";
import { preloadFrames } from "../components/Frame";
import { MomentPicker, nextMoment, type Moment } from "../components/MomentPicker";
import { Ranking } from "../components/Ranking";
import { Screen } from "../components/Screen";
import { Tradeoff } from "../components/Tradeoff";
import { PHONE, PHONE_TILES, Wall, WALL_SIZES } from "../components/Wall";
import { Link, setQuery } from "../nav";
import { useWrongChipRuns, WrongChipRuns } from "../power.ts";
import { matches, orderRows, ORDERS, type OrderKey } from "../order";
import { idText, judgeNames, severalJudges, standingText } from "../plain.ts";
import { findScene, frameAt, middleStop, SCENES, sceneOf } from "../scenes.ts";
import { resolveEngineFilter } from "../types";
import { foldVariants } from "../variants.ts";

function firstMoment(): Moment {
  const q = new URLSearchParams(window.location.search);
  const scene = findScene(q.get("scene")) ?? SCENES[0];
  const stop = q.has("at") ? scene.stops.indexOf(Number(q.get("at"))) : -1;
  return { scene, stop: stop >= 0 ? stop : middleStop(scene) };
}

export function Home({ voteCutoff }: { voteCutoff?: string }) {
  // The wall always shows the plain list. Filters change only the ranking below it.
  const plain = useBoard(NO_FILTERS, voteCutoff);
  const wallRows = useMemo(() => plain.data?.rows.filter((r) => !r.is_reality) ?? null, [plain.data]);

  const [moment, setMoment] = useState<Moment>(firstMoment); // what the controls say
  const [shown, setShown] = useState<Moment>(moment); // what the pictures show
  const [open, setOpen] = useState(-1);
  const [all, setAll] = useState(false);
  const [playing, setPlaying] = useState(false);
  const latest = useRef(moment);
  const folded = useMemo(() => foldVariants(wallRows ?? []).hidden, [wallRows]);

  const go = useCallback(
    async (next: Moment) => {
      latest.current = next;
      setMoment(next);
      setQuery({ scene: next.scene.id, at: String(next.scene.stops[next.stop]) });
      const open = all ? wallRows : wallRows?.filter((r) => !folded.has(r.system_key));
      const seen = !all && window.matchMedia(PHONE).matches ? open?.slice(0, PHONE_TILES) : open;
      const srcs = (seen ?? []).map((r) => frameAt(sceneOf(r, next.scene.id)?.screenshot_url, next.stop));
      await preloadFrames(srcs, WALL_SIZES);
      if (latest.current === next) setShown(next);
    },
    [wallRows, all, folded],
  );
  const hover = useHoverPlay(moment, playing, setPlaying, go);

  // An address such as /#ranking opens at that part, once everything above it has its height.
  const loaded = wallRows !== null;
  useEffect(() => {
    if (loaded) document.getElementById(window.location.hash.slice(1))?.scrollIntoView();
  }, [loaded]);

  const count = wallRows?.length;

  return (
    <>
      <div className="hero">
        <h1>Which AI model codes the most realistic film?</h1>
        <div>
          <p>
            {count ?? "All"} models and variants got the same brief: write a program that draws this scene as if a camera had filmed it. No
            photos, no 3D files, only code. {(!plain.data || plain.data.provisional) && <a href="#ranking" className={plain.data ? undefined : "waiting"}>Scores are provisional.</a>}
          </p>
          <p className="hero-links"><a href="#choose">Help me choose</a> <a href="#ranking">See the ranking</a></p>
        </div>
      </div>

      <div className="room">
        <div className="room-controls">
          <MomentPicker moment={moment} shown={shown} onChange={go} playing={playing} onPlaying={hover.play} />
        </div>
        {plain.failed && !wallRows ? (
          <div className="empty">
            <p>The results could not be loaded.</p>
            <button type="button" className="button" onClick={plain.reload}>Try again</button>
          </div>
        ) : (
          <Wall
            rows={wallRows}
            shown={shown}
            folded={folded}
            all={all}
            onAll={() => setAll(true)}
            onOpen={(i) => {
              hover.play(false);
              setOpen(i);
            }}
            onHover={hover.over}
          />
        )}
      </div>

      {open >= 0 && wallRows && (
        <Screen
          rows={wallRows}
          index={open}
          moment={moment}
          shown={shown}
          cutoff={plain.cutoff}
          onMoment={go}
          onIndex={setOpen}
          onClose={() => setOpen(-1)}
        />
      )}

      <Choose data={plain.data} shown={shown} cutoff={plain.cutoff} />
      <List voteCutoff={voteCutoff} moment={shown} />
    </>
  );
}

/**
 * Resting the mouse on the wall plays all pictures in step, and leaving it brings back the moment
 * from before. Whatever the visitor chooses with the controls stays.
 */
function useHoverPlay(moment: Moment, playing: boolean, setPlaying: (on: boolean) => void, go: (m: Moment) => void) {
  const timer = useRef(0);
  const back = useRef<Moment | null>(null);
  useEffect(() => () => window.clearTimeout(timer.current), []);
  const stay = () => {
    window.clearTimeout(timer.current);
    back.current = null;
  };
  return {
    over(on: boolean) {
      window.clearTimeout(timer.current);
      if (!on) {
        if (!back.current) return;
        setPlaying(false);
        go(back.current);
        back.current = null;
        return;
      }
      const saveData = (navigator as { connection?: { saveData?: boolean } }).connection?.saveData;
      if (playing || saveData || !window.matchMedia(HOVER_PLAY).matches) return;
      timer.current = window.setTimeout(() => {
        back.current = moment;
        go(nextMoment(moment));
        setPlaying(true);
      }, 350);
    },
    play(on: boolean) {
      stay();
      setPlaying(on);
    },
  };
}

// The same condition as for the hint in room.css.
const HOVER_PLAY = "(hover: hover) and (prefers-reduced-motion: no-preference)";

function List({ voteCutoff, moment }: { voteCutoff?: string; moment: Moment }) {
  const [filters, setFilters] = useState<Filters>(NO_FILTERS);
  const [order, setOrder] = useState<OrderKey>("score");
  const [search, setSearch] = useState("");
  const [engine, setEngine] = useState("");
  const [withoutVotes, setWithoutVotes] = useState(false);
  const [hardwareRate, setHardwareRate] = useState(0);
  const { data, failed, loading, cutoff, reload } = useBoard(filters, voteCutoff);
  const wrongChipRuns = useWrongChipRuns(data);

  const engines = useMemo(
    () => [...new Set((data?.rows ?? []).filter((r) => !r.is_reality).map((r) => r.recipe?.engine?.trim() ?? "").filter(Boolean))].sort(),
    [data],
  );
  const activeEngine = resolveEngineFilter(engine, engines);
  const rows = useMemo(() => {
    const kept = (data?.rows ?? []).filter(
      (r) => matches(r, search) && (!activeEngine || r.is_reality || r.recipe?.engine?.trim().toLowerCase() === activeEngine.toLowerCase()),
    );
    return orderRows(kept, order, withoutVotes);
  }, [data, search, activeEngine, order, withoutVotes]);

  const official = order === "score" && !withoutVotes;
  // Only the plain list hides variants. Whoever searches or filters sees everything that was found.
  const plainList = official && !search.trim() && !activeEngine && !Object.values(filters).some(Boolean);
  const standing = data && standingText(data);
  const set = (change: Partial<Filters>) => setFilters((f) => ({ ...f, ...change }));
  const counted = data?.vote_cutoff_at ? new Date(data.vote_cutoff_at) : null;

  return (
    <WrongChipRuns value={wrongChipRuns}>
      <div className="page">
        <section id="ranking" aria-labelledby="ranking-title">
          <div className="section-head">
            <h2 id="ranking-title">Every model, by score</h2>
            <p className="season">{[idText(data?.season), idText(data?.judge_panel)].filter(Boolean).join(" · ")}</p>
          </div>
          <div className="standing">
            {standing && (
              <p>
                <strong>{standing.title}</strong> {standing.body}
              </p>
            )}
            <p>
              The score runs from 0 to 10,000. Most of it is how real the picture looks to {data?.judge_panel ? "a panel of AI judges" : "an AI judge"}; the
              rest is passing the checks, speed, cost and smooth playback.{" "}
              {data && !data.rows.some((r) => (r.tier_votes ?? 0) > 0 || (r.fooling_total ?? 0) > 0) && "No human votes are counted yet. "}
              <Link href="/about">How it works</Link>
            </p>
            {data && (standing || data.judge_models?.length) && (
              <details>
                <summary>Judging and votes</summary>
                {data.judge_models?.length ? <p>{severalJudges(data) ? "Judges" : "Judge"}: {judgeNames(data.judge_models)}.{!data.judge_panel && severalJudges(data) && " Each scene was scored by one of them."}</p> : null}
                {data.provisional_reason && <p>The server&apos;s note: {data.provisional_reason}</p>}
                {(data.real_control_votes ?? 0) > 0 && typeof data.real_control_rate === "number" && (
                  <p>Real footage was called real in {data.real_control_rate.toFixed(0)}% of {data.real_control_votes} verified votes.</p>
                )}
                {counted && (
                  <p>
                    Votes are counted up to {counted.toLocaleString("en-GB", { dateStyle: "long", timeStyle: "short", timeZone: "UTC" })} UTC.{" "}
                    {!voteCutoff && <button type="button" className="linklike" onClick={reload}>Count again</button>}
                  </p>
                )}
              </details>
            )}
          </div>

          <div className="filters-bar">
            <label className="field">
              <span>Order by</span>
              <select value={order} onChange={(e) => setOrder(e.target.value as OrderKey)}>
                {ORDERS.map((o) => <option key={o.key} value={o.key}>{o.label}</option>)}
              </select>
            </label>
            <label className="field">
              <span>Scene</span>
              <select value={filters.task} onChange={(e) => set({ task: e.target.value })}>
                <option value="">All five</option>
                {SCENES.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}
              </select>
            </label>
            <label className="field grow">
              <span>Find</span>
              <input type="search" value={search} placeholder="Model or company" onChange={(e) => setSearch(e.target.value)} />
            </label>
            <details className="filters-more">
              <summary>More filters</summary>
              <div>
                <Check on={filters.unfinished} set={(v) => set({ unfinished: v })} label="Include models that did not finish or pass every scene" />
                <Check on={filters.allSetups} set={(v) => set({ allSetups: v })} label="Show every setup of a model, not only its best" />
                <Check on={filters.realtime} set={(v) => set({ realtime: v })} label="Only scenes that play in real time" />
                <Check on={filters.batch} set={(v) => set({ batch: v })} label="Only setups that built all five scenes at once" />
                <Check on={withoutVotes} set={setWithoutVotes} label="Leave human votes out of the score" />
                {engines.length > 0 && (
                  <label className="field">
                    <span>Local server software</span>
                    <select value={activeEngine} onChange={(e) => setEngine(e.target.value)}>
                      <option value="">Any</option>
                      {engines.map((x) => <option key={x}>{x}</option>)}
                    </select>
                  </label>
                )}
                <label className="field">
                  <span>Add hardware to the cost of local runs</span>
                  <select value={hardwareRate} onChange={(e) => setHardwareRate(Number(e.target.value))}>
                    <option value={0}>No, electricity only ($0.15 per kWh)</option>
                    <option value={0.5}>$0.50 an hour</option>
                    <option value={1.5}>$1.50 an hour</option>
                    <option value={3}>$3.00 an hour</option>
                  </select>
                </label>
                <p>The hardware cost is an estimate shown in the details. It never changes a score.</p>
              </div>
            </details>
          </div>

          <div aria-live="polite" className="sr">{loading ? "Loading" : `${rows.length} models listed`}</div>
          {failed ? (
            <div className="empty">
              <p>The list could not be loaded.</p>
              <button type="button" className="button" onClick={reload}>Try again</button>
            </div>
          ) : !data ? (
            <div className="board" aria-hidden="true">
              {Array.from({ length: 9 }, (_, i) => <div key={i} className="row ghost" />)}
            </div>
          ) : rows.length === 0 ? (
            <div className="empty">
              <p>No model matches.</p>
              <button
                type="button"
                className="button"
                onClick={() => {
                  setFilters(NO_FILTERS);
                  setSearch("");
                  setEngine("");
                }}
              >
                Clear the filters
              </button>
            </div>
          ) : (
            <div className={loading ? "busy" : undefined}>
              <Ranking rows={rows} official={official} fold={plainList} withoutVotes={withoutVotes} hardwareRate={hardwareRate} cutoff={cutoff} />
            </div>
          )}
          {data && !filters.unfinished && !filters.task && (
            <p className="below-list">
              Only models that passed the checks in all five scenes are listed.{" "}
              <button type="button" className="linklike" onClick={() => set({ unfinished: true })}>Show the others too</button>
            </p>
          )}
          {data && <BestAt data={data} hardwareRate={hardwareRate} cutoff={cutoff} />}
        </section>

        {data && rows.length > 1 && <Tradeoff rows={rows} scene={filters.task ? findScene(filters.task) ?? moment.scene : moment.scene} cutoff={cutoff} withoutVotes={withoutVotes} />}
      </div>
    </WrongChipRuns>
  );
}

function Check({ on, set, label }: { on: boolean; set: (v: boolean) => void; label: string }) {
  return (
    <label className="check">
      <input type="checkbox" checked={on} onChange={(e) => set(e.target.checked)} />
      <span>{label}</span>
    </label>
  );
}
