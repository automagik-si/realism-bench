# RFC: Previews of Shared Links

- **Status:** Proposed
- **Date:** 2026-12-22
- **Scope:** the `<head>` of the HTML pages. Scores, API responses and stored data do not change.

## 1. Problem

X, WhatsApp, Discord and LinkedIn read only the HTML that the server sends. Today that is the same `index.html` for every address: no picture, the text of the home page, and `canonical` and `og:url` pointing at the home page. A service that follows `og:url` shows the home page even for a link to a run.

## 2. Pictures

- **Run page:** the frame that the list already shows for the run, at its existing address with `?w=1280`. This is a JPEG of 1280×720. There is no new picture code.
- **All other pages:** one fixed file, `/assets/share/home-1.jpg`, 1200×630: "Wet parking lot" at 0:05 by the four best-placed models on the list, two by two. It is made once, from published frames, and committed. It has no names and claims no order, so a new ranking does not make it wrong.

There is no text in either picture. Text would need a font renderer on the server, and a wrong number in a picture cannot be corrected.

From memory, not checked against the services' documentation: they accept JPEG, prefer about 1200×630, and crop 16:9 slightly at the top and bottom. The strictest size limit is WhatsApp's, at about 300 to 600 KB. All 95 frames in the local test store are smaller than that at 1280 px: median 122 KB, largest 355 KB, three over 300 KB.

## 3. Text

| Page | Title | Description |
| --- | --- | --- |
| Run | `gpt-6.3-astra · Wet parking lot · Realism Mark` | "A film drawn only by code that an AI model wrote. Picture score by an AI judge: 83 of 100. Provisional, scoring v2.2." |
| Home, How it works, Compare, Rate | the page's browser title | one fixed sentence without results |

- **The judge's score is the only number.** It comes from `judgeVerdictFor`, which the API uses too. If it is missing, partial or invalid, that sentence is left out. The total score, rank, cost and time stay out: they depend on votes, other runs or corrections.
- **"Provisional" is always there** until the owner declares the scores final. With v2.3 the text says "by AI judges".
- **The model name is the public model ID**, as in the API. The site's nicer spelling exists only in TypeScript, and copying those rules is not worth it.
- **Home page:** "coded by every AI model" becomes "coded by AI models".
- **Only published Suite 2.0 runs that passed get their own tags.** The rule is the one for `/media/`: visible, and the exact stored or public ID. Every other `/runs/` address gets the same general page, byte for byte, whether the run is hidden or does not exist.

## 4. When scores change

The services keep a preview for days or longer, and we cannot recall it. An old post can therefore show an old score, which is why the text names the scoring version and says "provisional". The server builds the tags on every request, so a new fetch after the switch to v2.3 shows the new score. If a run is withdrawn, its picture address answers 404, but copies held by the services remain.

## 5. Cost and safety

- **Work per request:** a run page reads the records of one run. An address that is not a stored ID reads the records of one scene, as the API does today. Nothing is scored.
- **Pictures:** the existing limits apply: each is made once, two at a time, at most 64 waiting, 48 MB kept in memory. Making one took 0.3 s (median) and 0.6 s at most. When the queue is full, the original PNG of 2 to 4 MB is sent, which some services may refuse.
- **Names:** Go's `html/template` writes the tags and escapes HTML. Control characters are removed and names are cut at 80 characters.
- **Addresses:** absolute links start with a constant, `https://realism.automagik.si`, as `canonical` and the sitemap do today. The `Host` header is never read. Only `serve` writes these tags; `view` is local and keeps the general ones.

`index.html` marks the block to replace with two comments. If they are missing, the server sends the file unchanged.

## 6. Tests

- **Go:** the tags of each page; a hidden, failed, unknown and malformed run address give identical pages; missing, partial and invalid judge scores; v2.2 and v2.3 give the API's number; names with HTML, quotes and control characters; a false `Host` header; both comments exist in the built `index.html`; the picture address answers with a JPEG.
- **Local:** a script reads the served HTML without JavaScript and checks the size and format of each picture.
- **Only after publishing:** how each service crops and shortens, whether it accepts the picture, how long it keeps it, and whether the CDN lets the services through and does not keep the HTML.
