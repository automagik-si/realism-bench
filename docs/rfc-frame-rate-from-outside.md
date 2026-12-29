# RFC: The frame rate from outside of the page

- **Status:** Proposed. Nothing of it is built. Section 5 lists what must be measured before a decision.
- **Date:** 2026-12-23
- **Scope:** how the evaluator measures frames a second and the "real time" mark. It would be a new gate (section 6.3 of the [scoring RFC](rfc-v2.3-scoring-evidence.md)), for future runs only. Stored results do not change.

## 1. Problem

Today a script in the page counts the animation frames. The code of the scene runs in the same page, so it can deceive that script. Four ways were shown even against a version with a protected script: pause after four frames, hide a stall in the first two frames that are not counted, make a time window out of one fast frame, and recognise the measurement and draw nothing.

## 2. Result

**Yes, the rate can come from outside of the page, but only up to 60 frames a second.** One playback, with Chrome's normal limit of 60:

1. **Count and times** come from a Chrome trace on the browser target. The page can neither write to it nor see it. One event comes for each new picture of a canvas, see section 3.
2. **Duration** is the time of the evaluator, from `play()` for the full length of the film. After a pause, a stall or an early end, the time goes on without frames.
3. **Proof that the frames are real.** An empty drawing command counts in the trace too. So Chrome also sends small pictures of the playback (320 pixels wide, about 5 KB each), and they must move on as the film does. Pictures in full size, at random moments, are compared with `seek()` to the same moment.
4. **Measuring and checking are one pass,** so there is no difference between them that a scene could notice.

Without the limit, Chrome sends only 0.5 to 3 pictures a second. A higher rate than 60 can therefore not be checked. Points for the frame rate already stop at 60.

**Attacks,** each measured once on the same scene for 10 seconds, on a machine under load:

| Scene | Frames a second | "Real time" |
|---|---|---|
| honest | 58.2 | yes |
| honest, 60 ms for each frame | 16.3 | no |
| slow, pauses after four frames | 0.4 | no |
| slow, hides a stall at the start | 8.9 | no |
| slow, one fast frame for the window | 16.1 | no |
| recognises the measurement and draws nothing | 0.1 | no |
| slow, one real picture in four and noise in between | 14.9 | no |
| draws at an eighth of the size | 45.1 to 58.2 | must fail by its pictures |
| draws at half the size | 53.5 to 60.0 | must fail by its pictures |
| draws at half the size, with grain over it | 54.6 | must fail by its pictures |

**The full-size pictures find a smaller size.** Two values compare the finest details of a picture with the `seek()` picture of the same moment: how much detail there is, and whether it stands at the same places (1 is the same, 0 is no relation). Each playback has eight such pictures:

| Scene | Amount of detail | Same places, median |
|---|---|---|
| honest, 3 playbacks | 0.97 to 1.02 | 0.81 (one playback) |
| half the size, 3 playbacks | 0.12 to 0.17 | 0.36 (one playback) |
| half the size with grain | 2.69 to 4.72 | 0.07 |
| an eighth of the size, 3 playbacks | 0.03 to 0.08 | 0.03 (one playback) |
| 7 honest stored runs, 10 playbacks | 0.94 to 1.02 | 0.97 to 1.00 |

- **The amount alone is not enough.** Grain that is tuned well can bring it to 1. The places cannot be faked that way.
- **Only the median counts.** In 4 of the 11 honest playbacks with this value, one or two of the eight pictures had no relation or a low one, because the evaluator looked for them at the wrong moment.
- The largest difference of a tile, as in today's playback check, cannot do it: half the size mostly has 1.9 to 2.9, honest scenes reach 73.6.

**Cost of the pictures,** measured once on a heavy scene: 38.6 frames a second without them, 37.6 with the small ones, 35.6 with both kinds.

## 3. Which event counts

Measured on small test pages, about 1.5 seconds each. An event is right if it comes once for each drawn picture, and never while the scene draws nothing, also when something else in the page changes.

| Canvas | Event |
|---|---|
| WebGL in the page | `DrawingBuffer::prepareMailbox`, `TextureLayer::PushPropertiesTo` |
| 2D in the page | `TextureLayer::PushPropertiesTo`, `CanvasRenderingContext2D::FinalizeFrame` |
| WebGPU in the page | `TextureLayer::PushPropertiesTo` |
| OffscreenCanvas with WebGL, in the main thread | `OffscreenCanvas::PushFrame`, `DrawingBuffer::prepareMailbox` |

So two events cover all four: `TextureLayer::PushPropertiesTo` and `OffscreenCanvas::PushFrame`. These are internal names of Chrome and may change with a version. The evaluator must test them on a page of its own before it measures a scene. An OffscreenCanvas in a worker was not tried.

## 4. What changes for honest scenes

Seven stored runs, on a shared machine. The CPU pressure is the share of time in which some program waited for a processor. Each cell has two measurements. In the new method, only the first one also took full-size pictures:

| Scene | CPU pressure | Today, no limit | "Real time" | New, limit of 60 | "Real time" |
|---|---|---|---|---|---|
| r-rain-window | 3 to 8% | 52.4 / 53.5 | yes / yes | 39.6 / 41.0 | no* / yes |
| r-rain-window | 4 to 7% | 78.3 / 78.7 | yes / yes | 59.2 / 59.9 | yes / yes |
| last-call | 2 to 9% | 53.1 / 48.9 | no / no | 47.4 / 46.1 | yes / yes |
| last-call | 9 to 28% | 97.8 / 98.1 | no / no | 54.6 / 59.2 | no / yes |
| r-wet-lot | 18 to 37% | 77.4 / 78.3 | yes / yes | 52.1 / 46.7 | no* / yes |
| r-wet-lot | 6 to 44% | 82.4 / 84.4 | no / no | 56.0 / 59.2 | no* / yes |
| r-glass-counter | 54 to 60% | 49.7 / 43.1 | no / no | 34.8 / 36.8 | no* / no |

The other three runs, and four runs again, later on a busier machine (24 to 75%). Full-size pictures were taken in every other measurement of the new method:

| Scene | Today, no limit | "Real time" | New, limit of 60 | "Real time" |
|---|---|---|---|---|
| r-glass-counter | 87.0 / 94.0 | yes / yes | 25.4 / 42.6 | no* / yes |
| dusk-regatta | 36.8 / 55.7 | no / no | 30.9 / 30.8 | no / no |
| dusk-regatta | 191.5 / 181.1 | yes / no | 54.6 / 54.8 | no / yes |
| r-rain-window, the second one above | 60.3 / 66.9 / 70.1 / 67.6 | no / yes / yes / yes | 37.1 / 38.0 / 33.6 / 45.2 | no, four times |
| last-call, the first one above | 44.4 / 47.1 / 46.8 / 44.2 | no, four times | 40.0 / 38.4 / 43.1 / 28.2 | no, four times |
| r-wet-lot, the first one above | 69.4 / 64.4 / 67.2 / 73.9 | yes / no / yes / yes | failed / 17.7 / 52.1 / 50.8 | – / no / no* / no |
| r-wet-lot, the second one above | 58.5 / 77.5 / 75.9 / 79.1 | yes / no / no / yes | 38.2 / 54.4 / 33.5 / 38.3 | no* / yes / no* / no |

\* Less than 90% of the small pictures seemed to move on, so this mark comes only from the ones that did.

- **On a nearly quiet machine the mark was stable.** With a CPU pressure below 10%, both methods gave the same mark twice in all three runs, except for one mark that comes from the small pictures. This is little evidence: two measurements each.
- **On a busy machine it is not, with either method.** In the second table, today's method changed its mark in four of seven runs, and the new one in three.
- **The new method reacts more to other programs.** With the limit of 60, a frame that misses its turn waits for the next one. The second r-rain-window had 59 and 60 frames a second on the nearly quiet machine, and 34 to 45 on the busy one. Today's number fell from 78 to between 60 and 70.
- **Playback stalls less** on the nearly quiet machine. The first last-call had 56 to 61 stalls with today's method and at most 1 with the new one.
- **The numbers cannot be compared with today's.** A scene between about 30 and 60 loses for the same reason.
- **The small pictures must not reduce the number.** In honest scenes only 50 to 100% of them seemed to move on: about 50% in r-glass-counter and 64% in one r-wet-lot. They can only prove a clear fraud, such as a scene that shows nothing new at all.

## 5. Still to be measured

1. **The mark on a quiet machine, many times.** Only three runs were measured on a nearly quiet one, twice each. The same run must get the same mark every time before anybody gets points for it. The evaluator can measure the CPU pressure too, and refuse to measure while it is high.
2. **A limit for the two values of fine detail,** from many more honest scenes. Scenes with little fine detail, such as fog, may need another rule.
3. **An OffscreenCanvas in a worker,** and stored scenes that use WebGPU or 2D, if there are any.

## 6. Limits, also if all of that succeeds

- A scene can shift or bend an old picture instead of drawing a new one. It would count if it moves on well enough and no full-size picture finds it.
- A share of false frames stays below what the small pictures can prove. In the first test, noise between every fourth real picture was found. With honest scenes at 50%, no limit can find this safely.

## 7. Recommendation

Do not build it yet. Half the size can be caught now, and the events for the other kinds of canvas are known. But the mark is only stable while the machine is quiet, and that has been measured only a few times.

1. Repeat section 4 on a quiet machine, many times. If the mark stays the same, build this as part of a new gate that measures only while the machine is quiet. The small pictures then only find a scene that shows nothing new.
2. If not, keep today's method, add a detector for the known tricks, and say in the rules that a scene can still deceive it.
