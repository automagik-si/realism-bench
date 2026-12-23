import { useEffect, useMemo, useState, type AnchorHTMLAttributes, type MouseEvent } from "react";

const CHANGE = "rb:navigate";

/** Goes to a page of this site without reloading it. */
export function navigate(to: string, state: object = {}) {
  window.history[over() ? "replaceState" : "pushState"](state, "", to);
  window.dispatchEvent(new Event(CHANGE));
}

export function onNavigate(listener: () => void): () => void {
  window.addEventListener(CHANGE, listener);
  window.addEventListener("popstate", listener);
  return () => {
    window.removeEventListener(CHANGE, listener);
    window.removeEventListener("popstate", listener);
  };
}

/** Changes the query of the current address, so that it can be shared, without a history entry. */
export function setQuery(values: Record<string, string>) {
  const url = new URL(window.location.href);
  for (const [k, v] of Object.entries(values)) {
    if (v) url.searchParams.set(k, v);
    else url.searchParams.delete(k);
  }
  window.history.replaceState(window.history.state, "", url);
}

/** What lies over the page, by the present entry of the history. */
const over = () => (window.history.state as { over?: string } | null)?.over;

/**
 * Something that covers the page, such as a menu. It is an entry of the history, so the Back button of
 * a phone closes it and does not leave the page. A link inside it takes the place of that entry.
 */
export function overPage(name: string, show: (on: boolean) => void) {
  let leaving = false; // back() has been called, and the history has not moved yet
  const look = () => {
    leaving = false;
    show(over() === name);
  };
  return {
    /** A page starts without it, also after a reload with it open. */
    start() {
      if (over() === name) window.history.replaceState({ ...window.history.state, over: undefined }, "");
      window.addEventListener("popstate", look);
      return () => window.removeEventListener("popstate", look);
    },
    open() {
      if (leaving) return;
      if (over() !== name) window.history.pushState({ ...window.history.state, over: name }, "");
      show(true);
    },
    close() {
      show(false);
      if (leaving || over() !== name) return;
      leaving = true;
      window.history.back();
    },
  };
}

export function useOver(name: string): { on: boolean; open: () => void; close: () => void } {
  const [on, setOn] = useState(false);
  const page = useMemo(() => overPage(name, setOn), [name]);
  useEffect(page.start, [page]);
  return { on, open: page.open, close: page.close };
}

type LinkProps = AnchorHTMLAttributes<HTMLAnchorElement> & { href: string; state?: object };

/** A real link: it can be copied, opened in a new tab and followed without JavaScript events. */
export function Link({ href, state, onClick, ...rest }: LinkProps) {
  function follow(e: MouseEvent<HTMLAnchorElement>) {
    onClick?.(e);
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    navigate(href, state);
  }
  return <a href={href} onClick={follow} {...rest} />;
}

/**
 * The address of a run. The vote cutoff of the list travels in the history state, so that the run
 * page counts the same votes; an address that already names a cutoff keeps it.
 */
export function runLink(id: string, cutoff?: string): { href: string; state: object } {
  const named = new URLSearchParams(window.location.search).get("vote_cutoff")?.trim();
  const query = named ? `?vote_cutoff=${encodeURIComponent(named)}` : "";
  return { href: `/runs/${id}${query}`, state: { cutoff: cutoff ?? "" } };
}
