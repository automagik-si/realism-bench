#!/usr/bin/env python3
"""Recompute the public Suite 2.0 scores and ranks from the public evidence of each run.

    python3 scripts/check-public-scores.py [site]

It needs Python 3.9 or later and nothing else, and it only reads public pages. The rules are
written out again from docs/rfc-v2.2-outcome-first-scoring.md and docs/rfc-v2.3-scoring-evidence.md.
They do not come from the server's code, so a fault there shows up here as a difference.

It compares the scores, the judges' marks, the judging status, the cost basis, the counts of votes,
the ranks and the reasons for "no rank". Other numbers, such as average times, are not compared.

Taken from the site and not checked:
- the evidence itself: judge marks, check results, frame rates, times, costs, energy readings, votes;
- which attempt of a scene counts, and the corrections that the site lists for a run;
- an attempt without a run page: that it exists, whether it has a date and whether it was evaluated;
- three reasons for "no rank": another model did part of the work, a failure without a known
  cause, and a run that passed another version of the checks. The output counts these rows;
- the energy of scenes that ran as one suite: whether the readings add up to that of the suite.
  The output counts the runs whose reading the site accepts.

Three things are named one by one as NOT CHECKED, while everything else about the run is still
compared: judge reports that the site cannot read, an energy reading that it refuses or that was
shared between scenes, and a picture score with older votes, for which only a range is known.

The site does not publish the route under which a model was called. If only that name shows whose
model it was, a judge can be missing here for no visible reason, and the script reports a difference.

Exit code: 0 all the same, 1 something differs, 2 nothing differs but something could not be checked.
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
VOTES = ("tier_votes", "reality_votes", "fooled_count")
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
    return isinstance(x, (int, float)) and not isinstance(x, bool) and math.isfinite(x) and x > 0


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
    energy, bill = meta.get("energy"), usage.get("cost_usd")
    source, coverage = ((usage.get(k) or "").strip().lower() for k in ("cost_source", "cost_coverage"))
    sensor = ((energy or {}).get("source") or "").strip()
    hardware = ((meta.get("recipe") or {}).get("hardware_gpus") or "").strip()
    withdrawn = any("energy" in (c.get("fields") or []) for c in run["score"].get("corrections") or [])
    if withdrawn or (energy is not None and not (sensor == "power-cmd" or (sensor == "nvidia-smi" and hardware))):
        energy = {}
        if source == "electricity":
            bill, source, coverage = None, "", ""
        elif source == "hybrid":
            coverage = "partial"
    energy = energy or {}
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


def passed(run):
    checks = run.get("eval") or {}
    return bool(checks.get("passed")) and not checks.get("starter_unmodified")


def suite_of(meta):
    return ((meta.get("orchestration") or {}).get("suite_id") or "").strip()


def settle(run):
    """The judging and the cost, where the site decides something that is not public.

    Returns the mark, the judging status, the cost, its basis and what was not checked."""
    meta, shown = run["meta"], run["score"]
    (mark, status), (cost, basis), taken = judge(run), cost_of(run), []
    if passed(run) and shown.get("judge_status") == "error":
        mark, status = None, "error"
        taken.append("its judging: the site says that it cannot read the judge reports")
    if basis == "electricity":  # RFC v2.2, section 3.5: energy of several scenes counts only if it adds up
        energy = meta.get("energy") or {}
        shared = energy.get("shared_batch") or positive(energy.get("suite_energy_wh"))
        suite = suite_of(meta)
        if shared and not suite:
            cost, basis = None, "unverified"
        elif suite and shown.get("cost_basis") == "unverified":
            cost, basis = None, "unverified"
            taken.append("its energy: the site does not count the reading, as when those of a suite do not add up")
        elif shared:
            taken.append("its energy: the site accepts a reading that was shared between scenes")
    return mark, status, cost, basis, taken


def rated_picture(share, shown):
    """The lowest and the highest picture score that the public counts of people's ratings allow
    (RFC v2.2, section 3.2), and whether they leave one answer. share is the judges' part, 0 to 1.

    A rating is 1 to 5 and gives (min(rating, 4) - 1) / 3. Public are the number of ratings, their
    average with two decimals, and how many were 5, counted together with older votes for "real"."""
    n, average = shown["tier_votes"], shown.get("avg_realism_tier") or 0
    fooled, older = shown.get("fooled_count") or 0, (shown.get("reality_votes") or 0) - n
    lowest, highest = math.ceil(n * (average - 0.005) - 1e-6), math.floor(n * (average + 0.005) + 1e-6)
    ends = []
    for ratings, fives in ((lowest, min(fooled, n)), (highest, max(0, fooled - older))):
        points = min(n, max(0, (ratings - fives - n) / 3))
        ends.append(6200 * clip((8 * share + points) / (8 + n)))
    # The site adds thirds one by one, so an exact half may fall to either side there.
    return half_up(ends[0] - 1e-6), half_up(ends[1] + 1e-6), ends[0] == ends[1]


def with_sums(s):
    """Adds the fields that are sums of the six parts, as RFC v2.2, section 5 names them."""
    s["orch"] = 0
    s["human"] = s["craft"] + s["turing"]
    s["total"] = s["low"] = sum(s[p] for p in PARTS)
    s["automation"] = s["total"] - s["craft"] - s["turing"] + s["craft_cold"]
    s["high"] = s["total"] - s["craft"] + s["craft_high"]
    return s


def score_scene(run, mark, cost):
    """The scores of one run, and what was not checked."""
    checks, meta, shown = run.get("eval") or {}, run["meta"], run["score"]
    if not passed(run):
        return with_sums(dict.fromkeys(PARTS + ("craft_cold", "craft_high"), 0)), []
    fps, p95, p99 = (checks.get(k) or 0 for k in ("avg_fps", "p95_frame_ms", "p99_frame_ms"))
    realtime = checks.get("realtime")
    if realtime is None:
        realtime = fps >= 30 and 0 < p95 <= 50 and p95 <= p99 <= 83.3
    perf = 0
    if positive(fps) and not checks.get("software_gl"):
        perf = half_up(300 * clip(fps / 60)) + (100 if realtime else 0)
    cold = half_up(6200 * ((mark or 0) / 100))  # divided first, as in the RFC: one score is an exact tie
    votes, fooled = shown.get("reality_votes") or 0, shown.get("fooled_count") or 0
    own = {
        "gate": 1600,
        "perf": perf,
        "craft": cold,
        "craft_cold": cold,
        "craft_high": 6200 if mark is None else cold,
        "turing": half_up(400 * clip(2 * fooled / (votes + 8))) if votes else 0,
        "speed": half_up(600 * log_utility(meta.get("wall_s"), 180, 7200)),
        "efficiency": half_up(800 * log_utility(cost, 0.0001, 10)),
    }
    taken = []
    if shown.get("tier_votes"):
        low, high, certain = rated_picture((mark or 0) / 100, shown)
        own["craft"] = min(high, max(low, shown.get("score_craft") or 0))
        if mark is None:  # the best that the missing judges could still give
            least, most, _ = rated_picture(1, shown)
            others = sum(own[p] for p in PARTS if p != "craft")
            own["craft_high"] = min(most, max(least, (shown.get("score_high") or 0) - others))
        else:
            own["craft_high"] = own["craft"]
        if not certain:
            taken.append(f"its picture score {own['craft']}: with older votes only {low} to {high} is known")
    return with_sums(own), taken


def row_judging(statuses):
    """The judging status of a row from those of its passed scenes."""
    judged = statuses.count("complete")
    if not statuses:
        return "none"
    if "error" in statuses:
        return "error"
    if not judged and "partial" not in statuses:
        return "pending"
    return "complete" if judged == len(SCENES) else "partial"


def row_basis(bases):
    """The cost basis of a row from those of its passed scenes."""
    paid = [b for b in bases if b not in ("partial", "unverified", "missing")]
    if not paid:
        return next((b for b in ("partial", "unverified") if b in bases), "missing")
    if len(paid) < len(bases):
        return "partial"
    if "provisional_proxy" in paid:
        return "provisional_proxy"
    return paid[0] if len(set(paid)) == 1 else "hybrid"


class Check:
    def __init__(self):
        self.compared, self.different, self.unchecked = 0, [], []

    def same(self, what, own, shown):
        self.compared += 1
        if own != shown or isinstance(own, bool) != isinstance(shown, bool):
            self.different.append(f"{what}: recomputed {own}, the site shows {shown}")

    def scores(self, what, own, shown, total):
        for name in PARTS + ("craft_cold", "human", "orch", "automation", "low", "high"):
            self.same(f"{what} {name}", own[name], shown.get(f"score_{name}"))
        self.same(f"{what} {total}", own["total"], shown.get(total))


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

    check, competing, by_site, in_suite = Check(), [], 0, 0
    for row in rows:
        key, scenes = row["system_key"], row["scene_scores"]
        check.same(f"{key} scenes", sorted(SCENES), sorted(s["id"] for s in scenes))
        sums = dict.fromkeys(PARTS + ("craft_cold", "craft_high"), 0)
        votes = dict.fromkeys(VOTES, 0)
        statuses, bases, timed, undated, pending = [], [], 0, False, False  # the first three: of passed scenes
        for scene in scenes:
            if not scene.get("run_id"):
                nothing, what = with_sums(dict.fromkeys(sums, 0)), f"{key} {scene['id']} without a run"
                check.scores(what, nothing, scene, "score")
                check.same(f"{what}: judges' mark", None, scene.get("judge_score"))
                check.same(f"{what}: passed", False, scene.get("passed"))
                if not scene.get("completed"):  # there was no attempt either
                    check.same(f"{what}: evaluated", False, scene.get("evaluated"))
                    check.same(f"{what}: cost basis", "missing", scene.get("cost_basis"))
                    for name in VOTES:
                        check.same(f"{what}: {name}", 0, scene.get(name) or 0)
                undated |= bool(scene.get("missing_started_at"))
                pending |= bool(scene.get("completed")) and not scene.get("evaluated")
                continue
            what, run = scene["run_id"], runs[scene["run_id"]]
            page, good = run["score"], passed(run)
            mark, status, cost, basis, taken = settle(run)
            own, also_taken = score_scene(run, mark, cost)
            check.unchecked += [f"{what}: {line}" for line in taken + also_taken]
            in_suite += basis == "electricity" and bool(suite_of(run["meta"]))
            check.same(f"{what} scene", scene["id"], run["meta"]["task"])
            check.scores(what, own, scene, "score")
            check.scores(f"{what} on its own page:", own, page, "total")
            for name in PARTS + ("human", "orch"):
                check.same(f"{what} on its own page: short {name}", own[name], page.get(name))
            check.same(f"{what} passed", good, scene.get("passed"))
            check.same(f"{what} evaluated", run.get("eval") is not None, scene.get("evaluated"))
            for name in VOTES + ("avg_realism_tier",):
                check.same(f"{what} {name}", page.get(name) or 0, scene.get(name) or 0)
            for name in VOTES:
                votes[name] += page.get(name) or 0
            shown_mark = None if mark is None or not good else half_up(mark * 10) / 10
            for place, shown, unjudged in ((what, scene, None), (f"{what} on its own page:", page, "none")):
                check.same(f"{place} judging", status if good else unjudged, shown.get("judge_status"))
                check.same(f"{place} cost basis", basis, shown.get("cost_basis"))
                check.same(f"{place} judges' mark", shown_mark, shown.get("judge_score"))
            for name in sums:
                sums[name] += own[name]
            undated |= (run["meta"].get("started_at") or "0001-").startswith("0001-")  # how Go writes "no time"
            pending |= run.get("eval") is None
            if good:
                statuses.append(status)
                bases.append(basis)
                timed += positive(run["meta"].get("wall_s"))
        # RFC v2.2, section 4: each part is averaged over the five scenes and rounded, then added.
        own = with_sums({name: half_up(value / 5) for name, value in sums.items()})
        check.scores(key, own, row, "score")
        check.same(f"{key} judging", row_judging(statuses), row.get("judge_status"))
        check.same(f"{key} cost basis", row_basis(bases), row.get("cost_basis"))
        for name in VOTES:
            check.same(f"{key} {name}", votes[name], row.get(name) or 0)
        paid = sum(b not in ("partial", "unverified", "missing") for b in bases)
        listed = set(row.get("exclusion_reasons") or [])
        reasons = {name for name, true in (
            ("missing_started_at", undated),
            ("pending_eval", pending),
            ("incomplete_passes", len(statuses) < 5),
            ("incomplete_judging", statuses.count("complete") < 5),
            ("incomplete_wall", timed < 5),
            ("incomplete_cost", paid < 5),
            ("unverified_cost_provenance", paid == 5 and "provisional_proxy" in bases),
            # A row without any of the five scenes is there because of runs of other scenes.
            ("non_canonical_only", not any(s.get("completed") for s in scenes)),
        ) if true}
        check.same(f"{key} reasons for no rank", sorted(reasons), sorted(listed - SITE_REASONS))
        by_site += not reasons and bool(listed) and listed <= SITE_REASONS
        eligible = not reasons and not listed
        for name in ("eligible", "competitive"):
            check.same(f"{key} {name}", eligible, row.get(name))
        if eligible:
            competing.append((own["total"], row))
        else:
            for name in ("rank", "rank_best", "rank_worst"):
                check.same(f"{key} {name}", 0, row.get(name))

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
    if in_suite:
        print(f"{in_suite} runs were measured as part of a suite: that their energy adds up is taken from the site")
    for line in check.different:
        print("DIFFERENT", line)
    for line in check.unchecked:
        print("NOT CHECKED", line)
    if check.different:
        print(f"{len(check.different)} differ")
        return 1
    print("everything else is the same" if check.unchecked else "all the same")
    return 2 if check.unchecked else 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:  # a crash must not look like "something differs", which is exit code 1
        traceback.print_exc()
        print("the check could not be done", file=sys.stderr)
        sys.exit(2)
