# RFC: Films in Cloudflare R2

- **Status:** Live since 2026-12-23. On 2026-12-29, 186 of the 210 public masters and 190 of the 210 small copies came from the store. The rest, such as films over 500 MB and newer runs, still come from our server. Vote clips do too (section 3).
- **Date:** 2026-12-22
- **Scope:** where the two films of a run page come from: the master `showcase.mp4` and its small copy `web/showcase.mp4`. Scores, votes, stored JSON, page addresses and API answers do not change.

## 1. Problem

Our server sends every film through Cloudflare's CDN. [Cloudflare's terms](https://www.cloudflare.com/service-specific-terms-application-services/) say that customers below Enterprise must use one of its paid services "in order to serve video and other large files via the CDN", and that it may limit the CDN for those who do not. R2, its file storage, is [one of these services](https://www.cloudflare.com/service-specific-terms-developer-platform/).

## 2. Decision

- **Addresses stay the same.** Pages and the API keep `/media/<run>/showcase.mp4` and `/media/<run>/web/showcase.mp4`.
- **The server redirects a film to R2** when all of this is true: `REALISM_BENCH_FILMS_URL` is set, the run is public, and `films.json` in the store lists this film with the size and modification time of the local file. In every other case it serves the local file as before.
- **`realism-bench films` fills R2 and writes the list.** It uses [`rclone`](https://developers.cloudflare.com/r2/examples/rclone/) and lists a film only after it has read the whole copy back and compared size and SHA-256. Without `--apply` it only prints the plan. A stopped sync goes on where it was.
- **A film may change during a sync.** The sync uploads from a private temporary copy, one film at a time, and lists the film only if the file is unchanged and its run is still public. It skips other films, goes on, and ends with an error.
- **The web server never has the R2 keys.** Only `rclone` reads them, from the environment of the sync.
- **An object is named `<SHA-256>/showcase.mp4`.** A changed film gets a new name, so caches can keep an object for a year. The name does not contain the run.
- **Local films stay.** They are the way back.
- **The redirect is a 307 with `no-store`.** By default [the CDN keeps a 302 for 20 minutes](https://developers.cloudflare.com/cache/concepts/default-cache-behavior/), which would outlive a withdrawn run.
- **The server compares size and time, not the hash.** Hashing 83 MB for each view is too slow. The time catches a new film of the same size.
- **A bad address stops the server at the start.** If it were ignored, the move would look finished while every film still came from us. **A bad list does not stop it:** the server logs one line and serves local films.
- **Only these two files can be listed,** and the tile film of [`rfc-wall-films.md`](rfc-wall-films.md). A list that names a rating segment is refused.
- **No page change, CORS rule or Content-Security-Policy is needed.** No page reads film pixels or loads a film with `crossorigin`, and the server sends no such policy for its pages.

## 3. Blind votes

Clips in the votes keep their anonymous address on our server. They never redirect, not even when a clip is the same file as a master, and no answer or header names R2.

**Matching a clip to a run is already easy, and R2 does not make it much easier.** Masters and segments are public under `/media/`, and their exact size is enough to find the clip. R2 adds a hash for each master, which only confirms a match.

**This change does not finish the move: vote clips still go from our server through the CDN,** and so do segments under `/media/`. The CDN does not store vote clips, but it still carries them. The options:

| Option | Blind? | Problem |
| --- | --- | --- |
| Signed R2 addresses with random names | Only with a new name for each showing | A vote reveals the run. If the name comes back in a later pair, that pair is no longer blind. [Signed addresses do not work on our own domain](https://developers.cloudflare.com/r2/api/s3/presigned-urls/). |
| A host name outside the CDN | Yes | It shows the server's address and removes the CDN's protection. |
| **A small Worker in front of a private bucket** | Yes | More code. The free plan has [100,000 requests a day](https://developers.cloudflare.com/workers/platform/pricing/). |

**Recommendation: the Worker, in its own RFC.** Our server gives each showing a short-lived encrypted token, and the Worker sends the clip without its name, hash or date. The same RFC should decide whether segments stay public under `/media/`.

## 4. Steps for the owner

**Cost.** Masters (15.9 GB) and small copies (1.4 GB) are 17.3 GB. R2 [rounds up to 18 GB and gives 10 GB free](https://developers.cloudflare.com/r2/pricing/), so 8 GB cost **about $0.15 a month**, or $0.33 if the account already uses its free 10 GB. This uses $0.0185 per GB, [the price from January 1, 2027](https://developers.cloudflare.com/changelog/post/2026-12-08-r2-pricing-update/) (March 15 for accounts that subscribed before; $0.015 until then). Traffic is free. The first 10 million reads a month are free, then $0.36 per million. 100 new runs add about 9 GB, or $0.17 a month.

1. **Turn on R2** in the Cloudflare account that holds the site's domain. [The bucket and the domain must be in the same account](https://developers.cloudflare.com/r2/buckets/public-buckets/).
2. **Create one bucket** with Standard storage. Leave its public development URL (`r2.dev`) off: it is rate-limited and meant for tests.
3. **Connect a custom domain** to the bucket, such as `films.<our domain>`, under Settings, Custom Domains. This makes the bucket public. [Visitors cannot list it](https://developers.cloudflare.com/r2/buckets/public-buckets/).
4. **Create an API token** with "Object Read & Write" for this bucket only, and an end date.
5. **Run the sync** on the machine with the store, after the small copies are made. The temporary folder needs free space for the largest film (757 MB); `TMPDIR` chooses it. Enter the two keys in that shell only:

   ```bash
   export RCLONE_CONFIG_FILMS_TYPE=s3 RCLONE_CONFIG_FILMS_PROVIDER=Cloudflare RCLONE_CONFIG_FILMS_ENV_AUTH=true
   export RCLONE_CONFIG_FILMS_ENDPOINT=https://<account id>.r2.cloudflarestorage.com
   read -rs AWS_ACCESS_KEY_ID; read -rs AWS_SECRET_ACCESS_KEY; export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
   realism-bench films                                    # prints the plan
   realism-bench films --remote films:<bucket> --apply    # RCLONE_BWLIMIT=10M limits the speed
   ```

6. **Check one object** with `curl -sI -r 0-99 https://films.<our domain>/<SHA-256>/showcase.mp4`. Expect 206 and `cache-control: public, max-age=31536000, immutable`.
7. **Set `REALISM_BENCH_FILMS_URL=https://films.<our domain>`** and restart the server. Purge the CDN's stored `/media/` films, or wait two hours. Open a run page, seek, and open the full-quality film.
8. **Run the sync again after new runs.** Until then the server serves their films itself.

**To go back,** remove the setting and restart. The bucket can be deleted later.

**To withdraw a film,** hide the run and run the sync again. The server stops redirecting at once, but the object stays public for anyone who has its address. The sync names such objects. Delete them in R2 and [purge them from the CDN](https://developers.cloudflare.com/r2/reference/consistency/).

## 5. Not covered

- **Vote clips and segments** (section 3), pictures (7.8 GB) and archived films. The terms also name "a disproportionate percentage of pictures".
- **If R2 fails, the films fail.** The page tries the copy and then the master, but both are in R2. Going back is one setting.
- **Films over 500 MB stay on our server.** The CDN does [not cache files over 512 MB](https://developers.cloudflare.com/cache/interaction-cloudflare-products/r2/) below Enterprise, and in production about 1 in 3 range requests for them got the whole file instead, which can break seeking.
- **Scripts that download films** must follow redirects (`curl -L`).

## 6. Tested and not confirmed

**Tested on one machine,** with Chrome, a second server in R2's place, a 23 MB copy and a 502 MB master:

- The page plays and seeks through the redirect. If the copy is missing or breaks, the page goes on to the master. "Open the full-quality film" plays and seeks.
- The sync works with the real `rclone` and a local S3 server, also for uploads in parts.
- A view with three seeks made 7 reads of the copy, and up to about 130 of this very heavy master. Even if every read were paid, 10 million free reads are over 75,000 such master views a month.

**Not confirmed:**

- Whether a read from the CDN cache is free of the R2 read fee, and how a range is counted. The documentation does not say.
- The real R2. Step 6 checks its headers and ranges. The documentation says that the CDN [caches `.mp4`](https://developers.cloudflare.com/cache/concepts/default-cache-behavior/) and [answers ranges](https://developers.cloudflare.com/cache/reference/range-requests/), and that [one upload may be 5 GiB](https://developers.cloudflare.com/r2/platform/limits/).
- The site's Cloudflare settings. A cache rule that ignores `no-store` would keep redirects. A Content-Security-Policy added there must allow the films address in `media-src`.
- Browsers other than Chrome. Check Safari in step 7.
- Whether another site reads our films in a way that needs CORS. If so, the bucket needs [a CORS rule](https://developers.cloudflare.com/r2/buckets/cors/).
