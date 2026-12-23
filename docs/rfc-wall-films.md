# RFC: Films on the Home Page

- **Status:** Proposed. The code is in this change. The films are not uploaded; that needs the owner's approval.
- **Date:** 2026-12-23
- **Scope:** the wall of the home page. Votes, scores, the run page and the films they use do not change.

## 1. Problem

The home page has no film. Its play button changes a still every 1.2 seconds, which looks like a very slow film, and without a press nothing moves at all.

## 2. Decision

**The films on the screen start by themselves,** muted, in step and in a loop, on phones and computers. The controls stay: pause and play, the scenes, and the moments.

| Question | Answer |
| --- | --- |
| Which pictures get a film? | Those with at least half of their tile on the screen, nearest to the middle first: at most **6 on a phone, 20 elsewhere** (section 4). |
| Scrolling | 0.15 s after a scroll, pictures that left lose their film and new ones get one. A new film joins the others in step, and they do not stop for it. With no picture on the screen, all films wait. |
| "Show all" | The new pictures on the screen get films in the same way. |
| Another scene | If the films play, those of the new scene start from the still that is shown. If they are paused, the new scene is a still until play is pressed. |
| A moment | The films jump there, and go on if they were playing. |
| The large view | It still shows stills. The wall waits behind it, and goes on at the moment that was chosen there. |
| Tiles without a tile film | They take no place among the 6 or 20. |
| Pictures without a film | They show the still nearest to the clock of the films, so that the wall never compares different moments for long. |
| The clock | A bar on the timeline follows the films. The nearest moment is marked. The chosen one, for the keyboard and screen readers, and the address change only when the visitor chooses something. |

**The still stays until the first picture of the film is painted over it.** Nothing moves and nothing flashes black.

**Films do not start by themselves** with reduced motion, with data saver, or when the browser refuses, as phones do in low-power mode. The play button is then filled with colour, and a tap starts the films.

**A scene without tile films works as before,** with stills that step on a press. The button then shows a row of pictures, not the triangle of a player. Playing under the resting mouse is gone, because the films play anyway.

## 3. The tile film

`web/tile.mp4`: H.264, 640x360, every frame of the film, CRF 30, at most 700 kbit/s, a keyframe at least every 60 frames, no sound, no metadata, the index first.

The small copy of the run page is too heavy for a wall: 5.7 MB at the median and up to 34 MB.

| Scene | Length | Tile films, average | Largest |
| --- | --- | --- | --- |
| Wet parking lot | 10 s | 0.22 MB | 0.95 MB |
| Whiskey glass | 10 s | 0.07 MB | 0.23 MB |
| Rainy window | 10 s | 0.09 MB | 0.30 MB |
| Sunset sailboat | 16 s | 0.62 MB | 1.14 MB |
| Midnight diner | 45 s | 1.11 MB | 2.66 MB |

**All 190 published runs: 78 MB.** The wall shows 95 of them. Each film has as many frames as its small copy.

At 480x270 nine sailboat films were about 40% smaller, but they look soft on phones, where a tile is about 550 real pixels wide.

**Where they are made:** on the machine that submits, like the small copy and the light clips, not on the server.

| | On the server, in the background | **On our machine, then uploaded** |
| --- | --- | --- |
| Work for one film | 3 to 5 s of processor time and 150 MB of memory, measured with 2 processors | the same, but not on the server |
| All published runs | about 15 minutes of one of its two processors | done |
| Needs | `ffmpeg` on the server, which would then open files that came from outside | an upload |
| New runs | made after the upload | made by `submit` |

The server has the time for it. The reason against it is that a program as large as `ffmpeg` should not read uploaded files beside the votes. Nothing in this repository says whether it is installed there.

**Upload:** `kind=tile`, with the rules of [`rfc-web-video-copies.md`](rfc-web-video-copies.md), section 2. At most 4 MiB. A new master deletes the old tile film. The leaderboard names the tile film of a scene in `tile_film_url`, only if it exists. Answers for Suite 1.0 and for scoring v2.2 stay as they were published, without it. So no page asks for a missing one, and no browser remembers a 404.

**Blind votes:** the tile film is public under the name of its run, like the master. It has its own name, size, frame size and encoding, and shares no bytes or address with a light clip. The voting pages do not use it, and neither its address, its size nor its timing says anything about a clip there. It shows nothing that the public master does not show.

Two things do change. Whoever opens the home page now sees the films move beside their names, not only stills, and may recognise one in a later vote. And a program that compares the pictures of a clip with the public films has less to download: 1 to 19 MB for all 19 models of a scene, instead of 50 to 367 MB of small copies. Both were possible before.

## 4. How many at once

- **Phones: 6.** Google's requirements for fast Android phones ask for [at least 6 films decoded at once](https://source.android.com/docs/compatibility/17/mpc). A film beyond what a phone can do fails, and its picture stays a still. **This was not measured on a real phone.**
- **Elsewhere: 20.** That is every tile that fits on a large screen. Twenty films of this size have fewer pixels than three films at 1080p.

| 19 films at once in Chrome, decoded without a graphics card | 4 processors | 2 processors |
| --- | --- | --- |
| Speed | 0.99 to 1.00 | 1.00 |
| Frames dropped | 1.5% | 7.7% |

The machine was busy with other work.

## 5. Playing

`web/src/wallPlayer.ts` plays them. The votes keep `together.ts`, unchanged: there two films always wait for each other, and here a slow film must never hold up the others.

There is one clock: the film that is furthest leads it. Every other film follows it for itself.

- A small distance to the clock is closed by speed. A film more than a second behind is sent a little ahead, waits there, and starts when the clock comes by.
- The first films wait at most 1.5 s for slower ones, and at a jump or the loop at most 0.4 s.
- The clock stands only when no film has data. When one film has, it goes on.
- **Nothing is counted against a slow film.** A film gives its place back to the still only if it breaks, or gets no data at all for 15 seconds. It is tried again when play is pressed, when its picture comes back on the screen, and when its scene does.
- If no film can be played, the play button waits for a tap, which tries again.
- If a browser refuses single films after a tap, they stay stills until the next tap anywhere on the page.

Films are streamed, not loaded whole first as in the votes, so that they start sooner.

## 6. Measured

Chrome without a graphics card, with a private copy of the page and the real films over HTTP/2. The slow line has 1.2 MB/s and 60 ms. The numbers come from `web/tests/chrome/wall.mjs`.

| Slow line | Before | Phone, 390x844 | Computer, 1440x900 |
| --- | --- | --- | --- |
| Films run, from opening the page | never | **2.2 to 3.0 s** | **2.9 to 3.8 s** |
| **After 3 minutes on the parking lot, 17 loops** | | **4 of 4 films run** | **8 of 8 films run** |
| Longest time that one of them stood still in the 3 minutes | | 0.13 s | 0.38 s |
| Speed against the clock | | 0.99 to 1.00 | 0.99 to 1.00 |
| Films apart, median | | 0 to 3 ms | 0 to 3 ms |
| Frames dropped in the 3 minutes | | 3% | 7% |
| Frames dropped in the first 16 seconds | | 1 to 10% | 7 to 17% |
| Frames dropped while scrolling through the whole page | | 30% | 7% |
| Films at once: opening, whole page | 0 | 4, at most 6 | 8, at most 15 |
| Memory of all of Chrome | 284 MB | 291 to 383 MB | 306 to 420 MB |
| Films loaded by opening the page: parking lot, sailboat, diner | 0 | 0.8, 2.9, 5.1 MB | 1.3, 5.1, 8.9 MB |
| Films loaded by showing all models and scrolling to the end: parking lot, diner | 0 | 3.6, 9.9 MB | 3.4, 12.7 MB |
| Requests that failed | 0 | 0 | 0 |

The two runs of 3 minutes were made at the same time. The dropped frames are an upper limit: the machine was busy with other work, with a load of about 2.5 times its number of processors, and Chrome also counts the pictures that it skips at the start. On a quieter machine the films ran after 2.3 to 2.7 s on the phone and 2.6 to 3.0 s on the computer. The memory before is for a phone.

| What goes wrong, or what the visitor does (phone, slow line) | Result |
| --- | --- |
| One film never arrives | The other three start 1.5 s after they were asked for. |
| One film breaks | The other three start as usual. |
| The browser refuses to start films | Filled play button. One tap, and they play 0.6 s later. With reduced motion as well: also one tap, 1.3 s. |
| No film can be loaded at first | Filled play button. A tap tries again, and they play 0.9 s later. |
| Pause, scroll to other pictures, play | The new films go on where the clock was. |
| Scroll by two rows | The new films are in step within 0.6 s. |
| No tile film exists yet | Stills, no request for a film, no error. |

**Not tested:** real phones, Safari and Firefox.

## 7. Steps for the owner

1. **Deploy** this version. The old one refuses `kind=tile`.
2. **Upload** the films, which are made already: `go run ./scripts/lightclips upload -server <address> -out <folder>` prints the plan, and `-send -public` sends them. New runs need nothing: `submit` makes and sends theirs.
3. **Later, if wanted: run the films sync** of [`rfc-films-r2.md`](rfc-films-r2.md) again. Until then our server sends the tile films itself. After it, a server older than this change refuses the whole film list and sends every film itself.

**To go back,** delete the `web/tile.mp4` files. The page then shows stills. If the server goes back to an older version after step 3, its film list must be made again without the tile films.

## 8. Later

- Films in the large view.
- **A lighter small copy for the run page.** 38 of the 190 copies are over 12 MB: 26 of the 45-second diner, up to 34.4 MB, and 12 of the sailboat, up to 12.6 MB. All are at the limit of 6 Mbit/s. On the first 20 s of three diner copies, lighter settings gave:

  | Setting | Size, against today | SSIM against today's copy |
  | --- | --- | --- |
  | 1920x1080, CRF 28, at most 3 Mbit/s | 49%, 60%, 79% | 0.885, 0.947, 0.988 |
  | 1280x720, CRF 27, at most 2.5 Mbit/s | 35%, 40%, 34% | 0.852, 0.934, 0.980 |

  No copy could then be over 17 or 14 MB. **Proposal:** a second copy at 1280x720 for phones only, as they show the film at most about 1200 real pixels wide. Computers keep today's copy. Nothing of this is in this change.
