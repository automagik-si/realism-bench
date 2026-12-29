# RFC v2.3: Better Evidence for Suite 2.0 Scoring

- **Status:** v2.3 is the default. v2.2 stays available with `?scoring=v2.2`. Still to be set, as data: the opening time of Season 1 (section 3.4). It also switches on the four stricter checks of section 6.3.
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
| What ran | Not recorded | `usage.models_served` and `sandbox` in the run metadata |

v2.3 is computed when it is read, like v2.2. It first builds a corrected copy of each run in memory, then applies the v2.2 formulas to that copy. Stored bundles are never edited.

## 2. Selecting a version

- `GET /api/v1/leaderboard?scoring=v2.3` and `GET /api/v1/runs/<id>?scoring=v2.3`. Without the parameter the default applies, which is v2.3. An unknown version is a `400`.
- The default is one constant in the server.
- The public server (`serve`) refuses a version newer than the default, so a deployment cannot reveal the scores of a later version early. The local server (`view`) accepts every version. v2.2 stays selectable everywhere.
- `realism-bench list --compare [--json]` prints both leaderboards side by side from the local store. It only reads. `REALISM_BENCH_HOME` selects another store.
- **v2.2 stays reproducible.** Its scores do not use any of the new files or fields, and it ignores failure records. A test compares its full answers, over a store with panel reports, corrections and failure records, with the answers recorded before v2.3 existed. Runs made with a newer client carry `usage.models_served` and `sandbox` in their `meta`, and `/api/v1/runs` and the run pages show these two fields of a Suite 2.0 run in every version. The v2.2 leaderboard does not change with them.

## 3. Judges

### 3.1 Stored reports

A run directory can hold `judges.json`, a list of reports. Each report has the fields of today's `judge.json` plus:

- `blind` (boolean): the judge was not told who made the run, in the prompt, file names or metadata. Absent means no.
- `judge_effort` (text, optional).

`blind` does not mean that the judge could not guess. In a test on 20 runs, Claude Opus 5.6 still recognised the author's style in all 20, and the other two judges in 7 and 8. This is why a judge never scores its own family, blind or not.

A report always stores the judge's **raw** score. Corrections (section 3.3) are applied when it is read.

There is one report per judge model. A new report from the same judge replaces the old one, but a report that is not blind never replaces a blind one.

`judge.json` stays where it is and v2.2 reads only that file, so adding panel reports cannot change a v2.2 score.

| Client | Server | Result |
| --- | --- | --- |
| Old | New | Sends `judge` as before; stored as `judge.json` |
| New | New | After the upload, sends each panel report with `PATCH /api/v1/submissions/<id>/judges` |
| New | Old | The run is published as before; the `PATCH` is refused and the client says so |

`realism-bench judge <run> --report <file> --model <judge> [--blind]` adds a verdict made outside the CLI. `--blind` is the operator's statement. The CLI's own judge launch is not blind, because the run directory names the model.

Whoever holds the submit token can write panel reports, and `blind` is their claim, which the server cannot check. A flow for outside submitters therefore needs its own credential for panel reports first.

### 3.2 Which reports count

A report counts when all of these hold:

1. It passes the v2.2 checks (matching run ID, score from 0 to 100, a named judge that did not produce the run).
2. It is blind.
3. Its judge has a seat on the panel. Reasoning-effort suffixes are ignored: `gemini-4-neon-medium` is `gemini-4-neon`.
4. The judge's model family did not produce the run.

Families are Google (`gemini`, `gemma`), OpenAI (`gpt`, `codex`) and Anthropic (`claude`), wherever these stand in a name. As whole words, `google`, `openai`, OpenAI's `o` series (`o3`, `o4-mini`, `o3mini`), `anthropic`, `sonnet`, `opus`, `haiku` and `fable` count too, so `octopus` is no Opus. `flash` and `pro` count only behind `google/`, because open models use these words. A run belongs to every family found in its model, producing route, recipe model, weights repository, orchestration roles and `usage.models_served`. The harness does not count: Qwen inside Claude Code is not a Claude model.

Reports that do not count are still returned, each with its reason.

### 3.3 The panel

The panel is data, not code. It is part of the season record (section 3.4) and has an `id` and a list of seats, one per provider, with equal votes:

| Seat | Family | Effort used | Correction |
| --- | --- | --- | --- |
| `gemini-4-neon` | Google | medium | -0.9 |
| `gpt-6.3-astra` | OpenAI | medium, standard service tier | -2.5 |
| `claude-opus-5-6` | Anthropic | medium | +3.4 |

The **expected judges** of a run are the seats whose family did not produce it. The run's judge score is the mean of `raw score + correction` over the expected judges, clamped to 0-100. Visual Craft uses it divided by 100. A Google, OpenAI or Anthropic model is therefore judged by the other two seats, and any other model by all three. A panel with two seats, or other corrections, needs only a change to the data. Every leaderboard and every score names the panel's `id`. The effort is part of the record; the server does not check it against a report.

**Why corrections.** Judges use the scale differently. In a first test on 20 runs, Claude Opus 5.6 at medium effort scored 4.4 points below the mean of the other two (95% interval 3.1 to 5.7), with almost the same slope (0.98) and nearly the same order (rank correlation 0.95 and 0.93). Because each model skips its own family's judge, a plain mean would favour the family whose judge is strictest. One constant per seat removes that.

**Where they come from.** The constants are measured on a fixed set of reference runs, made by models that no judge is related to: open-weight models, without Gemma. Every seat scores all of them. The constant of a judge is the mean of all three judges minus that judge's own mean, so the constants add up to 0.

For `panel-2`, every seat outside a run's own family judged all 165 published Suite 2.0 runs blind at medium effort: 467 verdicts. The 137 reference runs among them give:

| Seat | Correction | 95% interval |
| --- | --- | --- |
| `gemini-4-neon` | -0.9 | -1.4 to -0.4 |
| `gpt-6.3-astra` | -2.5 | -2.9 to -2.0 |
| `claude-opus-5-6` | +3.4 | +3.0 to +3.8 |

**Known limit: strong runs.** One constant fits best where most reference runs lie, between 25 and 40 points. On the few runs above 60, two seats are still stricter than `gemini-4-neon` after the correction: `claude-opus-5-6` by 6.0 points (6 runs) and `gpt-6.3-astra` by 5.2 points (7 runs). This matters because the seats differ by family. A Google model is never judged by `gemini-4-neon`, an OpenAI model is judged by it and `claude-opus-5-6`, and an Anthropic model by it and `gpt-6.3-astra`. Strong OpenAI and Anthropic models are therefore affected about equally, and a strong Google model gets only the two stricter seats. A better correction needs more strong runs from models that no judge is related to.

**If an expected report is missing, the run has no valid judgement.** It is never averaged over the reports that happen to exist. As with a missing judge in v2.2, craft gets `j = 0`, `score_high` shows the ceiling, the row is `provisional` and it has no rank. `judge_status` is `partial` when some expected reports exist and `pending` when none do. It is `error`, on the run and on its leaderboard row, when the stored reports cannot be read, because the run may have been judged.

All rows judged by the same panel are comparable, so different judges on different rows no longer make the whole board provisional.

### 3.4 Seasons

Frontier models change quickly, and a score should not move because a judge was replaced. So the panel is locked for a season. The season is one data record:

```json
{"id": "season-1", "opens_at": null, "gate": 2, "panel": {"id": "panel-2", "seats": []}}
```

- `opens_at` is the opening time. It is unset for now; the owner sets it. It matters for failed runs (section 6) and for the version of the checks (section 6.3).
- `gate` is the version of the checks that runs of the season must pass. The record is `internal/seasons/season.json`, and the evaluator and the server read the same one.
- Changing a seat or a correction means a new panel `id`, and every run is rescored by the new panel. `panel-1` had the same seats with corrections of 0 and was never the default; `panel-2` has the measured ones. The old season's board stays archived and is not compared with the new one.
- A new judge must first pass an **entry test**: it scores the reference runs, and its order, slope and spread are compared with the seated judges before it gets a seat and a correction.

## 4. Energy

A stored reading counts only if its `source` shows that it can be the inference hardware:

| Stored `energy.source` | v2.3 |
| --- | --- |
| `power-cmd` | Measured: the operator named the meter |
| `manual` | Estimated: somebody typed in a wattage and nothing was read |
| `nvidia-smi`, and the recipe names the hardware | Measured |
| `nvidia-smi`, no hardware named | Not measured |
| `hwmon`, `rapl` | Not measured |
| Anything else, or empty | Not measured |

This applies the rules of [`rfc-energy-sensor-ownership.md`](rfc-energy-sensor-ownership.md) to stored readings: `hwmon` and `rapl` measure a CPU package or integrated GPU and are no longer read for new runs, and unnamed hardware is unmeasured.

Only a measured reading earns points. An estimate is treated like "not measured", which removes the energy, power and electricity cost of the run. Cost Efficiency is then 0 under section 3.5 of v2.2, with `cost_basis = "missing"`. The `score` block says `energy_status`: `measured`, `estimated`, `not_measured` or `none`. A cost that did not come from electricity is kept. A `hybrid` cost becomes `partial`, because part of it rests on the rejected reading.

The energy total of a suite follows the same rule. It counts only if its source passes for every run of the suite and none of their readings was withdrawn. All runs of the suite in the store are asked, whatever the request filters.

**All 123 wrong published readings are recognised by this rule,** including the 11 whose run names no hardware, because every one has `source = "hwmon"`. The 15 `power-cmd` readings are kept. No correction list is needed for energy, but a correction record can withdraw a single reading if one is found later.

Known limit: an `nvidia-smi` reading made before the sensor rules, on a client with its own NVIDIA card, cannot be told from a correct one. No published run has an `nvidia-smi` reading.

## 5. Corrections

`<store>/corrections.jsonl`, one JSON object per line:

```json
{"run_id": "r-wet-lot/20260101-000000_codex_example", "date": "2026-12-22", "source": "session log recount", "reason": "subagent sessions were not counted",
 "usage": {"input_tokens": 1, "cached_input_tokens": 2, "output_tokens": 3, "total_tokens": 6, "cost_usd": 0.01, "cost_source": "pricing_table"}}
```

- `run_id`, `date`, `source` and `reason` are required, and at least one correction: `usage` (replaces the whole stored block, cost included, but keeps the stored `models_served` when it has none itself), `energy: "not_measured"`, or `failure` (section 6).
- `run_id` is the stored or the public ID.
- **One record per field of a run.** Two records that correct the same field of the same run are an error that names both lines, also when they use different IDs. To change a correction, edit its line; git or a copy of the file keeps the history.
- **An invalid file is an error on every v2.3 answer with Suite 2.0 scores,** with status 500 and the line number: a silently missing correction would look like a correct score. An answer for both suites fails as a whole. Suite 1.0 alone never reads the file or the failure records.
- **A missing file is no error,** because a new store has none. The public server logs at its start how many correction and failure records it found, or that the file is missing.
- Unknown and repeated keys are invalid at every level, and so are blank texts. A positive `cost_usd` and its `cost_source` need each other, and `cost_source` and `cost_coverage` must be values that v2.2 knows.
- `meta` in API responses keeps the original values. The v2.3 `score` block uses the corrected ones and lists the records applied in file order, with date, source, reason and the `fields` they changed. A corrected scene on the leaderboard has the same list.
- A corrected `usage` block keeps the run local if it was local before, so a token correction cannot remove a measured electricity cost.
- A record that fits no Suite 2.0 run of the store, or gives a `failure` for a run that passed, is listed as `corrections_unmatched` on every v2.3 leaderboard and run page of Suite 2.0, whatever the filter, so a mistyped ID is visible. It is not an error, because a run can be removed later. The texts and IDs in the file are public.
- `effective_tok_per_s` is not recomputed. It carries no points.

## 6. Failed runs

A failure is published as a record: `failure` in the run metadata, with a `category` and a `reason`.

| Category | Meaning | Counts as an attempt |
| --- | --- | --- |
| `model_failure` | The scene broke a rule or did not work | Yes |
| `leftover_files` | The check failed only on scratch files the agent left behind | Yes |
| `infrastructure` | The attempt never reached a model | No |
| `unclassified` | Nobody has decided yet | Yes. It can hold the row back (section 6.1) |

- **`infrastructure` has one test for every model, and it needs positive evidence:** a non-zero exit, and either a session log that shows no tokens from any model, or no session log and an exit within a few seconds. Missing tokens in `meta.json` are not proof, because some harnesses do not report them there. Anything else stays `unclassified` until a person decides.
- The operator gives the category: `realism-bench submit <run> --failure <category> [--failure-reason <text>]`. The reason defaults to the evaluator's. A run that was never evaluated needs one.
- A failure record is metadata only. The client sends no evaluation, judge report or media, and the server refuses a record that has any. Submitting one does not change the local run. The reason is cleaned of local paths when it is stored and again on every answer.
- **Suite 2.0 only.** The server refuses a record without `suite_version` 2.0 and ignores any other one in the folder.
- **One attempt has one record.** An upload is a repeated one when its user, harness, model, effort, recipe, hardware, scene and `started_at` all equal those of a stored record, each compared on its own. It answers with the public ID of that record and changes nothing in it. To change its category, add a correction record.
- The server keeps failure records in their own folder, `<store>/failures`, apart from the runs. Their IDs look like `<task>/failed_<timestamp>_<harness>_<model>`. The ID of a run starts with its timestamp and the server makes every ID, so no run can have the ID of a record.
- Failure records appear only in the v2.3 leaderboard, in `GET /api/v1/runs?failures=1` and on their own run page. Every other endpoint, including video, voting, arenas and blind clips, reads only the runs folder, so it cannot see them. On the leaderboard they take no part in arena ratings and human votes. The same holds for v2.2 and for an older server on the same store.
- A row shows `attempts_passed` and `attempts` over all runs of that exact setup, plus `infrastructure_failures` and `unclassified_failures`. `attempts` does not include infrastructure failures. The counts follow the task and tier filters of the board.
- The rules also hold for a failed run in the operator's own store. A run without a verdict there is not a failure (section 6.2). A failed run is `unclassified` until a correction record classifies it. A scene that has only failed there stays visible on the local board, with 0 points.
- A run in the runs folder that a public server does not show, because it failed or was never evaluated, keeps the v2.2 rule: it pins its scene, before and after the opening, and no attempt count or reason of this section includes it.
- **Two setups never share a row.** v2.2 joins the names of a setup with ` / `, so names that hold that separator can make two setups read the same. The same goes for an effort with a `:` and a GPU name with an `@`. For those, the v2.3 `system_key` also spells out the fields. Every other `system_key` is the v2.2 one. The choice of blind clips has no version parameter and follows the default version.
- **A failure must be submitted with its recipe,** so that its setup is the same as the row's. Without one, the failure of a local model is shown, but it cannot pin a scene. A recipe without an `id` is no recipe. A model behind an API has no recipe, so its setup is exact without one.

### 6.1 Which failures pin a scene

| Run started | A failure that reached a model |
| --- | --- |
| Before Season 1 opens | Is shown in passed/attempted. It never pins a scene and never changes a score |
| From the opening on | Pins its scene if it is a scene of the suite and the first attempt of that exact setup. The scene scores 0, also for leftover scratch files |

Infrastructure failures never pin. While `opens_at` is unset, no failure pins, and failure records change only the attempt counts.

**Only Suite 2.0 runs are attempts.** Suite 1.0 has scenes of the same names, and its runs have no part in the decision.

**Equal start times.** If a failure and another attempt started at the same time, the failure is the first. IDs, names and upload order do not decide.

**Unclassified failures.** One that would pin its scene as a `model_failure` does not pin yet, but it takes its row out of the ranking until someone classifies it. The row has the exclusion reason `unclassified_failure`, is not eligible or competitive, and has no rank, badge or category win. `provisional_reason` on the board says so too. Any other unclassified failure is only counted: one from before the opening, after the first attempt that counts, without an exact setup, or on another scene.

**Suite energy.** Failure records never take part in the energy total of a suite. It is reconciled over the runs alone.

**Which side of the opening a run is on.** `started_at` comes from the submitter, so the server prefers its own fact where one exists. It stamps `received_at` on every failure record:

1. Received before the opening: the run belongs before it, whatever `started_at` says.
2. Received after the opening: `started_at` decides. This is the submitter's claim, so a failure that claims an earlier start is shown with both times.

**What this cannot do.** The rule is enforceable only for runs we make ourselves. Outside submitters can leave a failure out, and the server cannot know.

On the board of 2026-12-22, pinning would have lowered five rows by one scene each. Those runs are all from before Season 1, so their scores stay as they are.

A local store can be classified without publishing or editing anything, through `failure` in a correction record.

### 6.2 When the evaluating machine is too slow

A step of the evaluation that gets no answer in time can mean two things: the scene hangs, or the machine is busy. The evaluator tells them apart with one measurement.

- **When:** only if a timeout alone decides the result. That is a check that got no answer in time after everything before it had passed, or a run that passed all checks but has no film or no frame rate because of a timeout. An attempt at the frame rate that drew fewer than four frames before its time was over is such a timeout. A broken rule, a check that failed, or a JavaScript exception keeps its verdict without a measurement. A timeout that was repeated with success, or that decides nothing, does not matter.
- **How:** the evaluator ends the Chrome and the server of the submission, starts a new Chrome, and times a page that only clears its canvas. The fastest of up to three frames counts. A step of that page gets 5 seconds at most.
- **Slow too** (more than 1 second for a frame with its picture): the run is **not evaluated**. No new verdict is saved. The folder of the run stays as it was, except for the installed packages and the build in its `workspace`.
- **Fast:** the result stands. A scene that hangs fails, and a scene too heavy to measure keeps its 0 performance points.

A scene cannot reach "not evaluated" by hanging or by loading the processor or the graphics card, because none of its processes run during the measurement. It cannot hide a forbidden call either: the page reports each one to the evaluator at once, so it counts even if the page blocks its thread right after. Such calls count from every page load of the evaluation, not only from the last one.

**The reports cannot be switched off.** The code that reports a call runs before the submission, keeps nothing on the page, and calls only functions that it took before the submission could replace them. Chrome itself reports every frame, new window and media player, however it was made, because the same APIs are also available there. A page that runs without the code fails. The rules are the old ones; new for future runs is that four ways around them count as well: `window.open`, a worklet module, `new WebAssembly.Module` or `new WebAssembly.Instance`, and a video that arrives through HTML. An image as a 3D texture counts like one as a 2D texture.

**The frame rate is out of reach too.** This is new for future runs; the method and the limits stay the same. The samples used to be a list on the page, taken with the clock and the animation frames of the page, so a scene could write its own list or slow its clock down. Now the code that reports the calls takes them, with the functions of Chrome, and starts only when the evaluator says so from a JavaScript world of its own. The samples cover the whole playback: if a scene ends them early, it has no frame rate. As before, a scene that says within its first frames that it does not play has none either. The time of the scene still decides where a time window begins and ends, but every frame in between counts.

**When Chrome crashes** or its connection breaks, the evaluator may have missed a report. What counts is whether Chrome had begun to load the submission:

- **After that, the run fails,** also if it happens only while the frame rate is measured. The machine can be the reason, so the report says how to evaluate the run again. If something else had failed before, that stays the first reason.
- **Before that, there is nothing to report.** It counts like a Chrome that did not start, and the run is not evaluated. The frame rate has two attempts, so there the other one can still count.

**The two attempts at the frame rate** are weighed together, for a run that passed its checks. The first line that fits decides:

| One of the attempts | Result |
|---|---|
| lost Chrome after the submission began to load | the verdict is saved, and the run fails |
| gave a frame rate, or failed through a fault of the submission | the verdict is saved |
| ended in a timeout | the machine is measured, as above |
| lost Chrome before the submission began to load, and so did the other one | not evaluated |

**No checks after a timeout.** A timeout that decides a check ends the checks, because the run cannot pass any more. The report then has no result for the later ones.

**A run without a verdict is an attempt.** It is no failure. `attempts` includes it, and `unevaluated_attempts` says how many there are, so nobody can hide a bad first attempt by not evaluating it. Before Season 1 opens it changes no score. From the opening on, a first attempt without a verdict holds its scene, and the row has no rank (`pending_eval`) until it is evaluated. This is visible in the operator's own store, with `realism-bench view` and `list --compare`. A public server neither accepts nor counts such runs.

**Pictures, films and the verdict belong together.** They are written to a folder `.eval-<run>-…` next to the run. Only together with the verdict do they move into the run, and then they replace everything of the evaluation before: `screenshots`, `offrail`, `segments`, `showcase.mp4` and its small copies in `web` and `light`. So a run never shows an old film under a new verdict:

- An evaluation that ends early, for example because the build fails, leaves a run without pictures and film.
- An evaluation with `--no-video` leaves a run without a film, also if it had one. To keep the film, evaluate without that option.

The move takes whole entries of the folder and follows no symlink. First the old ones move aside, into the folder `old` in `.eval-<run>-…`, `eval.json` before the others. Then the new ones move in, `eval.json` last. Only then are the old ones deleted.

- **If a move fails,** everything goes back, and the run has its earlier verdict and media.
- **If the program is killed during the move,** the run has no `eval.json` and counts as not evaluated. The `.eval-…` folder has an `eval.json` and a folder `old` with files in it. Nothing is lost: every file is in the run or in that folder. The evaluator never deletes it. The next evaluation of the run gives it a verdict again and names the folder.
- **If the program is killed earlier,** the run is unchanged. The `.eval-…` folder has nothing in `old`, and the next evaluation of the run removes it once it is a day old.

**What this cannot do.** A machine that was busy only for a moment is fast again when it is measured, so that run fails as before. The build and the server of a submission run as ordinary programs of the operator, so one that hides a process on purpose could still slow the machine down. `realism-bench check` does not make this measurement.

**What the evaluator reads from a scene has limits:** 64 MB for a file, and 256 MB and 20,000 files for the whole scene, without `node_modules`. No scene so far had more than 5 MB of scripts or 170 files. A device, a pipe or a socket is never read. All of these are violations with their own text, and they do not hold up the evaluator. Links to normal files work as before. Of the output of the build, the tests and the server, only the end is kept.

**Open point:** the build and the server of a scene can still use any amount of memory themselves. Only a limit on these processes would stop that, for example a systemd scope on Linux. That is not decided yet.

### 6.3 Checks of Season 1

Four checks are stricter for Season 1. They make up **gate 2**. Gate 1 is every check from before. A new or stricter check always needs a new gate.

| | What gate 2 adds | Why |
| --- | --- | --- |
| a | **The same moment gives the same picture after one more drawn frame.** For every checkpoint, and for the moment before the flip of the neon sign, the evaluator draws other moments first, then the moment itself. It repeats this in the same way, with one more frame before it, with the moment drawn twice, and with a free camera view before it. Every call waits for the one before it and for a frame. Limit: the one of the determinism check, a largest tile difference of 1.0 | Gate 1 does not look for it, so a scene whose picture alternates or lags by one frame can pass by luck |
| b | **An error or timeout of `play()` fails the live playback check** | Gate 1 only warns, and may compare a scene that never played |
| c | **An error or timeout of the seek one frame further fails the motion check** | Gate 1 skips this comparison without a word |
| d | **Every file in the bundle belongs to the scene or to an allowed part of `three`,** whatever way it got in: by name, path, link, alias, pattern, style, worker or asset. `three` must be in `dependencies` | Gate 1 reads only the names in import statements. A path to a package that nobody declared passes |

**How (d) works.** The evaluator does not guess what Vite will do. It asks Vite.

- **A script of the evaluator runs the build,** in place of the `vite build` command and in the same way: the same Vite of the scene, the same settings, no other rights. It is outside the folder of the scene and adds one plugin. That plugin writes down every module that Vite loaded, who imported it, and every style and asset that Vite read. Only the lookups of Vite itself are left out, such as the one for the settings of a package. It is the reading function that decides this, never the name of a file. A module that Vite drops from the bundle in the end counts too.
- **This is the build that is judged and filmed,** so there is no second one, and the record always fits it. Before it, the evaluator deletes `dist/`.
- **The evaluator then looks at the real place of each file,** after all links. It must be in the folder of the scene and not in `node_modules`, or in the installed `three`. From `three`, a scene may use the library itself and the allowed addons, by any path. One allowed addon needs a helper that is not allowed itself (`MaskPass.js`, for `EffectComposer.js`), and only that addon may load it. No other importer excuses a file.
- **The installed `three` must be the published one.** The evaluator compares its content with a fixed hash, because the lock file can name any archive for it, and a scene can bring its own `node_modules`. All 26 stored installs have this hash.
- **The public folder must hold plain files and folders.** Vite copies what a link in it leads to into `dist/`, and nothing in `dist/` tells where a copy is from. So a link there fails, and the report says to put the file itself there. The folder must be in the scene, and not in a package. No stored scene has one.
- **Files that Vite does not reach** are not part of this check. For them, only gate 1 counts, which reads the names in all scripts of the folder.
- **Another build command than the one of the starter scene** runs first, and then the script builds again. Both have one time limit together, and a program that the first one leaves in the background does not use it up. If the two results differ, the scene fails, because the record says nothing about the first one. The report says so.
- **If the evaluator cannot even start the build,** for example because it cannot write its script, there is no verdict, and nothing is saved. No code of the scene has run at that point, so the scene cannot be the reason.
- **If the build ran but its record is missing or broken,** the reason can be the machine or the code of the scene, and the evaluator cannot tell which. The run is saved and does not pass. Its reason is "the files in the bundle could not be checked", not a broken rule, and the class of the failure stays open until a person decides. There is no automatic second try, because a scene must not be able to cause one. The operator can evaluate the run again if the machine was the reason. The website shows the reason without the details.
- `check --no-build` cannot do this check and prints a warning.

**What (d) cannot see.** The Vite settings of a scene are code and run in the same process as the plugin, as in every Vite build. Settings that are written to forge the record, or to paste text of a package into the output, are not found. The report warns when the settings bring plugins of their own. No stored scene does. Nor does (d) check Vite and the other installed packages, if a scene comes with its own `node_modules`, or a server that shows another folder than `dist/`. All stored scenes have the unchanged server of the starter scene. Code that was copied from a package into the folder of the scene counts as code of the scene.

**It was tested with Vite itself.** The tests build 137 small scenes with Vite 8.4.1. A forbidden package marks its code, so the output says whether the check must find it.

**All 304 stored scenes were built both ways.** 298 of them can be built, and the script and the command gave the same `dist/` for each one, byte for byte. The other 6 had failed before: 5 do not build either way, and 1 has no `realism.json`. The script takes 0.52 seconds and the command 0.63 (median). Judging the record takes 0.05 seconds, most of it for the hash of `three`.

**Measured effect.** Stored runs that had passed were built and checked again with gate 2, without film and frame rate. This is not a new evaluation: the published verdicts and scores stay.

| Check | Measured on | Runs that fail it |
| --- | --- | --- |
| a | 162 runs, every combination of scene, model and program at least once | 2, both of `r-rain-window` |
| b | the same | 0 |
| c | the same | 0 |
| d | all 231 runs | 1, a run of `r-wet-lot` that imports a file of `postprocessing` by its path |

**Both failures of (a) are real.** Drawing the same moment again and again shows it:

- One scene alternates between two pictures that differ by 74, where 1.0 is the limit. It draws the background of its glass before it moves the rain, and reads the depth of the frame before in every second frame.
- The other one shows a wrong picture right after a free camera view, 134 away from every later picture of the same moment. Its lens blur uses the depth of the frame before. Here the extra frames of (a) make an older check fail, the one before the flip of the sign.

**Three other runs fail, but not because of gate 2.** One is the unchanged starter scene. In the other two, an older check depends on the random seed of the evaluation: a free camera view of one `r-wet-lot` is sometimes too dark (it passed four of five times), and one `r-rain-window` sometimes changes too little under another seed (it passed two of five times). The other 156 pass.

**A frame that Chrome loses can fail an honest scene, in both gates.** The check of the live playback compares one picture of it with a `seek()` to the same moment. Sometimes Chrome reports that it could not copy a new picture, and the screenshot shows an older one. In 480 playbacks of one test scene on a busy machine this happened 27 times, and 3 of them failed. The picture was then the one from 0.03 to 0.08 seconds before. The 453 playbacks without a lost frame all passed. The report names a lost frame, but the check has no second try, because a scene must not be able to cause one. This was so before gate 2, and nothing is loosened here.

**From when.** The switch is `opens_at` of the season record, and there is no second one:

- A run of Suite 2.0 that starts at or after `opens_at` is judged by `gate` of the season. Every other run is judged by gate 1, also when somebody evaluates it again later.
- `opens_at` is `null`, so today nothing changes for anybody.
- The program does not start with a record whose `gate` is missing, is 1, or is newer than the program knows, or whose `opens_at` is the zero time.
- `eval.json` stores the gate as `gate_version`. Reports without it are from gate 1.

**The server never judges a run again.** It compares the gate of the report with the start time of the run. If they do not fit, it refuses the submission and says what to do. That also catches an old program in Season 1. If such a run is in the store anyway, its row has no rank (`wrong_gate`). A failure record has no gate: whatever fails gate 1 also fails gate 2.

**Two gates in one list.** Once the season is open, a list can hold rows of both gates. Then the answer has `gate_versions`, for the list, each row and each scene with a later gate than 1. The website marks each row with older scenes "Passed only the older checks", and `list --compare` prints the version. An answer with only gate 1 has none of these fields and stays as it was.

**What the authors of scenes can know.** The task prompts of Suite 2.0 are frozen and do not change.

- (b) is in every prompt: keep `play` and `seek` working. (c) follows from it.
- (a) is there only in general: "Pure deterministic function" of the seed and the time, and an identical path for `play()` and `seek()`. **No prompt says that a picture must not depend on the frames before it.**
- (d) is there only in part: only `three` in `dependencies`, and a list of allowed addons. **No prompt says that this also counts for packages that are imported by a path.**
- Every prompt tells the model to run `realism-bench check` until it passes. From the opening on, `check` applies gate 2 and names the broken rule. That is how a model learns of (a) and (d) before it is judged. `check` does not know the suite of a workspace, so it applies gate 2 to scenes of Suite 1.0 too, whose runs do not need it.
- The page "How it works" lists the four rules.

**What this cannot do.** The start time is the claim of the submitter, as for failures. A false one gets the older checks, and the mark that goes with them. A `play()` that returns a promise is not awaited, because it may end only with the film; so (b) does not see one that hangs.

**To be decided by the owner**

1. The opening time. Before that, participants should update the program, because the server refuses reports of an old one for runs of the season.
2. Whether rows of the two gates share one ranking with the mark, as here, or whether Season 1 gets a ranking of its own.
3. Whether a later suite should name (a) and (d) in its prompts.

## 7. What really ran

The runner fills two optional fields in `meta.json`:

- `usage.models_served`: tokens per model name, subagents included. The local file has the names exactly as the session logs do. It adds up to `total_tokens`. Tokens without a name in the log are counted under `unknown`. It is absent when no session log was read.
- `sandbox`: `"bwrap"` or `"none"`. Absent for older runs. It is shown, not scored.

**The server refuses a `models_served` that does not add up,** with a `400` at upload and as an invalid line in `corrections.jsonl`. Every entry needs a name and a positive number of tokens, and the sum must be `total_tokens`. The server does not fill in missing tokens; the client lists them under `unknown`. A `usage` correction without `models_served` keeps the stored entries with their old counts, so that a new total cannot hide a model.

**First: is it the run's own model?** This is decided on the name as the log has it, before any cleaning, at upload, for stored runs and for corrections. The rule has this order and fails closed:

1. A hidden name (below) is never the run's own. If the run's model is itself hidden or a placeholder, no name is.
2. A name of a vendor of section 3.2 other than the vendor of the run's public model is never its own. No route, alias or recipe changes that. This includes `openai/<model>` from a local server of another model.
3. Of the rest, the run's own names are its public model and the names it declares: producing route, recipe model and weights repository. A local server that answers as `vllm/main` needs that name as the run's route. An older run without a route has its only alias as the route. Other aliases do not count, because an upload does not carry them.

Both sides are compared without what does not make another model: the path and the provider, also in Amazon Bedrock's form for its known providers (`us.anthropic.…-v1:0`), a revision (`@…`), letter case, `[1m]`, a date (`-20260101`, `-2026-01-01`), `-latest`, `-fast`, effort suffixes, the `-tiered` marker that one harness adds, `:latest`, the routes of OpenRouter (`:free`, `:nitro`, `:floor`, `:online`) and the ending of a weights file. `.` and `-` are treated alike. A precision in an Ollama tag or a file name (`:fp16`, `.Q4_K_M.gguf`) is the same model as the name without it. Any other tag is part of the name: `:35b` is not `:235b`.

**Then: what do we show?** The run's own model has only its public name, and the tokens of all its spellings are added up under it. A name that is the run's own only because it is declared as route or weights repository shows as declared, without the path before it: a Qwen run with the route `deepseek-v4` lists `deepseek-v4`. If the cleaning below would hide it, the run's model name stands there instead, and the public answer does not tell. Of other names, one is shown only when all of it reads as a model name. Anything else becomes a hidden name, for example a name with a login, a query, a file path, or a dot that belongs to no version, weights file or Claude model of Bedrock. No tokens are lost. There are four hidden names: `hidden-anthropic`, `hidden-google` and `hidden-openai` when the name tells one vendor, and `hidden-name` for everything else, including names that only look like these four.

**A run is mixed when any name that is not its own served any of its tokens, even one.** Local runs, names nobody knows and a share of 100% are no exception. `unknown` is not a name. It holds the tokens for which the log gives none, and does not make a run mixed.

**What this cannot do.** Declared and served names both come from the uploader, so a Qwen run can declare `deepseek-v4`, or a Claude run another Claude model, and stay ranked; the run page lists the declared name with its tokens, except when it had to be hidden. It also cannot see a model that the log does not name or that an upload leaves out. In a mixed run, a login or host name that nothing marks as one, such as `alice-box/qwen4` or `alice:free`, reads as a model name and is shown.

**A vendor's name in a private path makes the run mixed.** `/home/claude/qwen4.gguf` on a Qwen run counts as Anthropic, because rule 2 sees the whole name. The operator can rename the folder, or let the server answer with a plain name such as `qwen4` (`--served-model-name` in vLLM, `--alias` in llama.cpp), and run again.

**When the vendor of a hidden name is unknown,** any vendor could have served the run, so no judge on the panel counts. The run has no valid judgement: the judge's part of Visual Craft is 0, `score_high` shows the ceiling and `judge_status` stays `pending` (section 3.3). The row has no rank anyway, because the run is mixed.

A row with a mixed run is labelled `mixed_models`, keeps its score, has no rank and cannot win a category. The scene and the run page carry the same label. A run without `models_served` is unknown and ranks as before.

## 8. Order of work

1. This document, the season record with its judge panel, version selection and `list --compare`.
2. Corrections and energy.
3. Failure records, their pinning rule and `received_at`.
4. `models_served`, the mixed label and `sandbox`.
5. The website. It treats any version other than v2.2 as the old Suite 1.0 layout, so it had to be updated before the default changed.
