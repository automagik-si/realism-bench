import { useCallback, useEffect, useRef, useState } from "react";
import { useBallot, type Ahead, type Ballot } from "../ballot.ts";
import { Maker, SceneOf, VoteProblem, VotingNotice, VotingRoom } from "../components/VotingRoom";
import { Link } from "../nav";
import type { RealityNextResponse, RealityVoteResponse } from "../types";
import { progressText } from "../values.ts";
import { getVoterID } from "../voter";

const TIERS = [
  { tier: 1, name: "Very fake", note: "Broken or like a cartoon" },
  { tier: 2, name: "Video game", note: "Clearly made by a computer" },
  { tier: 3, name: "Nice 3D", note: "Good graphics, still 3D" },
  { tier: 4, name: "Almost real", note: "I had to look twice" },
  { tier: 5, name: "Looks real", note: "I would think it was filmed" },
];

function resultText({ is_real, correct, realism_tier }: RealityVoteResponse): string {
  if (is_real) return correct ? "You were right: this was filmed with a real camera." : "This one was filmed with a real camera.";
  if (realism_tier === 5) return "You took it for real, but an AI model coded it.";
  const chosen = TIERS.find((t) => t.tier === realism_tier);
  return `${chosen ? `You gave it ${chosen.tier} of 5, "${chosen.name.toLowerCase()}". ` : ""}An AI model coded it.`;
}

const AHEAD: Ahead<RealityNextResponse> = {
  id: (clip) => clip.challenge_id,
  films: (clip) => (clip.light && clip.video_url ? [clip.video_url] : []),
};

export function Rate() {
  const [voter] = useState(getVoterID);
  const query = new URLSearchParams({ suite: "2.0", voter });
  const ballot = useBallot<RealityNextResponse, RealityVoteResponse>(`/api/v1/reality/next?${query}`, "/api/v1/reality/vote", AHEAD);
  return <RateView ballot={ballot} voter={voter} />;
}

export function RateView({ ballot, voter }: { ballot: Ballot<RealityNextResponse, RealityVoteResponse>; voter: string }) {
  const { phase, item: clip, answer, vote, next } = ballot;
  const after = useRef<HTMLButtonElement>(null);
  const asked = useRef(0);

  const id = clip?.challenge_id;
  useEffect(() => void (asked.current = Date.now()), [id]);
  useEffect(() => {
    if (phase === "done") after.current?.focus({ preventScroll: true });
  }, [phase]);

  const choose = useCallback(
    (tier: number) =>
      vote({
        challenge_id: clip?.challenge_id,
        realism_tier: tier,
        guess: tier === 5 ? "real" : "ai",
        watch_ms: Math.max(0, Date.now() - asked.current),
        voter,
      }),
    [vote, clip, voter],
  );
  const onKey = useCallback(
    (key: string, open: boolean) => {
      if (phase === "open" && open && /^[1-5]$/.test(key)) choose(Number(key));
      else if (phase === "done" && (key === "n" || key === "enter")) next();
    },
    [phase, choose, next],
  );

  if (phase === "offline") {
    return (
      <VotingNotice title="The film could not be loaded">
        <p>Check your connection and try again.</p>
        <div className="buttons"><button type="button" className="button" onClick={() => next()}>Try again</button></div>
      </VotingNotice>
    );
  }
  if (phase === "none") {
    return (
      <VotingNotice title={clip?.all_done ? "You have rated every film" : "No films to rate yet"}>
        <p>{clip?.all_done ? "Thank you. Ratings are not verified yet, so they do not change scores." : "Films appear here when models have finished a scene."}</p>
        <div className="buttons">
          <Link className="button" href="/">See the results</Link>
          <Link className="button quiet" href="/compare">Compare two films</Link>
          {clip?.all_done && <button type="button" className="button quiet" onClick={() => next(true)}>Rate again</button>}
        </div>
      </VotingNotice>
    );
  }

  const done = phase === "done" && answer;
  const progress = progressText(clip?.judged_by_voter, clip?.total_clips, Boolean(done), "films rated");

  return (
    <VotingRoom
      title="How realistic does this film look?"
      note={<><SceneOf task={clip?.task} /> Choose 5 only if it looks like real camera footage. Ratings are not verified yet, so they do not change scores.</>}
      tools={<p className={progress ? "vote-count" : "vote-count waiting"}>{progress || "0 of 100 films rated"}</p>}
      round={clip?.challenge_id ?? ""}
      light={Boolean(clip?.light)}
      onLoaded={ballot.prepare}
      onSkip={() => next()}
      onKey={onKey}
      status={done ? `Your answer is saved. ${resultText(answer)}` : phase === "saving" ? "Saving your answer" : ""}
      films={[{ src: clip?.video_url ?? "", label: "The film" }]}
    >
      {(open) =>
        done ? (
          <div className="vote-result">
            <div>
              <p><strong>{resultText(answer)}</strong> Your answer is saved.</p>
              <Maker isReal={answer.is_real} run={answer.run} take={answer.real_take} />
            </div>
            <button ref={after} type="button" className="button" onClick={() => next()}>Next film</button>
          </div>
        ) : phase === "problem" ? (
          <VoteProblem ballot={ballot} next={<button type="button" className="button quiet" onClick={() => next()}>Show another film</button>} />
        ) : (
          <fieldset className="answers five" disabled={!open || phase === "saving"}>
            <legend>{phase === "saving" ? "Saving your answer" : open ? "Your answer" : phase === "loading" ? "Loading a film" : "Watch the start of the film to answer"}</legend>
            {TIERS.map((t) => (
              <button key={t.tier} type="button" className="answer" onClick={() => choose(t.tier)}>
                <kbd>{t.tier}</kbd>
                <b>{t.name}</b>
                <span>{t.note}</span>
              </button>
            ))}
          </fieldset>
        )
      }
    </VotingRoom>
  );
}
