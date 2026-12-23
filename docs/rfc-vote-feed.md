# RFC: The Voting Feed

- **Status:** Implemented in the same pull request. The points in section 9 are decided.
- **Date:** 2026-12-22
- **Scope:** a phone-first voting page (`/vote`), a page that turns the votes into a choice (`/your-model`), one new endpoint, and optional fields on a side-by-side vote. No score changes: side-by-side votes have no weight in any score, before or after.
- **Does not block:** [the "Real or AI?" page](https://github.com/automagik-si/realism-bench/pull/11). The feed never shows real footage and never mentions it.

## 1. The loop

1. `/vote` opens with two films of the same scene, one above the other, playing together. There is no start page.
2. One touch on the better film, a swipe towards it, or a small button under the thumb answers. "About the same" is always there. The first pair of a new visitor carries one hint, "Tap the one that looks more real". There is no other explanation.
3. The chosen film comes forward, the other one steps back, and the names land with price and time. One line says the difference, for example "Your pick: 40× cheaper". The visitor can act again after 350 ms; a tap before that belongs to the vote.
4. The next pair comes by itself after 2.4 seconds. A thin line shows the time running out. Touch and hold, the pause button or the menu stops it; a tap or a swipe up goes on at once. The Back button of a phone closes the menu and does not leave the page. A page inside the menu takes the menu's place, so Back from there returns to the films, and a page load never starts with the menu open. One rule decides whether films play: somebody wants them to, and nothing keeps them from being seen (the menu, a hidden tab, a finger that holds them). It is worked out again and again, so it also holds for films that arrive under the menu, and only films that play count for the two seconds of section 4.
5. After ten pairs the round stops at a card with your top models. Another round starts only with a tap.
6. `/your-model` turns the votes plus a need (under $1 a scene, or runs on my own computer) and a time limit into a recommendation with links to the runs.

**Who gets a "Next" button.** After an answer by keyboard, by a screen reader or by a switch, and with reduced motion or data saver, nothing moves on by itself. A "Next" button takes the focus instead. The page recognises a real finger or mouse by contact area and pressure; in doubt it shows the button. The touch or key that made this answer decides, not an earlier one. A touch belongs to the pair on which it began: held over the change to the next pair, it does nothing there.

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

- **`free`**: two different models each time. The server fits the visitor's earlier votes and picks the pairs that teach it the most, a little more often among models the visitor likes. Within a matchup it takes the films with the fewest votes that count in the rating. This runs on the server because a browser that asked for "Gemini against Qwen" would tell the visitor who is playing.
- **`daily`**: the date chooses ten pairs by hash, first the two models and then the films, so every matchup has the same chance each day. No model appears more than four times. The day changes at 00:00 UTC. 
- **`close`**: two different models whose films the AI judges scored within 5 points of each other.
- **`versions`**: two setups of the same base model, for example 4-bit against 16-bit.

No round shows the same film twice, and none shows a matchup (scene, part of the film and the two systems) that the visitor has judged before. This is the rule by which the server refuses a second vote of a signed-in voter, so a round never hands out a pair that it would refuse. If a vote is refused all the same, for example because another tab was faster, the page goes on to the next pair. A film that the visitor has seen in an earlier round comes back only when no other fits, because it may be recognised. The order inside a round is shuffled for each visitor.

**Which votes count in the public side-by-side rating.** Votes from `free`, `close` and `versions` rounds and from `/compare` count. Votes from the daily round never do: everybody gets the same ten pairs, so anyone can learn the names first and vote afterwards. The daily round is for the days in a row and for "what others chose". One function decides this for the ranking, its vote counts, the run page and the list of arenas. The menu of the feed says it in plain words. (If a server is set up with passkey sign-in, its ranking shows only signed-in votes by default, as before.)

**The pair ID is an encrypted ticket.** It holds the pair itself, the kind of round, the time and a mark of the voter, sealed with AES-GCM under a key that the server makes at its start. The server therefore keeps nothing for an open pair, and nobody can push out the pairs of others by asking for many. All tickets have the same length, and two tickets for one pair have nothing in common. A ticket works for two hours, and only for the voter who got it, for the films as well as for the vote. Any other one gets the same "not found". After a restart the old tickets are dead; the page then loads a new round by itself and keeps the visitor's votes.

**Load.** The server keeps the films, models and possible pairs in memory and shares them between requests. It builds them again after a change through its own interface, and at the latest after 30 seconds. The votes are in memory, too. A vote that the server itself has just stored is added to them; after any other change of the vote file all of it is read again. The daily pairs are drawn once a day. With 100 runs, 5,000 votes and two processors, a free round takes about 0.5 ms (20 ms before), the daily round 0.05 ms (20 ms) and a vote 0.1 ms (12 ms). In another run on the same machine it was four times as much. `go test ./internal/server -run - -bench Round -cpu 2` measures it.

## 4. Vote quality

- **Blind.** Before the vote the page receives a random-looking pair ID, the scene and two addresses that contain only this ID, `a` or `b`, and the visitor's own random ID. The public list of models is loaded for the price and time, but nothing connects it to a pair. Which film is A is random for every visitor.
- **Two seconds.** An answer is sent once both films have played for two seconds together. That is long enough to look at each film twice; flicker, frozen rain and wrong reflections show within the first second of looking. It is less than the three seconds on `/compare`, which waits before it accepts a touch. Here nobody waits: an early touch lights up at once, is sent when the two seconds are over, and can be changed until then. The number is a judgement, so each vote stores how long the films had played. If votes under four seconds agree less with later ones, we raise it.
- **Sent once.** One pair takes one vote. The stored votes decide that, so nothing can forget it, and two votes at the same moment count once. The browser adds a random key to the vote. If the answer gets lost and the same vote is sent again, the server recognises the key, stores nothing and repeats its answer.
- **About the same** is a full answer and counts as half a win for each.

## 5. The profile

A Bradley-Terry model with a normal prior (mean 0, standard deviation 1) on each base model's strength. A tie counts as half a win for each side. We find the most likely strengths with Newton's method and use the curvature there for the uncertainty (Laplace approximation). It needs no library and takes about a millisecond.

- **One order for everything**: the most likely strengths. A model without votes counts as average. The card, the menu and `/your-model` all use this order, so a model that lost its pairs never stands before one that the visitor has not seen, and the page says when it has no votes on a model. Among equals the AI judges decide, and models without their score come last. The card lists only the places before the first model that the visitor has not seen.
- **A favourite is named only** when the first of this order is the visitor's first with enough certainty, after at least 10 votes, and when they have seen every model at least once. This means every model that the feed can show: one with a film of a scene of which another model has a film, too. The leaderboard says for each scene whether there is such a film (`film`), by the same function that fills the rounds. Without this, a model whose runs have all failed would stand in the way for ever. Otherwise the page names the models that are missing. The page looks after every vote, so chance gets many tries, and with few models one of them leads easily. The server also asks most about the leading models, which gives chance even more tries. The threshold therefore depends on the number of models: 99.75% for two, 99% for three, 97.75% for four, 96.5% from five on. In simulations with 1,500 visitors who answer by coin toss, with pairs chosen as the server chooses them and a look after every vote up to 100, at most 3.5% were ever told of a favourite, for 2 to 12 models. (A fixed 90% gave 69% for two models and 37% for three.) A test counts it with a fixed seed, for these pairs and for random ones, and allows 5%. **The price:** a real taste takes many votes. In simulations with 11 models, 8% to 26% of the visitors with a real taste got a favourite within 100 votes, depending on how strong the taste was; with two models it was 72% to 88%. Of the favourites named, 98% to 100% were right. Until then the page says that it is too early.
- **Still in the running** are the models that hold the visitor's first place with 90% certainty, and every other model whose own chance is at least a third of an equal share (so that no model is "out" after one vote). Without a favourite there are always at least two. After a vote that changes the number, the page says "Your favourite: 8 left"; otherwise it says nothing.
- **Focus of "your eye"** = 1 minus the remaining variance of the difference between two models, divided by that variance before any vote, averaged over all pairs of models.
- **Different from the AI judges** is said only about a pair of models where you prefer one with 99.97% certainty, because there are many pairs and one of them always stands out by chance (at most 3.1% of coin-tossers ever see such a sentence, and the same test counts it), and the judges scored the other one at least 5 points higher.
- **`/your-model`** uses the same profile as the card, so without a need both name the same model. Only before the first vote does it show the order of the AI judges, and it says so. Its sentences count only votes on the models that fit the need. (A first version mixed the judges' scores into the visitor's votes. After one round the card and this page then named different models.) Its needs ("under $1 a scene by API", "runs on my own computer") are the rules of the "Which model should I choose?" block on the start page (`web/src/picks.ts`); only the order differs: there the judges, here your votes. The card uses the same two rules.
- **Prices.** A film is called cheaper than another only when both have an API bill. Electricity leaves out the computer, so it is never compared with a bill.

Votes from "versions" rounds do not enter the profile, because both films belong to one model.

The shared picture shows a still of the visitor's first model. Of all its scenes and moments the browser takes the one with the most light and detail.

## 6. What is stored

**On the device** (`rb_feed` in local storage): the visitor's own votes (scene, films, models, answer and time), the days played and the number of rounds. If storage is blocked or full, everything works for the visit, on all pages, and the page says that it will not be remembered. "Forget everything" deletes it together with the random voter ID, so that later votes cannot be connected to earlier ones. It does so in every open tab, whatever page it shows, and an answer that is still on its way is thrown away. To make that sure, no page trusts its own copy: each look asks the storage first, and each change starts from what is stored now.

**On the server**, in today's `votes.jsonl`. All new fields are optional and older lines are read as before:

| Field | Content |
| --- | --- |
| `round` | `free:<random>`, `daily:2026-12-22`, `close:<random>` or `versions:<random>` |
| `pair` | The random number of the ticket, so that a pair is judged once |
| `key` | The random key that the browser sent with the vote, so that the same vote sent again gets the same answer |
| `layout` | `stacked` or `side` |
| `watch_ms` | How long both films had played when the answer was given |

`light` comes from the playback change and says whether both films were light clips.

**A shared card** is a picture made in the browser, or a link that carries the names of the top models behind the `#`, which browsers do not send to servers. It holds no ID and no votes. The page that opens such a link shows the names only if they are models of this site, and says that nobody has checked them.

## 7. Failures

- A vote that does not get through is sent again by itself, up to three times, then the page offers a button. The next pair stays available.
- A pair that the server no longer accepts (after two hours or a restart) is replaced by a new round, without a question.
- With data saver or reduced motion, films wait for a touch on "Play" and the next pair is not loaded ahead (data saver), and nothing moves (reduced motion).

## 8. Is it any good? Measuring without tracking

Everything comes from `votes.jsonl`, with no cookie and no extra request: the share of rounds with a first vote that reach the tenth, how many voter IDs play a second round, how many come back on another day, and the median `watch_ms`. If rounds rise while `watch_ms` falls to the minimum, the page has become a slot machine and we should change it.

## 9. Decided

1. The menu has "Vote" and "Your model" in place of "Compare" and "Rate". The old pages stay and are linked from the feed.
2. A vote counts after two seconds of film.
3. There is no undo once the names are shown.
4. Votes from the daily round never count in the side-by-side rating.
5. What others chose is split into numbers only from ten other people on.
6. All versions of a model count as one model in the profile. The day changes at midnight UTC.
