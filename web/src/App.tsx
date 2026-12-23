import { lazy, Suspense, useEffect, useLayoutEffect, useRef, useState } from "react";
import { FamilyDrawer } from "./components/FamilyDrawer";
import { PRIVACY_POLICY_URL, PrivacyNotice } from "./components/PrivacyNotice";
import { Link, onNavigate } from "./nav";
import { Home } from "./pages/Home";

const Run = lazy(() => import("./pages/Run").then((m) => ({ default: m.Run })));
const Compare = lazy(() => import("./pages/Compare").then((m) => ({ default: m.Compare })));
const Rate = lazy(() => import("./pages/Rate").then((m) => ({ default: m.Rate })));
const Vote = lazy(() => import("./pages/Vote").then((m) => ({ default: m.Vote })));
const YourModel = lazy(() => import("./pages/YourModel").then((m) => ({ default: m.YourModel })));
const About = lazy(() => import("./pages/About").then((m) => ({ default: m.About })));

const ALEXANDRIA_REPO_URL = "https://github.com/automagik-si/alexandria";

type Page = "home" | "vote" | "yours" | "compare" | "rate" | "about" | "run";

interface Route {
  page: Page;
  id: string;
  voteCutoff?: string;
}

/** An address with a broken % sign stays as it is; no run has such a name. */
function decoded(text: string): string {
  try {
    return decodeURIComponent(text);
  } catch {
    return text;
  }
}

function readRoute(): Route {
  const p = window.location.pathname.replace(/\/+$/, "") || "/";
  const voteCutoff = new URLSearchParams(window.location.search).get("vote_cutoff")?.trim() || undefined;
  if (p === "/vote" || p === "/your-model") return { page: p === "/vote" ? "vote" : "yours", id: "" };
  if (p === "/arena" || p === "/compare") return { page: "compare", id: "" };
  if (p === "/eval" || p === "/rate" || p === "/reality") return { page: "rate", id: "" };
  if (p === "/methodology" || p === "/about") return { page: "about", id: "" };
  if (p.startsWith("/runs/")) {
    // The list hands over its cutoff, so that both pages count the same votes.
    const handed = (window.history.state as { cutoff?: string } | null)?.cutoff || undefined;
    return { page: "run", id: decoded(p.slice("/runs/".length)), voteCutoff: voteCutoff ?? handed };
  }
  return { page: "home", id: "", voteCutoff };
}

const NAV: { page: Page; href: string; label: string }[] = [
  { page: "home", href: "/", label: "Results" },
  { page: "vote", href: "/vote", label: "Vote" },
  { page: "yours", href: "/your-model", label: "Your model" },
  { page: "about", href: "/about", label: "How it works" },
];

const TITLES: Record<Page, string> = {
  home: "Realism Mark · Which AI model codes the most realistic film?",
  vote: "Which film looks more real? · Realism Mark",
  yours: "Your model · Realism Mark",
  compare: "Compare two films · Realism Mark",
  rate: "Rate a film · Realism Mark",
  about: "How it works · Realism Mark",
  run: "Realism Mark",
};

type Theme = "light" | "dark";

function firstTheme(): Theme {
  try {
    const saved = window.localStorage.getItem("rb_theme");
    if (saved === "light" || saved === "dark") return saved;
  } catch {
    // Without storage the system setting decides.
  }
  return window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}

export function App() {
  const [route, setRoute] = useState<Route>(readRoute);
  const [drawer, setDrawer] = useState(false);
  const [theme, setTheme] = useState<Theme>(firstTheme);
  const main = useRef<HTMLElement>(null);

  useLayoutEffect(() => {
    document.documentElement.setAttribute("data-theme", theme);
  }, [theme]);

  useEffect(() => {
    if (/^\/(gpu|calculator|economics)\/?$/.test(window.location.pathname)) {
      window.location.replace(ALEXANDRIA_REPO_URL);
      return;
    }
    return onNavigate(() => setRoute(readRoute()));
  }, []);

  const place = `${route.page}/${route.id}`;
  const firstPlace = useRef(place);
  useEffect(() => {
    if (route.page !== "run") document.title = TITLES[route.page];
    if (firstPlace.current === place) return;
    firstPlace.current = "";
    if (!window.location.hash) window.scrollTo(0, 0); // else the page goes to that part itself
    main.current?.focus({ preventScroll: true });
  }, [place, route.page]);

  function switchTheme() {
    const next = theme === "dark" ? "light" : "dark";
    setTheme(next);
    try {
      window.localStorage.setItem("rb_theme", next);
    } catch {
      // The choice then lasts for this visit only.
    }
  }

  // Pages for voting need the bottom edge themselves.
  const lowNotice = ["home", "run", "about"].includes(route.page);

  return (
    <>
      <FamilyDrawer open={drawer} onClose={() => setDrawer(false)} />
      <div className="shell" data-family-page>
        {/* It stands in the reading order where it is seen. The key keeps its state when it moves. */}
        {!lowNotice && <PrivacyNotice key="privacy" />}
        <header className="topbar">
          <button
            type="button"
            className="fam-btn"
            aria-label="Automagik menu"
            aria-expanded={drawer}
            aria-controls="family-drawer"
            onClick={() => setDrawer((v) => !v)}
          >
            <span className="fam-lines" aria-hidden="true"><span /><span /><span /></span>
          </button>
          <Link className="brand" href="/">Realism Mark</Link>
          <nav className="nav" aria-label="Pages">
            {NAV.map((n) => (
              <Link key={n.page} href={n.href} aria-current={route.page === n.page ? "page" : undefined}>
                {n.label}
              </Link>
            ))}
          </nav>
          <button type="button" className="round theme-switch" onClick={switchTheme} aria-label={`Use the ${theme === "dark" ? "light" : "dark"} theme`}>
            <svg viewBox="0 0 20 20" width="20" height="20" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round">
              {theme === "dark" ? (
                <path d="M10 2v2M10 16v2M2 10h2M16 10h2M4.3 4.3l1.4 1.4M14.3 14.3l1.4 1.4M4.3 15.7l1.4-1.4M14.3 5.7l1.4-1.4M13.5 10a3.5 3.5 0 1 1-7 0 3.5 3.5 0 0 1 7 0Z" />
              ) : (
                <path d="M16.5 11.8A7 7 0 0 1 8.2 3.5a7 7 0 1 0 8.3 8.3Z" strokeLinejoin="round" />
              )}
            </svg>
          </button>
        </header>

        <main className="main" ref={main} tabIndex={-1}>
          <Suspense fallback={<div className="empty tall">Loading</div>}>
            {route.page === "home" && <Home voteCutoff={route.voteCutoff} />}
            {route.page === "run" && <Run key={route.id} id={route.id} voteCutoff={route.voteCutoff} />}
            {route.page === "vote" && <Vote />}
            {route.page === "yours" && <YourModel />}
            {route.page === "compare" && <Compare />}
            {route.page === "rate" && <Rate />}
            {route.page === "about" && <About />}
          </Suspense>
        </main>

        <footer className="site-footer">
          <div className="footer-links">
            <a href="https://automagik.si/">Automagik</a>
            <a href="https://github.com/automagik-si/realism-bench">Source code</a>
            <a href="https://weunfold.ai/initiatives/alexandria/">Alexandria</a>
            <a href={ALEXANDRIA_REPO_URL}>Alexandria source</a>
            <a href={PRIVACY_POLICY_URL}>Privacy</a>
          </div>
          <a className="oi-tag" href="https://weunfold.ai/" aria-label="Open Intelligence by we unfold" />
        </footer>
        {lowNotice && <PrivacyNotice key="privacy" low />}
      </div>
    </>
  );
}
