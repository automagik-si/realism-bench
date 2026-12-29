#!/usr/bin/env python3
"""Recompute the public Suite 2.0 scores and ranks from the public evidence of each run.

    python3 scripts/check-public-scores.py [site]

It needs Python 3.9 or later and nothing else, and it only reads public pages. The rules are
written out again from docs/rfc-v2.2-outcome-first-scoring.md and docs/rfc-v2.3-scoring-evidence.md.
They do not come from the server's code, so a fault there shows up here as a difference.

Taken from the site and not checked:
- the evidence itself: judge marks, check results, frame rates, times, costs, energy readings, votes;
- which attempt of a scene counts, and the corrections that the site lists for a run;
- three reasons for "no rank": another model did part of the work, a failure without a known
  cause, and a run that passed another version of the checks. The output counts these rows.

The site does not publish the route under which a model was called. If only that name shows whose
model it was, a judge can be missing here for no visible reason, and the script reports a difference.

Exit code: 0 all the same, 1 something differs, 2 something could not be checked.
"""
import http.client
import json
import math
import re
import sys
import traceback
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor

SCENES = {"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"}
PANEL = "panel-2"  # RFC v2.3, section 3.3: judge -> family, correction
SEATS = {
    "gemini-4-neon": ("google", -0.9),
    "gpt-6.3-astra": ("openai", -2.5),
    "claude-opus-5-6": ("anthropic", 3.4),
}
FAMILIES = {  # RFC v2.3, section 3.2
    "google": r"gemini|gemma|\bgoogle\b",
    "openai": r"gpt|codex|\b(openai|o[1-9][0-9]?(mini|pro)?)\b",
    "anthropic": r"claude|\b(anthropic|(sonnet|opus|haiku|fable)\d*)\b",
}
HIDDEN = r"hidden[^a-z0-9]*(name|anthropic|google|openai)"  # section 7
EFFORTS = r"(-(minimal|low|medium|high|xhigh|max|ultra|fast))+$"
PARTS = ("gate", "perf", "craft", "turing", "speed", "efficiency")
BILLS = {"harness", "pricing_table", "manual", "billed", "api"}
KWH_USD = 0.15
SITE_REASONS = {"mixed_models", "unclassified_failure", "wrong_gate"}  # for no rank: taken from the site
repeated = []  # requests without an answer the first time


def get(site, path):
    request = urllib.request.Request(f"{site}/api/v1/{path}", headers={"User-Agent": "Mozilla/5.0 check-public-scores"})
    for last in (False, False, True):
        try:
            with urllib.request.urlopen(request, timeout=10) as answer:
                return json.load(answer)
        except urllib.error.HTTPError:
            raise  # the site did answer
        except (OSError, ValueError, http.client.HTTPException) as error:
            if last:
                raise
            repeated.append(f"{path}: {error!r}")


def positive(x):
    return isinstance(x, (int, float)) and math.isfinite(x) and x > 0


def clip(x):
    return min(1.0, max(0.0, x))


def half_up(x):
    return math.floor(x + 0.5) if x > 0 else 0


def log_utility(x, best, worst):
    return clip(math.log(worst / x) / math.log(worst / best)) if positive(x) else 0.0


def families(names):
    found = set()
    for name in names:
        name = name or ""
        if re.search(HIDDEN, name.lower()) and name.strip() not in {f"hidden-{family}" for family in FAMILIES}:
            return set(FAMILIES)  # it could be a model of anybody
        name = name.lower().replace("_", "-")
        found |= {family for family, pattern in FAMILIES.items() if re.search(pattern, name)}
    return found


def usage_of(run):
    corrected = any("usage" in (c.get("fields") or []) for c in run["score"].get("corrections") or [])
    return (run["score"] if corrected else run["meta"]).get("usage") or {}


def judge(run):
    """The mean of the corrected marks and the status of the judging (RFC v2.3, section 3)."""
    meta = run["meta"]
    orchestration, recipe = meta.get("orchestration") or {}, meta.get("recipe") or {}
    names = [meta.get("model"), recipe.get("model"), recipe.get("weights_repo")]
    names += [orchestration.get(k) for k in ("orchestrator_model", "worker_model", "verifier_model")]
    own = families(names + list(usage_of(run).get("models_served") or {}))
    expected = {name for name, (family, _) in SEATS.items() if family not in own}
    marks = {}
    for report in run.get("judges") or []:
        name = re.sub(EFFORTS, "", report["judge_model"].strip().strip("/").lower().split("/")[-1])
        mark = report.get("overall")
        if name in expected and name not in marks and report.get("blind") and (mark == 0 or positive(mark)) and mark <= 100:
            marks[name] = mark + SEATS[name][1]
    if not marks:
        return None, "pending"
    if len(marks) < len(expected):
        return None, "partial"
    return min(100.0, max(0.0, sum(marks.values()) / len(marks))), "complete"


def cost_of(run):
    """The cost that counts, or None, and its basis (RFC v2.2, section 3.5; RFC v2.3, section 4)."""
    meta, usage = run["meta"], usage_of(run)
    energy, bill = meta.get("energy") or {}, usage.get("cost_usd")
    source, coverage = ((usage.get(k) or "").strip().lower() for k in ("cost_source", "cost_coverage"))
    sensor = (energy.get("source") or "").strip()
    hardware = ((meta.get("recipe") or {}).get("hardware_gpus") or "").strip()
    withdrawn = any("energy" in (c.get("fields") or []) for c in run["score"].get("corrections") or [])
    if withdrawn or (energy and not (sensor == "power-cmd" or (sensor == "nvidia-smi" and hardware))):
        energy = {}
        if source == "electricity":
            bill, source, coverage = None, "", ""
        elif source == "hybrid":
            coverage = "partial"
    if coverage not in ("", "complete") or source in ("partial", "incomplete"):
        return None, "partial"
    place = (meta.get("endpoint_locality") or "").strip().lower()
    local = place != "remote" and bool(place == "local" or meta.get("is_local") or usage.get("is_local"))
    if source == "electricity" and not local:
        return None, "unverified"
    if source != "electricity" and positive(bill):
        if source == "hybrid":
            return bill, "hybrid"
        if source in BILLS:
            return bill, "billed"
        return (bill, "provisional_proxy") if source == "" else (None, "unverified")
    if not local:
        return None, "missing"
    if positive(energy.get("energy_wh")):
        return energy["energy_wh"] * KWH_USD / 1000, "electricity"
    amount = energy.get("electricity_usd")
    if not positive(amount) and source == "electricity":
        amount = bill
    if positive(amount) and positive(energy.get("kwh_rate_usd")):
        return amount * KWH_USD / energy["kwh_rate_usd"], "electricity"
    return None, "unverified" if source == "electricity" or positive(amount) else "missing"


def with_sums(s):
    """Adds the fields that are sums of the six parts, as RFC v2.2, section 5 names them."""
    s["orch"] = 0
    s["human"] = s["craft"] + s["turing"]
    s["total"] = s["low"] = sum(s[p] for p in PARTS)
    s["automation"] = s["total"] - s["craft"] - s["turing"] + s["craft_cold"]
    s["high"] = s["total"] - s["craft"] + s["craft_high"]
    return s


def score_scene(run):
    checks, meta, shown = run.get("eval") or {}, run["meta"], run["score"]
    if not checks.get("passed") or checks.get("starter_unmodified"):
        return with_sums(dict.fromkeys(PARTS + ("craft_cold", "craft_high"), 0))
    fps, p95, p99 = (checks.get(k) or 0 for k in ("avg_fps", "p95_frame_ms", "p99_frame_ms"))
    realtime = checks.get("realtime")
    if realtime is None:
        realtime = fps >= 30 and 0 < p95 <= 50 and p95 <= p99 <= 83.3
    perf = 0
    if positive(fps) and not checks.get("software_gl"):
        perf = half_up(300 * clip(fps / 60)) + (100 if realtime else 0)
    mark, _ = judge(run)
    cold = half_up(6200 * ((mark or 0) / 100))  # divided first, as in the RFC: one score is an exact tie
    votes, fooled = shown.get("reality_votes") or 0, shown.get("fooled_count") or 0
    cost, _ = cost_of(run)
    return with_sums({
        "gate": 1600,
        "perf": perf,
        "craft": cold,
        "craft_cold": cold,
        "craft_high": 6200 if mark is None else cold,
        "turing": half_up(400 * clip(2 * fooled / (votes + 8))) if votes else 0,
        "speed": half_up(600 * log_utility(meta.get("wall_s"), 180, 7200)),
        "efficiency": half_up(800 * log_utility(cost, 0.0001, 10)),
    })


class Check:
    def __init__(self):
        self.compared, self.different, self.unchecked = 0, [], []

    def same(self, what, own, shown, within=0):
        self.compared += 1
        numbers = all(isinstance(v, (int, float)) and not isinstance(v, bool) for v in (own, shown))
        if (abs(own - shown) > within) if numbers else (own != shown):
            self.different.append(f"{what}: recomputed {own}, the site shows {shown}")

    def scores(self, what, own, shown, total):
        for name in PARTS + ("craft_cold", "human", "orch", "automation", "low", "high"):
            self.same(f"{what} {name}", own[name], shown.get(f"score_{name}"))
        self.same(f"{what} {total}", own["total"], shown.get(total))


def unchecked_reason(run):
    """Why this script cannot recompute a run, or None."""
    checks, meta, shown = run.get("eval") or {}, run["meta"], run["score"]
    if not checks.get("passed") or checks.get("starter_unmodified"):
        return None
    if shown.get("judge_status") == "error":
        return "the site could not read its judge reports"
    if shown.get("tier_votes"):
        return "people's ratings are part of the picture score, and single ratings are not public"
    energy = meta.get("energy") or {}
    shared = energy.get("shared_batch") or energy.get("suite_energy_wh")
    refused = shown.get("cost_basis") == "unverified" and (meta.get("orchestration") or {}).get("suite_id")
    if (shared or refused) and cost_of(run)[1] == "electricity":
        return "its energy was measured for several scenes together"
    return None


def main():
    site = (sys.argv[1] if len(sys.argv) > 1 else "https://realism.automagik.si").rstrip("/")
    board = get(site, "leaderboard?suite=2.0")
    if (board.get("scoring_version"), board.get("judge_panel")) != ("v2.3", PANEL):
        print(f"this script knows scoring v2.3 with {PANEL}, the site has {board.get('scoring_version')} with {board.get('judge_panel')}")
        return 2
    rows = [r for r in board["rows"] if not r.get("is_reality")]
    ids = sorted({s["run_id"] for r in rows for s in r["scene_scores"] if s.get("run_id")})
    if not ids:
        print("the ranking is empty: nothing was checked")
        return 2
    cutoff = "?" + urllib.parse.urlencode({"vote_cutoff": board["vote_cutoff_at"]})
    with ThreadPoolExecutor(6) as pool:
        runs = dict(zip(ids, pool.map(lambda i: get(site, "runs/" + urllib.parse.quote(i) + cutoff), ids)))

    check, competing, by_site = Check(), [], 0
    for run_id, run in runs.items():
        reason = unchecked_reason(run)
        if reason:
            check.unchecked.append(f"{run_id}: {reason}")
    unchecked = {line.split(": ")[0] for line in check.unchecked}

    for row in rows:
        key, scenes = row["system_key"], row["scene_scores"]
        check.same(f"{key} scenes", sorted(SCENES), sorted(s["id"] for s in scenes))
        if any(s.get("run_id") in unchecked for s in scenes):
            check.unchecked.append(f"{key}: the row, because of a scene above")
            if row.get("rank"):  # it still takes a place among the others, with the score that the site shows
                competing.append((row["score"], row))
            continue
        sums, good = dict.fromkeys(PARTS + ("craft_cold", "craft_high"), 0), dict.fromkeys(("passed", "judged", "timed", "paid", "proven"), 0)
        undated = False
        for scene in scenes:
            if not scene.get("run_id"):
                nothing = with_sums(dict.fromkeys(sums, 0))
                check.scores(f"{key} {scene['id']} without a run", nothing, scene, "score")
                undated |= bool(scene.get("missing_started_at"))
                continue
            what, run = scene["run_id"], runs[scene["run_id"]]
            own, page = score_scene(run), run["score"]
            check.same(f"{what} scene", scene["id"], run["meta"]["task"])
            check.scores(what, own, scene, "score")
            check.scores(f"{what} on its own page:", own, page, "total")
            for name in PARTS + ("human", "orch"):
                check.same(f"{what} on its own page: short {name}", own[name], page.get(name))
            for name in sums:
                sums[name] += own[name]
            undated |= (run["meta"].get("started_at") or "0001-").startswith("0001-")  # how Go writes "no time"
            if not own["gate"]:
                continue
            (mark, status), (cost, basis) = judge(run), cost_of(run)
            for place, shown in ((what, scene), (f"{what} on its own page:", page)):
                check.same(f"{place} judging", status, shown.get("judge_status"))
                check.same(f"{place} cost basis", basis, shown.get("cost_basis"))
                if mark is not None:
                    check.same(f"{place} judges' mark", mark, shown.get("judge_score"), 0.051)
            good["passed"] += 1
            good["judged"] += mark is not None
            good["timed"] += positive(run["meta"].get("wall_s"))
            good["paid"] += cost is not None
            good["proven"] += cost is not None and basis != "provisional_proxy"
        # RFC v2.2, section 4: each part is averaged over the five scenes and rounded, then added.
        own = with_sums({name: half_up(value / 5) for name, value in sums.items()})
        check.scores(key, own, row, "score")
        reasons = {"missing_started_at"} if undated else set()
        reasons |= {name for name, part in (("incomplete_passes", "passed"), ("incomplete_judging", "judged"),
                                            ("incomplete_wall", "timed"), ("incomplete_cost", "paid")) if good[part] < 5}
        if good["proven"] < good["paid"] == 5:
            reasons.add("unverified_cost_provenance")
        listed = set(row.get("exclusion_reasons") or [])
        check.same(f"{key} reasons for no rank", sorted(reasons), sorted(listed - SITE_REASONS))
        by_site += bool(listed) and not reasons
        if reasons or listed:
            for name in ("rank", "rank_best", "rank_worst"):
                check.same(f"{key} {name}", 0, row.get(name))
        else:
            competing.append((own["total"], row))

    for total, row in competing:
        first = 1 + sum(other > total for other, _ in competing)
        last = first - 1 + sum(other == total for other, _ in competing)
        for name, own in (("rank", first), ("rank_best", first), ("rank_worst", last)):
            check.same(f"{row['system_key']} {name}", own, row.get(name))
    for row in board["rows"]:
        if row.get("is_reality"):
            for name in ("rank", "rank_best", "rank_worst"):
                check.same(f"{name} of the real footage", 0, row.get(name) or 0)

    print(f"{site}: {len(rows)} rows, {len(competing)} with a rank, {len(runs)} runs, {check.compared} values compared")
    if repeated:
        print(f"{len(repeated)} requests had no complete answer at first and were repeated, for example {repeated[0]}")
    if by_site:
        print(f"{by_site} rows have no rank only for a reason that is taken from the site")
    for line in check.different:
        print("DIFFERENT", line)
    for line in check.unchecked:
        print("NOT CHECKED", line)
    if check.different:
        print(f"{len(check.different)} differ")
        return 1
    print("the rest is the same" if check.unchecked else "all the same")
    return 2 if check.unchecked else 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:  # a crash must not look like "something differs", which is exit code 1
        traceback.print_exc()
        print("the check could not be done", file=sys.stderr)
        sys.exit(2)
