# RFC: The Voting Feed

- **Status:** Implemented in the same pull request. The points in section 9 are decided.
- **Date:** 2026-12-22
- **Scope:** a phone-first voting page (`/vote`), a page that turns the votes into a choice (`/your-model`), one new endpoint, and optional fields on a side-by-side vote. No score changes: side-by-side votes have no weight in any score, before or after.
- **Does not block:** [the "Real or AI?" page](https://github.com/automagik-si/realism-bench/pull/11). The feed never shows real footage and never mentions it.

## 1. The loop

1. `/vote` opens with two films of the same scene, one above the other, playing together. There is no start page.
2. One touch on the better film, a swipe towards it, or a small button under the thumb answers. "About the same" is always there. The first pair of a new visitor carries one hint, "Tap the one that looks more real". There is no other explanation.
3. The chosen film comes forward, the other one steps back, and the names land with price and time. One line says the difference, for example "Your pick: 40× cheaper". The visitor can act again after 350 ms; a tap before that belongs to the vote.
4. The next pair comes by itself after 2.4 seconds. A thin line shows the time running out. Touch and hold, the pause button or the menu stops it; a tap or a swipe up goes on at once.
5. After ten pairs the round stops at a card with your top models. Another round starts only with a tap.
6. `/your-model` turns the votes plus a need (under $1 a scene, or runs on my own computer) and a time limit into a recommendation with links to the runs.

**Who gets a "Next" button.** After an answer by keyboard, by a screen reader or by a switch, and with reduced motion or data saver, nothing moves on by itself. A "Next" button takes the focus instead. The page recognises a real finger or mouse by contact area and pressure; in doubt it shows the button.

**How much of the films is visible.** On a phone both films are cut in the same way around the centre, to 3:2 at most. That takes 8% off each side. We compared crops on films of all five scenes. At 5:4 the first letter of the sign in the rainy window is cut, and the person who steers the sailboat and its stern are gone. Another anchor for each scene does not help, because glass and mug do not both fit. At 3:2 people, boats, glasses and mugs stay visible and the sign stays readable, although in some films its first letter touches the edge. On lower windows (most phone browsers with their bars) the films show between 84% and all of the picture. The rest of the screen takes a faint light from the colours of both films. `layout: stacked` in a vote means this view.

On a wide screen the films stand side by side, and the keys are `←` `→`, `↓` for the same, `Enter` for next and space for pause.

**Loading.** The first pair plays while it loads. In a test at 9 Mbit/s it started after 2 to 3 seconds; loading both light clips whole first took almost 6. The following pairs are loaded while the visitor watches. For a visitor who answers at once, both films were visible and moving about 0.2 seconds after the last pair had left at 20 Mbit/s, and after 0.2 to 3 seconds at 9 Mbit/s, longest at the start of the round. A pair that is not nearly loaded when its turn comes plays while it loads, like the first one.

## 2. What we use to make it enjoyable, and what we refuse

| Kept | Why it is fair |
| --- | --- |
| The names appear at once, with a short animation and a light vibration | The same for every answer |
| "Your eye", a picture that comes into focus, and the number of models that are left | Both show real numbers: what your votes have settled so far (section 5) |
| Rounds of ten, with a card at the end | A natural place to stop. The card has "Done for today" beside "One more round" |
| The next pair comes by itself, inside a round | One gesture for each pair. It is always visible, one touch stops it, and it ends at the tenth pair |
| A daily round, the same ten pairs for everybody | It is where enough people meet on one pair for a comparison with others |
| Days in a row, with one free day between two visits | Nothing is lost on a missed day and nobody is warned |
| New kinds of rounds after 1, 2 and 3 rounds: choose a scene, nearly equal films, versions of one model | Earned by finishing rounds, never by an answer. All three also collect votes we need |
| Facts about price and time after each vote | Always both models, in the same words whether your pick was cheaper or dearer |

| Dropped | Why |
| --- | --- |
| Points, levels, "correct" answers | There is no correct answer, and points for agreement teach people to guess the crowd |
| What others chose, before the vote | It pushes towards one answer |
| Ranking of voters, notifications, countdowns, streak warnings | Pressure, not interest |
| Rounds that start by themselves | Stopping must be the easy part |
| Undo after the names appear | A vote that can change once the names are known is no longer blind. Before that, an early touch can still be changed (section 4) |
| Sound | The films have none |

## 3. Which pairs

`GET /api/v1/arena/round?kind=&task=&voter=` hands out up to ten pairs at once, so that the next films can load early. The pairs are ordinary blind pairs: the existing film and vote addresses serve them.

"Model" below means a base model: every setup whose name contains the name of another one belongs to it, so `Swift-Qwen4-35B-A3B-FP8` counts as Qwen4 35B. Without this, most pairs would compare one open model with itself.

- **`free`**: two different models each time. The server fits the visitor's earlier votes and picks the pairs that teach it the most, a little more often among models the visitor likes. Within a matchup it takes the films with the fewest votes of all. This runs on the server because a browser that asked for "Gemini against Qwen" would tell the visitor who is playing.
- **`daily`**: the date chooses ten pairs by hash, first the two models and then the films, so every matchup has the same chance each day. No model appears more than four times. The day changes at 00:00 UTC. The order is different for each visitor.
- **`close`**: two different models whose films the AI judges scored within 5 points of each other.
- **`versions`**: two setups of the same base model, for example 4-bit against 16-bit.

No round shows the same film twice. A film that the visitor has seen in an earlier round comes back only when no other fits, because it may be recognised. Such votes can be told apart later from the vote file.

**One pair must not dominate the ratings.** The daily round sends everybody to the same films, so one film could decide a model's side-by-side rating. The rating therefore counts at most the first 20 daily votes on a pair. All votes stay stored, and all of them count in "what others chose". Twenty votes already place a share within about 22 points, and more votes on the same two films say nothing about the other films of those models. All other rounds go to the least-voted films.

## 4. Vote quality

- **Blind.** Before the vote the page receives a random pair ID, the scene and two addresses that contain only the ID and `a` or `b`. The public list of models is loaded for the price and time, but nothing connects it to a pair. Which film is A is random for every visitor.
- **Two seconds.** An answer is sent once both films have played for two seconds together. That is long enough to look at each film twice; flicker, frozen rain and wrong reflections show within the first second of looking. It is less than the three seconds on `/compare`, which waits before it accepts a touch. Here nobody waits: an early touch lights up at once, is sent when the two seconds are over, and can be changed until then. The number is a judgement, so each vote stores how long the films had played. If votes under four seconds agree less with later ones, we raise it.
- **Sent once.** One pair takes one vote. The browser adds a random key to the vote. If the answer gets lost and the same vote is sent again, the server recognises the key, stores nothing and repeats its answer.
- **About the same** is a full answer and counts as half a win for each.

## 5. The profile

A Bradley-Terry model with a normal prior (mean 0, standard deviation 1) on each base model's strength. A tie counts as half a win for each side. We find the most likely strengths with Newton's method and use the curvature there for the uncertainty (Laplace approximation). It needs no library and takes about a millisecond.

- **Still in the running** are the models that hold the visitor's first place with 90% certainty, and every other model whose own chance is at least a third of an equal share (so that no model is "out" after one vote). After a vote that changes the number, the page says "Your favourite: 8 left"; otherwise it says nothing. In simulations with 12 models it holds about 10 models after 10 votes, 5 to 6 after 30 and 3 to 4 after 80, and the true first is in it in 91% to 100% of cases, depending on how clear the visitor's taste is.
- **A favourite is named only** when one model is left in the running, after at least 10 votes. A test lets visitors answer by coin toss: at most 1 in 20 may be told that they have a favourite after 10, 20, 40 or 80 votes. (The simulations gave 0% to 3%.) Below that the page says "leading so far".
- **Focus of "your eye"** = 1 minus the remaining variance of the difference between two models, divided by that variance before any vote, averaged over all pairs of models.
- **Different from the AI judges** is said only about a pair of models where you prefer one with 90% certainty and the judges scored the other one at least 5 points higher.
- **`/your-model`** uses the same profile as the card, so both always name the same model. Only before the first vote does it show the order of the AI judges, and it says so. (A first version mixed the judges' scores into the visitor's votes. After one round the card and this page then named different models.) Its needs ("under $1 a scene by API", "runs on my own computer") are the rules of the "Which model should I choose?" block on the start page (`web/src/picks.ts`); only the order differs: there the judges, here your votes. The card uses the same two rules.
- **Prices.** A film is called cheaper than another only when both have an API bill. Electricity leaves out the computer, so it is never compared with a bill.

Votes from "versions" rounds do not enter the profile, because both films belong to one model.

The shared picture shows a still of the visitor's first model. Of all its scenes and moments the browser takes the one with the most light and detail.

## 6. What is stored

**On the device** (`rb_feed` in local storage): the visitor's own votes (scene, films, models, answer and time), the days played and the number of rounds. If storage is blocked or full, everything works for the visit and the page says that it will not be remembered. "Forget everything" deletes it together with the random voter ID, so that later votes cannot be connected to earlier ones.

**On the server**, in today's `votes.jsonl`. All new fields are optional and older lines are read as before:

| Field | Content |
| --- | --- |
| `round` | `free:<random>`, `daily:2026-12-22`, `close:<random>` or `versions:<random>` |
| `layout` | `stacked` or `side` |
| `watch_ms` | How long both films had played when the answer was given |

`light` comes from the playback change and says whether both films were light clips.

**A shared card** is a picture made in the browser, or a link that carries the names of the top models behind the `#`, which browsers do not send to servers. It holds no ID and no votes. The page that opens such a link shows the names only if they are models of this site, and says that nobody has checked them.

## 7. Failures

- A vote that does not get through is sent again by itself, up to three times, then the page offers a button. The next pair stays available.
- A pair that the server no longer knows (after two hours or a restart) is replaced by a new round.
- With data saver or reduced motion, films wait for a touch on "Play" and the next pair is not loaded ahead (data saver), and nothing moves (reduced motion).

## 8. Is it any good? Measuring without tracking

Everything comes from `votes.jsonl`, with no cookie and no extra request: the share of rounds with a first vote that reach the tenth, how many voter IDs play a second round, how many come back on another day, and the median `watch_ms`. If rounds rise while `watch_ms` falls to the minimum, the page has become a slot machine and we should change it.

## 9. Decided

1. The menu has "Vote" and "Your model" in place of "Compare" and "Rate". The old pages stay and are linked from the feed.
2. A vote counts after two seconds of film.
3. There is no undo once the names are shown.
4. At most 20 daily votes on one pair count in the side-by-side rating.
5. What others chose is split into numbers only from ten other people on.
6. All versions of a model count as one model in the profile. The day changes at midnight UTC.
