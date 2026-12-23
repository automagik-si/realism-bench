# RFC: The frame rate from outside of the page

- **Status:** Proposed. Nothing of it is built. Section 4 lists what must be measured before a decision.
- **Date:** 2026-12-23
- **Scope:** how the evaluator measures frames a second and the "real time" mark. It would be a new gate (section 6.3 of the [scoring RFC](rfc-v2.3-scoring-evidence.md)), for future runs only. Stored results do not change.

## 1. Problem

Today a script in the page counts the animation frames. The code of the scene runs in the same page, so it can deceive that script. Four ways were shown even against a version with a protected script: pause after four frames, hide a stall in the first two frames that are not counted, make a time window out of one fast frame, and recognise the measurement and draw nothing.

## 2. Result

**Yes, the rate can come from outside of the page, but only up to 60 frames a second.** One playback, with Chrome's normal limit of 60:

1. **Count and times** come from a Chrome trace on the browser target. The page can neither write to it nor see it. The event `DrawingBuffer::prepareMailbox` comes once for each new WebGL picture.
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
| draws at an eighth of the size | 58.2, but the full-size pictures differ: 5.8 to 7.1, honest 0.6 to 1.5 | must fail, limit open |
| **draws at half the size** | **56.8, the pictures differ by 1.1 to 2.4. The limit of today's playback check, 4.0, does not catch it** | **open** |

**Cost of the pictures,** measured once on a heavy scene: 38.6 frames a second without them, 37.6 with the small ones, 35.6 with both kinds.

## 3. What changes for honest scenes

Seven stored runs, on a shared machine under changing load. Each cell has two measurements. In the new method, only the first one also took full-size pictures:

| Scene | Today, no limit | "Real time" | New, limit of 60 | "Real time" |
|---|---|---|---|---|
| r-rain-window | 52.4 / 53.5 | yes / yes | 39.6 / 41.0 | no / yes |
| r-rain-window | 78.3 / 78.7 | yes / yes | 59.2 / 59.9 | yes / yes |
| last-call | 53.1 / 48.9 | no / no | 47.4 / 46.1 | yes / yes |
| last-call | 97.8 / 98.1 | no / no | 54.6 / 59.2 | no / yes |
| r-wet-lot | 77.4 / 78.3 | yes / yes | 52.1 / 46.7 | no / yes |
| r-wet-lot | 82.4 / 84.4 | no / no | 56.0 / 59.2 | no / yes |
| r-glass-counter | 49.7 / 43.1 | no / no | 34.8 / 36.8 | no / no |

- **The numbers cannot be compared with today's.** A scene between about 30 and 60 loses, because a frame that misses its turn waits for the next one.
- **Playback stalls less.** Both scenes of last-call had 23 to 61 stalls and now have 0 to 2.
- **The mark differs between two measurements in four of the seven runs.** The load of the machine and the full-size pictures are mixed up here, so this shows no cause.
- Under load, the small pictures miss real frames too: in honest scenes only 70 to 100% of them seemed to move on. So they may only prove a clear fraud, and must not reduce the number.

## 4. Still to be measured

1. **Half and an eighth of the size,** with a new measure for fine detail in the full-size pictures. It is 1.00 to 1.03 in honest scenes. Whether it falls clearly for small ones is not known. A fixed limit on the difference cannot do it: honest scenes reach 8.5, and one picture of a loaded scene 25.5.
2. **The events for WebGPU, 2D and OffscreenCanvas scenes.** Only WebGL in the page is known.
3. **The other stored runs:** one of r-glass-counter and both of dusk-regatta.
4. **All of them again on a quiet machine,** several times, with and without full-size pictures. The mark must be stable before anybody gets points for it.

## 5. Limits, also if all of that succeeds

- A scene can shift or bend an old picture instead of drawing a new one. It would count if it moves on well enough and no full-size picture finds it.
- A small share of false frames stays below what the small pictures can prove.

## 6. Recommendation

Do the measurements of section 4 first. If half the size can be caught and the mark is stable, build this as part of a new gate and remove the script in the page. If not, keep today's method, add a detector for the known tricks, and say in the rules that a scene can still deceive it.
