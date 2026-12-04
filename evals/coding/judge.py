"""The blind judge grade of the coding eval (score 2 of README.md).

  python3 -I evals/coding/judge.py requirements CASE...
  python3 -I evals/coding/judge.py prepare --out DIR LABEL... [--results evals/coding/results]
  python3 -I evals/coding/judge.py grade --out DIR --judge claude|codex [ID...]
  python3 -I evals/coding/judge.py table --out DIR

requirements: the requirements of a case, one list for each case, from its instructions only
(requirements/<case>.json). Each run of each model gets the grade against the same list. A model
makes the list one time; a person reads it before it goes into the repository.

prepare: one blind item for each run with a diff: DIR/items/<random id>/ with the instructions,
the requirements, the approved diff, the review lessons at the base commit, the diff of the run,
and tree/ (the repository at the base commit with the diff of the run). The judge does not see
the label or the model. The map from id to label and case is DIR/map.json, outside items/.

grade: the judge reads one item and writes items/<id>/grade-<judge>.json: a status for each
requirement (done, partly, not_done), the defects (requirement, quality, edge), and a grade
(approve, small_comments, revise, reject).
- claude: Claude Code, claude-opus-5-5, high effort, only the tools Read, Grep and Glob. It does
  not run commands: the tree has code that a model wrote, and its commands have network.
- codex: Codex, gpt-6.2-astra, high effort, sandbox workspace-write (no network) in a copy of the
  item. It can run the tests of the tree.
The two judges do not agree on how strict to be; compare models with one judge at a time.

table: the grades of each label, for each judge.
"""
import argparse
import concurrent.futures
import json
import os
import secrets
import shutil
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
GRADES = ["approve", "small_comments", "revise", "reject"]

SCHEMA = {
    "type": "object", "additionalProperties": False,
    "required": ["grade", "sentences", "defects", "summary"],
    "properties": {
        "grade": {"type": "string", "enum": GRADES},
        "sentences": {"type": "array", "items": {
            "type": "object", "additionalProperties": False, "required": ["n", "status", "note"],
            "properties": {"n": {"type": "integer"},
                           "status": {"type": "string", "enum": ["done", "partly", "not_done"]},
                           "note": {"type": "string"}}}},
        "defects": {"type": "array", "items": {
            "type": "object", "additionalProperties": False, "required": ["severity", "file", "problem"],
            "properties": {"severity": {"type": "string", "enum": ["requirement", "quality", "edge"]},
                           "file": {"type": "string"},
                           "problem": {"type": "string"}}}},
        "summary": {"type": "string"},
    },
}

PROMPT = """You are the reviewer of one code change in the repository of Magi. Grade it as a careful senior reviewer would grade a pull request.

The files of this directory:
- instructions.md: the task that the author got. This is what the change must do.
- candidate.diff: the change to grade.
- tree/: the repository with the change applied. Read the code around the change when you need it.
- approved.diff: a different change for the same task that a person approved. Use it only as a reference for what a good answer looks like. A correct change can use other names, other structure, and other tests. Do not mark a difference from approved.diff as a defect unless it breaks a sentence of the task or a review lesson.
- lessons.md: lessons from earlier reviews of this repository. A change that breaks a lesson has a defect.
- requirements.md: the numbered requirements of the task, taken from instructions.md.

{extra}

Do this:
1. For each requirement of requirements.md (n is its number), say done, partly, or not_done, with a short note of the evidence (file and function). Give one entry for each number. For a "passes" requirement (tests, check), say done only when you have evidence that it passes; without evidence say partly.
2. List the defects. severity "requirement": a sentence of the task is not done, or the change is wrong for an ordinary input. "quality": a review lesson is broken, a test does not test what it says, dead or duplicate code, scope outside the task, a missing README line that the task asks for. "edge": an unusual input or a small weakness.
3. Grade: "approve" (merge as is), "small_comments" (merge after small fixes that need no new review), "revise" (a requirement defect, or quality defects that need a new review), "reject" (the change does not do the task, or does damage).

Judge only from the files. Be specific and short."""

EXTRA = {
    "claude": "You cannot run commands. Read the code.",
    "codex": "You can run the tests of the tree (no network), for example: cd tree/primitives/apprentice && python3 -m unittest discover -s tests -q. Do not change the files of the change.",
}

REQUIREMENTS_PROMPT = """Below are the instructions of a coding task. Split them into a list of requirements: each thing that the change must do, one per item, including each test that the task asks for and each scope limit. Keep the words of the task. Do not add requirements that the task does not state. Do not split one requirement into parts that cannot be checked alone.

Instructions:
"""
REQUIREMENTS_SCHEMA = {"type": "object", "additionalProperties": False, "required": ["requirements"],
                       "properties": {"requirements": {"type": "array", "items": {"type": "string"}}}}


def claude_command(schema: dict, tools: str = "Read,Grep,Glob") -> list[str]:
    return ["claude", "-p", "--model", "claude-opus-5-5", "--effort", "high", "--tools", tools,
            "--output-format", "json", "--json-schema", json.dumps(schema)]


def codex_command(schema_file: str, out_file: str) -> list[str]:
    # --ignore-user-config drops the model setting of the person: name the model and the effort.
    return ["codex", "exec", "-m", "gpt-6.2-astra", "-c", 'model_reasoning_effort="high"', "-s", "workspace-write",
            "--skip-git-repo-check", "--ephemeral", "--ignore-user-config", "--color", "never",
            "--output-schema", schema_file, "-o", out_file, "-"]


def load_cases(path: str = os.path.join(HERE, "cases.jsonl")) -> dict[str, dict]:
    with open(path) as f:
        return {c["id"]: c for c in (json.loads(l) for l in f if l.strip())}


def requirements_file(case: str) -> str:
    return os.path.join(HERE, "requirements", case + ".json")


def make_requirements(case: str, run=subprocess.run) -> list[str]:
    """The requirement list of a case, from its instructions only (not from a run)."""
    with open(os.path.join(HERE, "cases", case + ".md")) as f:
        instructions = f.read()
    r = run(claude_command(REQUIREMENTS_SCHEMA, tools=""), input=REQUIREMENTS_PROMPT + instructions,
            capture_output=True, text=True, timeout=900)
    return json.loads(r.stdout)["structured_output"]["requirements"]


def git(repo: str, *args: str) -> bytes:
    return subprocess.run(["git", "-C", repo, *args], check=True, capture_output=True).stdout


def prepare(results: str, out: str, labels: list[str], cases: dict[str, dict], repo: str = REPO) -> list[str]:
    """Blind items for the runs of labels. An item that exists is not made again, so a series
    that adds runs over hours can call this after each label. Returns the new ids."""
    map_file = os.path.join(out, "map.json")
    m = {}
    if os.path.exists(map_file):
        with open(map_file) as f:
            m = json.load(f)
    have = {(v["label"], v["case"]) for v in m.values()}
    new = []
    for label in labels:
        root = os.path.join(results, label)
        for case in sorted(os.listdir(root)):
            d = os.path.join(root, case)
            if (label, case) in have or not os.path.isfile(os.path.join(d, "result.json")):
                continue
            diff = os.path.join(d, "diff.patch")
            if not os.path.isfile(diff) or os.path.getsize(diff) == 0:
                # A run with no diff did not do the task: it gets "reject" with no judge.
                m["nodiff-%s-%s" % (label, case)] = {"label": label, "case": case, "nodiff": True}
                continue
            c = cases[case]
            iid = secrets.token_hex(4)
            item = os.path.join(out, "items", iid)
            os.makedirs(os.path.join(item, "tree"))
            shutil.copy(os.path.join(HERE, "cases", case + ".md"), os.path.join(item, "instructions.md"))
            with open(requirements_file(case)) as f:
                reqs = json.load(f)
            with open(os.path.join(item, "requirements.md"), "w") as f:
                f.write("".join("%d. %s\n" % (i, r) for i, r in enumerate(reqs, 1)))
            with open(os.path.join(item, "approved.diff"), "wb") as f:
                f.write(git(repo, "diff", c["base"], c["approved"]))
            try:
                lessons = git(repo, "show", c["base"] + ":magi/compose/baseknowledge/review-lessons.md")
            except subprocess.CalledProcessError:
                lessons = b"(no review lessons at the base commit)\n"
            with open(os.path.join(item, "lessons.md"), "wb") as f:
                f.write(lessons)
            shutil.copy(diff, os.path.join(item, "candidate.diff"))
            subprocess.run(["tar", "-x", "-C", os.path.join(item, "tree")], input=git(repo, "archive", c["base"]), check=True)
            applied = subprocess.run(["git", "apply", "--whitespace=nowarn", os.path.abspath(os.path.join(item, "candidate.diff"))],
                                     cwd=os.path.join(item, "tree"), capture_output=True).returncode == 0
            m[iid] = {"label": label, "case": case, "applied": applied}
            new.append(iid)
            with open(map_file + ".tmp", "w") as f:
                json.dump(m, f, indent=1)
            os.replace(map_file + ".tmp", map_file)
    os.makedirs(out, exist_ok=True)
    with open(map_file + ".tmp", "w") as f:
        json.dump(m, f, indent=1)
    os.replace(map_file + ".tmp", map_file)
    return new


def grade(out: str, iid: str, judge: str, run=subprocess.run) -> str:
    """Grade one item. Returns the grade, "have" for an item with a grade, or "error ...";
    an item with an error has no grade file, so the next call tries it again."""
    item = os.path.join(out, "items", iid)
    dest = os.path.join(item, "grade-%s.json" % judge)
    if os.path.exists(dest):
        return "have"
    prompt = PROMPT.format(extra=EXTRA[judge])
    t0 = time.time()
    if judge == "claude":
        r = run(claude_command(SCHEMA), input=prompt, cwd=item, capture_output=True, text=True, timeout=1800)
        try:
            res = json.loads(r.stdout)["structured_output"]
        except (ValueError, KeyError, TypeError):
            with open(os.path.join(item, "error-claude.txt"), "w") as f:
                f.write((r.stdout or "")[-4000:] + "\n--\n" + (r.stderr or "")[-4000:])
            return "error (exit %s)" % r.returncode
    else:
        work = os.path.join(out, "work", iid)
        if os.path.exists(work):  # the copy of an attempt that failed
            shutil.rmtree(work)
        shutil.copytree(item, work, ignore=shutil.ignore_patterns("grade-*", "error-*", "log-*"))
        schema_file = os.path.join(out, "work", "schema.json")
        with open(schema_file, "w") as f:
            json.dump(SCHEMA, f)
        # Codex refuses an output path with "..".
        out_file = os.path.join(out, "work", iid + ".json")
        r = run(codex_command(schema_file, out_file), input=prompt, cwd=work, capture_output=True, text=True, timeout=2400)
        with open(os.path.join(item, "log-codex.txt"), "w") as f:
            f.write((r.stdout or "")[-20000:] + "\n--\n" + (r.stderr or "")[-6000:])
        try:
            with open(out_file) as f:
                res = json.load(f)
        except (OSError, ValueError):
            return "error (exit %s)" % r.returncode
    res["seconds"] = round(time.time() - t0)
    with open(dest, "w") as f:
        json.dump(res, f, indent=1)
    return res["grade"]


def table(out: str) -> list[str]:
    """For each label and judge: the count of each grade, the share of requirements done, and
    the requirement defects for each run."""
    with open(os.path.join(out, "map.json")) as f:
        m = json.load(f)
    rows = {}
    for iid, v in m.items():
        for judge in ("claude", "codex"):
            if v.get("nodiff"):
                g = {"grade": "reject", "sentences": [], "defects": []}
            else:
                p = os.path.join(out, "items", iid, "grade-%s.json" % judge)
                if not os.path.exists(p):
                    continue
                with open(p) as f:
                    g = json.load(f)
            rows.setdefault((v["label"], judge), []).append(g)
    lines = ["%-20s %-7s %4s  %-28s %6s %8s" % ("label", "judge", "runs", " / ".join(GRADES), "done", "req.def")]
    for (label, judge), gs in sorted(rows.items()):
        counts = " / ".join(str(sum(g["grade"] == k for g in gs)) for k in GRADES)
        sent = [s["status"] == "done" for g in gs for s in g["sentences"]]
        done = sum(sent) / len(sent) if sent else 0.0
        req = sum(d["severity"] == "requirement" for g in gs for d in g["defects"]) / len(gs)
        lines.append("%-20s %-7s %4d  %-28s %6.2f %8.2f" % (label, judge, len(gs), counts, done, req))
    return lines


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("requirements")
    p.add_argument("cases", nargs="+")
    p = sub.add_parser("prepare")
    p.add_argument("--out", required=True)
    p.add_argument("--results", default=os.path.join(HERE, "results"))
    p.add_argument("labels", nargs="+")
    p = sub.add_parser("grade")
    p.add_argument("--out", required=True)
    p.add_argument("--judge", required=True, choices=sorted(EXTRA))
    p.add_argument("--jobs", type=int, default=3)
    p.add_argument("ids", nargs="*")
    p = sub.add_parser("table")
    p.add_argument("--out", required=True)
    a = ap.parse_args(argv)
    if a.cmd == "requirements":
        for case in a.cases:
            if os.path.exists(requirements_file(case)):
                print("%s: has a list; remove the file to make a new one" % case)
                continue
            reqs = make_requirements(case)
            with open(requirements_file(case), "w") as f:
                json.dump(reqs, f, indent=1)
                f.write("\n")
            print("%s: %d requirements; read them before you commit them" % (case, len(reqs)))
    elif a.cmd == "prepare":
        for iid in prepare(a.results, a.out, a.labels, load_cases()):
            print(iid)
    elif a.cmd == "grade":
        ids = a.ids or sorted(os.listdir(os.path.join(a.out, "items")))
        with concurrent.futures.ThreadPoolExecutor(a.jobs) as ex:
            for iid, g in zip(ids, ex.map(lambda i: grade(a.out, i, a.judge), ids)):
                print(time.strftime("%H:%M:%S"), a.judge, iid, g, flush=True)
    else:
        print("\n".join(table(a.out)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
