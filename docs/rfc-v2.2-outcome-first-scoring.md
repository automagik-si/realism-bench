# RFC v2.2: Outcome-First Scoring for Suite 2.0 (Audited Contract)

- **Status:** Accepted & Frozen (audited non-circular contract)
- **Scope:** Realism-Bench Suite 2.0 (`suite_version == "2.0"`). Suite 1.0 (`suite_version == "1.0"`) scoring is frozen and byte-for-byte unchanged.
- **Retroactivity:** Derived on read from stored bundles, evaluation reports, judge reports, and the verified human vote ledger (`GET /api/v1/leaderboard` and `GET /api/v1/runs/<id>`) without mutating stored bundles.

## 1. Design Principles

1. **Outcome over process:** Score what the user actually receives — hard-gate conformance, real-time rendering smoothness, visual craft, human reality-test fooling, single-scene delivery latency, and measured cost/energy efficiency. Retain orchestration telemetry (`subagents_spawned`, `max_parallel_subagents`, `modular_files_created`, `suite_concurrency`, `parallel_tool_batches`, `subagent_completion_rate`) as first-class metadata with zero score weight (`score_orch = 0`).
2. **Orthogonal axes (zero circularity):** Never multiply speed or cost by visual quality. Every axis measures one independent property so improving speed or spend never alters Visual Craft, changing a judge score never alters Delivery Speed or Cost Efficiency, and adding or filtering competitors never rescales a frozen score.
3. **Anti-junk floor by budget allocation:** Allocate `6,200` points to Visual Craft so even a maximum-bonus low-craft output (`q = 0.18`, `4,916` pts max across all remaining axes) can never catch a fully delivered `q = 0.55` output with zero performance, Turing, speed, or cost bonuses (`5,010` pts).
4. **Honest missingness and provenance:** Never conflate a genuine measured zero (`J = 0`) with a missing judge report, never impute missing cloud or local bills, never substitute client Wh for a missing API bill, and flag uncalibrated cross-judge cohorts as `provisional`.
5. **No model-name or victory-margin regressions:** Acceptance checks test mathematical properties, invariance under identity/metadata permutation, missingness bounds, orthogonality, deduplication, and synthetic adversarial archetypes — never hardcoded model names or prescribed leads.

## 2. Math Primitives

All intermediate computations use full IEEE-754 floating-point precision with unrounded inputs until axis rounding:

- **Half-up rounding:** `R(x) = floor(x + 0.5)` for finite `x >= 0` (else `0`).
- **Unit clip:** `clip(x) = min(1, max(0, x))` for finite `x` (else `0`).
- **Logarithmic utility:** For `0 < a < b` and finite `x > 0`:
  ```text
  L(x, a, b) = clip(ln(b / x) / ln(b / a))
  ```
  Missing, nonpositive (`x <= 0`), or nonfinite (`NaN`/`Inf`) observations yield `0`.

## 3. Per-Scene Contract (Suite 2.0, 0–10,000 Points)

A missing canonical slot, missing evaluation (`eval == nil`), or failed evaluation (`eval.passed != true`) earns **six zeros** (`G = P = C = T = S = E = 0`, including human points). Pending (`eval == nil`) and failed (`eval.passed == false`) states remain distinct in metadata.

For each passed canonical Suite 2.0 scene (`eval.passed == true`):

| Axis | JSON Field | Max | Formula |
| --- | --- | ---: | --- |
| 1. Gate `G` | `score_gate` | 1,600 | `1,600` on pass |
| 2. Rendering `P` | `score_perf` | 400 | `0` if software GL or invalid/nonpositive FPS; else `R(300 * clip(fps / 60)) + 100 * RT` |
| 3. Visual Craft `C` | `score_craft` | 6,200 | `R(6,200 * q)` where `q = (8*j + sum(h)) / (8 + n)` |
| 4. Human Reality Test `T` | `score_turing` | 400 | `R(400 * clip(2*f / (m + 8)))` |
| 5. Delivery Speed `S` | `score_speed` | 600 | `R(600 * L(wall_s, 180, 7200))` |
| 6. Cost Efficiency `E` | `score_efficiency` | 800 | `R(800 * L(usd, 0.0001, 10))` |
| Telemetry only | `score_orch` | 0 | Always `0` |
| Compatibility subtotal | `score_human` | 6,600 | `C + T` (labeled Visual; never double-counted) |
| **Total** | **`score`** | **10,000** | **`G + P + C + T + S + E`** |

With zero human votes (`n = m = 0`), `T = 0` and the attainable cold-start ceiling is **9,600**.

### 3.1 Gate & Rendering (`G`, `P`)

- `G = 1,600` iff `eval != nil && eval.passed == true`; else all six axes are `0`.
- `P = 0` whenever `eval.software_gl == true` or `avg_fps` is nonfinite or `<= 0`.
- Explicit evaluator `eval.realtime` (`true` or `false`) is trusted verbatim (`rt_source = "evaluator"`). An explicit `false` is **never** overridden by pooled `p95`/`p99`.
- Only when legacy `eval.realtime == nil` is RT inferred (`rt_source = "inferred"`): `RT = true` iff `avg_fps >= 30`, `0 < p95 <= 50 ms`, and `p95 <= p99 <= 83.3 ms` (all finite).
- FPS points saturate at 60 FPS with no raw FPS tie-break.

### 3.2 Visual Craft (`C`) and Bounds (`score_low`, `score_high`)

1. Revalidate the stored `judge` report on read: matching run ID (if present), concrete `judge_model`, independent from the run's producing model/recipe/aliases/route/role models, and finite `overall ∈ [0, 100]`.
   - If valid: `j = overall / 100` (a genuine `J = 0` counts as judged!).
   - Otherwise: `j = 0` (conservative missing prior; never labeled as a measured zero).
2. Over the run's deduplicated verified single-clip Reality responses with valid tier `k ∈ {1, 2, 3, 4, 5}` (`n` responses):
   - `h = (min(k, 4) - 1) / 3` (`k=1 -> 0`, `k=2 -> 1/3`, `k=3 -> 2/3`, `k=4 -> 1`, `k=5 -> 1`).
   - Tiers 4 and 5 contribute identical craft (`h = 1.0`) so the "fooled" claim only moves `T`.
3. `q = (8*j + sum(h)) / (8 + n)`, kept at full precision until `C = R(6,200 * clip(q))`.
4. **Bounds:** `score_low` uses `j = 0` on passed scenes lacking a valid judge (equal to `score`); `score_high` replaces missing `j` with `1.0` (`q_high = (8 + sum(h)) / (8 + n)`).
5. `craft_source`:
   - `"judge"` — valid judge, `n == 0`
   - `"blended"` — valid judge, `n > 0`
   - `"human_lower_bound"` — missing judge, `n > 0`
   - `"pending"` — unevaluated run, or passed run with missing judge and `n == 0`
   - `"mixed"` — suite row combining heterogeneous per-scene `craft_source` values

### 3.3 Human Reality Test (`T`) and Deduplicated Vote Ledger

- Construct one shared run-specific Reality vote ledger across detail, candidate selection, and leaderboard rows.
- Include only verified single-clip Reality votes (`voter_tier == "public-passkey"`, non-empty `voter`, `is_real == false`), matching canonical run ID (stored or public alias), task, and suite version, with either valid tier `k ∈ {1..5}` or valid legacy binary response (`tier == 0 && guess ∈ {"real", "ai"}`).
- Exclude Arena pairwise votes and `FooledA`/`FooledB` flags and exclude real reference clips.
- Order by `(created_at ASC, id ASC)` and retain only the **first** valid verified response per `(voter, canonical_run_id)` across all segments.
- Over those `m` deduplicated responses, let `f` be the count with `tier == 5` or legacy binary `guess == "real"`:
  ```text
  T = R(400 * clip(2 * f / (m + 8)))
  ```
- Arena pairwise A/B ratings remain a strictly separate ranking channel with zero scalar weight in v2.2.

### 3.4 Delivery Speed (`S`) and Verified Batch Suite Wall

- `w` is positive finite per-scene coding `wall_s`. Missing or invalid `w` yields `S = 0` and updates `wall_coverage`. Never substitute `suite_wall_s` or token rate.
- `S = R(600 * L(w, 180, 7200))` (3 min to 2 hours).
- **Verified batch `suite_wall_s`:** Verified (`suite_wall_verified = true`) only when all 5 distinct canonical Suite 2.0 scenes share one non-empty `suite_id`, configuration (`system_key`), and suite version `"2.0"`, have complete positive `wall_s`, have matching positive `suite_wall_s` `W` at stored precision, and satisfy `W >= max(w)` and `sum(w) <= 5*W` (within duration rounding). When verified, publish `throughput_per_hour = 5 * 3600 / W`, `amortized_s = W / 5`, and `overlap = sum(w) / W`.

### 3.5 Cost / Energy Efficiency (`E`)

- `E = R(800 * L(usd, 0.0001, 10))` across five price decades (`$0.0001` to `$10.00/scene`), preserving sub-cent local differences.
- **Reference electricity tariff:** `$0.15 / kWh`.
  - For electricity-sourced local bills (`cost_source == "electricity"`) or local-only runs lacking a bill: use measured allocated `energy_wh * 0.15 / 1000` before any stored electricity amount. If `energy_wh` is absent, normalize a positive recorded electricity amount using its known positive `kwh_rate_usd` (`amount * 0.15 / kwh_rate_usd`); otherwise mark `cost_basis = "unverified"` (`E = 0`).
  - For genuine non-electricity bills (`harness`, `pricing_table`, `manual`, `billed`) or documented `hybrid` all-in totals: use `cost_usd` once.
  - Historical positive `cost_usd` with empty `cost_source` is flagged `cost_basis = "provisional_proxy"`.
  - **Never** substitute client `energy_wh` for a missing cloud/remote API bill.
  - Missing, nonpositive, nonfinite, or unverified cost earns `E = 0` with explicit `cost_basis` and `cost_coverage`.

## 4. Suite Aggregation, Selection, Tie-Splitting & Outlier Categories

1. **Suite partitioning:** Group leaderboard rows by `(system_key, suite_version)` so Suite 1.0 and Suite 2.0 runs never merge under `suite=all`.
2. **Per-scene attempt pinning (Suite 2.0):** By default (`selection=earliest_pinned`), pin the earliest attempt per `(configuration, canonical scene)` (`started_at ASC`, valid timestamp preferred over missing, tie-break canonical `run_id ASC`) before judging, visibility filtering, or search/UI filters so retries or filters never replace an earlier attempt; hidden pinned attempts suppress private evidence without promoting retries. Exploratory best-of-history (`selection=best_of_history` / `exploratory=1`) is an explicit non-competitive mode that scores each candidate with its own deduplicated Reality votes (never migrating votes) and orders by `(passed DESC, total DESC, run_id ASC)` with no raw FPS or recency tie-breaks.
3. **Canonical 5-slot aggregation:** Exclude custom non-canonical tasks from canonical 5-slot totals and awards. For each axis `A ∈ {G, P, C, T, S, E}`, `suite_A = R(sum(A_i) / 5)` over the 5 canonical Suite 2.0 slots (`r-rain-window`, `r-glass-counter`, `r-wet-lot`, `dusk-regatta`, `last-call`). `score = sum(suite_A)`. No second completion penalty (4/5 tops out at `8,000`).
4. **Equal-score tie splitting:** Sort Suite 2.0 AI rows by `score DESC`, then `system_key ASC` for display stability only. Equal `score` rows share the exact same `rank` (standard competition ranking `1, 1, 3`). Keep the Reality reference row outside competition (`rank = 0`, `eligible = false`).
5. **Cross-judge comparability:** Mark rows and leaderboard `provisional = true` when the Suite 2.0 cohort contains multiple uncalibrated judge models (or when a row has incomplete passes, judging, wall, or cost).
6. **Pinned Outlier Category Badges (zero extra index points):** Computed on the full configuration set **before** `best_per_model` collapse:
   - `overall`: highest eligible index (`5/5` canonical passes, `5/5` valid single-judge reports, complete wall & verified cost)
   - `visual_craft`: highest `score_craft` only (`5/5` passes + `5/5` judged)
   - `lowest_spend` (plus `lowest_spend_electricity` and `lowest_spend_billed`): lowest verified 5-pass total spend
   - `value_40`, `value_55` (default), `value_75` + `pareto_frontier`: cheapest verified 5-pass suite meeting minimum mean Craft quality (`40`, `55`, `75` out of `100`) and non-dominated Cost–Craft Pareto frontier
   - `fastest_scene` & `fastest_suite`: lowest mean per-scene coding wall vs lowest verified 5-scene batch wall
   - `best_local` & `best_open_weights`: highest eligible index within independently verified local vs open-weights categories (local execution does not imply open weights)

## 5. API Contract

Suite 2.0 responses expose: `scoring_version` (`"v2.2"`), all six numeric axis fields (`score_gate`, `score_perf`, `score_craft`, `score_turing`, `score_speed`, `score_efficiency` — always serialized including `0`), `score_orch` (`0`), `score_human` (`C + T`), `craft_source`, `judge_count`, `judge_models`, `judge_status`, `provisional`, `score_low`, `score_high`, `eligible`, `exclusion_reasons`, `cost_basis`, `cost_coverage`, `wall_coverage`, `suite_wall_verified`, `throughput_per_hour`, `amortized_s`, `overlap`, `rt_source`, `distinct_voters`, `pareto_frontier`, `badge_scope`, `badges[]`, and top-level `categories`. Detail endpoint (`GET /api/v1/runs/<id>`) preserves all short aliases (`total`, `human`, `craft`, `turing`, `gate`, `perf`, `speed`, `efficiency`, `orch`) alongside the canonical v2.2 fields.
