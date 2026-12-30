# RFC: Small Copies of Videos

- **Status:** Live. On 2026-12-29, all 210 public runs had a small copy.
- **Date:** 2026-12-22
- **Scope:** which video files the run page (sections 1 to 6) and the rating pages (section 7) play. Scoring ([`rfc-v2.2-outcome-first-scoring.md`](rfc-v2.2-outcome-first-scoring.md)), the stored JSON schema, and judge inputs do not change.

## 1. Problem

Every visitor to a run page downloads the master, `showcase.mp4`, encoded at CRF 16 with no rate limit. The 190 published masters total 15.9 GB: 83 MB on average for clips of 10 to 45 seconds, and up to 757 MB. The CDN did not cache the three largest (over 512 MB), so the server sends those in full every time.

## 2. Decision

- **`submit` makes one small copy of the master** and uploads it after the other media. The server stores it as `web/showcase.mp4` in the run directory.
- **The run page plays the copy** and links to the master. If there is no copy, or it breaks during playback, the page plays the master.
- **The rating pages do not use this copy** (section 4). They have their own, see section 7.
- **The master is never changed.** The judge works in the local run directory, so the copy is encoded to a temporary file outside it.
- **No schema field records the copy.** The file is there or it is not.

Encoding: H.264, same size and frame rate, BT.709, `-preset medium -crf 26 -maxrate 6M -bufsize 12M`, at most 4 threads. H.264 plays in every browser that plays the master.

Upload: `POST /api/v1/submissions/<run-id>/file?kind=web`, with the submit token.

- The whole file goes in one request and replaces the old copy only when complete, so a broken upload cannot hide the master.
- The server refuses a copy that is over 40 MiB, not smaller than its master, or not a complete MP4 file. It checks the file's structure, not the picture.
- Any write to the master deletes the old copy, and a copy is refused if the master changed during its upload.
- For the copy, the server never follows symlinks: it reads, writes and deletes only real files in the run's own directory.
- The run ID can be the stored one or the public one that the API lists.
- If encoding or uploading the copy fails, `submit` prints a warning and the run is still published.

## 3. Measurements

The sample is 15 local masters, three per scene: a small one, a median one and a large one. SSIM (luma) compares each copy with its master.

| Setting | Sample size | Estimated size for 190 runs |
| --- | --- | --- |
| Master | 1,170 MB | 15.9 GB |
| CRF 23, max 8 Mbit/s | 149 MB | 1.9 GB |
| **CRF 26, max 6 Mbit/s** | **82 MB** | **1.0 GB** |
| CRF 28, max 4 Mbit/s | 56 MB | 0.7 GB |

At the chosen setting:

| Scene | Small master | Median master | Large master |
| --- | --- | --- | --- |
| `dusk-regatta` | 14.6 → 5.6 MB, 0.993 | 33.3 → 8.3 MB, 0.968 | 139.4 → 9.5 MB, 0.788 |
| `last-call` | 15.0 → 5.9 MB, 0.995 | 75.0 → 7.9 MB, 0.980 | 434.7 → 12.4 MB, 0.781 |
| `r-glass-counter` | 2.4 → 0.8 MB, 0.992 | 21.3 → 0.4 MB, 0.978 | 106.1 → 7.9 MB, 0.694 |
| `r-rain-window` | 1.8 → 0.4 MB, 0.997 | 8.8 → 0.8 MB, 0.984 | 142.5 → 8.0 MB, 0.528 |
| `r-wet-lot` | 3.7 → 1.2 MB, 0.994 | 28.5 → 5.0 MB, 0.955 | 143.2 → 8.1 MB, 0.564 |

- **Small and median masters** keep an SSIM of 0.955 or more.
- **Large masters** are large because of film grain, which changes in every frame and cannot be kept at a low bitrate. In still frames of all five, shapes, rain streaks and reflections survive. Grain is smoothed or turns blotchy, dark gradients lose some smoothness, and the faintest rain streaks fade. CRF 23 has the same faults at nearly twice the size.
- **Encoding** took 2 to 30 seconds per clip on a shared desktop CPU. The largest local master (757 MB) took 40 seconds and became 34 MB.

**Disk space.** The estimate interpolates the sample over the real sizes of the 190 published masters. If every copy ran at the maximum rate, the total would be about 2.5 GB. Both fit in the roughly 4 GB free on the production disk. Copies are a small part of future growth: a new run adds about 5 MB for its copy, but 83 MB on average for its master and about as much again for its rating segments.

## 4. Why the rating pages keep masters

- **Compression changes what raters judge.** Smoothing grain can hide rendering faults, and blotchy gradients can add new ones. The effect differs by run: SSIM ranges from 0.997 to 0.528. That could shift "real or AI" answers, which the scoring contract uses once they are verified, and side-by-side choices, which feed the separate Arena rating.
- **Existing votes were cast on masters.** Votes cast on copies would not be comparable with them.
- **Copies exist only for some runs.** Until all have one, a pair could mix a copy with a master.

The server enforces this. The rating pages accept only a top-level video or one in `segments/`, so a copy is refused even if a submitted `eval.json` names it. The blind endpoints are unchanged, and so are the names, headers and sizes they expose.

Section 7 solves the first and the third point with one encoding for every clip, and marks the votes for the second.

## 5. Existing runs: a separate step

Runs that were published before this change had no copy. A backfill added them. **It writes to production and needs the owner's approval each time.** The steps:

1. Check the free space on the production disk again, and stop if it is under 3 GB.
2. For each run, download the master, encode it with the settings above and upload it with `kind=web`. Work on one run at a time, away from the production server.
3. Check that the copy has the same frame count as its master, and that the run page plays it.

To undo it, delete the `web/` directories. The pages then play masters again.

## 6. Known limits

1. **The copy comes from the submitter,** like every other file of a run. The server does not check that it shows the same video as the master. Votes and judging never use it.
2. **A missing copy can be remembered.** The CDN lets browsers cache the 404 for four hours, so a recent visitor may play the master for that long after a copy is added.
3. **`ffmpeg` is needed on the submitting machine.** It is already needed to record the master. It reads the master as a stream, so an MP4 with its index at the end gets no copy. The recorder always writes the index first. Servers without this change refuse the copy, and `submit` prints the warning.
4. **`realism-bench view` plays masters,** because local runs have no copy.

## 7. Light clips for the rating pages

Compare plays two films at once. Their full segments are 35 MB each at the median and up to 301 MB, for 10 to 16 seconds. On a phone they never played together.

**Every segment gets one light clip**, `light/seg_<n>.mp4`: H.264, 1280x720, about 1.6 Mbit/s, a keyframe at least every 30 frames, the index first, no sound and no metadata. It has the same frames at the same times as the segment. The run page still offers the master.

- **All clips of a scene have exactly the same size:** 2.0 MB for 10 seconds, 3.0 MB for 15, 3.2 MB for 16. The encoder aims just below that and a `free` box, which players skip, fills the rest. The server refuses any other size, and a clip of another size on the disk counts as missing. That includes the clips of real camera takes, which nobody uploads. Until now the size of a full segment could be compared with the public one and named the run.
- **Never mixed.** Both sides of a pair are light, or both are full. The choice is made when the pair is handed out and holds until the vote. While any real camera take of the scene has no light clip, all films there are full, because "full" would mean "probably real".
- **No public address.** `/media/` refuses light clips. Only an open pair or an open single film leads to one.
- **The next pair does not give this one away.** A page that loads the next pair ahead names the open one with `?after=`, so that it does not come twice. The server listens to that only for the voter who got the open pair, and only once. Everybody else gets the same answer as without it. Otherwise somebody could ask until only one pair never comes.
- **Votes say what was seen.** New votes carry `light: true` when the clips were light. Nothing uses this field yet. It lets a later rule separate them from votes on full segments.
- **Upload:** `kind=light&name=seg_0.mp4`, with the rules of section 2. A new segment deletes its old light clip. `submit` makes the clips; if that fails, the run is still published and voters get the full segments.

### What is lost

| Setting (hardest clips) | SSIM at 1080p |
| --- | --- |
| Rain on glass, 157 MB: 540p at 1.2, 2.0, 2.8 Mbit/s | 0.609, 0.614, 0.618 |
| The same: 720p at 1.2, 2.0 Mbit/s | 0.606, 0.611 |
| Night street with grain, 226 MB: 720p, 540p at 1.6 Mbit/s | 0.502, 0.503 |
| Glass and steam, 126 MB: 720p, 540p | 0.797, 0.798 |
| Wet parking lot, 53 MB: 720p, 540p | 0.891, 0.891 |
| Regatta at dusk, 28 MB: 720p, 540p | 0.938, 0.933 |

Low values come from film grain, which changes in every frame. More bits hardly help. Side by side, shapes, rain streaks, reflections and steam survive. Grain becomes smoother, and dark or misty areas lose some fine gradation. That can make a noisy film look a little cleaner than it is, so votes on light clips are marked.

### Playing together

`web/src/together.ts` starts the films only when all can play through. If one runs out of data, all wait. Each film is sent to a common moment with one seek and then stays where the browser settles, because some browsers go to the nearest frame. Small distances are closed by speed, large ones by a seek, and the films loop together.

Light clips are loaded completely before they start. The alternative is to let the browser stream them:

| Wet parking lot, measured in Chrome | Full segments, old page | Light, streamed | **Light, loaded first** |
| --- | --- | --- | --- |
| Bytes for the pair | 69.6 MB | 8.1 MB (loaded twice, because blind films may not be cached) | **4.0 MB** |
| Both play, fast 4G | 61 s | 2.4 s | **5.8 s** |
| Both play, slow 4G | not within 330 s | 8.7 s, with stops on the way | **28 s, then smooth** |
| Pictures apart, no stall (median, 99%, largest) | 300, 467, 667 ms | not measured without a throttle | **0, 33, 67 ms** |
| Pictures apart, one film stalls for 4 s (three runs) | 133 to 267 ms at the median, never repaired | 0 to 33 ms, largest 267 ms | **0 ms, largest 33 to 67 ms** |
| Together again after the stall | never | 11 to 75 ms | **47 to 119 ms** |

One frame is 33 ms here. The machine was busy and dropped frames, so 0 to 1% of the pictures were more than one frame apart. In one run without a graphics card, 0.1% were late, by up to 400 ms, while the clocks agreed. The clocks of the two films stayed within 4 ms, apart from one reading of 19 ms on fast 4G. Fast and slow 4G are Chrome's own presets, about 8 and 1.4 Mbit/s. The numbers come from `web/tests/chrome/together.mjs`.

The next pair loads while the visitor watches this one, so this wait happens only once. If that load fails, it is tried again when the pair is shown. Time in a hidden tab never counts as a failure. With data saver nothing is loaded ahead and nothing starts by itself.

### Published runs

`scripts/lightclips` makes the clips on another machine and uploads them. The upload is a dry run by default. **It writes to production and needs the owner's approval.** All clips should go up in one go: until then a single film on Rate shows by its size whether its run already has a clip.

### Known limits

1. A person who encodes the public segments with the same settings can still recognise a clip. Full segments had the same weakness.
2. A run without a light clip stays recognisable as the one that is not light, for example after a submission from an old version of the tool.
3. As with web copies, the server checks the size and structure of a clip, not its picture. Here that matters more, because people vote on it. Uploading needs the submit token.
4. On slow 4G the first pair takes about half a minute. A second size for phones (640x360, about half the bytes) would halve that. It would also be a second version that must never be mixed within a pair.
