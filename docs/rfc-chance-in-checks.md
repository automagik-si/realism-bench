# RFC: Chance in the Checks

- **Status:** Proposed. This change is only this document. No check, limit or rule changes with it.
- **Date:** 2026-12-24
- **Scope:** two places where luck decides whether an honest scene passes. Published results and the points of scoring v2.3 stay as they are. Whatever is chosen here counts from Season 1 on at the earliest. B1 would need a new gate and small changes to the v2.3 RFC (section 3).

## 1. Short answer

| Source of luck | How big it is | Recommendation |
| --- | --- | --- |
| **A. Chrome loses a drawn frame** | Only on software graphics: 18 of 60 whole checks lost a frame, 1 of 60 failed by it. On a graphics card: 0 lost in more than 24,000 frames | **A1:** start Chrome without one flag. 0 of 60 checks lost a frame then |
| **B. One random seed decides** | At least 10 of 231 passed scenes could fail with another seed. If all 231 were judged once more with new seeds, about 1 would fail | **B1:** five seeds instead of one, drawn once and saved first; 3 of 5 must pass. Then about 0.2 would fail |

All stored evaluations that name their graphics ran on a card (285 of 289), so source A is mostly a problem for CI and for people without a card. Source B concerns everyone.

## 2. Source A: lost frames

With an antialiased WebGL canvas, Chrome copies each drawn frame into the buffer that it shows. Sometimes this copy fails with the message `glBlitFramebuffer: Blit feedback loop`, and the canvas keeps its previous picture. The scene did nothing wrong. This happens in gate 1 (today) and in gate 2 (Season 1). Gate 2 takes 20 to 25 more pictures with the same number of repeats, so it is a little more exposed.

### What a lost frame does today

| Where | Result |
| --- | --- |
| Checks that can repeat a step (checkpoints, free camera, repeatability, reload and others) | The step is drawn again, at most 5 times for all checks together. The sixth loss ends the checks: **the run fails** with "Chrome lost too many frames" |
| Live playback against seek | No repeat. If the pictures then differ, **the run fails**. If not, it passes |
| Film | 8 repeats, then there is no film. The run stays passed |
| Frame rate | No effect, it takes no pictures |

A lost frame alone never gives "not evaluated". Only if the repeats take longer than the time limit of the step, and the machine is then measured as too slow, the run is not evaluated. The message is also no proof of a wrong picture: 25 of 39 pictures with a message in the free camera were right, because a later frame had already repaired them.

### Measured

Chrome 159, one Linux server, at most 6 CPUs. Other work ran at the same time (load 5 to 37).

| Software graphics (llvmpipe) | With the flag, as today | Without it |
| --- | --- | --- |
| Whole checks (gate 2) of the starter scene that lost a frame | 18 of 60 | 0 of 60 |
| ... that failed by it | 1 of 60 | 0 of 60 |
| A stored scene, free camera: lost / drawn frames | 34 / 5,764 | 0 / 5,075 |
| The same scene, live playback | 2 / 5,464 | 0 / 4,957 |
| Test page with a costly picture | 30 / 7,424 | 0 / 7,718 |

The flag is `--enable-features=Vulkan`. It makes Chrome put its own window together with Vulkan. The evaluator sets it only on Linux, and not with `REALISM_BENCH_SW_GL=1`. Git does not say why it was added.

- **Graphics card, with the flag:** 0 lost in 10,802 pictures, 8,193 playback frames and 5,977 free camera frames. 20 stored scenes passed the whole checks again.
- **CI:** 2 of 108 whole checks failed by a lost frame in the playback since lost frames are recognised (54 runs of one test).
- **Scene:** frames are lost while a scene draws all the time (free camera and playback). None was lost in 768 pictures after a seek. A page that only clears the canvas lost none, a page with a costly picture did.
- **Load:** no clear effect. 30 checks while the server was busy had 12 messages and no failure, 30 while it was quieter had 6 messages and 1 failure. 2 or 6 CPUs made no difference (4 and 3 lost in 60 s).
- **How the picture is taken:** not the cause. Without any pictures the test page lost 38 of 7,917 frames.
- **Other ways to stop it:** no antialiasing (0 of 5,754), or Chrome's graphics code in its main process (0 of 5,582).
- **The estimate in the code is too low.** It says that 110 runs never lost more than 2 frames. CI has since seen a run with at least 6.

### Supposed, not proven

The copy and the window seem to share a state that gets out of step when both use Vulkan. This fits the message and all variants above, but we did not find the faulty line in Chrome. We also could not repeat the CI run with 6 or more losses.

### Options

| | A1. Start Chrome without the flag | A2. Play again | A3. "Not evaluated" |
| --- | --- | --- | --- |
| **What** | No flag for the Chrome that takes pictures. The Chrome that measures the frame rate keeps it, and so do scenes that use WebGPU | If Chrome reports a loss in the playback, throw this playback away, **whatever it shows**, and play again, at most 3 playbacks in all | If lost frames are the only reason to fail, save no verdict and evaluate again with the same seed, a limited number of times |
| **Honest scenes** | Lost none in 60 checks | With 11 of 60 playbacks hit, three in a row are hit in about 0.6% | No wrong failure, but some scenes wait |
| **Cheating** | No new way | A scene can cause the message itself and get up to 3 tries. Throwing away every hit playback, good or bad, keeps this fair | A scene can cause the message to avoid a verdict. It needs the limit |
| **Time** | None | One more playback (4 to 5 s) in about 1 of 5 checks on software graphics (11 of 60) | A whole evaluation |
| **Published results** | None change | None change | None change |

**Recommendation: A1.** It removes the cause, and it changes no rule. The repeats and the messages stay, so we would notice if frames still got lost. If that happens, add A2.

What A1 costs:

- **WebGPU needs the flag.** Without it a WebGPU page got no working canvas on the card, and none of the other flags we tried helped. So the evaluator starts Chrome without the flag and, if the page asks for WebGPU, once more with it. What the first start reported still counts. `hooks.js` now reports WebGPU only when Chrome offers an adapter. In our test it did, but it may not on every machine, so the hook must report the request itself. That is a small change. None of the 289 stored evaluations used WebGPU. The WebGPU tests need the flag too.
- **The pictures stay the same.** On software graphics 30 of 30 were identical. On the card, with 12 scenes that repeat exactly, 176 of 185 were identical and 9 differed by at most 0.009 (the strictest limit is 1.0). Two more scenes do not repeat their free camera pictures with any setting.
- **The frame rate** on the card was about 4% lower at the median without the flag. This is why the Chrome that measures it keeps the flag.

## 3. Source B: the seed

The free camera is not random: it uses four fixed views at fixed times. Only the **seed** is random. It is drawn after the agent has finished, and it changes what the scene shows, for example how dark the view backwards is. If that view is close to a limit, the seed decides.

### Measured

**Stored pictures of all 231 passed scenes.** Smallest value of each scene, compared with its limit:

| Less than | 1.1 times the limit | 1.25 times | 1.5 times | 2 times |
| --- | --- | --- | --- | --- |
| Scenes | 8 | 12 | 17 | 42 |

In 41 of the 42 it is the same check: the contrast of a free view (at least 3.5), nearly always backwards or from above. A value near the limit is not always luck: some scenes have the same one with every seed.

**New seeds:**

| Scenes | Seeds | Result |
| --- | --- | --- |
| Random sample of 60 passed scenes | 3 each | 0 of 180 seeds fail |
| The other 35 passed scenes below 2 times a limit | 3 each | 2 of 105 seeds fail, both of one scene |
| 25 of these 95 scenes, those with the smallest margins | 40 more each | **8 can fail.** Contrast: 9, 7, 6, 4, 2 and 1 of 40 seeds. "Another seed must change the picture": 27% and 9% of the pairs of seeds |
| The remaining 136 passed scenes, only the checkpoint, the sign and the effect of the seed | 5 each, then 40 more for 2 scenes | **2 more can fail.** "Another seed must change the picture": 6% and 4% of the pairs |
| 6 scenes that failed such a check | 40 each | 1 is a coin toss (20 of 40 pass). The other 5 fail with nearly every seed |

So every passed scene was tried with new seeds, but the free views only of 95 scenes: all 42 below 2 times a limit, and 53 others. The stored pictures do not show how much the seed changes a scene, so they could not warn of the last 2. Together the 10 scenes give **about 1.2 expected failures** if all passed scenes were judged once more with new seeds. There may be a few more such scenes (section 4). The same seed again gives the same result: 20 of 20.

Two things make it worse:

- **`realism-bench check` does not warn.** It uses the same seed every time, and it does not say how close a value is to its limit. The task text does not name the contrast limit either. A model can finish with a scene that passes by a hair and not know it.
- **A new seed can be had by stopping.** A first evaluation that ends without a verdict saves nothing, so the next one draws another seed. This is from reading the code; we did not look for runs that did it.

### Options

| | B1. Five seeds, 3 must pass | B2. A fixed, public set of seeds | B3. Only `check` tries more seeds |
| --- | --- | --- | --- |
| **What** | See below | The same five seeds for every scene | `check` tries five seeds and shows how close each value is. The verdict still uses one seed |
| **Honest scenes** | Expected failures fall from 1.2 to about 0.2. A scene that fails with fewer than half of its seeds passes more often than today, one that fails with more than half passes less often | No luck between two evaluations | Models can repair a weak view in time. How often they do is not measured |
| **Cheating** | Harder: a trick must work with most of five unknown seeds. Saved seeds keep honest runs from getting new ones by a stop. They do not bind a submitter who deletes the file | **Easier:** a scene can be tuned for the known seeds, or look different only for them | As today. Stopping still brings a new seed |
| **Time** | 40 to 70 s more on a card (4 scenes), 25 to 65 s on software graphics (2 scenes), so 10 to 17 s and 6 to 16 s per seed. The checks without build and film take about 27 s now | The same | The same, in `check` only |
| **Published results** | None, as long as nothing is evaluated again. If it were, 11 known scenes could change: the 10, and the failed coin toss | The same | None |

A secret set of seeds for a season is no real option: everyone runs the evaluator on their own machine and could read it. Seeds made from the hash of the build are none either: a model could change a comment until the seeds suit it.

**Recommendation: B1, with the `check` of B3 as a part of it:**

1. **Seeds.** Draw five after the agent has finished and **save them before the evaluation starts**. A stopped or repeated evaluation uses the same five. If the run already has a report with one seed, that one stays the first of the five.
2. **3 of 5.** A seed passes if all its pictures reach the limits of today: the checkpoints are not blank, the free views have enough contrast and differ from the checkpoint and from each other, and the switched sign changes the picture. At least 3 of the 5 seeds must pass. There is one result per seed, not one per check.
3. **"Another seed must change the picture"** compares the middle checkpoint of all 10 pairs of the five seeds. At least 5 of the 10 pairs must reach the limit of today (1% of the tiles).
4. **Strict with the first seed, as today:** camera path, motion, repeatability with the extra frames of gate 2, the same picture before the switch of the sign, reload, and playback. The first seed decides them even if it is one of the two that may fail in point 2.
5. **Strict with every seed:** the page loads, every step works, and the camera is where it was set. One console or page error, forbidden call or forbidden request with any seed fails the run at once. A step that gets no answer in time is treated as today: the machine is measured first. In our tests no step failed in about 2,300 page loads.
6. **What is shown:** pictures, film and frame rate come from the first seed, in the saved order, that passed point 2. The report names this seed and lists all five.
7. **`check`** does the same with its own seeds and shows how close each value is to its limit.

Why 3 of 5, calculated for new, independent seeds:

| Expected failures among the passed scenes | 1 seed (today) | 2 of 3 | **3 of 5** | 4 of 7 | All 3 | Any of 3 |
| --- | --- | --- | --- | --- | --- | --- |
| Contrast, with the shares as measured | 0.73 | 0.31 | **0.16** | 0.09 | 1.85 | 0.02 |
| Contrast, if we allow for only 40 seeds per scene | 0.78 | 0.37 | **0.21** | 0.14 | 1.94 | 0.03 |
| "Another seed must change the picture", half of the pairs | 0.46 | 0.14 | **0.06** | 0.03 | | |
| More time on a card | | 20 to 35 s | **40 to 70 s** | 60 to 105 s | | |

The first two rows are a binomial calculation and its average over the shares that fit the data (Jeffreys prior). The third counts all groups of the measured seeds. **With only 40 seeds per scene, the total for 3 of 5 is about 0.2, but anything from 0.1 to 0.5 fits the data.**

3 of 5 stays our choice. 2 of 3 costs half the time and leaves twice the failures (almost 0.5). 4 of 7 would save about 0.1 more failures in 231 scenes, for 20 to 35 s more in every evaluation. "All 3" makes the luck worse. "Any of 3" lets a scene through that is bad with most seeds.

**No number of seeds helps a scene exactly at the limit.** The failed coin toss stays one under every rule that asks for a majority.

**A1 should come before B1.** Five seeds mean about five times as many free camera pictures, and on software graphics the 5 repeats could run out. The limit would then have to grow with the seeds.

### What B1 means for gates and failure records

- **B1 is not stricter than gates 1 and 2.** A scene can fail with one seed and pass 3 of 5. So it cannot be a quiet change of gate 2, which the program already has with one seed. It would be **gate 3**: the four rules of gate 2 and the five seeds. A1 changes no check and needs no new gate.
- **It must be ready before Season 1 opens.** The season record has one gate and one opening time. If the season opens with gate 2, B1 waits for the next season.
- **Failure records need a gate.** Today they have none, because whatever fails gate 1 also fails gate 2 ([v2.3 RFC, section 6.3](rfc-v2.3-scoring-evidence.md#63-checks-of-season-1)). With B1 this is no longer true: an old program could fail a scene with one seed, and from Season 1 on the record would hold the first attempt at 0 points.
- **The simplest safe rule** is the one that passed runs already have. The program writes into the record the gate of the report, or, without an evaluation, the gate that the start time of the run asks for. No gate counts as gate 1. If the gate does not fit the start time, the server refuses the record and asks for a new evaluation with the current program. In the operator's own store, a failed report of the wrong gate counts as "no verdict yet". Records of runs from before the opening stay valid, and they never take a scene.
- **The v2.3 RFC changes** in sections 3.4 (gate 3), 6 and 6.3 (failure records, new checks) and 6.2 (the folder of a run without a verdict now holds its seeds). So does the page "How it works".

### Related proposal: a stopped evaluation

**A run whose evaluation was stopped is evaluated again with the same scene. It is never replaced by a new attempt of the model.** From Season 1 on, such a first attempt already holds its scene until it has a verdict (v2.3 RFC, section 6.2). The proposal adds that we never discard one. It can be decided without B1, but only saved seeds stop a new draw. Like the saved seeds, it binds only the runs we make ourselves.

## 4. What stays unknown

- Why Chrome's copy fails, and whether a later Chrome fixes it.
- Other graphics cards, drivers and systems. We had one AMD card and one software renderer. SwiftShader gave no WebGL in our tests.
- Whether scenes that use WebGPU lose frames. With the flag, our WebGPU test page showed wrong pictures on software graphics (100 of 100) and right ones on the card (100 of 100). One page is not enough to judge scenes.
- How the free views of the 136 other passed scenes behave with new seeds. In their stored pictures they are at least 2 times above the limits. 53 random scenes like them had no failure with 3 seeds each. So scenes that fail often are probably rare among them (fewer than 1 in 18), but scenes that fail now and then could have been missed. A test with 3 seeds each would take about 45 minutes.
- Whether scenes of Season 1 will be as near to the limits. Other models may write other scenes.
- How often models would repair a weak view if `check` showed it.

## 5. Decisions for the owner

1. A1, A2, A3 or nothing? A1 changes no rule. For runs it would start with Season 1, by the same start time as the gate. CI could use it earlier, to stop the false alarms.
2. B1, B2, B3 or nothing? B1 means gate 3, and it must be ready before Season 1 opens. Should the opening wait for it, or does B1 wait for the next season? B3 also needs a common start: a `check` that says more helps new runs, but not those already on the board.
3. If B1: 3 of 5, or 4 of 7 for more time? And do failure records carry their gate, as proposed?
4. Is a run with a stopped evaluation always evaluated again, and never replaced by a new attempt?
