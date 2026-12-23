import { useCallback, useEffect, useState, type AnchorHTMLAttributes, type MouseEvent } from "react";

const CHANGE = "rb:navigate";

/** Goes to a page of this site without reloading it. */
export function navigate(to: string, state: object = {}) {
  window.history.pushState(state, "", to);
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

const isOver = (name: string) => (window.history.state as { over?: string } | null)?.over === name;

/**
 * Something that covers the page, such as a menu. It is an entry of the history, so the Back button of
 * a phone closes it and does not leave the page.
 */
export function useOver(name: string): { on: boolean; open: () => void; close: () => void } {
  const [on, setOn] = useState(() => isOver(name));
  useEffect(() => {
    const look = () => setOn(isOver(name));
    window.addEventListener("popstate", look);
    return () => window.removeEventListener("popstate", look);
  }, [name]);
  const open = useCallback(() => {
    if (!isOver(name)) window.history.pushState({ ...window.history.state, over: name }, "");
    setOn(true);
  }, [name]);
  const close = useCallback(() => {
    setOn(false);
    if (isOver(name)) window.history.back();
  }, [name]);
  return { on, open, close };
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
