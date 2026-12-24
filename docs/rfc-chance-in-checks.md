# RFC: Chance in the Checks

- **Status:** Proposed. This change is only this document. No check, limit or rule changes with it.
- **Date:** 2026-12-24
- **Scope:** two places where luck decides whether an honest scene passes. Published results and scoring v2.3 stay as they are. Whatever is chosen here counts from Season 1 on at the earliest.

## 1. Short answer

| Source of luck | How big it is | Recommendation |
| --- | --- | --- |
| **A. Chrome loses a drawn frame** | Only on software graphics: 18 of 60 whole checks lost a frame, 1 of 60 failed by it. On a graphics card: 0 lost in more than 24,000 frames | **A1:** start Chrome without one flag. 0 of 60 checks lost a frame then |
| **B. One random seed decides** | At least 8 of 231 passed scenes could fail with another seed. If all 231 were judged once more with new seeds, about 1 would fail | **B1:** five seeds instead of one, drawn once and saved first; 3 of 5 must pass |

All stored evaluations that name their graphics ran on a card (285 of 289), so source A is mostly a problem for CI and for people without a card. Source B concerns everyone.

## 2. Source A: lost frames

With an antialiased WebGL canvas, Chrome copies each drawn frame into the buffer that it shows. Sometimes this copy fails with the message `glBlitFramebuffer: Blit feedback loop`, and the canvas keeps its previous picture. The scene did nothing wrong. All of this is the same in gate 1 (today) and gate 2 (Season 1).

### What a lost frame does today

| Where | Result |
| --- | --- |
| Checks that can repeat a step (checkpoints, free camera, repeatability, reload and others) | The step is drawn again, at most 5 times for all checks together. The sixth loss ends the checks: **the run fails** with "Chrome lost too many frames" |
| Live playback against seek | No repeat. If the pictures then differ, **the run fails**. If not, it passes |
| Film | 8 repeats, then there is no film. The run stays passed |
| Frame rate | No effect, it takes no pictures |

"Not evaluated" never happens because of a lost frame. The message is also no proof of a wrong picture: 25 of 39 pictures with a message in the free camera were right, because a later frame had already repaired them.

### Measured

Chrome 159, one Linux server, at most 6 CPUs. Other work ran at the same time (load 5 to 37).

| Software graphics (llvmpipe) | With the flag, as today | Without it |
| --- | --- | --- |
| Whole checks of the starter scene that lost a frame | 18 of 60 | 0 of 60 |
| ... that failed by it | 1 of 60 | 0 of 60 |
| A stored scene, free camera: lost / drawn frames | 34 / 5,764 | 0 / 5,075 |
| The same scene, live playback | 2 / 5,464 | 0 / 4,957 |
| Test page with a costly picture | 30 / 7,424 | 0 / 7,718 |

The flag is `--enable-features=Vulkan`. It makes Chrome put its own window together with Vulkan. Git does not say why it was added.

- **Graphics card, with the flag:** 0 lost in 10,802 pictures, 8,193 playback frames and 5,977 free camera frames. 20 stored scenes passed the whole checks again.
- **CI:** 2 of 108 whole checks failed by a lost frame in the playback since lost frames are recognised (54 runs of one test).
- **Scene:** frames are lost while a scene draws all the time (free camera and playback). None was lost in 768 pictures after a seek. A page that only clears the canvas lost none, a page with a costly picture did.
- **Load:** no clear effect. The 30 checks on a busy server had 12 messages and no failure, the 30 on a quieter one had 6 messages and 1 failure. 2 or 6 CPUs made no difference (4 and 3 lost in 60 s).
- **How the picture is taken:** not the cause. Without any pictures the test page lost 38 of 7,917 frames.
- **Other ways to stop it:** no antialiasing (0 of 5,754), or Chrome's graphics code in its main process (0 of 5,582).
- **The estimate in the code is too low.** It says that 110 runs never lost more than 2 frames. CI has since seen a run with at least 6.

### Supposed, not proven

The copy and the window seem to share a state that gets out of step when both use Vulkan. This fits the message and all variants above, but we did not find the faulty line in Chrome. We also could not repeat the CI run with 6 or more losses.

### Options

| | A1. Start Chrome without the flag | A2. Play again | A3. "Not evaluated" |
| --- | --- | --- | --- |
| **What** | No flag for the Chrome that takes pictures. The Chrome that measures the frame rate keeps it, and so do scenes that use WebGPU | If Chrome reports a loss in the playback, throw this playback away, **whatever it shows**, and play again, at most 3 times | If lost frames are the only reason to fail, save no verdict and evaluate again with the same seed, a limited number of times |
| **Honest scenes** | Lost none in 60 checks | With 11 of 60 playbacks hit, three in a row are hit in about 0.6% | No wrong failure, but some scenes wait |
| **Cheating** | No new way | A scene can cause the message itself and get up to 3 tries. Throwing away every hit playback, good or bad, keeps this fair | A scene can cause the message to avoid a verdict. It needs the limit |
| **Time** | None | One more playback (4 to 5 s) in about 1 of 5 checks on software graphics (11 of 60) | A whole evaluation |
| **Published results** | None change | None change | None change |

**Recommendation: A1.** It removes the cause, and it changes no rule. The repeats and the messages stay, so we would notice if frames still got lost. If that happens, add A2.

What A1 costs:

- **WebGPU needs the flag.** Without it a WebGPU page got no working canvas on the card, and none of the other flags we tried helped. So the evaluator starts Chrome without the flag and, if the page asks for WebGPU, once more with it. None of the 289 stored evaluations used WebGPU. The WebGPU tests need the flag too.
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
| 25 passed scenes near a limit | 40 each | **8 can fail.** Contrast: 9, 7, 6, 4, 2 and 1 of 40 seeds. "Another seed must change the picture": 27% and 9% of the pairs of seeds |
| 6 scenes that failed such a check | 40 each | 1 is a coin toss (20 of 40 pass). The other 5 fail with nearly every seed |

Together the 8 scenes give **about 1.1 expected failures** if all passed scenes were judged once more with new seeds. There may be a few more such scenes, because most were tried with three new seeds or none (section 4). The same seed again gives the same result: 20 of 20.

Two things make it worse:

- **`realism-bench check` does not warn.** It uses the same seed every time, and it does not say how close a value is to its limit. The task text does not name the contrast limit either. A model can finish with a scene that passes by a hair and not know it.
- **A new seed can be had by stopping.** An evaluation that ends without a verdict saves nothing, so the next one draws another seed. This is from reading the code; we did not look for runs that did it.

### Options

| | B1. Five seeds, 3 must pass | B2. A fixed, public set of seeds | B3. Only `check` tries more seeds |
| --- | --- | --- | --- |
| **What** | See below | The same five seeds for every scene | `check` tries five seeds and shows how close each value is. The verdict still uses one seed |
| **Honest scenes** | Expected failures fall from 1.1 to about 0.2 | No luck between two evaluations | Models can repair a weak view in time. How often they do is not measured |
| **Cheating** | Harder: a trick must work with most of five unknown seeds, and stopping brings no new ones | **Easier:** a scene can be tuned for the known seeds, or look different only for them | As today. Stopping still brings a new seed |
| **Time** | 40 to 70 s more on a card (4 scenes), 25 to 65 s on software graphics (2 scenes). The checks without build and film take about 27 s now | The same | The same, in `check` only |
| **Published results** | None, as long as nothing is evaluated again. If it were, 9 known scenes could change: the 8, and the failed coin toss | The same | None |

A secret set of seeds for a season is no real option: everyone runs the evaluator on their own machine and could read it. Seeds made from the hash of the build are none either: a model could change a comment until the seeds suit it.

**Recommendation: B1, with the `check` of B3 as a part of it:**

1. Draw five seeds after the agent has finished and **save them before the evaluation starts**. A stopped or repeated evaluation uses the same five.
2. Each check that depends on the seed passes if at least **3 of 5** seeds pass it.
3. "Another seed must change the picture" compares all 10 pairs of the five seeds, and the median must reach the limit of today.
4. The checks that do not depend on luck (camera path, repeatability, reload, playback) stay as strict as today, with the first seed.
5. `check` does the same with its own seeds and shows how close each value is to its limit.

Why 3 of 5, calculated from the measured seeds for the contrast check:

| Rule | 1 seed (today) | 2 of 3 | **3 of 5** | 4 of 7 | All 3 | Any of 3 |
| --- | --- | --- | --- | --- | --- | --- |
| Expected failures among the passed scenes | 0.73 | 0.28 | **0.12** | 0.05 | 1.89 | 0.01 |

"All 3" makes the luck worse. "Any of 3" lets a scene through that is bad with most seeds. The second check falls from 0.36 to 0.06 with five seeds.

B1 is a changed check, so it needs a new gate version ([section 6.3 of the v2.3 RFC](rfc-v2.3-scoring-evidence.md#63-checks-of-season-1)). A1 needs none.

**No number of seeds helps a scene exactly at the limit.** The failed coin toss stays one under every rule that asks for a majority.

**A1 should come before B1.** Five seeds mean about five times as many free camera pictures, and on software graphics the 5 repeats could run out.

## 4. What stays unknown

- Why Chrome's copy fails, and whether a later Chrome fixes it.
- Other graphics cards, drivers and systems. We had one AMD card and one software renderer. SwiftShader gave no WebGL in our tests.
- Whether scenes that use WebGPU lose frames. With the flag, our WebGPU test page showed wrong pictures on software graphics (100 of 100) and right ones on the card (100 of 100). One page is not enough to judge scenes.
- How 136 passed scenes behave with another seed: we have only their stored one. All their values are at least twice the limit. 53 random scenes like them had no failure in 159 seeds, so the chance to fail is probably below 2% per seed on average, but not zero.
- Whether scenes of Season 1 will be as near to the limits. Other models may write other scenes.
- How often models would repair a weak view if `check` showed it.

## 5. Decisions for the owner

1. A1, A2, A3 or nothing? A1 changes no rule. For runs it would start with Season 1. CI alone could use it earlier, to stop the false alarms.
2. B1, B2, B3 or nothing, from Season 1 on? B3 also needs a common start: a `check` that says more helps new runs, but not those already on the board.
