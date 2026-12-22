import "../styles/earlier.css";
import { useCallback, useEffect, useRef, useState } from "react";
import type { RealityNextResponse, RealityVoteResponse } from "../types";
import {
  friendlyModelName,
  REALISM_TIERS,
  realismTierLabel,
} from "../types";
import { sceneName } from "../scenes.ts";
import { getVoterID } from "../voter";

interface Props {
  onOpenRun: (id: string) => void;
  onOpenArena: () => void;
  onOpenLeaderboard: () => void;
  onOpenMethodology: () => void;
}

export function RealityTest({ onOpenRun, onOpenArena, onOpenLeaderboard, onOpenMethodology }: Props) {
  const voterID = useRef(getVoterID()).current;
  const [clip, setClip] = useState<RealityNextResponse | null>(null);
  const [reveal, setReveal] = useState<RealityVoteResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [submitting, setSubmitting] = useState(false);
  const [progress, setProgress] = useState(0);
  const [unlocked, setUnlocked] = useState(false);
  const [paused, setPaused] = useState(false);
  const startWallRef = useRef<number>(Date.now());
  const videoRef = useRef<HTMLVideoElement>(null);

  const loadNext = useCallback(
    (allowRepeats = false) => {
      setLoading(true);
      setReveal(null);
      setProgress(0);
      setUnlocked(false);
      setPaused(false);
      startWallRef.current = Date.now();
      const params = new URLSearchParams();
      params.set("suite", "2.0");
      params.set("voter", voterID);
      if (allowRepeats) params.set("allow_repeats", "1");
      fetch(`/api/v1/reality/next?${params.toString()}`)
        .then((r) => r.json())
        .then((d: RealityNextResponse) => setClip(d))
        .catch(() => setClip({ available: false, reason: "Could not load video." }))
        .finally(() => setLoading(false));
    },
    [voterID]
  );

  useEffect(() => {
    loadNext(false);
  }, [loadNext]);

  const submitTier = useCallback(
    async (tier: number) => {
      if (!clip?.challenge_id || submitting || reveal || !unlocked) return;
      setSubmitting(true);
      try {
        const watchMs = Math.max(0, Date.now() - startWallRef.current);
        const resp = await fetch("/api/v1/reality/vote", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            challenge_id: clip.challenge_id,
            realism_tier: tier,
            guess: tier === 5 ? "real" : "ai",
            watch_ms: watchMs,
            voter: voterID,
          }),
        });
        if (!resp.ok) return;
        const data: RealityVoteResponse = await resp.json();
        setReveal(data);
      } finally {
        setSubmitting(false);
      }
    },
    [clip, submitting, reveal, unlocked, voterID]
  );

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.target instanceof HTMLInputElement || e.target instanceof HTMLTextAreaElement) return;
      const k = e.key.toLowerCase();
      if (k === " ") {
        e.preventDefault();
        const v = videoRef.current;
        if (v) {
          if (v.paused) {
            v.play().catch(() => {});
            setPaused(false);
          } else {
            v.pause();
            setPaused(true);
          }
        }
      } else if (!reveal && unlocked && ["1", "2", "3", "4", "5"].includes(k)) {
        submitTier(Number(k));
      } else if (reveal && (k === "n" || k === "enter")) {
        loadNext(false);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [reveal, unlocked, submitTier, loadNext]);

  function handleTimeUpdate() {
    const v = videoRef.current;
    if (!v || !v.duration || !Number.isFinite(v.duration)) return;
    const pct = Math.min(100, (v.currentTime / v.duration) * 100);
    setProgress(pct);
    if (!unlocked && (pct >= 40 || v.currentTime >= 3.0)) {
      setUnlocked(true);
    }
  }

  function handleVideoEnded() {
    setUnlocked(true);
    setProgress(100);
    const v = videoRef.current;
    if (v) {
      v.currentTime = 0;
      v.play().catch(() => {});
    }
  }

  if (loading) {
    return (
      <div className="cinema-wrap">
        <div className="empty-state">Loading video…</div>
      </div>
    );
  }

  if (!clip || !clip.available) {
    return (
      <div className="cinema-wrap">
        <div className="card" style={{ width: "100%", maxWidth: 680 }}>
          <div className="empty-state">
            {clip?.all_done ? (
              <>
                <span className="badge good" style={{ marginBottom: 12 }}>
                  ✓ All {clip.total_clips ?? 0} videos rated
                </span>
                <h2 style={{ margin: "0 0 8px", color: "var(--text)" }}>You&apos;ve rated every video!</h2>
                <p style={{ maxWidth: 460, margin: "0 auto" }}>
                  Thanks for rating! Ratings are not verified yet, so they do not change scores.
                </p>
                <div style={{ marginTop: 20, display: "flex", gap: 10, justifyContent: "center", flexWrap: "wrap" }}>
                  <button className="btn primary" onClick={onOpenLeaderboard}>
                    See Rankings →
                  </button>
                  <button className="btn" onClick={onOpenArena}>
                    Compare Two Videos →
                  </button>
                  <button className="btn" onClick={() => loadNext(true)}>
                    Rate Again
                  </button>
                </div>
              </>
            ) : (
              <>
                <h2 style={{ margin: "0 0 8px", color: "var(--text)" }}>No videos yet</h2>
                <p style={{ maxWidth: 460, margin: "0 auto" }}>
                  {clip?.reason || "Videos will appear here as soon as AI models are tested."}
                </p>
                <div style={{ marginTop: 18 }}>
                  <button className="btn" onClick={onOpenMethodology}>
                    How It Works →
                  </button>
                </div>
              </>
            )}
          </div>
        </div>
      </div>
    );
  }

  const ratedTier = reveal?.realism_tier ?? (reveal?.guess === "real" ? 5 : 0);

  return (
    <div className="cinema-wrap">
      <div className="cinema-stage">
        <video
          ref={videoRef}
          key={clip.video_url}
          className="cinema-video"
          src={clip.video_url}
          autoPlay
          muted
          playsInline
          onTimeUpdate={handleTimeUpdate}
          onEnded={handleVideoEnded}
          onClick={() => {
            const v = videoRef.current;
            if (!v) return;
            if (v.paused) {
              v.play().catch(() => {});
              setPaused(false);
            } else {
              v.pause();
              setPaused(true);
            }
          }}
        />
        <div className="cinema-progress">
          <div className="cinema-progress-fill" style={{ width: `${unlocked ? 100 : progress}%` }} />
        </div>
        <div className="cinema-meta-bar">
          <div>
            <strong>{sceneName(clip.task)}</strong>
          </div>
          <div style={{ display: "flex", alignItems: "center", gap: 12 }}>
            {typeof clip.total_clips === "number" && clip.total_clips > 0 && (
              <span>
                {(clip.judged_by_voter ?? 0) + (reveal ? 1 : 0)} / {clip.total_clips} rated
              </span>
            )}
            <span>{paused ? "Paused" : unlocked ? "Ready" : "Watching…"}</span>
          </div>
        </div>
      </div>

      {!reveal ? (
        <>
          <div style={{ textAlign: "center" }}>
            <h1 className="reality-question">How realistic does this video look?</h1>
            <p className="subtitle" style={{ marginTop: 4 }}>
              Pick <strong>1–4</strong> if it still looks computer-made. Only pick <strong>5</strong> if it genuinely looks like real camera footage.
            </p>
            <p className="muted" style={{ margin: "6px 0 0" }}>
              Ratings are not verified yet, so they do not change scores.
            </p>
          </div>

          <div className="ladder-grid">
            {REALISM_TIERS.map((item) => (
              <button
                key={item.tier}
                type="button"
                className={`ladder-btn ${item.tier === 5 ? "tier-real" : ""}`}
                disabled={!unlocked || submitting}
                onClick={() => submitTier(item.tier)}
              >
                <span className="ladder-num mono">{item.tier}</span>
                <span className="ladder-title">{item.short}</span>
                <span className="ladder-desc">{item.desc}</span>
              </button>
            ))}
          </div>
        </>
      ) : (
        <div className={`reveal-banner ${reveal.correct ? "correct" : "fooled"}`}>
          <div>
            <div style={{ display: "flex", alignItems: "center", gap: 10, marginBottom: 4, flexWrap: "wrap" }}>
              <span className={`badge ${reveal.correct ? "good" : "accent"}`}>
                {reveal.is_real
                  ? reveal.correct
                    ? "Real Camera Video"
                    : "That was a real camera!"
                  : ratedTier === 5
                    ? "Fooled! Made by AI"
                    : `Rated ${ratedTier}/5 · ${realismTierLabel(ratedTier)}`}
              </span>
              {reveal.run && (
                <strong style={{ fontSize: 16 }}>
                  {friendlyModelName(reveal.run.meta.model, reveal.run.meta.effort, reveal.run.meta.recipe?.model)}
                </strong>
              )}
            </div>
            {reveal.run && (
              <div className="muted">
                {reveal.run.meta.recipe?.badge ? `${reveal.run.meta.recipe.badge} · ` : "Generated from scratch in code · "}
                {reveal.run.eval?.avg_fps ? `${Math.round(reveal.run.eval.avg_fps)} fps` : "video"}
              </div>
            )}
          </div>

          <div style={{ display: "flex", gap: 10, alignItems: "center" }}>
            {reveal.run && (
              <button className="btn" onClick={() => onOpenRun(reveal.run!.meta.id)}>
                Details
              </button>
            )}
            <button className="btn primary" onClick={() => loadNext(false)}>
              Next Video →
            </button>
          </div>
        </div>
      )}
    </div>
  );
}
