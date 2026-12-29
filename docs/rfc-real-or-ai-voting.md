# RFC: "Real or AI?" Voting Page

- **Status:** Proposed. Design only, no code yet.
- **Date:** 2026-12-22
- **Scope:** a new voting page, its private clip pack and its votes. The formulas and stored data of [v2.2](rfc-v2.2-outcome-first-scoring.md) do not change.
- **Builds on:** PR #10 (web video copies). **Fits with:** PR #9 (scoring v2.3).

## 1. Summary

The voter sees one clip and answers "Real or AI?". "Real" is stored as 5. "AI" leads to a second question, a rating from 1 to 4. Clips come in rounds of ten, and two to four of them are real camera footage. The voter learns which ones at the end of the round.

- AI and real clips are encoded together, by one command, into one private folder, the **pack**. The server serves both kinds the same way.
- Without a complete pack the page is closed and says nothing about real footage.
- Votes on AI clips go into today's ledger in today's format. Votes on real clips go into a separate private ledger, so they cannot reach the leaderboard.
- Only votes from a verified passkey sign-in can count toward a score, as today.

## 2. What exists today

Checked in the code on `dev` (8ca38a3) and with read-only requests to production on 2026-12-22.

| Fact | Consequence |
| --- | --- |
| `/rate` shows one clip and asks for 1 to 5. The server stores a `RealityVote` with `realism_tier`, and sets `guess` to `real` for 5 and `ai` for 1-4 | The new answers fit the existing record |
| v2.2 counts a run's first vote per verified voter. A 5 counts toward the Human Reality Test; for craft, 4 and 5 are equal | No formula change is needed |
| Sign-in is not configured in production. It holds 11 single-clip votes, none verified | No v2.2 score contains a human vote yet |
| `real_takes/` is supported but empty in production. One valid Suite 2.0 file there would put real clips on `/rate` (half of all picks) and `/compare`, set the public `has_real_takes`, and add a "Reality" row with 10,000 points to the leaderboard | Control clips must not go there |
| After a vote on a real take, the response includes its licence, checksum and camera note | The new page needs its own response |
| Blind clips are the same files as the public ones. Within each of the three simple scenes, all published clips (100 in total) had different sizes, so size alone names the run | Blind clips need their own encoding |
| Those 10-second clips are 1.5 to 246 MB | Too heavy for phones |
| The three simple scenes have 100 AI clips on `/rate` (34, 32 and 34) | Used for the numbers in section 6 |

`internal/rating` and `internal/arena` handle side-by-side votes only. This design does not use them, except for the arena engine's limit on open items as a model.

## 3. Answers and storage

| Voter answers | `realism_tier` | `guess` | Human Reality Test (v2.2) | Craft value `h` (v2.2) |
| --- | ---: | --- | --- | ---: |
| Real | 5 | `real` | Counts as fooled | 1 |
| AI, 4 "Almost real" | 4 | `ai` | Not fooled | 1 |
| AI, 3 "Nice 3D" | 3 | `ai` | Not fooled | 2/3 |
| AI, 2 "Video game" | 2 | `ai` | Not fooled | 1/3 |
| AI, 1 "Very fake" | 1 | `ai` | Not fooled | 0 |

- The answer is sent once, when it is complete. "Back" returns from the second question to the first. A clip left at the second question is not a vote.
- **AI clips:** appended to `votes_reality.jsonl` with the run ID, scene, segment and suite, as today. Two optional fields are new: `protocol` (`"blind-1"`) and `round_id`. Existing lines have neither, are never rewritten, and are read as before.
- **Real clips:** appended to a new private file, `votes_control.jsonl`, with the same fields plus the clip's `setup` (section 4). No leaderboard code reads this file, so v2.2's optional "Reality" row stays absent.
- **Effect on scores:** none today, because no vote is verified. After sign-in arrives, verified votes from this page enter v2.2 through its existing rule. v2.3 leaves that rule as it is.

**One scene, one page.** People who know that some clips are real will say "real" more often than people on `/rate`. While the test is open, `/rate` therefore stops offering its scenes. Every model then gets its votes on a scene under the same conditions. `/rate` keeps `dusk-regatta` and `last-call`.

## 4. Real clips that nothing gives away

### 4.1 The pack

`realism-bench blind pack` runs on one machine and writes one folder. The operator copies it to `<store>/blind/`:

```text
blind/pack.json      private, never served
blind/<random>.mp4   AI and real clips together
```

`pack.json` gives each file its checksum, its scene, and either a run ID or a `real` block: `setup`, `licence`, `source_sha256`, and the date, place and device. A **setup** is one filmed arrangement: one window, one glass or one car park. The originals stay offline with the operator.

`/media/` only serves run folders, so it cannot reach the pack.

### 4.2 One pipeline

1. Real originals are first cut to the scene's length and converted to the format of the evaluator's masters: 1920x1080, constant frame rate, BT.709, H.264 CRF 16, no sound.
2. Every AI master and every real master then goes through **the same second encoding**, with the same `ffmpeg` binary: H.264, CRF 20, at most 8 Mbit/s, all metadata and sound removed. A 10-second clip is at most about 10 MB, and 112 clips at most about 1.1 GB.

This reuses the encoder function of PR #10 with other settings. The web copies themselves are not suitable: they are public files, so they would identify the AI clips, and at CRF 26 they lose film grain, which PR #10 measured. That PR leaves "one encoding for every clip, including real footage" to a separate RFC. This is it.

**The command refuses to write a pack** if any clip differs from its scene's size, frame rate, frame count, pixel format, colour tags or stream list; if a real clip has no licence note; or if a real clip is larger or smaller than every AI clip of its scene.

CRF 20 at 8 Mbit/s is a starting value. Before opening, compare masters and pack copies of both kinds by eye. If grain visibly breaks up, raise the limit for all clips.

### 4.3 Serving

| Possible giveaway | Rule |
| --- | --- |
| URL and ID | A random token per clip and round, always the same length |
| Response fields | Only the token, video URL and scene name. No segment, duration, counts or `has_real_takes` |
| Headers and caching | The same handler for both kinds: `video/mp4`, `no-store`, no modification date |
| Timing | Both kinds are read from the pack folder by token. Whether an AI run is still public is checked when the round is made, not when the clip is served |
| Order | Shuffled on the server. The number of real clips is 2, 3 or 4, so voters cannot count them down |
| Scene | Only scenes with real clips are in the test, and both kinds are drawn from them in equal proportions |
| Reply to a vote | `{"recorded": true}` and nothing else |

### 4.4 Results at the end of the round

Today the answer appears after every vote. Here that would spoil the test: once a voter knows that one window is real, every other clip of that window is recognisable. So:

- Results appear after the tenth clip, or when the voter chooses "Finish now". They cover only the clips the voter answered. For an AI clip they name the model; for a real clip they say "Real camera footage" and nothing more.
- A voter never gets the same setup twice, or an AI clip they already judged on this page, `/rate` or `/compare`.
- With 12 setups, a voter can play about four rounds. Then the page says that they have finished.

**What cannot be hidden.** AI videos are public on the run pages, so a script can compare pictures, and someone who has studied those pages may recognise a clip. The design protects honest human voting, not against a determined script. That is one reason why anonymous votes never count.

## 5. Before the footage exists

**The page stays switched off.** It opens only when `pack.json` is valid, says `"open": true`, and has at least four real setups for every scene in the test. The server checks this at startup. Any problem closes the test and is logged.

- **Closed:** no menu link. The address `/real-or-ai` says "This page is not open yet" and links to `/rate`. No round can be started.
- **Open:** the sentence "Some of these clips are real camera footage" is sent by the server with the open status. It is not in the web page's own text, so the page cannot claim it by mistake.

Running the page with AI clips only is not an option: it would ask "Real or AI?" when the answer is always the same.

The first test covers `r-rain-window`, `r-glass-counter` and `r-wet-lot`: 12 real clips, one per setup. `/rate` and `/compare` stay as they are until it opens.

## 6. What the control group tells us

### 6.1 The measurement

"40% of voters thought this AI clip was real" means little alone, because voters also call real footage AI. The control group measures how often. If real clips are called real 75% of the time, 75% is the practical ceiling, and 40% is about half of it.

The main result is therefore two numbers side by side: the share of **real** clips called real, and the share of **AI** clips called real. If they are equal, voters cannot tell the difference.

### 6.2 How many votes

95% intervals (Wilson) for one clip:

| Votes | If half say "real" | If three quarters say "real" |
| ---: | --- | --- |
| 10 | 24-76% | 44-92% |
| 30 | 33-67% | 57-87% |
| 100 | 40-60% | 66-82% |

- **Under 10 votes:** show only the count. **10 to 29:** marked "early". **30 or more:** show the share with its interval.
- To tell 40% from 75% reliably (80% power) takes about 30 votes on each side. To tell 60% from 75% takes about 150, so close calls need a model's scenes combined.
- 30 votes on each of 100 AI clips is 3,000 answers, or about 430 rounds. The real clips then have about 107 votes each. Clips with the fewest votes are served first.
- With 11 votes so far, visitors are the limit. The overall comparison is useful long before single clips are: 100 rounds give about 300 answers on real clips, or roughly ±5 points.
- Twelve clips from a few places do not represent all real footage. Reports must say so.

### 6.3 Careless voters

Wrong answers on real clips must **not** mark a voter as careless. First, removing those voters would raise the very number we want to measure. Second, three real clips say too little: a careful voter who is right 75% of the time misses all three in 1.6% of rounds, and someone flipping a coin in only 12.5%.

A round is flagged when at least one of these holds:

- the median playing time before answering is under 4 seconds;
- all ten answers are identical, including the rating;
- at least two clips that almost everyone recognises as AI (30 or more votes, under 5% "real") were called real.

Flagged rounds stay stored. Reports give results with and without them, and how many there were. They do not change v2.2, which has no such filter. Using the flag in a score would need a new scoring version.

### 6.4 Which AI judge recognises real footage

The same pack can be shown to AI judges later, with the same two questions and no names. Three results per judge: real clips called real, AI clips called AI, and how closely its order of the AI clips matches the voters'. A judge skips AI clips made by its own family, as in section 3.2 of v2.3.

Twelve clips can expose a poor judge but cannot rank good ones: 12 of 12 correct still means 76-100%, and 9 of 12 means 47-91%. About 50 different real clips narrow that to roughly ±12 points. Asking a judge again about the same clip does not replace new footage.

The result can inform who sits on the judge panel in a later v2.3 season. It never changes a score within a season.

## 7. Abuse and sign-in

**Today** a voter ID is any text the browser sends. The server has no rate limit, does not tie a clip to the voter who received it, and accepts a vote for a clip that was never loaded. Anyone can invent as many voters as they like.

| Limit on the new page | Rule |
| --- | --- |
| Rounds | Tied to one voter ID, one open round per ID, expire after 2 hours |
| Votes | Only for a clip in that voter's open round, once, and after its video was requested |
| Memory | At most 4,096 open rounds; the oldest is dropped first (as the arena engine does) |
| Other websites | Votes must be sent as JSON, so another site's form cannot vote through a visitor's browser |
| Floods | A per-address limit at the CDN. The server does not know visitors' addresses today, and this keeps them out of our data |

These stop accidents and simple floods, not a person who invents IDs. So:

- **Anonymous votes never count toward a v2.2 or v2.3 score.** They appear only in reports, separate from verified votes.
- **Verified votes** follow the current rule unchanged: a passkey sign-in, known by its salted hash, first answer per run.
- **When sign-in arrives,** earlier anonymous votes are not upgraded. The browser also sends its old anonymous ID, only so that the person is not shown clips they have already seen.
- Anonymous voting stays allowed after that. One person with two accounts can still vote twice, which is already true of the current rule.

## 8. Using the page

- **Playback:** clips have no sound at all. They start muted, except when the device asks for reduced motion or blocks autoplay; then there is a Play button. Play, pause and replay are always available.
- **Answering:** possible after 3 seconds of playing time. `watch_ms` counts playing time only. On `/rate` it also counts loading and pauses.
- **Keyboard:** `R` real, `A` AI, `1`-`4` rating, `Esc` back, space to pause. Focus moves to the second question when it appears, and changes are announced to screen readers. Nothing is shown by colour alone.
- **Screen readers:** the test is visual, and the page says so before the first clip.
- **Phones:** clip on top, two large buttons below it (at least 44 px high), then the four ratings in the same place. No sideways scrolling, and no forced full screen.
- **Slow connections:** a loading indicator and the clip's position in the round. Only the next clip is loaded ahead, and not when the browser asks to save data.
- **A clip fails to load:** one automatic retry, then "Try again" or "Skip". A skip is not a vote, but it is logged so that we notice if one kind of clip fails more often. If the round has expired or the server has restarted, the page offers a new round. Saved votes are kept.
- **A vote fails to save:** the page says so, keeps the answer and offers a retry. "Already recorded" counts as saved.

## 9. Work plan

After PR #10, in three PRs:

1. **Pack command.** `blind pack`, using the shared encoder. *Tests:* AI and real test clips come out with the same stream properties and no metadata or sound; each refusal in 4.2; failed runs are left out, and retries never replace the earliest attempt.
2. **Server.** Status, rounds, clips, votes and results under `/api/v1/blind/`; the control ledger; `/rate` skips the test's scenes while it is open. *Tests:* closed without a complete pack, with no mention of real footage; responses and headers have the same shape for both kinds; nothing is revealed before the end of a round; every limit in section 7; **leaderboard, run, task and arena responses are identical with and without a pack and control votes**; a verified vote gives the same v2.2 score as the same answer on `/rate`.
3. **Page and report.** `/real-or-ai`, the text on `/about`, the rebuilt `web/dist`, and `realism-bench blind report` for the numbers in section 6. *Tests:* report figures and flags on fixed data; a browser check by keyboard, at phone width, with reduced motion, and with a clip and a vote that fail.

`/about` shows only the two totals from 6.1, after 300 answers on real clips. Individual real clips are never listed.

Opening the test means copying a pack to production. It is a separate step that needs the owner's approval, as does the CDN limit.

## 10. Decisions for the owner

1. **Film 12 different setups, not four takes of three setups?** *Recommended: yes.* Voters recognise a second take of the same window. With three setups, each voter could play only one round.
2. **Show results after each round of ten instead of after each clip?** *Recommended: yes.* It gives less instant feedback, but revealing each clip spoils the control group.
3. **Let verified votes from this page count in the Human Reality Test and craft once sign-in exists?** *Recommended: yes.* It is the existing v2.2 rule. The alternative is to use the page for research only.
4. **Open to anonymous voters before sign-in is ready?** *Recommended: yes.* Their votes give us the control numbers early and cannot change a score.

## 11. Assumptions

Not verified, because the footage does not exist yet:

- The 75% used in the examples is an illustration, not a measurement.
- Phone footage can pass the checks in 4.2, and the second encoding affects both kinds about equally.
- All footage is our own, or its licence requires no credit next to the clip. A required credit would reveal the clip.
- The production disk has room for the pack. PR #10 reports about 4 GB free, and its web copies need 1 to 2.5 GB of that.
- The CDN in front of production can apply a per-address limit.
