"""Run the cases of the coding eval through the code-change workflow of Magi.

  python3 evals/coding/run.py --url URL --token-file F (--model JSON | --routes) --label L
      [--cases pr2,pr5 | --set long] [--max-minutes 240]
      [--out evals/coding/results]

Without --cases and --set, the script runs the short cases: the cases that
have no "set" field in cases.jsonl. --set runs the cases of one set.

Each case starts one task: kind code-change, repo magi, the title of the
case, the instructions of cases/<id>.md, the base of the case, and the
model of the candidate. With --routes, the task names no model: the routes
of the model catalog select the model of the work, and the task can get a
round with the backup model. The script polls the task until it waits for a
decision or ends, then writes result.json and the diff of the task. It
never decides: a person grades the run and rejects it.
"""
import argparse
import json
import os
import re
import sys
import time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__)))),
                                "clients", "python"))
from magi_rpc import HttpTransport, RpcError  # noqa: E402
from magi_magi.client import MagiClient  # noqa: E402
from magi_magi import types as T  # noqa: E402

POLL_SECONDS = 60
MAX_POLL_ERRORS = 5

# The runner ends each work step with a note of this shape (magi/runner/steps.go):
# "apprentice finished after 14 steps, 24 tool calls (cost $0.389);
# gemini-4-neon: 432k prompt (375k cached), 7.6k completion, $0.389;
# review qwen3.6-35b-a3b: 118k prompt, 54k completion, $0: ...".
# The cost is the cost of the round: the sum of the models. A provider that
# reports no cost leaves the "(cost ...)" part out, and a result with no
# usage leaves the models out. Notes of an older runner have the token
# totals of the round before the cost, or no token parts.
WORK_NOTE = re.compile(r"^apprentice (\S+) after (\d+) steps, (\d+) tool calls"
                       r"(?:, \S+ prompt tokens(?: \(\S+ cached\))?)?(?:, \S+ completion tokens)?"
                       r"(?: \(cost \$([0-9.]+)\))?[:;]")


class TokenExpired(Exception):
    """The server answered 401. The token is not valid any more."""


def log(msg):
    print(time.strftime("%H:%M:%S"), msg, flush=True)


def load_cases(path):
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def pick_cases(cases, want, case_set=""):
    """The cases to run: the ones that --cases lists, or the cases of one set.

    A case with no "set" field is a short case. They are the default, so
    that a run with no option does not start the long cases, which take
    hours.
    """
    if want and case_set:
        raise SystemExit("use --cases or --set, not the two")
    if not want:
        out = [c for c in cases if c.get("set", "") == case_set]
        if not out:
            raise SystemExit("no case of the set %s in cases.jsonl" % case_set)
        return out
    ids = [i.strip() for i in want.split(",") if i.strip()]
    by_id = {c["id"]: c for c in cases}
    missing = [i for i in ids if i not in by_id]
    if missing:
        raise SystemExit("no case %s in cases.jsonl" % ", ".join(missing))
    return [by_id[i] for i in ids]


def work_totals(task):
    """Model calls, tool calls, and cost of the apprentice of one task.

    Each work step ends with one note that has the numbers, so a task that
    went back from the check step adds the notes of its work steps.
    """
    out = {"status": "", "steps": 0, "tool_calls": 0, "cost": None}
    for st in task.steps:
        if st.step != "work":
            continue
        for note in st.notes:
            m = WORK_NOTE.match(note)
            if not m:
                continue
            out["status"] = m.group(1)
            out["steps"] += int(m.group(2))
            out["tool_calls"] += int(m.group(3))
            if m.group(4):
                out["cost"] = round((out["cost"] or 0) + float(m.group(4)), 3)
    return out


BACKUP_NOTE = re.compile(r"A work round with the backup model (\S+) starts\.")


def backup_model(task):
    """The backup model that did a work round of the task, or None."""
    for st in task.steps:
        if st.step != "backup":
            continue
        for note in st.notes:
            if m := BACKUP_NOTE.search(note):
                return m.group(1)
    return None


def check_view(task):
    """The check of one task: pass or fail, and how many times it ran.

    Each attempt of the check step is one entry in the history of the task,
    so the count of those entries is the number of attempts.
    """
    attempts, last = 0, ""
    for st in task.steps:
        if st.step != "check":
            continue
        attempts += 1
        if st.outcome:
            last = st.outcome
    if not attempts:
        return None
    return {"outcome": "pass" if last == "pass" else "fail", "attempts": attempts, "step_outcome": last}


# A check step that ends with "pass" tells the verdicts of the readers of the
# change in its last note (magi/runner/steps.go, the words of ReaderVerdicts
# in magi/compose/personas.go): "Checks passed. Readers of the change: the
# checker found defects; the model review found no defect. Waiting for review."
# The words of the verdict "answered" have a "; " in them: "the checker found
# defects in an earlier round; the worker answered them in round 2 (the
# checker did not read the change again)".
READERS_NOTE = re.compile(r"Readers of the change: (.*?)\. Waiting for review\.")
READER_WORDS = re.compile(
    r"the (checker|model review) (found defects in an earlier round; the worker answered them in "
    r"(?:round \d+|a later round) \(the (?:checker|model review) did not read the change again\)"
    r"|found defects|found no defect)(?:; |$)")
VERDICTS = {"found defects": "revise", "found no defect": "approve"}


def readers(task):
    """The verdict of each reader at the last check: "approve", "revise",
    "answered" (the worker answered the findings of the checker, and the
    checker did not read the change again), or None for a reader that did
    not run or has no verdict."""
    out = {"checker": None, "model_review": None}
    last = None
    for st in task.steps:
        if st.step == "check":
            last = st
    if last is None:
        return out
    for note in last.notes:
        m = READERS_NOTE.search(note)
        if not m:
            continue
        for w in READER_WORDS.finditer(m.group(1)):
            out[w.group(1).replace(" ", "_")] = VERDICTS.get(w.group(2), "answered")
    return out


def at_end(task):
    """True when the task waits for a human decision or the run is over.

    The workflow has no other state between running and those two, and the
    task view shows the result of a succeeded run in its status.
    """
    return task.status != "running"


def call(client, op, *args):
    """One RPC operation. A 401 stops the whole run: the token expired."""
    try:
        return getattr(client, op)(*args)
    except RpcError as e:
        if e.code == 401:
            raise TokenExpired(e.message) from None
        raise


def poll(client, run_id, max_minutes, sleep=time.sleep, now=time.monotonic):
    """Poll one task until it waits for a decision, ends, or the time is over.

    An error of one poll is logged and the poll repeats. Five errors in a
    row stop the case. Returns the last task view (None when no poll
    answered), and whether the time ran out.
    """
    deadline = now() + max_minutes * 60
    errors, last = 0, None
    while True:
        try:
            last = call(client, "get_task", T.GetTaskRequest(id=run_id))
            errors = 0
        except RpcError as e:
            errors += 1
            log("poll %s failed (%d of %d): %s" % (run_id, errors, MAX_POLL_ERRORS, e))
            if errors >= MAX_POLL_ERRORS:
                raise
        if last is not None and at_end(last):
            return last, False
        if now() >= deadline:
            return last, True
        sleep(POLL_SECONDS)


# The outputs of a task (the names of `magi output` check and transcript)
# -> the file of each in the case directory. verdict.py reads the token use
# from transcript.ndjson.
OUTPUT_FILES = {"check.output": "check.output.txt", "apprentice.transcript": "transcript.ndjson"}


def collect(client, case, task, model, label, started, out_dir, timed_out=False):
    """Write result.json, the diff, the check output, and the transcript of one case.

    The diff and the outputs come from the same RPC operations that the
    commands `magi diff` and `magi output` use.
    """
    run = task.id if task else ""
    diff, files, outputs, partial = "", [], {}, False
    if task:
        try:
            d = call(client, "get_task_diff", T.GetTaskDiffRequest(id=run))
            diff, files = d.patch, [f.path for f in d.files]
            # The run stopped before its checks passed: the diff is the
            # state of its work directory, and the probes grade that state.
            partial = bool(getattr(d, "partial", False))
        except RpcError as e:
            log("diff of %s: %s" % (run, e))
        # A missing output is logged: the case keeps its other files.
        for name in OUTPUT_FILES:
            try:
                outputs[name] = call(client, "get_task_output", T.GetTaskOutputRequest(id=run, name=name)).text
            except RpcError as e:
                log("%s of %s: %s" % (name, run, e))
    work = work_totals(task) if task else {"status": "", "steps": 0, "tool_calls": 0, "cost": None}
    result = {
        "id": case["id"],
        "label": label,
        "model": model,
        "run": run,
        "status": task.status if task else "timeout",
        "step": task.current_step if task else "",
        "error": task.error or ("the case did not end within the time limit" if timed_out else None),
        "check": check_view(task) if task else None,
        "readers": readers(task) if task else {"checker": None, "model_review": None},
        "apprentice": work,
        "minutes": round((time.monotonic() - started) / 60, 1),
        "files": sorted(set(files) | set(case.get("changed", []))),
        "diff_files": sorted(files),
        "diff_partial": partial,
        "backup_model": backup_model(task) if task else None,
    }
    os.makedirs(out_dir, exist_ok=True)
    with open(os.path.join(out_dir, "result.json"), "w") as f:
        json.dump(result, f, indent=2, sort_keys=True)
        f.write("\n")
    with open(os.path.join(out_dir, "diff.patch"), "w") as f:
        f.write(diff)
    for name, text in outputs.items():
        with open(os.path.join(out_dir, OUTPUT_FILES[name]), "w") as f:
            f.write(text)
    return result


def release(client, task):
    """Cancel a task that waits for review, after its result is saved.

    An eval run never merges. Magi releases its sandbox VM (about 12 GB of
    memory on the runner host) at review. This cancel is a second guard: it
    ends the task also when the release did not occur, so that the VMs of a
    series cannot use all the memory. Returns True when the task was
    cancelled.
    """
    if task is None or task.status != "waiting":
        return False
    try:
        call(client, "cancel_task", T.CancelTaskRequest(
            task=task.id, reason="eval run: the result is saved", confirm=True))
    except RpcError as e:
        log("cancel of %s: %s" % (task.id, e))
        return False
    return True


def summary_line(r):
    check = "-"
    if r["check"]:
        # A pass with a reader that found defects is not a clean pass, and a
        # pass with answered findings that no reader read again is not one
        # either. A result file of an earlier run has no "readers".
        verdicts = (r.get("readers") or {}).values()
        found = next((v for v in ("revise", "answered") if v in verdicts), "")
        check = "%s (%d%s)" % (r["check"]["outcome"], r["check"]["attempts"], ", readers: " + found if found else "")
    cost = "$%.3f" % r["apprentice"]["cost"] if r["apprentice"]["cost"] is not None else "-"
    return "%-5s %-10s %-11s %4d steps  %s  %6.1f min" % (
        r["id"], r["status"], check, r["apprentice"]["steps"], cost, r["minutes"])


def with_checks(instructions: str, checks_dir: str, case_id: str) -> str:
    """The instructions with the acceptance checks of the case at the end.
    The checks come from a spec step that ran before the eval (a model
    that read only the instructions), so the eval measures whether checks
    in the task text help the first attempt."""
    if not checks_dir:
        return instructions
    path = os.path.join(checks_dir, case_id + ".md")
    if not os.path.exists(path):
        return instructions
    with open(path) as f:
        checks = f.read().strip()
    first, _, rest = checks.partition("\n")
    if first.strip().strip("#*: ").lower() == "acceptance checks":
        checks = rest.strip()
    return instructions.rstrip() + "\n\nAcceptance checks:\n\n" + checks + "\n"


def main(argv=None, client=None, sleep=time.sleep):
    here = os.path.dirname(os.path.abspath(__file__))
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--url", required=True)
    ap.add_argument("--token-file", required=True, help="file with a linkchain access token of an operator")
    ap.add_argument("--model", default="",
                    help='the model field of StartTask, for example \'{"name": "qwen3.6-35b-a3b"}\'; '
                         'max_cost_usd stops all work rounds of a task on a paid model at that many dollars, '
                         'for example \'{"name": "gemini-4-neon", "max_cost_usd": 2}\'')
    ap.add_argument("--routes", action="store_true",
                    help="name no model: the routes of the catalog select it, and a backup round is possible")
    ap.add_argument("--label", required=True, help="names the candidate in the output path")
    ap.add_argument("--cases", default="", help="comma-separated case ids; the default is the short cases")
    ap.add_argument("--set", default="", help='run the cases of this set, for example "long"')
    ap.add_argument("--max-minutes", type=float, default=240)
    ap.add_argument("--out", default=os.path.join(here, "results"))
    ap.add_argument("--checks-dir", default="",
                    help="a directory with <id>.md files of acceptance checks, added at the end of the instructions")
    args = ap.parse_args(argv)
    if bool(args.model) == args.routes:
        raise SystemExit("use --model or --routes, not the two and not none")
    model = {"routes": True} if args.routes else json.loads(args.model)
    if not args.routes and (not isinstance(model, dict) or not model.get("name")):
        raise SystemExit('--model must be a JSON object with a "name" field')
    cases = pick_cases(load_cases(os.path.join(here, "cases.jsonl")), args.cases, args.set)
    if client is None:
        client = MagiClient(HttpTransport(args.url, open(args.token_file).read().strip()))
    out_root = os.path.join(args.out, args.label)
    results = []
    for case in cases:
        log("%s: starting (%s)" % (case["id"], case["title"]))
        with open(os.path.join(here, "cases", case["id"] + ".md")) as f:
            instructions = f.read()
        instructions = with_checks(instructions, args.checks_dir, case["id"])
        started = time.monotonic()
        task = call(client, "start_task", T.StartTaskRequest(
            kind="code-change", instructions=instructions, title=case["title"], repo="magi",
            model=args.model or None, base=case["base"]))
        log("%s: %s started" % (case["id"], task.id))
        try:
            task, timed_out = poll(client, task.id, args.max_minutes, sleep=sleep)
        except RpcError as e:
            log("%s: %s" % (case["id"], e))
            continue
        r = collect(client, case, task, model, args.label, started, os.path.join(out_root, case["id"]),
                    timed_out=timed_out)
        log("%s: %s%s" % (case["id"], summary_line(r), " (time limit)" if timed_out else ""))
        release(client, task)
        results.append(r)
    print()
    for r in results:
        print(summary_line(r))
    if not results:
        raise SystemExit("no case ended")


def cli():
    try:
        main()
    except TokenExpired as e:
        raise SystemExit("the token expired (401: %s). Sign in again and start a new run." % e) from None


if __name__ == "__main__":
    cli()
