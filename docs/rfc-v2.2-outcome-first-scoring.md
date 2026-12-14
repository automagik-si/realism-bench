# RFC v2.2: Outcome-First Scoring for Suite 2.0

- **Status:** Accepted
- **Scope:** Realism-Bench Suite 2.0 (`suite_version == "2.0"`). Suite 1.0 (`suite_version == "1.0"`) scoring is frozen and unchanged.
- **Retroactivity:** Dynamically recalculated on all existing stored Suite 2.0 runs at read time (`GET /api/v1/leaderboard` and `GET /api/v1/runs/<id>`) without requiring re-execution.

## 1. Problem Statement

Under Suite 2.0 v2.0/v2.1 scoring (`Gate 2,000 + Perf 1,500 + Human 5,000 + Speed 900 + Orchestration 600`), real-world cold-start runs revealed four structural distortions:

1. **Cold-start blindness to visual quality:** With `0` human votes, `score_human` was identically `0` even when an independent cross-family visual rubric judge clearly separated photorealistic scenes (84/100) from crude primitive geometry (26/100).
2. **No cost or energy efficiency signal:** A model spending `$1.85/scene` scored identically on economics to one delivering higher visual quality at `$0.135/scene` or `$0.006/scene` on local hardware.
3. **Over-weighted raw frame rate and fragile real-time flag:** `score_perf` consumed `1,500` points (30% of the cold-start budget), letting visually primitive 300–700 FPS scenes outscore visually superior 100+ FPS scenes whose `realtime` boolean missed a narrow check despite smooth `p95`/`p99` frame times.
4. **Harness-shape penalty (`score_orch`):** Awarding up to `600` points for parallel subagent count penalized efficient sequential harnesses (`-300 pts` at `peak=1`) even when they delivered 2× faster, 13× cheaper, and +24 visual rubric points higher than a parallel swarm.

## 2. Design Principles

- **Outcome over process:** Score what the user actually receives — valid conformance, smooth real-time playback, visual realism, delivery time, and cost/energy efficiency. Preserve orchestration metrics (`subagents_spawned`, `max_parallel_subagents`, `modular_files_created`, `suite_concurrency`, `parallel_tool_batches`, `subagent_completion_rate`) as full telemetry, never as a score tax on simpler harnesses.
- **Cold-start accuracy with human sovereignty:** Use verified independent cross-family visual judge scores as a Bayesian prior for Visual Craft (`0–3,000`), smoothly yielding to human votes as they accumulate (`humanW = humanN / (humanN + 8)`). Keep Reality Fooling / Turing (`0–2,500`) 100% exclusive to human Reality Test votes.
- **Quality-gated efficiency:** Weight both speed and cost/energy efficiency by effective visual quality (`qualW ∈ [0.25, 1.0]`) so low-quality primitive outputs cannot farm speed or cost points.
- **Strict anti-gaming floors:** Failed runs earn `0` gate, `0` judge prior, `0` speed, and `0` efficiency. Unjudged runs earn `0` judge prior and a conservative `0.35` quality multiplier. Unknown cloud cost falls back to `$1.00/scene` instead of free `$0`.

## 3. v2.2 Formula (0–10,000 Points)

For each Suite 2.0 scene (`isV2 == true`):

| Axis | Field | Max Pts | Summary |
| --- | --- | ---: | --- |
| 1. Hard Gate | `score_gate` | 1,700 | `1,700` if `eval.passed == true`, else `0` |
| 2. Real-Time Floor | `score_perf` | 800 | `0..600` FPS scaling capped at 60 FPS + `200` smoothness bonus |
| 3a. Visual Craft | `score_craft` | 3,000 | Bayesian blend of human craft votes and independent judge prior |
| 3b. Reality Fooling | `score_turing` | 2,500 | 100% human Reality Test fooling rate (50% fooled ceiling) |
| 4a. Delivery Speed | `score_speed` | 1,000 | Log curve `180s..3600s`, weighted by visual quality `qualW` |
| 4b. Cost / Energy Efficiency | `score_efficiency` | 1,000 | Log curve `$0.05..$5.00/scene`, weighted by visual quality `qualW` |
| Telemetry only | `score_orch` | 0 | Orchestration telemetry retained; zero score weight |
| **Total** | **`score`** | **10,000** | `gate + perf + craft + turing + speed + efficiency` |

Suite-level scores average each component across the canonical 5 scenes (`denom = len(activeScenes)`), preserving incomplete-suite scaling and maintaining exact additive consistency:

```text
score_human = score_craft + score_turing
score       = score_gate + score_perf + score_human + score_speed + score_efficiency
```

### 3.1 Hard Gate (`0–1,700`, `score_gate`)

```text
score_gate = 1700 if eval.passed == true else 0
```

### 3.2 Real-Time Floor (`0–800`, `score_perf`)

When `eval != nil && !eval.software_gl`:

- **FPS floor (`0–600`):** `round(min(1.0, avg_fps / 60.0) * 600.0)` when `avg_fps > 0` (capped at 60 FPS; zero bonus for primitive 700 FPS scenes above 60 FPS).
- **Smoothness bonus (`+200`):** awarded if either:
  - `eval.realtime != nil && *eval.realtime`, **or**
  - `eval.avg_fps >= 30.0 && eval.p95_frame_ms > 0 && eval.p95_frame_ms <= 50.0 && eval.p99_frame_ms > 0 && eval.p99_frame_ms <= 83.3`
- Clamped to `[0, 800]`. Software GL always receives `0`.

### 3.3 Visual Realism (`0–5,500`, `score_human = score_craft + score_turing`)

#### Visual Craft (`0–3,000`, `score_craft`)

1. Compute human craft `humanCraft ∈ [0, 3000]` and `turingV1 ∈ [0, 3000]` via the existing human scoring formula (`1–5` Realism Ladder `0–2,000` + A/B Craft Preference `0–1,000`), with sample count:
   ```text
   humanN = tierVotes + arenaWins + arenaLosses + arenaTies
   ```
2. Compute the independent cross-family judge prior `judgeCraft ∈ [0, 3000]`:
   ```text
   judgeCraft = clamp(judgeScore / 100.0, 0, 1) * 3000.0   if passed && judgeScore > 0
              = 0                                           otherwise
   ```
3. Smooth Bayesian blend:
   ```text
   if judgeCraft > 0:
       humanW = humanN / (humanN + 8.0)
       craft  = round(humanW * humanCraft + (1.0 - humanW) * judgeCraft)
   else:
       craft  = humanCraft
   ```
   Clamped to `[0, 3000]`.
   - At `humanN = 0`: `100%` independent judge prior (`craft_source = "judge"`).
   - At `humanN = 8`: `50/50` blend (`craft_source = "blended"`).
   - At `humanN = 32`: `80%` human / `20%` judge prior (`craft_source = "blended"`).
   - Unjudged run with human votes: `100%` human (`craft_source = "human"`).
   - Unjudged run with `0` human votes: `craft = 0`, `craft_source = ""` (omitted).

#### Reality Fooling / Turing (`0–2,500`, `score_turing`)

100% exclusive to human Reality Test votes:

```text
score_turing = clamp(round(turingV1 * 2500.0 / 3000.0), 0, 2500)
```

### 3.4 Quality-Weighted Delivery & Cost Efficiency (`0–2,000`)

Strictly returns `(0, 0)` whenever `!passed`.

1. **Visual quality weight `qualW ∈ [0.25, 1.0]`:**
   ```text
   q01   = craft / 3000.0                  if craft > 0
         = clamp(judgeScore / 100.0, 0, 1) else if judgeScore > 0
         = 0.35                            otherwise (conservative unjudged fallback)
   qualW = clamp(q01, 0.25, 1.0)
   ```
2. **Delivery Speed (`0–1,000`, `score_speed`):**
   Smooth logarithmic curve from `<= 180s` (3 min `-> 1.0`) to `>= 3600s` (60 min `-> 0.0`):
   ```text
   speedRaw    = 0                                                                 if wallS <= 0
               = clamp(1.0 - log(max(wallS, 180.0) / 180.0) / log(3600.0 / 180.0), 0, 1)
   score_speed = clamp(round(speedRaw * qualW * 1000.0), 0, 1000)
   ```
3. **Cost / Energy Efficiency (`0–1,000`, `score_efficiency`):**
   Determine effective per-scene USD cost `costEff`:
   ```text
   costEff = costUSD                      if costUSD > 0
           = (energyWh / 1000.0) * 0.15   else if energyWh > 0  ($0.15/kWh electricity rate)
           = 0.01                         else if isLocal       (local hosting floor)
           = 1.00                         otherwise             (conservative unknown cloud cost)
   ```
   Smooth logarithmic curve from `<= $0.05/scene -> 1.0` to `>= $5.00/scene -> 0.0`:
   ```text
   costRaw          = clamp(1.0 - log(max(costEff, 0.05) / 0.05) / log(5.00 / 0.05), 0, 1)
   score_efficiency = clamp(round(costRaw * qualW * 1000.0), 0, 1000)
   ```

## 4. Per-Scene Best-Run Selection

When deduplicating multiple runs of the same `(system, scene)` for Suite 2.0, `isBetterSceneRun` ranks passing runs by their full v2.2 objective score (`gate + perf + judge_craft + speed + efficiency`) rather than technical score alone, ensuring a visually superior passing run beats a faster lower-quality run.

## 5. Reference Cold-Start Scenario

At `0` human votes on passing smooth real-time scenes:

| Model | Judge | Wall (s) | Cost/Scene | Gate | Perf | Craft | Speed | Eff | **v2.2 Total** |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `gpt-6.3-astra` | 84.3 | 513 | $0.135 | 1,700 | 800 | 2,529 | 548 | 661 | **6,238** |
| `gemini-4-neon-high` | 69.0 | 1,213 | $1.590 | 1,700 | 800 | 2,070 | 251 | 172 | **4,993** |
| `gemini-4-hydrogen-high` | 60.4 | 1,050 | $1.850 | 1,700 | 800 | 1,812 | 248 | 130 | **4,690** |
| `Qwen4-35B` (local) | 41.6 | 2,467 | $0.006 | 1,700 | 800 | 1,248 | 52 | 416 | **4,216** |
| `gpt-6-luna` | 26.5 | 744 | $0.286 | 1,700 | 800 | 795 | 139 | 165 | **3,599** |

## 6. API & Backward Compatibility

- **Suite 1.0 (`isV2 == false`):** Completely unchanged (`Gate 2,500 + Perf 1,500 + Craft 3,000 + Turing 3,000 = 10,000`).
- **Additive JSON fields (`omitempty`):**
  - `LeaderboardRow` and `SceneScore` gain `score_efficiency` (`int`) and `craft_source` (`"judge" | "blended" | "human"`).
  - `GET /api/v1/runs/<id>` `score` includes `score_efficiency` (and `efficiency`) plus optional `craft_source`.
  - `score_orch` remains in schema (always `0` / omitted for v2.2) for backward compatibility.
- **Orchestration telemetry:** Unchanged and persisted via `PATCH /api/v1/submissions/<id>/orchestration`.
