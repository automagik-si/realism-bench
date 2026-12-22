import type { AnchorHTMLAttributes, MouseEvent } from "react";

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
