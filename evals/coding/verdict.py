"""The comparison verdict of the coding eval: pass, fail, or no change.

  python3 -I evals/coding/verdict.py --baseline LABEL,LABEL --candidate LABEL,LABEL
      [--results evals/coding/results] [--cases pr2,pr3] [--json]

A label is one run of run.py with probe.py after it: results/<label>/<case>/probe.json.
The baseline labels are runs of the version before the change. The candidate
labels are runs of the version with the change, with the same model. The
score of a run is the sum of the parts of the probes that pass, one part for
each case, so each case counts the same. A case with no diff has the score 0.

- fail: a probe passes in each baseline run and fails in each candidate run
  (the floor), or the candidate mean is below the baseline mean by more than
  the spread.
- pass: the candidate mean is above the baseline mean by more than the
  spread.
- no change: the difference is not larger than the spread.

The spread of one side is the sum, over the cases, of the highest part of
the case minus the lowest part in the runs of that side. The spread of the
verdict is the larger of the two sides. The totals of two runs can be
equal when one case goes up and a different case goes down, so the spread
is not the difference of the totals.
- no verdict: fewer than two baseline runs, so there is no spread.

The exit status is 0 for pass, 1 for fail, 2 for no change, 3 for no verdict.

The command also shows the cost of each side, because a harness change can
keep the score and double the cost. For each side it shows the mean, for
each case and in total, of: minutes (result.json "minutes"), model calls
(apprentice.steps), tool calls (apprentice.tool_calls), and prompt,
completion, and cached tokens (the "usage" of the records of kind "result"
in <case>/transcript.ndjson, when that file exists). A run that does not
have a value is not in the mean, and the output shows how many runs had
it. The total of a run is the sum over the cases; a run that does not
have the value for each case is not in the mean of the total. The output
shows the change of each total in percent and one line "cost: higher"
when the candidate total of minutes or of prompt tokens is more than 25%
above the baseline, "cost: lower" when more than 25% below, else "cost:
same" ("cost: unknown" when neither total of the baseline is above 0).
The cost does not change the verdict or the exit status: it is information
for the person who reads the verdict.

--json prints the verdict, the scores, and the cost as one JSON object.
"""
import argparse
import json
import os
import sys


def case_dirs(results: str, label: str) -> list[tuple[str, str]]:
    """(case id, directory) of each case of one run that has a result."""
    root = os.path.join(results, label)
    return [(case, os.path.join(root, case)) for case in sorted(os.listdir(root))
            if os.path.isfile(os.path.join(root, case, "result.json"))]


def load(results: str, label: str) -> dict[str, dict]:
    """Case id -> {"passed": set, "failed": set} for one run. A case that
    has a result and no probe result has empty sets."""
    out = {}
    for case, d in case_dirs(results, label):
        res = {"passed": set(), "failed": set()}
        p = os.path.join(d, "probe.json")
        if os.path.isfile(p):
            with open(p) as f:
                j = json.load(f)
            res = {"passed": set(j.get("passed") or []), "failed": {x["probe"] for x in j.get("failed") or []}}
        out[case] = res
    return out


# The measures of the cost: name -> path of the value in result.json, or
# None for a token count from the transcript.
COST = {"minutes": ("minutes",), "model_calls": ("apprentice", "steps"),
        "tool_calls": ("apprentice", "tool_calls"), "prompt_tokens": None,
        "completion_tokens": None, "cached_tokens": None}
# A change of the total of minutes or of prompt tokens by more than this
# percent makes the cost higher or lower.
COST_LIMIT = 25.0


def load_cost(results: str, label: str) -> dict[str, dict]:
    """Case id -> {measure: value or None} for one run."""
    out = {}
    for case, d in case_dirs(results, label):
        with open(os.path.join(d, "result.json")) as f:
            res = json.load(f)
        vals = {}
        for name, path in COST.items():
            if path is None:
                continue
            x = res
            for k in path:
                x = x.get(k) if isinstance(x, dict) else None
            vals[name] = x if isinstance(x, (int, float)) and not isinstance(x, bool) else None
        tokens = {name: None for name, path in COST.items() if path is None}
        t = os.path.join(d, "transcript.ndjson")
        if os.path.isfile(t):
            with open(t) as f:
                for line in f:
                    try:
                        rec = json.loads(line)
                    except ValueError:
                        continue
                    if not isinstance(rec, dict) or rec.get("kind") != "result":
                        continue
                    # A run that went back to work has one result record for each work step.
                    usage = rec.get("usage") if isinstance(rec.get("usage"), dict) else {}
                    for name in tokens:
                        if isinstance(usage.get(name), (int, float)):
                            tokens[name] = (tokens[name] or 0) + usage[name]
        out[case] = vals | tokens
    return out


def cost(baseline: list[dict], candidate: list[dict], ids: list[str]) -> dict:
    """The cost of each side for the cases ids, from the runs of load_cost."""
    def side(runs: list[dict], name: str) -> dict:
        by_case = {}
        for case in ids:
            xs = [r[case][name] for r in runs if case in r and r[case][name] is not None]
            by_case[case] = {"mean": sum(xs) / len(xs) if xs else None, "runs": len(xs)}
        totals = [sum(r[case][name] for case in ids) for r in runs
                  if ids and all(case in r and r[case][name] is not None for case in ids)]
        return {"total": sum(totals) / len(totals) if totals else None, "runs": len(totals),
                "by_case": by_case}

    measures = {}
    for name in COST:
        b, c = side(baseline, name), side(candidate, name)
        percent = None
        if b["total"] and c["total"] is not None:
            percent = (c["total"] - b["total"]) / b["total"] * 100
        measures[name] = {"baseline": b, "candidate": c, "percent": percent}
    changes = [measures[n]["percent"] for n in ("minutes", "prompt_tokens") if measures[n]["percent"] is not None]
    if not changes:
        change = "unknown"
    elif any(p > COST_LIMIT for p in changes):
        change = "higher"
    elif any(p < -COST_LIMIT for p in changes):
        change = "lower"
    else:
        change = "same"
    return {"change": change, "measures": measures}


def compare(baseline: list[dict], candidate: list[dict], cases: list[str] | None = None) -> dict:
    """The verdict for the runs of the baseline and of the candidate."""
    runs = baseline + candidate
    ids = sorted(set.intersection(*(set(r) for r in runs))) if runs else []
    if cases:
        ids = [c for c in ids if c in cases]
    # The probes of a case: a run with no diff does not name them.
    probes = {c: set().union(*(r[c]["passed"] | r[c]["failed"] for r in runs)) for c in ids}
    ids = [c for c in ids if probes[c]]

    def score(run: dict) -> float:
        return sum(len(run[c]["passed"]) / len(probes[c]) for c in ids)

    def mean(xs: list[float]) -> float:
        return sum(xs) / len(xs) if xs else 0.0
    def spread(side: list[dict]) -> float:
        parts = [[len(r[case]["passed"]) / len(probes[case]) for r in side] for case in ids]
        return sum(max(p) - min(p) for p in parts if p)
    b, c = [score(r) for r in baseline], [score(r) for r in candidate]
    floor = sorted(f"{case}:{p}" for case in ids for p in probes[case]
                   if baseline and candidate and all(p in r[case]["passed"] for r in baseline)
                   and not any(p in r[case]["passed"] for r in candidate))
    by_case = {case: (mean([len(r[case]["passed"]) / len(probes[case]) for r in baseline]),
                      mean([len(r[case]["passed"]) / len(probes[case]) for r in candidate])) for case in ids}
    out = {"cases": ids, "baseline": b, "candidate": c, "floor": floor, "by_case": by_case,
           "spread": max(spread(baseline), spread(candidate)), "difference": mean(c) - mean(b)}
    if len(b) < 2 or not c or not ids:
        out["verdict"] = "no verdict"
    elif floor or out["difference"] < -out["spread"]:
        out["verdict"] = "fail"
    elif out["difference"] > out["spread"]:
        out["verdict"] = "pass"
    else:
        out["verdict"] = "no change"
    return out


def report(v: dict) -> str:
    lines = [f"verdict: {v['verdict']}",
             f"runs: {len(v['baseline'])} of the baseline, {len(v['candidate'])} of the candidate; "
             f"cases: {', '.join(v['cases']) or 'none'}",
             "baseline scores:  " + " ".join(f"{x:.2f}" for x in v["baseline"]),
             "candidate scores: " + " ".join(f"{x:.2f}" for x in v["candidate"]),
             f"difference of the means: {v['difference']:+.2f}; spread: {v['spread']:.2f}"]
    lines += [f"  {case:5} {b:.2f} -> {c:.2f}" for case, (b, c) in v["by_case"].items()]
    if v["floor"]:
        lines.append("probes that pass in each baseline run and fail in each candidate run:")
        lines += ["  " + p for p in v["floor"]]
    if v["verdict"] == "no verdict":
        lines.append("A verdict needs two or more baseline runs, one or more candidate runs, and a case with "
                     "probes in each run.")
    if "cost" in v:
        def num(x: dict, key: str) -> str:
            return ("-" if x[key] is None else f"{x[key]:.1f}") + f" [{x['runs']}]"
        lines.append(f"cost: {v['cost']['change']}")
        lines.append("cost: mean of the baseline -> mean of the candidate [runs that have the value]")
        for name, m in v["cost"]["measures"].items():
            pct = "-" if m["percent"] is None else f"{m['percent']:+.1f}%"
            lines.append(f"  {name:17} {num(m['baseline'], 'total')} -> {num(m['candidate'], 'total')}  {pct}")
            lines += [f"    {case:15} {num(m['baseline']['by_case'][case], 'mean')} -> "
                      f"{num(m['candidate']['by_case'][case], 'mean')}" for case in v["cases"]]
    return "\n".join(lines)


def main(argv=None) -> int:
    here = os.path.dirname(os.path.abspath(__file__))
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--baseline", required=True, help="comma-separated labels of the runs before the change")
    ap.add_argument("--candidate", required=True, help="comma-separated labels of the runs with the change")
    ap.add_argument("--results", default=os.path.join(here, "results"))
    ap.add_argument("--cases", default="", help="comma-separated case ids; the default is the cases in each run")
    ap.add_argument("--json", action="store_true", help="print the verdict, the scores, and the cost as JSON")
    args = ap.parse_args(argv)
    base = [x for x in args.baseline.split(",") if x]
    cand = [x for x in args.candidate.split(",") if x]
    v = compare([load(args.results, x) for x in base], [load(args.results, x) for x in cand],
                [c for c in args.cases.split(",") if c] or None)
    v["cost"] = cost([load_cost(args.results, x) for x in base], [load_cost(args.results, x) for x in cand],
                     v["cases"])
    print(json.dumps(v, indent=2, sort_keys=True) if args.json else report(v))
    return {"pass": 0, "fail": 1, "no change": 2, "no verdict": 3}[v["verdict"]]


if __name__ == "__main__":
    sys.exit(main())
