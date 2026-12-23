/**
 * Loads whole films into memory, so that nothing can stall once they play, and so that the next
 * ones are there before they are needed. Meant for the light clips (a few MB each).
 */

/** So many seconds may a download receive nothing at all while the page is in front of the visitor. */
const DEAD_S = 15;

export interface FilmLoad {
  /** The address to give to a video element. */
  src: Promise<string>;
  /** Bytes so far, and in all (0 while unknown). */
  got: number;
  size: number;
  onProgress?: () => void;
}
interface Entry extends FilmLoad {
  end: () => void;
}

const loads = new Map<string, Entry>();

const hidden = () => typeof document !== "undefined" && document.hidden;
/** Resolves once the page is in front of the visitor, or once nobody wants the film any more. */
function inFront(stop: AbortSignal): Promise<void> {
  return new Promise((done) => {
    function look() {
      if (hidden() && !stop.aborted) return;
      document.removeEventListener("visibilitychange", look);
      stop.removeEventListener("abort", look);
      done();
    }
    if (!hidden() || stop.aborted) return done();
    document.addEventListener("visibilitychange", look);
    stop.addEventListener("abort", look);
  });
}

/**
 * Starts a download, or joins the one that is running or done. One that failed is forgotten, so
 * that the next call asks again. A hidden page is no reason to fail: phones slow its downloads down
 * or end them, and then they start again when the visitor is back.
 */
export function loadFilm(url: string, urgent = true): FilmLoad {
  const old = loads.get(url);
  if (old) return old;
  const stop = new AbortController();
  let blobURL = "";
  let ended = false;
  const entry: Entry = {
    got: 0,
    size: 0,
    src: Promise.resolve(""),
    end() {
      ended = true;
      stop.abort();
      if (blobURL) URL.revokeObjectURL(blobURL);
    },
  };
  entry.src = (async () => {
    for (;;) {
      let away = hidden();
      let quiet = 0;
      const noticed = () => ((away = true), (quiet = 0));
      if (typeof document !== "undefined") document.addEventListener("visibilitychange", noticed);
      // It counts seconds instead of looking at the clock, because on a locked phone no timer runs.
      const timer = setInterval(() => (hidden() ? (quiet = 0) : ++quiet >= DEAD_S && stop.abort()), 1000);
      let refused = false;
      try {
        const r = await fetch(url, { signal: stop.signal, priority: urgent ? "auto" : "low" } as RequestInit);
        refused = !r.ok || !r.body;
        if (refused) throw new Error(String(r.status));
        entry.size = Number(r.headers.get("Content-Length")) || 0;
        entry.got = 0;
        const parts: Uint8Array<ArrayBuffer>[] = [];
        for (const reader = r.body!.getReader(); ; ) {
          const { done, value } = await reader.read();
          if (done) break;
          quiet = 0;
          parts.push(value as Uint8Array<ArrayBuffer>);
          entry.got += value.length;
          entry.onProgress?.();
        }
        if (ended) throw new Error("dropped");
        return (blobURL = URL.createObjectURL(new Blob(parts, { type: r.headers.get("Content-Type") ?? "video/mp4" })));
      } catch (why) {
        if (ended || refused || !away || stop.signal.aborted) throw why;
      } finally {
        clearInterval(timer);
        if (typeof document !== "undefined") document.removeEventListener("visibilitychange", noticed);
      }
      await inFront(stop.signal);
      if (ended) throw new Error("dropped");
    }
  })();
  // Whoever waits for it hears of it.
  entry.src.catch(() => loads.get(url) === entry && loads.delete(url));
  loads.set(url, entry);
  return entry;
}

/** Forgets a film: stops its download and gives its memory back. */
export function dropFilm(url: string) {
  loads.get(url)?.end();
  loads.delete(url);
}

/** Loads the next films at low priority. They wait here until useTogether asks for them, or until dropFilm. */
export function preloadFilms(urls: string[]) {
  urls.forEach((u) => loadFilm(u, false));
}
