# RFC: Web Copies of Showcase Videos

- **Status:** Proposed
- **Date:** 2026-12-22
- **Scope:** which video file the run page plays. Scoring ([`rfc-v2.2-outcome-first-scoring.md`](rfc-v2.2-outcome-first-scoring.md)), the stored JSON schema, judge inputs and the rating pages do not change.

## 1. Problem

Every visitor to a run page downloads the master, `showcase.mp4`, encoded at CRF 16 with no rate limit. The 190 published masters total 15.9 GB: 83 MB on average for clips of 10 to 45 seconds, and up to 757 MB. The CDN did not cache the three largest (over 512 MB), so the server sends those in full every time.

## 2. Decision

- **`submit` makes one small copy of the master** and uploads it after the other media. The server stores it as `web/showcase.mp4` in the run directory.
- **The run page plays the copy** and links to the master. If there is no copy, or it breaks during playback, the page plays the master.
- **The rating pages keep using masters** (section 4).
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

The rating pages therefore stay as heavy as they are today. Making them lighter needs one encoding for every clip, including real footage, and a decision about existing votes. That is a separate RFC.

## 5. Existing runs: a separate step

Published runs have no copy and keep playing the master. A backfill would add them. **It writes to production and needs the owner's approval.** It is not part of this change:

1. Check the free space on the production disk again, and stop if it is under 3 GB.
2. For each run, download the master, encode it with the settings above and upload it with `kind=web`. Work on one run at a time, away from the production server.
3. Check that the copy has the same frame count as its master, and that the run page plays it.

To undo it, delete the `web/` directories. The pages then play masters again.

## 6. Known limits

1. **The copy comes from the submitter,** like every other file of a run. The server does not check that it shows the same video as the master. Votes and judging never use it.
2. **A missing copy can be remembered.** The CDN lets browsers cache the 404 for four hours, so a recent visitor may play the master for that long after a copy is added.
3. **`ffmpeg` is needed on the submitting machine.** It is already needed to record the master. It reads the master as a stream, so an MP4 with its index at the end gets no copy. The recorder always writes the index first. Servers without this change refuse the copy, and `submit` prints the warning.
4. **`realism-bench view` plays masters,** because local runs have no copy.
