import "../styles/earlier.css";
import { useCallback, useEffect, useRef, useState } from "react";
import type { ArenaPairResponse, ArenaVoteResponse, RealTake, RunBundle, TaskItem } from "../types";
import { sceneName } from "../scenes.ts";
import { formatMinutes, friendlyModelName } from "../types";
import { getVoterID } from "../voter";

interface Props {
  initialTask: string;
  onOpenRun: (id: string) => void;
  onOpenLeaderboard: () => void;
  onOpenReality: () => void;
}

export function Arena({ initialTask, onOpenRun, onOpenLeaderboard, onOpenReality }: Props) {
  const voterID = useRef(getVoterID()).current;
  const [tasks, setTasks] = useState<TaskItem[]>([]);
  const [task, setTask] = useState(initialTask);
  const [pair, setPair] = useState<ArenaPairResponse | null>(null);
  const [reveal, setReveal] = useState<ArenaVoteResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [submitting, setSubmitting] = useState(false);
  const [unlocked, setUnlocked] = useState(false);
  const [fooledA, setFooledA] = useState(false);
  const [fooledB, setFooledB] = useState(false);
  const vidA = useRef<HTMLVideoElement>(null);
  const vidB = useRef<HTMLVideoElement>(null);

  useEffect(() => {
    fetch("/api/v1/tasks?suite=2.0")
      .then((r) => r.json())
      .then((d) => setTasks(d.tasks || []))
      .catch(() => {});
  }, []);

  const loadPair = useCallback(
    (selectedTask: string, allowRepeats = false) => {
      setLoading(true);
      setReveal(null);
      setUnlocked(false);
      setFooledA(false);
      setFooledB(false);
      const params = new URLSearchParams();
      params.set("suite", "2.0");
      if (selectedTask) params.set("task", selectedTask);
      params.set("voter", voterID);
      if (allowRepeats) params.set("allow_repeats", "1");
      fetch(`/api/v1/arena/pair?${params.toString()}`)
        .then((r) => r.json())
        .then((d: ArenaPairResponse) => setPair(d))
        .catch(() => setPair({ available: false, reason: "Could not load videos." }))
        .finally(() => setLoading(false));
    },
    [voterID]
  );

  useEffect(() => {
    loadPair(task, false);
  }, [task, loadPair]);

  const syncReplay = useCallback(() => {
    [vidA.current, vidB.current].forEach((v) => {
      if (v) {
        v.currentTime = 0;
        v.play().catch(() => {});
      }
    });
  }, []);

  const vote = useCallback(
    async (outcome: "A" | "B" | "tie") => {
      if (!pair?.pair_id || submitting || reveal || !unlocked) return;
      setSubmitting(true);
      try {
        const resp = await fetch("/api/v1/arena/vote", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            pair_id: pair.pair_id,
            outcome,
            fooled_a: fooledA,
            fooled_b: fooledB,
            voter: voterID,
          }),
        });
        if (!resp.ok) return;
        const data: ArenaVoteResponse = await resp.json();
        setReveal(data);
      } finally {
        setSubmitting(false);
      }
    },
    [pair, submitting, reveal, unlocked, fooledA, fooledB, voterID]
  );

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.target instanceof HTMLInputElement || e.target instanceof HTMLSelectElement) return;
      const k = e.key.toLowerCase();
      if (!reveal && unlocked) {
        if (k === "a" || k === "arrowleft") vote("A");
        else if (k === "b" || k === "arrowright") vote("B");
        else if (k === "t") vote("tie");
      } else if (reveal && (k === "n" || k === "enter")) {
        loadPair(task, false);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [reveal, unlocked, vote, loadPair, task]);

  return (
    <div>
      <div className="header-row">
        <div>
          <h1>Which video looks more realistic?</h1>
          <p className="subtitle">
            Both were created from scratch by AI. Pick whichever looks better — even if neither looks real yet.
          </p>
        </div>
        <div className="filters" style={{ marginBottom: 0 }}>
          {pair && typeof pair.total_pairs === "number" && pair.total_pairs > 0 && (
            <span className="stat-pill">
              {(pair.judged_by_voter ?? 0) + (reveal ? 1 : 0)} / {pair.total_pairs}
            </span>
          )}
          <select className="select" value={task} onChange={(e) => setTask(e.target.value)}>
            <option value="">All Scenes</option>
            {tasks
              .filter((t) => t.kind === "scene")
              .map((t) => (
                <option key={t.id} value={t.id}>
                  {sceneName(t.id)}
                </option>
              ))}
          </select>
        </div>
      </div>

      {loading ? (
        <div className="card">
          <div className="empty-state">Loading two videos…</div>
        </div>
      ) : !pair || !pair.available ? (
        <div className="card">
          <div className="empty-state">
            {pair?.all_done ? (
              <>
                <span className="badge good" style={{ marginBottom: 12 }}>
                  ✓ All {pair.total_pairs ?? 0} pairs compared
                </span>
                <h2 style={{ margin: "0 0 8px", color: "var(--text)" }}>You&apos;ve seen them all!</h2>
                <p style={{ maxWidth: 460, margin: "0 auto" }}>
                  Thanks for judging! Side-by-side picks feed the separate Arena rating. They never change the Suite 2.0 score (0–10,000).
                </p>
                <div style={{ marginTop: 20, display: "flex", gap: 10, justifyContent: "center", flexWrap: "wrap" }}>
                  <button className="btn primary" onClick={onOpenLeaderboard}>
                    See Rankings →
                  </button>
                  <button className="btn" onClick={onOpenReality}>
                    Rate Single Videos →
                  </button>
                  <button className="btn" onClick={() => loadPair(task, true)}>
                    Compare Again
                  </button>
                </div>
              </>
            ) : (
              <div>{pair?.reason || "No videos available to compare yet."}</div>
            )}
          </div>
        </div>
      ) : (
        <>
          <div className="arena-grid">
            <div className={`video-panel ${reveal?.outcome === "A" ? "winner" : ""}`}>
              <div className="video-head">
                <strong>Left Video {reveal?.outcome === "A" ? "· Winner" : ""}</strong>
                <span className="muted">
                  {reveal
                    ? reveal.is_real_a
                      ? "Real Camera"
                      : friendlyModelName(reveal.reveal_a?.meta.model || "", reveal.reveal_a?.meta.effort, reveal.reveal_a?.meta.recipe?.model)
                    : sceneName(pair.task)}
                </span>
              </div>
              <video
                ref={vidA}
                className="video-el"
                src={pair.side_a?.video_url}
                autoPlay
                loop
                muted
                playsInline
                onTimeUpdate={(e) => {
                  const v = e.currentTarget;
                  if (!unlocked && v.duration && (v.currentTime / v.duration >= 0.4 || v.currentTime >= 3.0)) {
                    setUnlocked(true);
                  }
                }}
              />
              {reveal && (
                <SideReveal
                  isReal={reveal.is_real_a}
                  run={reveal.reveal_a}
                  realTake={reveal.real_take_a}
                  markedReal={Boolean(reveal.fooled_a)}
                  onOpenRun={onOpenRun}
                />
              )}
            </div>

            <div className={`video-panel ${reveal?.outcome === "B" ? "winner" : ""}`}>
              <div className="video-head">
                <strong>Right Video {reveal?.outcome === "B" ? "· Winner" : ""}</strong>
                <span className="muted">
                  {reveal
                    ? reveal.is_real_b
                      ? "Real Camera"
                      : friendlyModelName(reveal.reveal_b?.meta.model || "", reveal.reveal_b?.meta.effort, reveal.reveal_b?.meta.recipe?.model)
                    : sceneName(pair.task)}
                </span>
              </div>
              <video
                ref={vidB}
                className="video-el"
                src={pair.side_b?.video_url}
                autoPlay
                loop
                muted
                playsInline
              />
              {reveal && (
                <SideReveal
                  isReal={reveal.is_real_b}
                  run={reveal.reveal_b}
                  realTake={reveal.real_take_b}
                  markedReal={Boolean(reveal.fooled_b)}
                  onOpenRun={onOpenRun}
                />
              )}
            </div>
          </div>

          {!reveal ? (
            <div className="arena-vote-box">
              <div className="vote-bar vote-bar-3">
                <button className="vote-btn" disabled={!unlocked || submitting} onClick={() => vote("A")}>
                  <span>← Left is Better</span>
                </button>
                <button className="vote-btn" disabled={!unlocked || submitting} onClick={() => vote("tie")}>
                  <span>About the Same</span>
                </button>
                <button className="vote-btn" disabled={!unlocked || submitting} onClick={() => vote("B")}>
                  <span>Right is Better →</span>
                </button>
              </div>

              <div className="reality-check-simple">
                <span className="muted">Did either actually look like a real camera video? (optional)</span>
                <div className="reality-check-toggles">
                  <label className={`check-pill ${fooledA ? "checked" : ""}`}>
                    <input type="checkbox" checked={fooledA} onChange={(e) => setFooledA(e.target.checked)} />
                    <span>Left looked real</span>
                  </label>
                  <label className={`check-pill ${fooledB ? "checked" : ""}`}>
                    <input type="checkbox" checked={fooledB} onChange={(e) => setFooledB(e.target.checked)} />
                    <span>Right looked real</span>
                  </label>
                  <button type="button" className="btn" onClick={syncReplay} style={{ marginLeft: "auto" }}>
                    ↻ Replay
                  </button>
                </div>
              </div>
            </div>
          ) : (
            <div className="controls-bar" style={{ justifyContent: "space-between", marginTop: 14 }}>
              <span className="muted">
                {reveal.fooled_a || reveal.fooled_b
                  ? "Vote saved (marked as looking real)."
                  : "Vote saved — better pick recorded, neither marked as real."}
              </span>
              <button className="btn primary" onClick={() => loadPair(task, false)}>
                Next Pair →
              </button>
            </div>
          )}
        </>
      )}
    </div>
  );
}

function SideReveal({
  isReal,
  run,
  realTake,
  markedReal,
  onOpenRun,
}: {
  isReal: boolean;
  run?: RunBundle | null;
  realTake?: RealTake | null;
  markedReal: boolean;
  onOpenRun: (id: string) => void;
}) {
  if (isReal) {
    return (
      <div style={{ padding: "12px 16px", borderTop: "1px solid var(--border)" }}>
        <span className="badge accent">Real Camera Video</span>
        {realTake?.camera_info && <div className="muted" style={{ marginTop: 4 }}>{realTake.camera_info}</div>}
      </div>
    );
  }
  if (!run) return null;
  return (
    <div style={{ padding: "12px 16px", borderTop: "1px solid var(--border)", display: "flex", justifyContent: "space-between", alignItems: "center", gap: 10 }}>
      <div>
        <div style={{ fontWeight: 600, display: "flex", alignItems: "center", gap: 8 }}>
          <span>{friendlyModelName(run.meta.model, run.meta.effort, run.meta.recipe?.model)}</span>
          {markedReal && <span className="badge accent">Looked Real</span>}
        </div>
        <div className="muted">
          {run.meta.recipe?.badge ? `${run.meta.recipe.badge} · ` : ""}
          Built in {formatMinutes(run.meta.wall_s)}
          {run.eval?.avg_fps ? ` · ${Math.round(run.eval.avg_fps)} fps` : ""}
        </div>
      </div>
      <button className="btn" onClick={() => onOpenRun(run.meta.id)}>
        Details →
      </button>
    </div>
  );
}
