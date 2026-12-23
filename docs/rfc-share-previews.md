# RFC: Previews of Shared Links

- **Status:** Accepted
- **Date:** 2026-12-22
- **Scope:** the `<head>` of the HTML pages. Scores, API responses and stored data do not change.

X, WhatsApp, Discord and LinkedIn read only the HTML that the server sends. Before this change every address got the same `index.html`: no picture, the text of the home page, and `canonical` and `og:url` pointing at the home page, even for a run.

## 1. Pictures

- **Run page:** the frame that the list already shows, at its existing address with `?w=1280&share=1` (JPEG, 1280×720). If a run has no frame that can be made small, its preview has no picture: the shared one below would show other models' work under its name.
- **All other pages:** one committed file, `/assets/share/home-1.jpg` (1200×630): "Wet parking lot" at 0:05 by the four best-placed models, two by two. It shows no names or order, so a new ranking does not make it wrong. It has 152 KB, and nothing important sits at its top or bottom edge, where X crops to about 2:1.

Neither picture contains text: that would need a font renderer, and a wrong number in a picture cannot be corrected.

The tags also give the picture's type, width, height and an alternative text: what the scene shows, and that code by an AI model drew it (for a mixed run, code by AI). `twitter:card` is `summary_large_image`, without which X shows only a small picture.

| Service | Limits for the picture | Source |
| --- | --- | --- |
| WhatsApp | under 600 KB, at least 300 px wide, at most 4:1 | official documentation; many guides say 300 KB |
| LinkedIn | at least 1200×627, at most 5 MB | guides only |
| X | at least 300×157, about 2:1, at most 5 MB | guides only |

The 95 frames in the local test store have a median of 125 KB at 1280 px. The largest has 364 KB (1 KB = 1,000 bytes), so all meet the official limit, but a few exceed 300 KB.

## 2. Text

| Page | Title | Description |
| --- | --- | --- |
| Run | `gpt-6.3-astra · Wet parking lot · Realism Mark` | "A film drawn only by code that an AI model wrote. Picture score by an AI judge: 83 of 100. Provisional, scoring v2.2." |
| Mixed run | `Wet parking lot · Realism Mark` | "A film drawn only by code that AI wrote. The log does not show that the model this run is named after did all of the work, so the run gets no rank." |
| Others | the browser title | one fixed sentence without results |

- **The judge's score is the only number,** from the function that the API uses. If it is missing, partial or invalid, its sentence is left out. In v2.3 the text says "AI judges", by the same rule as the page. Total, rank, cost and time stay out, because they depend on votes, other runs or corrections.
- **"Provisional" stays** until the owner declares the scores final.
- **A mixed run** (RFC v2.3, section 7) is not presented as a result of the model it is named after: its preview has no model name and no score. The text says only what the log does not show, because a hidden name can be the model itself. In v2.2 it leaves out the rank. In v2.3 corrections are applied first, as on the run page.
- **The model name is the public model ID** without its provider path, at most 80 characters. The nicer spelling exists only in TypeScript.
- **Only visible Suite 2.0 runs that passed get their own tags,** by exact ID, as for `/media/`. Every other `/runs/` address gets the same general page, byte for byte, whether the run is hidden or does not exist.

## 3. When scores change

The services keep previews for days or longer, and we cannot recall them. Old posts can show an old score, so the text names the scoring version. The server builds the tags on every request: a new fetch after the switch to v2.3 shows the new score. The picture of a withdrawn run answers 404, but copies held by the services remain.

For caches in between, the HTML pages say `Cache-Control: no-cache`, and the pictures of runs say `max-age=3600`, also in a 404. There, a withdrawn picture is gone after an hour at most. Films, other pictures and the files of the site are cached as before. The shared picture gets a new name when it changes.

## 4. Cost and safety

- **Per request:** the records of one run are read. For an address that is not a stored ID, it is the records of one scene, as in the API today.
- **Pictures:** each small picture is made once and then kept in `small-frames` in the store (at most 1 GB, the oldest go first; today about 2,000 files and 120 MB). The name depends on the size and the time of the original, so a changed original gets a new one. The folder is only a copy and can be deleted. Every request still passes the check that the run is public. `serve` makes the pictures ahead, one at a time and never while a visitor waits. At most two are made at once, always with one processor left free, and at most 64 wait. A client that leaves is taken out of the queue. With a full queue, the answer is a 503 with `Retry-After` and `no-store`, and the pages ask again by themselves. The original PNG of 2 to 4 MB is sent only when no small picture can be made of it.
- **Names:** `html/template` escapes them. Control and invisible characters are removed.
- **Addresses** start with the constant `https://realism.automagik.si`, as `canonical` and the sitemap do today. The `Host` header is never read. Only `serve` writes these tags; `view` is local.

Two comments in `index.html` mark the block to replace. Without them the file is sent unchanged.

## 5. Tests

- **Go:** the tags of each page; identical pages for hidden, failed, unknown and malformed run addresses; missing, partial and invalid scores; the API's score in v2.2 and v2.3; names with HTML and control characters; a false `Host`; both comments in the built `index.html`; a JPEG at the picture address; the caching of pages, pictures and other files.
- **Local check, not in the repository:** a script read every page of the test store without JavaScript. All 165 runs had the score of the API, and all pictures had the promised size and format.
- **Only after publishing:** how each service crops, shortens and caches, whether it accepts the pictures, and whether the CDN lets it through and does not keep the HTML.
