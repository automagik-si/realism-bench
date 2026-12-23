import { useMemo } from "react";
import { Link, runLink } from "../nav";
import { isFastest, picks, type Pick } from "../picks.ts";
import { attemptLinkText, effortText, judgeWord, missingPicture, modelName } from "../plain.ts";
import { useWrongChipRuns } from "../power.ts";
import { frameAt, sceneOf } from "../scenes.ts";
import type { LeaderboardResponse } from "../types";
import { costText, rowCost, rowJudge, rowTime, timeText } from "../values.ts";
import { Frame } from "./Frame";
import type { Moment } from "./MomentPicker";
import { TooLow } from "./Parts";

interface Props {
  data: LeaderboardResponse | null;
  shown: Moment;
  cutoff: string;
  failed: boolean;
  onRetry: () => void;
}

/** Which model should I choose? The first of the ranked models for each of three needs. */
export function Choose({ data, shown, cutoff, failed, onRetry }: Props) {
  const wrong = useWrongChipRuns(data);
  const found = useMemo(() => (data ? picks(data.rows, wrong) : null), [data, wrong]);
  if (found && !found.length) return null;
  if (!found && failed) {
    return (
      <section id="choose" className="page choose" aria-labelledby="choose-title">
        <h2 id="choose-title">Which model should I choose?</h2>
        <div className="empty">
          <p>The answers could not be loaded.</p>
          <button type="button" className="button" onClick={onRetry}>Try again</button>
        </div>
      </section>
    );
  }
  return (
    <section id="choose" className="page choose" aria-labelledby="choose-title" aria-busy={!found}>
      <h2 id="choose-title">Which model should I choose?</h2>
      <p className="lead">
        Each of these comes first among the ranked models for one need. {(!data || data.provisional) && <span className={data ? undefined : "waiting"}>They are as provisional as the scores. </span>}This
        site tests only code that draws film scenes, and no other kind of work.
      </p>
      <ul className="picks">
        {found
          ? found.map((p) => <Answer key={p.key} pick={p} all={data!.rows} shown={shown} cutoff={cutoff} wrong={wrong} />)
          : [0, 1, 2].map((i) => <li key={i} className="pick ghost" aria-hidden="true"><h3>&nbsp;</h3><span className="frame" /></li>)}
      </ul>
    </section>
  );
}

function Answer({ pick, all, shown, cutoff, wrong }: { pick: Pick; all: LeaderboardResponse["rows"]; shown: Moment; cutoff: string; wrong: ReadonlySet<string> }) {
  const { row } = pick;
  const scene = sceneOf(row, shown.scene.id);
  const judged = rowJudge(row)!;
  const cost = rowCost(row, wrong);
  const time = rowTime(row);
  const hardware = row.hardware_gpu || row.recipe?.hardware_gpus;
  const picture = (
    <Frame
      src={frameAt(scene?.screenshot_url, shown.stop)}
      alt={`${shown.scene.name} by ${modelName(row)}`}
      sizes="(max-width: 767px) 94vw, 32vw"
      missing={missingPicture(scene)}
    />
  );
  return (
    <li className="pick">
      <h3>{pick.title}</h3>
      {scene?.run_id ? <Link {...runLink(scene.run_id, cutoff)}>{picture}</Link> : picture}
      <p className="pick-name">
        <strong>{modelName(row)}</strong>
        {row.effort && <span>{effortText(row.effort)}</span>}
      </p>
      <div className="pick-mark">
        <span className="meter" aria-hidden="true"><i style={{ width: `${Math.min(100, Math.max(0, judged.mean))}%` }} /></span>
        <p><b>{Math.round(judged.mean)}</b> of 100, {judgeWord(row)}</p>
      </div>
      <dl className="pick-facts">
        <div><dt>Cost of a scene</dt><dd>{costText(cost)}{cost?.note && (cost.low ? <TooLow>{cost.note}</TooLow> : <small>{cost.note}</small>)}</dd></div>
        <div><dt>Time to build it</dt><dd>{timeText(time?.s)}{isFastest(row, all) && <small>the fastest with a rank</small>}</dd></div>
        {row.is_local && hardware && <div><dt>It ran on</dt><dd>{hardware}</dd></div>}
      </dl>
      <p className="pick-why">{pick.why}</p>
      {scene?.run_id && <Link className="button quiet" {...runLink(scene.run_id, cutoff)}>{attemptLinkText(scene)}</Link>}
    </li>
  );
}
