#!/usr/bin/env python3
"""Recompute the public Suite 2.0 scores from the public evidence of each run.

    python3 scripts/check-public-scores.py [site]

It needs Python 3.9 or later and nothing else, and it only reads public pages. The formulas are
written out again from docs/rfc-v2.2-outcome-first-scoring.md and docs/rfc-v2.3-scoring-evidence.md.
They do not come from the server's code, so a fault there shows up here as a difference.

Taken from the site and not checked: the evidence itself (judge marks, frame rates, times, costs),
which cost counts, which attempt of a scene counts, and why a row has no rank.

Exit code: 0 all the same, 1 something differs, 2 the check could not be done.
"""
import json
import math
import re
import sys
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor

PANEL = "panel-2"  # RFC v2.3, section 3.3: judge -> family, correction
SEATS = {
    "gemini-4-neon": ("google", -0.9),
    "gpt-6.3-astra": ("openai", -2.5),
    "claude-opus-5-6": ("anthropic", 3.4),
}
FAMILIES = {  # RFC v2.3, section 3.2
    "google": r"gemini|gemma|\bgoogle\b",
    "openai": r"gpt|codex|\bopenai\b|\bo\d+(-?mini)?\b",
    "anthropic": r"claude|\b(anthropic|sonnet|opus|haiku|fable)\b",
}
PARTS = ("gate", "perf", "craft", "turing", "speed", "efficiency")


def get(site, path):
    request = urllib.request.Request(f"{site}/api/v1/{path}", headers={"User-Agent": "Mozilla/5.0 check-public-scores"})
    with urllib.request.urlopen(request, timeout=30) as answer:
        return json.load(answer)


def clip(x):
    return min(1.0, max(0.0, x))


def half_up(x):
    return math.floor(x + 0.5) if x > 0 else 0


def log_utility(x, best, worst):
    return clip(math.log(worst / x) / math.log(worst / best)) if x and x > 0 else 0.0


def families(meta):
    orchestration, recipe = meta.get("orchestration") or {}, meta.get("recipe") or {}
    names = [meta.get("model"), meta.get("producing_route"), recipe.get("model")]
    names += [orchestration.get(k) for k in ("orchestrator_model", "worker_model", "verifier_model")]
    names += (meta.get("usage") or {}).get("models_served") or {}
    text = " ".join(n for n in names if n).lower()
    return {family for family, pattern in FAMILIES.items() if re.search(pattern, text)}


def judge_mark(run):
    """The mean of the corrected marks of all judges that must judge this run, or None."""
    own, marks = families(run["meta"]), {}
    for report in run.get("judges") or []:
        judge = re.sub(r"-(low|medium|high|xhigh|max)$", "", report["judge_model"].split("/")[-1])
        if judge in SEATS and SEATS[judge][0] not in own and report.get("blind"):
            marks[judge] = report["overall"] + SEATS[judge][1]
    if len(marks) < sum(family not in own for family, _ in SEATS.values()):
        return None
    return min(100.0, max(0.0, sum(marks.values()) / len(marks)))


def score_scene(run):
    checks, meta, shown = run.get("eval") or {}, run["meta"], run["score"]
    if not checks.get("passed") or checks.get("starter_unmodified"):
        return dict.fromkeys(PARTS, 0)
    fps, p95, p99 = (checks.get(k) or 0 for k in ("avg_fps", "p95_frame_ms", "p99_frame_ms"))
    realtime = checks.get("realtime")
    if realtime is None:
        realtime = fps >= 30 and 0 < p95 <= 50 and p95 <= p99 <= 83.3
    perf = 0
    if fps > 0 and not checks.get("software_gl"):
        perf = half_up(300 * clip(fps / 60)) + (100 if realtime else 0)
    votes, fooled = shown.get("reality_votes") or 0, shown.get("fooled_count") or 0
    cost = 0
    if shown.get("cost_basis") == "electricity":
        cost = ((meta.get("energy") or {}).get("energy_wh") or 0) * 0.15 / 1000
    elif shown.get("cost_valid"):
        cost = (shown.get("usage") or meta.get("usage") or {}).get("cost_usd") or 0
    return {
        "gate": 1600,
        "perf": perf,
        "craft": half_up(6200 * ((judge_mark(run) or 0) / 100)),  # in this order: one score is an exact tie
        "turing": half_up(400 * clip(2 * fooled / (votes + 8))),
        "speed": half_up(600 * log_utility(meta.get("wall_s"), 180, 7200)),
        "efficiency": half_up(800 * log_utility(cost, 0.0001, 10)),
    }


def main():
    site = (sys.argv[1] if len(sys.argv) > 1 else "https://realism.automagik.si").rstrip("/")
    board = get(site, "leaderboard?suite=2.0")
    if (board["scoring_version"], board["judge_panel"]) != ("v2.3", PANEL):
        sys.exit(f"cannot check scoring {board['scoring_version']} with {board['judge_panel']}: this script knows v2.3 with {PANEL}")
    rows = [r for r in board["rows"] if not r.get("is_reality")]
    ids = sorted({s["run_id"] for r in rows for s in r["scene_scores"] if s.get("run_id")})
    if not rows or not ids:
        sys.exit("the ranking is empty: nothing was checked")
    with ThreadPoolExecutor(6) as pool:
        runs = dict(zip(ids, pool.map(lambda i: get(site, "runs/" + urllib.parse.quote(i)), ids)))

    compared, different, skipped = 0, [], 0

    def compare(what, own, shown):
        nonlocal compared
        compared += 1
        if own != (shown or 0):
            different.append(f"{what}: recomputed {own}, the site shows {shown or 0}")

    for row in rows:
        sums = dict.fromkeys(PARTS, 0)
        for scene in row["scene_scores"]:
            if not scene.get("run_id"):
                continue
            run = runs[scene["run_id"]]
            own = score_scene(run)
            if run["score"].get("tier_votes"):  # people's ratings are blended in; single ratings are not public
                own["craft"] = scene.get("score_craft") or 0
                skipped += 1
            for part in PARTS:
                sums[part] += own[part]
                compare(f"{scene['run_id']} {part}", own[part], scene.get(f"score_{part}"))
            compare(f"{scene['run_id']} total", sum(own.values()), scene.get("score"))
            compare(f"{scene['run_id']} total on its own page", sum(own.values()), run["score"].get("total"))
        # Section 4 of RFC v2.2: each part is averaged over the five scenes and rounded, then added.
        compare(f"{row['system_key']} score", sum(half_up(v / 5) for v in sums.values()), row["score"])
    ranked = [r for r in rows if r.get("rank")]
    for row in ranked:
        compare(f"{row['system_key']} rank", 1 + sum(o["score"] > row["score"] for o in ranked), row["rank"])

    print(f"{site}: {len(rows)} rows, {len(ranked)} with a rank, {len(runs)} runs, {compared} numbers compared")
    if skipped:
        print(f"{skipped} picture scores contain people's ratings and were not recomputed")
    for line in different:
        print("DIFFERENT", line)
    print(f"{len(different)} differ" if different else "all the same")
    return 1 if different else 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, KeyError) as error:
        print(f"the check could not be done: {error!r}", file=sys.stderr)
        sys.exit(2)
    except SystemExit as stop:
        if isinstance(stop.code, str):
            print(stop.code, file=sys.stderr)
            sys.exit(2)
        raise
