/**
 * Loads whole films into memory, so that nothing can stall once they play, and so that the next
 * ones are there before they are needed. Meant for the light clips (a few MB each).
 */

/** So long may a download receive nothing at all. */
const DEAD_MS = 15_000;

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

/** Starts a download, or joins the one that is running or done. */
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
    let timer = setTimeout(() => stop.abort(), DEAD_MS);
    try {
      const r = await fetch(url, { signal: stop.signal, priority: urgent ? "auto" : "low" } as RequestInit);
      if (!r.ok || !r.body) throw new Error(String(r.status));
      entry.size = Number(r.headers.get("Content-Length")) || 0;
      const parts: Uint8Array<ArrayBuffer>[] = [];
      for (const reader = r.body.getReader(); ; ) {
        const { done, value } = await reader.read();
        if (done) break;
        clearTimeout(timer);
        timer = setTimeout(() => stop.abort(), DEAD_MS);
        parts.push(value as Uint8Array<ArrayBuffer>);
        entry.got += value.length;
        entry.onProgress?.();
      }
      if (ended) throw new Error("dropped");
      return (blobURL = URL.createObjectURL(new Blob(parts, { type: r.headers.get("Content-Type") ?? "video/mp4" })));
    } finally {
      clearTimeout(timer);
    }
  })();
  entry.src.catch(() => {}); // whoever waits for it hears of it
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
