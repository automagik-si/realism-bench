import { useCallback, useEffect, useRef, useState } from "react";
import { useBallot, type Ahead, type Ballot } from "../ballot.ts";
import { Maker, SceneOf, VoteProblem, VotingNotice, VotingRoom } from "../components/VotingRoom";
import { Link } from "../nav";
import { SCENES } from "../scenes.ts";
import type { ArenaPairResponse, ArenaVoteResponse } from "../types";
import { progressText } from "../values.ts";
import { getVoterID } from "../voter";

type Outcome = "A" | "B" | "tie";
const KEYS: Record<string, Outcome> = { a: "A", arrowleft: "A", b: "B", arrowright: "B", t: "tie" };
const PICKED: Record<Outcome, string> = { A: "You chose film A.", B: "You chose film B.", tie: "You found them about the same." };

const AHEAD: Ahead<ArenaPairResponse> = {
  id: (pair) => pair.pair_id,
  films: (pair) => (pair.light && pair.side_a && pair.side_b ? [pair.side_a.video_url, pair.side_b.video_url] : []),
};

export function Compare() {
  const [voter] = useState(getVoterID);
  const [task, setTask] = useState("");
  const query = new URLSearchParams({ suite: "2.0", ...(task && { task }), voter });
  const ballot = useBallot<ArenaPairResponse, ArenaVoteResponse>(`/api/v1/arena/pair?${query}`, "/api/v1/arena/vote", AHEAD);
  return <CompareView ballot={ballot} voter={voter} task={task} setTask={setTask} />;
}

interface Props {
  ballot: Ballot<ArenaPairResponse, ArenaVoteResponse>;
  voter: string;
  task: string;
  setTask: (task: string) => void;
}

export function CompareView({ ballot, voter, task, setTask }: Props) {
  const [looksReal, setLooksReal] = useState({ A: false, B: false });
  const { phase, item: pair, answer, vote, next } = ballot;
  const after = useRef<HTMLButtonElement>(null);

  const id = pair?.pair_id ?? "";
  useEffect(() => setLooksReal({ A: false, B: false }), [id]);
  useEffect(() => {
    if (phase === "done") after.current?.focus({ preventScroll: true });
  }, [phase]);

  const choose = useCallback(
    (outcome: Outcome) => vote({ pair_id: id, outcome, fooled_a: looksReal.A, fooled_b: looksReal.B, voter }),
    [vote, id, looksReal, voter],
  );
  const onKey = useCallback(
    (key: string, open: boolean) => {
      if (phase === "open" && open && KEYS[key]) choose(KEYS[key]);
      else if (phase === "done" && (key === "n" || key === "enter")) next();
    },
    [phase, choose, next],
  );

  const scenes = (
    <label className="field">
      <span>Scene</span>
      <select value={task} onChange={(e) => setTask(e.target.value)}>
        <option value="">All five</option>
        {SCENES.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}
      </select>
    </label>
  );

  if (phase === "offline") {
    return (
      <VotingNotice title="The films could not be loaded">
        <p>Check your connection and try again.</p>
        <div className="buttons"><button type="button" className="button" onClick={() => next()}>Try again</button></div>
      </VotingNotice>
    );
  }
  if (phase === "none") {
    return (
      <VotingNotice title={pair?.all_done ? "You have compared every pair" : "Nothing to compare yet"}>
        <p>
          {pair?.all_done
            ? "Thank you. Your choices feed a separate rating of pairs. They never change a model's score."
            : "Two models must have finished the same scene first."}
        </p>
        {scenes}
        <div className="buttons">
          <Link className="button" href="/">See the results</Link>
          <Link className="button quiet" href="/rate">Rate single films</Link>
          {pair?.all_done && <button type="button" className="button quiet" onClick={() => next(true)}>Compare again</button>}
        </div>
      </VotingNotice>
    );
  }

  const done = phase === "done" && answer;
  const outcome = answer?.outcome as Outcome | undefined;
  const picked = (outcome && PICKED[outcome]) ?? "";
  const progress = progressText(pair?.judged_by_voter, pair?.total_pairs, Boolean(done), "pairs compared");
  const sides = [
    { side: "A" as const, src: pair?.side_a?.video_url, isReal: answer?.is_real_a, run: answer?.reveal_a, take: answer?.real_take_a, marked: answer?.fooled_a },
    { side: "B" as const, src: pair?.side_b?.video_url, isReal: answer?.is_real_b, run: answer?.reveal_b, take: answer?.real_take_b, marked: answer?.fooled_b },
  ];

  return (
    <VotingRoom
      title="Which film looks more realistic?"
      note={<><SceneOf task={pair?.task} /> Choose the better one, even if neither looks real yet. Your choice never changes a model&apos;s score.</>}
      tools={
        <>
          <p className={progress ? "vote-count" : "vote-count waiting"}>{progress || "0 of 100 pairs compared"}</p>
          {scenes}
        </>
      }
      round={id}
      light={Boolean(pair?.light)}
      onLoaded={ballot.prepare}
      onSkip={() => next()}
      onKey={onKey}
      status={done ? `Your answer is saved. ${picked}` : phase === "saving" ? "Saving your answer" : ""}
      films={sides.map(({ side, src, isReal, run, take, marked }) => ({
        src: src ?? "",
        label: `Film ${side}`,
        under: (
          <>
            <span className="vote-side">Film {side}{done && outcome === side && <b>Your choice</b>}{done && marked && <b>Looked real to you</b>}</span>
            {done ? (
              <Maker isReal={isReal} run={run} take={take} />
            ) : (
              <label className="check">
                <input type="checkbox" disabled={phase !== "open"} checked={looksReal[side]} onChange={(e) => setLooksReal((v) => ({ ...v, [side]: e.target.checked }))} />
                <span>It looks like real camera footage</span>
              </label>
            )}
          </>
        ),
      }))}
    >
      {(open) =>
        done ? (
          <div className="vote-result">
            <p><strong>{picked}</strong> Your answer is saved.</p>
            <button ref={after} type="button" className="button" onClick={() => next()}>Next pair</button>
          </div>
        ) : phase === "problem" ? (
          <VoteProblem ballot={ballot} next={<button type="button" className="button quiet" onClick={() => next()}>Show other films</button>} />
        ) : (
          <fieldset className="answers three" disabled={!open || phase === "saving"}>
            <legend>{phase === "saving" ? "Saving your answer" : open ? "Your answer" : phase === "loading" ? "Loading two films" : "Watch the start of both films to answer"}</legend>
            <button type="button" className="answer" onClick={() => choose("A")}><b>A is better</b><kbd>A</kbd></button>
            <button type="button" className="answer" onClick={() => choose("tie")}><b>About the same</b><kbd>T</kbd></button>
            <button type="button" className="answer" onClick={() => choose("B")}><b>B is better</b><kbd>B</kbd></button>
          </fieldset>
        )
      }
    </VotingRoom>
  );
}
