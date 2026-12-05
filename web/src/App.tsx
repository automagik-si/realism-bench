import { useEffect, useState } from "react";
import oiTagSvg from "./assets/open-intelligence-tag.svg?raw";
import { FamilyDrawer } from "./components/FamilyDrawer";
import { Arena } from "./pages/Arena";
import { GPUEconomics } from "./pages/GPUEconomics";
import { Leaderboard } from "./pages/Leaderboard";
import { Methodology } from "./pages/Methodology";
import { RealityTest } from "./pages/RealityTest";
import { RunDetail } from "./pages/RunDetail";

type Route =
  | { page: "leaderboard" }
  | { page: "gpu" }
  | { page: "arena"; task: string }
  | { page: "eval" }
  | { page: "methodology" }
  | { page: "run"; id: string };

function parseLocation(): Route {
  const p = window.location.pathname.replace(/\/+$/, "") || "/";
  if (p === "/gpu" || p === "/calculator" || p === "/economics") return { page: "gpu" };
  if (p === "/arena" || p === "/compare") return { page: "arena", task: "" };
  if (p === "/eval" || p === "/rate" || p === "/reality") return { page: "eval" };
  if (p === "/methodology" || p === "/about") return { page: "methodology" };
  if (p.startsWith("/runs/")) {
    return { page: "run", id: decodeURIComponent(p.slice("/runs/".length)) };
  }
  return { page: "leaderboard" };
}

function routePath(r: Route): string {
  switch (r.page) {
    case "leaderboard":
      return "/";
    case "gpu":
      return "/gpu";
    case "arena":
      return "/compare";
    case "eval":
      return "/rate";
    case "methodology":
      return "/about";
    case "run":
      return `/runs/${r.id}`;
  }
}

function initialTheme(): "light" | "dark" {
  try {
    const saved = window.localStorage.getItem("rb_theme");
    if (saved === "light" || saved === "dark") return saved;
  } catch {
    // ignore storage errors
  }
  if (window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches) {
    return "dark";
  }
  return "light";
}

export function App() {
  const [route, setRoute] = useState<Route>(() => parseLocation());
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [theme, setTheme] = useState<"light" | "dark">(() => initialTheme());

  useEffect(() => {
    document.documentElement.setAttribute("data-theme", theme);
    try {
      window.localStorage.setItem("rb_theme", theme);
    } catch {
      // ignore
    }
  }, [theme]);

  function navigate(next: Route) {
    setRoute(next);
    const target = routePath(next);
    if (window.location.pathname !== target) {
      window.history.pushState({}, "", target);
    }
    window.scrollTo({ top: 0, behavior: "smooth" });
  }

  useEffect(() => {
    const onPop = () => setRoute(parseLocation());
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, []);

  return (
    <>
      <FamilyDrawer open={drawerOpen} onClose={() => setDrawerOpen(false)} />

      <div className="shell" data-family-page>
        <header className="topbar">
          <button
            type="button"
            className="fam-btn"
            aria-label="Automagik family menu"
            aria-expanded={drawerOpen}
            aria-controls="family-drawer"
            onClick={() => setDrawerOpen((v) => !v)}
          >
            <span className="fam-lines" aria-hidden="true">
              <span />
              <span />
              <span />
            </span>
          </button>

          <div className="topbar-in">
            <div className="brand" onClick={() => navigate({ page: "leaderboard" })}>
              <span className="brand-title">Realism-Bench</span>
              <span className="brand-ver">v2.0</span>
            </div>

            <nav className="nav" aria-label="Main navigation">
              <button
                className={`nav-btn ${route.page === "leaderboard" ? "active" : ""}`}
                onClick={() => navigate({ page: "leaderboard" })}
              >
                Rankings
              </button>
              <button
                className={`nav-btn ${route.page === "gpu" ? "active" : ""}`}
                onClick={() => navigate({ page: "gpu" })}
              >
                GPU Rent vs Buy
              </button>
              <button
                className={`nav-btn ${route.page === "arena" ? "active" : ""}`}
                onClick={() => navigate({ page: "arena", task: "" })}
              >
                Compare
              </button>
              <button
                className={`nav-btn ${route.page === "eval" ? "active" : ""}`}
                onClick={() => navigate({ page: "eval" })}
              >
                Rate Videos
              </button>
              <button
                className={`nav-btn ${route.page === "methodology" ? "active" : ""}`}
                onClick={() => navigate({ page: "methodology" })}
              >
                How It Works
              </button>
              <a
                className="nav-btn nav-ext"
                href="https://weunfold.ai/initiatives/alexandria/"
                target="_blank"
                rel="noreferrer"
                title="New Alexandria — Open Tokens · Open Intelligence"
              >
                New Alexandria ↗
              </a>
              <button
                type="button"
                className="nav-btn theme-btn"
                onClick={() => setTheme((t) => (t === "dark" ? "light" : "dark"))}
                title={`Switch to ${theme === "dark" ? "light" : "dark"} theme`}
                aria-label="Toggle color theme"
              >
                {theme === "dark" ? "☀" : "☾"}
              </button>
            </nav>
          </div>
        </header>

        <main className="main">
          {route.page === "leaderboard" && (
            <Leaderboard
              onOpenRun={(id) => navigate({ page: "run", id })}
              onOpenArena={(task) => navigate({ page: "arena", task })}
            />
          )}
          {route.page === "gpu" && <GPUEconomics />}
          {route.page === "arena" && (
            <Arena
              initialTask={route.task}
              onOpenRun={(id) => navigate({ page: "run", id })}
              onOpenLeaderboard={() => navigate({ page: "leaderboard" })}
              onOpenReality={() => navigate({ page: "eval" })}
            />
          )}
          {route.page === "eval" && (
            <RealityTest
              onOpenRun={(id) => navigate({ page: "run", id })}
              onOpenArena={() => navigate({ page: "arena", task: "" })}
              onOpenLeaderboard={() => navigate({ page: "leaderboard" })}
              onOpenMethodology={() => navigate({ page: "methodology" })}
            />
          )}
          {route.page === "methodology" && <Methodology />}
          {route.page === "run" && (
            <RunDetail
              runID={route.id}
              onBack={() => navigate({ page: "leaderboard" })}
            />
          )}
        </main>

        <footer className="site-footer">
          <div className="site-footer-in">
            <div className="footer-links">
              <a href="https://automagik.si/">Automagik</a>
              <a href="https://weunfold.ai/initiatives/alexandria/" target="_blank" rel="noreferrer">
                New Alexandria
              </a>
              <a href="https://github.com/namastex888/inference-recipes" target="_blank" rel="noreferrer">
                Inference Recipes
              </a>
              <a href="https://github.com/automagik-si/realism-bench" target="_blank" rel="noreferrer">
                GitHub
              </a>
            </div>
            <a
              className="oi-tag"
              href="https://weunfold.ai/"
              target="_blank"
              rel="noreferrer"
              aria-label="Open Intelligence by we unfold"
              dangerouslySetInnerHTML={{ __html: oiTagSvg }}
            />
          </div>
        </footer>
      </div>
    </>
  );
}
