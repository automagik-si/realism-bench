# RFC v2.3: Better Evidence for Suite 2.0 Scoring

- **Status:** Proposed. v2.2 stays the default until the owner approves the switch. One item is open: the final judge panel (section 3.3).
- **Scope:** Suite 2.0 only. Suite 1.0 and v2.2 results do not change.
- **Base:** [`rfc-v2.2-outcome-first-scoring.md`](rfc-v2.2-outcome-first-scoring.md). Everything not mentioned here works as in v2.2.

## 1. What changes

The six axes, their points and their formulas stay as in v2.2. v2.3 changes the evidence that goes into them:

| | v2.2 | v2.3 |
| --- | --- | --- |
| Judging | One report per run, any judge | A fixed panel of blind judges |
| Energy | Any stored reading counts | Readings from a sensor that cannot be the right one are "not measured" |
| Token costs | As stored | Corrected by a dated record; the original stays readable |
| Failed runs | Not published | Published as records without media; rows show passed/attempted |
| What ran | Not recorded | `models_served` and `sandbox` in the run metadata |

v2.3 is computed when it is read, like v2.2. It first builds a corrected copy of each run in memory, then applies the v2.2 formulas to that copy. Stored bundles are never edited.

## 2. Selecting a version

- `GET /api/v1/leaderboard?scoring=v2.3` and `GET /api/v1/runs/<id>?scoring=v2.3`. Without the parameter the default applies, which is v2.2. An unknown version is a `400`.
- The default is one constant in the server. Changing it is the switch.
- The public server (`serve`) refuses a version newer than the default, so a deployment cannot reveal v2.3 scores early. The local server (`view`) accepts both. After the switch, v2.2 stays selectable everywhere.
- `realism-bench list --compare [--json]` prints both leaderboards side by side from the local store. It only reads. `REALISM_BENCH_HOME` selects another store.
- **v2.2 stays reproducible.** It does not read any of the new files or fields, and it ignores failure records. A test compares its full response, over fixtures that contain all of them, with the response recorded before v2.3 existed.

## 3. Judges

### 3.1 Stored reports

A run directory can hold `judges.json`, a list of reports. Each report has the fields of today's `judge.json` plus:

- `blind` (boolean): the judge was not told, and could not see from file names or metadata, who made the run. Absent means no.
- `judge_effort` (text, optional).

There is one report per judge model. A new report from the same judge replaces the old one, but a report that is not blind never replaces a blind one.

`judge.json` stays where it is and v2.2 reads only that file, so adding panel reports cannot change a v2.2 score.

| Client | Server | Result |
| --- | --- | --- |
| Old | New | Sends `judge` as before; stored as `judge.json` |
| New | New | Also sends `judges`; `PATCH /api/v1/submissions/<id>/judges` adds one report |
| New | Old | The extra field is ignored; the `PATCH` is refused |

`realism-bench judge <run> --report <file> --model <judge> [--blind]` adds a verdict made outside the CLI. `--blind` is the operator's statement. The CLI's own judge launch is not blind, because the run directory names the model.

### 3.2 Which reports count

A report counts when all of these hold:

1. It passes the v2.2 checks (matching run ID, score from 0 to 100, a named judge that did not produce the run).
2. It is blind.
3. Its judge is on the panel. Reasoning-effort suffixes are ignored: `gemini-4-neon-medium` is `gemini-4-neon`.
4. The judge's model family did not produce the run.

Families are Google (`gemini`, `gemma`), OpenAI (`gpt`, `codex`, OpenAI's `o` series) and Anthropic (`claude`). A run belongs to every family found in its model, recipe model, weights repository, aliases, orchestration roles and `models_served`. The harness does not count: Qwen inside Claude Code is not a Claude model.

Reports that do not count are still returned, each with its reason.

### 3.3 Combining them

The **expected judges** of a run are the panel minus the run's own families. Visual Craft uses `j = combine(reports of the expected judges) / 100`.

- Starting panel: `gemini-4-neon` and `gpt-6.3-astra`. `combine` is the plain mean.
- A Google model is therefore judged by GPT-6.3 Astra alone, an OpenAI model by Gemini 4 Neon alone, and any other model by both.
- The panel and `combine` are one list and one small function, so the rule can change without touching anything else.

**If an expected report is missing, the run has no valid judgement.** It is never averaged over the reports that happen to exist. As with a missing judge in v2.2, craft gets `j = 0`, `score_high` shows the ceiling, the row is `provisional` and it has no rank. `judge_status` is `partial` when some expected reports exist and `pending` when none do.

All rows judged by the same panel are comparable, so different judges on different rows no longer make the whole board provisional.

**Open: Claude Opus 5.6 as a third judge.** The panel has two entries until its scale is measured. A plain mean of three is only fair if all three use the same scale, because each model skips its own family's judge. In the pilot, Claude scored strong runs about 18 points below the other two and weak runs about 2 below. With that gap and a plain mean, a strong run would lose about 6 judge points if made by an unaffiliated model, 9 if made by Google or OpenAI, and none if made by Anthropic. If the gap is confirmed, the options are to keep two judges or to map Claude's scores onto the common scale with constants fixed in this document.

## 4. Energy

A stored reading counts only if its `source` shows that it can be the inference hardware:

| Stored `energy.source` | v2.3 |
| --- | --- |
| `power-cmd`, `manual` | Measured: the operator named the meter |
| `nvidia-smi`, and the recipe names the hardware | Measured |
| `nvidia-smi`, no hardware named | Not measured |
| `hwmon`, `rapl` | Not measured |
| Anything else, or empty | Not measured |

This applies the rules of [`rfc-energy-sensor-ownership.md`](rfc-energy-sensor-ownership.md) to stored readings: `hwmon` and `rapl` measure a CPU package or integrated GPU and are no longer read for new runs, and unnamed hardware is unmeasured.

"Not measured" removes the energy, power and electricity cost of the run, and the energy total of its suite when that came from such a source. Cost Efficiency is then 0 under section 3.5 of v2.2, with `cost_basis = "missing"`. A cost that did not come from electricity is kept. A `hybrid` cost becomes `partial`, because part of it rests on the rejected reading.

**All 123 wrong published readings are recognised by this rule,** including the 11 whose run names no hardware, because every one has `source = "hwmon"`. The 15 `power-cmd` readings are kept. No correction list is needed for energy, but a correction record can withdraw a single reading if one is found later.

Known limit: an `nvidia-smi` reading made before the sensor rules, on a client with its own NVIDIA card, cannot be told from a correct one. No published run has an `nvidia-smi` reading.

## 5. Corrections

`<store>/corrections.jsonl`, one JSON object per line, appended and never rewritten:

```json
{"run_id": "r-wet-lot/20260101-000000_codex_example", "date": "2026-12-22", "source": "session log recount", "reason": "subagent sessions were not counted",
 "usage": {"input_tokens": 1, "cached_input_tokens": 2, "output_tokens": 3, "total_tokens": 6, "cost_usd": 0.01, "cost_source": "pricing_table"}}
```

- `run_id`, `date`, `source` and `reason` are required, and at least one correction: `usage` (replaces the stored block), `energy: "not_measured"`, `models_served`, or `failure` (section 6).
- `run_id` is the stored or the public ID. If two records correct the same thing, the later line wins.
- An invalid line is an error for v2.3, not a skipped line: a silently missing correction would look like a correct score.
- `meta` in API responses keeps the original values. The v2.3 `score` block uses the corrected ones and lists the records applied, with source and date.
- `effective_tok_per_s` is not recomputed. It carries no points.

## 6. Failed runs

A failure is published as a record: `failure` in the run metadata, with a `category` and a `reason`.

| Category | Meaning | Counts as an attempt |
| --- | --- | --- |
| `model_failure` | The scene broke a rule or did not work | Yes |
| `leftover_files` | The check failed only on scratch files the agent left behind | Yes |
| `infrastructure` | The harness, provider, evaluator or machine failed | No |

- The operator chooses the category: `realism-bench submit <run> --failure <category> [--failure-reason <text>]`. The reason defaults to the evaluator's. A run that was never evaluated needs one.
- The client sends no media. The server refuses media, judge reports and a passing evaluation on a failure record, and keeps only a path-free summary of the evaluation.
- Failure records appear only in the v2.3 leaderboard, in `GET /api/v1/runs?failures=1` and on their own run page. Every other endpoint, including video, voting, arenas and blind clips, does not see them.
- A row shows `attempts_passed` and `attempts` over all runs of that exact setup, plus `infrastructure_failures`.
- **Pinning is unchanged:** the earliest attempt of each exact setup and scene is the scored one, now including published failures. An earlier failure therefore scores 0 for that scene even if a retry passed. Infrastructure failures are left out before pinning.

A local store can be classified without publishing or editing anything, through `failure` in a correction record. A failed or unevaluated run without a category counts as an attempt, as in v2.2.

## 7. What really ran

The runner fills two optional fields in `meta.json`:

- `models_served`: tokens per model name, read from the same session logs as the token totals. It is absent when the logs do not name the model.
- `sandbox`: `"bwrap"` or `"none"`. Absent for older runs. It is shown, not scored.

A run is **mixed** when another model served any of its tokens. Names are compared after removing the provider path, letter case, a `[1m]` suffix, a date (`-20260101`, `-2026-01-01`), `-latest`, effort suffixes and the `-tiered` marker that one harness adds. `.` and `-` are treated alike. Then:

1. Names that match the run's own model, recipe model, weights repository, route or aliases are the run's model.
2. Two or more different models: mixed.
3. One model, not the run's: mixed if both names belong to a known vendor family of section 3.2. Otherwise it is not mixed, because local servers often answer under a route name that says nothing about the weights.

A row with a mixed run is labelled `mixed_models`, has no rank and cannot win a category. A run without `models_served` is unknown and ranks as before.

## 8. Order of work

1. This document, the judge panel, version selection and `list --compare`.
2. Corrections and energy.
3. Failure records, `models_served` and `sandbox`.

The website follows separately. It treats any version other than v2.2 as the old Suite 1.0 layout, so it must be updated before the default changes.
