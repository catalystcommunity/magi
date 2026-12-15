"""Tests of evals/coding/run.py with a fake client: no network.

The fake client records the calls and answers with task views that the
code-change workflow of Magi produces.
"""
import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
import unittest.mock
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
sys.path.insert(0, str(Path(__file__).resolve().parents[2].joinpath("clients", "python")))

import run as R  # noqa: E402
import verdict  # noqa: E402
from magi_rpc import RpcError  # noqa: E402
from magi_magi import types as T  # noqa: E402


def step(step_id, status, notes=(), outcome=None):
    return T.TaskStep(step=step_id, status=status, notes=list(notes), started_ms=1, outcome=outcome)


def task(status, steps, current_step="", error=None):
    return T.Task(id="run_1", kind="code-change", title="t", status=status, current_step=current_step,
                  steps=steps, refs=[], created_ms=1, updated_ms=2, error=error)


WORK_NOTES = [
    "The apprentice started.",
    "apprentice finished after 42 steps, 87 tool calls (cost $2.647): the change is done",
]
WORK_NOTES_TWICE = WORK_NOTES + [
    "apprentice finished after 12 steps, 20 tool calls: the checks failed, so I tried again",
]


class TestWorkTotals(unittest.TestCase):
    def test_cost_and_steps_of_one_work_step(self):
        got = R.work_totals(task("waiting", [step("work", "done", WORK_NOTES)]))
        self.assertEqual(got, {"status": "finished", "steps": 42, "tool_calls": 87, "cost": 2.647})

    def test_no_cost_is_none(self):
        got = R.work_totals(task("waiting", [
            step("work", "done", ["apprentice finished after 3 steps, 4 tool calls: done"])]))
        self.assertEqual(got, {"status": "finished", "steps": 3, "tool_calls": 4, "cost": None})

    def test_tokens_and_cost(self):
        """The runner puts the tokens between the tool calls and the cost."""
        got = R.work_totals(task("waiting", [step("work", "done", [
            "apprentice finished after 3 steps, 7 tool calls, 1k prompt tokens (400 cached), "
            "300 completion tokens (cost $0.031): done"])]))
        self.assertEqual(got, {"status": "finished", "steps": 3, "tool_calls": 7, "cost": 0.031})

    def test_usage_of_each_model(self):
        """The runner gives the cost of the round, then each model alone."""
        got = R.work_totals(task("waiting", [step("work", "done", [
            "apprentice finished after 14 steps, 24 tool calls (cost $0.389); gemini-4-neon: 432k prompt "
            "(375k cached), 7.6k completion, $0.389; review qwen3.6-35b-a3b: 118k prompt, 54k completion, $0: done"])]))
        self.assertEqual(got, {"status": "finished", "steps": 14, "tool_calls": 24, "cost": 0.389})

    def test_usage_of_each_model_and_no_cost(self):
        """A local model reports tokens and no cost."""
        got = R.work_totals(task("waiting", [step("work", "done", [
            "apprentice finished after 2 steps, 4 tool calls; local: 900 prompt, 100 completion, $0: done"])]))
        self.assertEqual(got, {"status": "finished", "steps": 2, "tool_calls": 4, "cost": None})

    def test_tokens_and_no_cost(self):
        """A local model reports tokens and no cost."""
        got = R.work_totals(task("waiting", [step("work", "done", [
            "apprentice finished after 80 steps, 120 tool calls, 11.3M prompt tokens (11.0M cached), "
            "57k completion tokens: done"])]))
        self.assertEqual(got, {"status": "finished", "steps": 80, "tool_calls": 120, "cost": None})

    def test_prompt_tokens_only(self):
        got = R.work_totals(task("waiting", [step("work", "done", [
            "apprentice finished after 2 steps, 4 tool calls, 900 prompt tokens (cost $0.010): done"])]))
        self.assertEqual(got, {"status": "finished", "steps": 2, "tool_calls": 4, "cost": 0.01})

    def test_two_work_steps_add_up(self):
        """A task that the check step sent back has two work steps."""
        got = R.work_totals(task("waiting", [step("work", "done", WORK_NOTES_TWICE)]))
        self.assertEqual(got["steps"], 54)
        self.assertEqual(got["tool_calls"], 107)
        self.assertEqual(got["cost"], 2.647)

    def test_other_notes_do_not_count(self):
        got = R.work_totals(task("waiting", [
            step("prepare", "done", ["Environment env_1 is ready on branch task/run_1."]),
            step("work", "done", WORK_NOTES),
            step("check", "done", ["Checks passed. Waiting for review."], outcome="pass"),
        ]))
        self.assertEqual(got["steps"], 42)


class TestCheckView(unittest.TestCase):
    def test_pass_with_attempts(self):
        got = R.check_view(task("waiting", [
            step("check", "done", ["Checks failed (attempt 1)."], outcome="fail-checks"),
            step("check", "done", ["Checks passed."], outcome="pass"),
        ]))
        self.assertEqual(got, {"outcome": "pass", "attempts": 2, "step_outcome": "pass"})

    def test_fail(self):
        got = R.check_view(task("gave-up", [
            step("check", "done", ["The checks failed 3 times."], outcome="give-up"),
        ]))
        self.assertEqual(got["outcome"], "fail")
        self.assertEqual(got["attempts"], 1)

    def test_no_check_step(self):
        self.assertIsNone(R.check_view(task("failed", [step("prepare", "failed", ["no runner"])])))


# A transcript of the apprentice: a run that went back to work once has two
# records of kind "result".
TRANSCRIPT = "".join(json.dumps(r) + "\n" for r in [
    {"kind": "assistant", "usage": {"prompt_tokens": 999}},
    {"kind": "result", "status": "finished",
     "usage": {"prompt_tokens": 11289783, "completion_tokens": 56741, "cached_tokens": 10979488}},
    {"kind": "result", "status": "finished", "usage": {"prompt_tokens": 1000, "completion_tokens": 10, "cached_tokens": 500}},
])


READERS_NOTE = ("Checks passed. Readers of the change: the checker found defects; "
                "the model review found defects. Waiting for review.")


class TestReaders(unittest.TestCase):
    def test_both_readers_found_defects(self):
        got = R.readers(task("waiting", [
            step("check", "done", ["Checks passed. The checker started.", READERS_NOTE,
                                   "Eval run (base c347c04): it ends at review."], outcome="pass"),
        ]))
        self.assertEqual(got, {"checker": "revise", "model_review": "revise"})

    def test_one_reader_with_no_defect(self):
        got = R.readers(task("waiting", [step("check", "done", [
            "Checks passed. Readers of the change: the model review found no defect. Waiting for review."], outcome="pass")]))
        self.assertEqual(got, {"checker": None, "model_review": "approve"})

    def test_no_readers_note(self):
        got = R.readers(task("waiting", [step("check", "done", ["Checks passed. Waiting for review."], outcome="pass")]))
        self.assertEqual(got, {"checker": None, "model_review": None})
        self.assertEqual(R.readers(task("failed", [step("prepare", "failed", ["no runner"])])),
                         {"checker": None, "model_review": None})

    def test_the_last_check_step_decides(self):
        """A note of an earlier check is not the verdict of the last check."""
        got = R.readers(task("waiting", [
            step("check", "done", [READERS_NOTE], outcome="pass"),
            step("work", "done", WORK_NOTES),
            step("check", "done", ["Checks passed. Readers of the change: the checker found no defect. Waiting for review."],
                 outcome="pass"),
        ]))
        self.assertEqual(got, {"checker": "approve", "model_review": None})

    def test_answered_findings_have_their_own_verdict(self):
        """The words of the verdict "answered" have a "; " in them: the model
        review after them is still a verdict of its own."""
        answered = ("the checker found defects in an earlier round; the worker answered them in round 2 "
                    "(the checker did not read the change again)")
        got = R.readers(task("waiting", [step("check", "done", [
            "Checks passed. Readers of the change: " + answered + ". Waiting for review."], outcome="pass")]))
        self.assertEqual(got, {"checker": "answered", "model_review": None})
        got = R.readers(task("waiting", [step("check", "done", [
            "Checks passed. Readers of the change: " + answered + "; the model review found defects. Waiting for review."],
            outcome="pass")]))
        self.assertEqual(got, {"checker": "answered", "model_review": "revise"})
        got = R.readers(task("waiting", [step("check", "done", [
            "Checks passed. Readers of the change: " + answered.replace("round 2", "a later round") +
            "; the model review found no defect. Waiting for review."], outcome="pass")]))
        self.assertEqual(got, {"checker": "answered", "model_review": "approve"})


def result(readers=None, **more):
    r = {"id": "long1", "status": "waiting", "check": {"outcome": "pass", "attempts": 2, "step_outcome": "pass"},
         "apprentice": {"status": "finished", "steps": 40, "tool_calls": 80, "cost": None}, "minutes": 12.0}
    if readers is not None:
        r["readers"] = readers
    r.update(more)
    return r


class TestSummaryLine(unittest.TestCase):
    def test_a_reader_with_defects_is_shown(self):
        line = R.summary_line(result({"checker": "revise", "model_review": "revise"}))
        self.assertIn(" pass (2, readers: revise) ", line)
        line = R.summary_line(result({"checker": None, "model_review": "revise"}))
        self.assertIn(" pass (2, readers: revise) ", line)

    def test_readers_with_no_defect_give_the_plain_check(self):
        line = R.summary_line(result({"checker": "approve", "model_review": None}))
        self.assertIn(" pass (2) ", line)
        self.assertNotIn("readers", line)

    def test_answered_findings_are_not_a_clean_pass(self):
        line = R.summary_line(result({"checker": "answered", "model_review": "approve"}))
        self.assertIn(" pass (2, readers: answered) ", line)
        # An open finding of a reader is the stronger word.
        line = R.summary_line(result({"checker": "answered", "model_review": "revise"}))
        self.assertIn(" pass (2, readers: revise) ", line)

    def test_an_old_result_file_without_readers(self):
        """A result.json of a run before the readers were recorded."""
        path = os.path.join(tempfile.mkdtemp(), "result.json")
        self.addCleanup(os.remove, path)
        with open(path, "w") as f:
            json.dump(result(), f)
        with open(path) as f:
            old = json.load(f)
        self.assertNotIn("readers", old)
        self.assertEqual(R.summary_line(old), "long1 waiting    pass (2)      40 steps  -    12.0 min")


class TestAtEnd(unittest.TestCase):
    def test_running_is_not_the_end(self):
        self.assertFalse(R.at_end(task("running", [step("work", "claimed")], "work")))

    def test_waiting_is_the_end(self):
        self.assertTrue(R.at_end(task("waiting", [step("review", "waiting")], "review")))

    def test_ended_run_is_the_end(self):
        for status in ("succeeded", "failed", "cancelled"):
            self.assertTrue(R.at_end(task(status, [])), status)


class TestRelease(unittest.TestCase):
    def client(self, error=None):
        class C:
            calls = []
            def cancel_task(self, req):
                C.calls.append(req)
                if error:
                    raise error
        return C()

    def test_a_waiting_task_is_cancelled_with_confirm(self):
        c = self.client()
        self.assertTrue(R.release(c, task("waiting", [])))
        self.assertEqual(len(c.calls), 1)
        self.assertTrue(c.calls[0].confirm)

    def test_an_ended_task_is_not_cancelled(self):
        for status in ("succeeded", "failed", "cancelled"):
            c = self.client()
            self.assertFalse(R.release(c, task(status, [])))
            self.assertEqual(c.calls, [])

    def test_no_task_is_not_cancelled(self):
        self.assertFalse(R.release(self.client(), None))

    def test_an_error_is_logged_not_raised(self):
        c = self.client(error=RpcError(500, "boom"))
        self.assertFalse(R.release(c, task("waiting", [])))


class TestWithChecks(unittest.TestCase):
    def test_checks_go_at_the_end_without_their_own_heading(self):
        with tempfile.TemporaryDirectory() as d:
            with open(os.path.join(d, "pr2.md"), "w") as f:
                f.write("Acceptance checks\n\n1. \"Do X.\" Result: Y. Seam: run.\n")
            self.assertEqual(R.with_checks("Task text.\n", d, "pr2"),
                             "Task text.\n\nAcceptance checks:\n\n1. \"Do X.\" Result: Y. Seam: run.\n")
            # A case with no file, and no directory, keep the instructions.
            self.assertEqual(R.with_checks("Task text.\n", d, "pr3"), "Task text.\n")
            self.assertEqual(R.with_checks("Task text.\n", "", "pr2"), "Task text.\n")


class TestPickCases(unittest.TestCase):
    CASES = [{"id": "pr2"}, {"id": "pr5"}, {"id": "long1", "set": "long"}, {"id": "long2", "set": "long"}]

    def ids(self, want="", case_set=""):
        return [c["id"] for c in R.pick_cases(self.CASES, want, case_set)]

    def test_no_option_gives_the_short_cases(self):
        """A long case takes hours, so a run with no option does not start it."""
        self.assertEqual(self.ids(), ["pr2", "pr5"])

    def test_a_set_gives_the_cases_of_the_set(self):
        self.assertEqual(self.ids(case_set="long"), ["long1", "long2"])

    def test_cases_names_a_case_of_each_set(self):
        self.assertEqual(self.ids("long1"), ["long1"])
        self.assertEqual(self.ids("long2, pr5"), ["long2", "pr5"])

    def test_a_set_with_no_case_stops(self):
        with self.assertRaises(SystemExit) as e:
            self.ids(case_set="huge")
        self.assertIn("huge", str(e.exception))

    def test_cases_and_a_set_together_stop(self):
        with self.assertRaises(SystemExit):
            self.ids("pr2", "long")

    def test_the_cases_file(self):
        """Each case of cases.jsonl has its instructions, and the six short cases have no set."""
        here = os.path.dirname(os.path.abspath(R.__file__))
        cases = R.load_cases(os.path.join(here, "cases.jsonl"))
        self.assertEqual([c["id"] for c in R.pick_cases(cases, "")], ["pr2", "pr3", "pr4", "pr5", "pr6", "pr7"])
        long = R.pick_cases(cases, "", "long")
        self.assertGreaterEqual(len(long), 2)
        for c in cases:
            self.assertTrue(os.path.exists(os.path.join(here, "cases", c["id"] + ".md")), c["id"])
            self.assertEqual(set(c) - {"set"}, {"id", "title", "run", "base", "approved", "changed", "hidden_tests"})
            self.assertTrue(set(c["hidden_tests"]) <= set(c["changed"]), c["id"])


class TestCall401(unittest.TestCase):
    def test_401_raises_token_expired(self):
        class C:
            def get_task(self, req):
                raise RpcError(401, "no caller")

        with self.assertRaises(R.TokenExpired):
            R.call(C(), "get_task", T.GetTaskRequest(id="run_1"))

    def test_other_errors_pass_through(self):
        class C:
            def get_task(self, req):
                raise RpcError(404, "no run run_1")

        with self.assertRaises(RpcError):
            R.call(C(), "get_task", T.GetTaskRequest(id="run_1"))


class TestPoll(unittest.TestCase):
    def poll(self, tasks, errors=(), max_minutes=10):
        """A client that answers with tasks in turn, then errors. The clock
        and the sleep are fake, so the poll loop runs without a delay."""
        calls = {"n": 0, "sleeps": 0}

        class C:
            def get_task(self, req):
                i = calls["n"]
                calls["n"] += 1
                if i < len(tasks):
                    return tasks[i]
                raise RpcError(500, "boom")

        def sleep(s):
            calls["sleeps"] += 1

        t, out = R.poll(C(), "run_1", max_minutes, sleep=sleep, now=lambda: 0.0)
        return t, out, calls

    def test_ends_when_the_task_waits(self):
        t, out, calls = self.poll([task("running", [step("work", "claimed")], "work"),
                                   task("waiting", [step("review", "waiting")], "review")])
        self.assertEqual(t.status, "waiting")
        self.assertFalse(out)
        self.assertEqual(calls["n"], 2)

    def test_ends_when_the_run_is_over(self):
        t, out, _ = self.poll([task("running", [], "check"), task("gave-up", [])])
        self.assertEqual(t.status, "gave-up")
        self.assertFalse(out)

    def test_time_limit_returns_the_last_view(self):
        t, out, calls = self.poll([task("running", [], "work")] * 3, max_minutes=0)
        self.assertEqual(t.status, "running")
        self.assertTrue(out)
        self.assertEqual(calls["sleeps"], 0)

    def test_time_limit_with_no_answer_returns_none(self):
        """No poll answered before the time ran out."""
        calls = {"n": 0}

        class C:
            def get_task(self, req):
                calls["n"] += 1
                raise RpcError(500, "boom")

        t, out = R.poll(C(), "run_1", 0, sleep=lambda s: None, now=lambda: 0.0)
        self.assertIsNone(t)
        self.assertTrue(out)
        self.assertEqual(calls["n"], 1)

    def test_five_errors_in_a_row_stop_the_case(self):
        """The fifth error of a row stops the case, after four sleeps."""
        calls = {"n": 0, "sleeps": 0}

        class C:
            def get_task(self, req):
                calls["n"] += 1
                raise RpcError(500, "boom")

        def sleep(s):
            calls["sleeps"] += 1

        with self.assertRaises(RpcError):
            R.poll(C(), "run_1", 10, sleep=sleep, now=lambda: 0.0)
        self.assertEqual(calls["n"], 5)
        self.assertEqual(calls["sleeps"], 4)

    def test_an_error_then_a_task_keeps_going(self):
        """An error of one poll is logged and the poll repeats."""
        calls = {"n": 0}

        class C:
            def get_task(self, req):
                calls["n"] += 1
                if calls["n"] == 1:
                    raise RpcError(500, "boom")
                return task("waiting", [step("review", "waiting")], "review")

        t, out = R.poll(C(), "run_1", 10, sleep=lambda s: None, now=lambda: 0.0)
        self.assertEqual(t.status, "waiting")
        self.assertEqual(calls["n"], 2)


class TestMain(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.out = os.path.join(self.dir.name, "results")
        self.addCleanup(self.dir.cleanup)

    def run_main(self, client, cases="pr2", minutes="1", extra=(),
                 model=("--model", '{"name": "m1", "context_tokens": 60000}')):
        argv = ["--url", "http://example.local", "--token-file", "/dev/null", *model, "--label", "cand",
                "--cases", cases, "--max-minutes", minutes, "--out", self.out, *extra]
        R.main(argv, client, sleep=lambda s: None)

    def test_routes_names_no_model_and_the_result_has_the_backup_model(self):
        class C:
            started = []

            def start_task(self, req):
                self.started.append(req)
                return task("running", [], "prepare")

            def get_task(self, req):
                return task("waiting", [
                    step("work", "done", WORK_NOTES),
                    step("check", "done", ["Running ./tools/check.sh"], outcome="guard-stop"),
                    step("backup", "done", ["A work round with the backup model careful-1 starts."], outcome="work"),
                    step("work", "done", WORK_NOTES),
                    step("check", "done", ["Checks passed."], outcome="pass"),
                    step("review", "waiting"),
                ], "review")

            def get_task_diff(self, req):
                return T.TaskDiff(task=req.id, patch="", truncated=False, files=[])

            def cancel_task(self, req):
                return None

            def get_task_output(self, req):
                raise RpcError(404, "no output")

        c = C()
        self.run_main(c, model=("--routes",))
        self.assertIsNone(c.started[0].model)
        self.assertEqual(c.started[0].base, "c347c04a923a3ad3c435265bcd3345d5572fb552")
        with open(os.path.join(self.out, "cand", "pr2", "result.json")) as f:
            r = json.load(f)
        self.assertEqual((r["model"], r["backup_model"]), ({"routes": True}, "careful-1"))

    def test_model_and_routes_together_stop_and_none_stops(self):
        for model in (("--routes", "--model", '{"name": "m1"}'), ()):
            with self.assertRaises(SystemExit) as e:
                self.run_main(object(), model=model)
            self.assertIn("--model or --routes", str(e.exception))

    def test_checks_dir_adds_the_checks_to_the_started_task(self):
        checks = os.path.join(self.dir.name, "checks")
        os.mkdir(checks)
        with open(os.path.join(checks, "pr2.md"), "w") as f:
            f.write("1. \"Read AGENTS.md.\" Result: the heading. Seam: run_task.\n")

        class C:
            started = []

            def start_task(self, req):
                self.started.append(req)
                return task("running", [], "prepare")

            def get_task(self, req):
                raise RpcError(500, "down")  # five in a row stop the case

        c = C()
        with self.assertRaises(SystemExit):  # no case ended
            self.run_main(c, extra=["--checks-dir", checks])
        self.assertTrue(c.started[0].instructions.endswith(
            "\n\nAcceptance checks:\n\n1. \"Read AGENTS.md.\" Result: the heading. Seam: run_task.\n"))
        self.assertIn("Project instructions", c.started[0].instructions)

    def test_one_case_writes_result_and_diff(self):
        class C:
            def __init__(self):
                self.started = []

            def start_task(self, req):
                self.started.append(req)
                return task("running", [], "prepare")

            def get_task(self, req):
                return task("waiting", [
                    step("prepare", "done", ["Environment env_1 is ready."]),
                    step("work", "done", WORK_NOTES),
                    step("check", "done", ["Checks passed."], outcome="pass"),
                    step("review", "waiting"),
                ], "review")

            def get_task_diff(self, req):
                return T.TaskDiff(task=req.id, patch="--- a/f\n+++ b/f\n", truncated=False,
                                  files=[T.FileChange(path="f", additions=1, deletions=0)])

            def cancel_task(self, req):
                self.cancelled = req

            def get_task_output(self, req):
                self.outputs = getattr(self, "outputs", []) + [req.name]
                text = {"check.output": "ALL CHECKS PASSED\n", "apprentice.transcript": TRANSCRIPT}[req.name]
                return T.TaskOutput(task=req.id, name=req.name, media_type="text/plain",
                                    text=text, truncated=False)

        c = C()
        self.run_main(c)
        req = c.started[0]
        self.assertEqual(req.kind, "code-change")
        self.assertEqual(req.repo, "magi")
        self.assertEqual(req.title, "Apprentice: project instructions and repository picture at start")
        self.assertEqual(req.base, "c347c04a923a3ad3c435265bcd3345d5572fb552")
        self.assertEqual(json.loads(req.model), {"name": "m1", "context_tokens": 60000})
        self.assertIn("Project instructions", req.instructions)
        # The result is saved, then the waiting task is cancelled to free its sandbox.
        self.assertEqual(c.cancelled.task, "run_1")
        d = os.path.join(self.out, "cand", "pr2")
        with open(os.path.join(d, "result.json")) as f:
            r = json.load(f)
        self.assertEqual(r["id"], "pr2")
        self.assertEqual(r["label"], "cand")
        self.assertEqual(r["model"], {"name": "m1", "context_tokens": 60000})
        self.assertEqual(r["run"], "run_1")
        self.assertEqual(r["status"], "waiting")
        self.assertEqual(r["step"], "review")
        self.assertEqual(r["check"], {"outcome": "pass", "attempts": 1, "step_outcome": "pass"})
        self.assertEqual(r["readers"], {"checker": None, "model_review": None})
        self.assertEqual(r["apprentice"], {"status": "finished", "steps": 42, "tool_calls": 87, "cost": 2.647})
        self.assertEqual(r["minutes"], 0.0)
        self.assertFalse(r["diff_partial"])
        self.assertIsNone(r["backup_model"])
        self.assertIn("f", r["files"])
        self.assertIn("primitives/apprentice/README.md", r["files"])  # the changed files of the case
        with open(os.path.join(d, "diff.patch")) as f:
            self.assertEqual(f.read(), "--- a/f\n+++ b/f\n")
        # The check output and the transcript come from the same operation as `magi output`.
        self.assertEqual(c.outputs, ["check.output", "apprentice.transcript"])
        with open(os.path.join(d, "check.output.txt")) as f:
            self.assertEqual(f.read(), "ALL CHECKS PASSED\n")
        with open(os.path.join(d, "transcript.ndjson")) as f:
            self.assertEqual(f.read(), TRANSCRIPT)

    def outputs_client(self, outputs):
        """A client of a task that waits for review. outputs is name ->
        text of each output of the task; an other name gives a 404."""
        class C:
            def start_task(self, req):
                return task("running", [], "prepare")

            def get_task(self, req):
                return task("waiting", [step("work", "done", WORK_NOTES), step("review", "waiting")], "review")

            def get_task_diff(self, req):
                return T.TaskDiff(task=req.id, patch="", truncated=False, files=[])

            def cancel_task(self, req):
                return None

            def get_task_output(self, req):
                if req.name not in outputs:
                    raise RpcError(404, "task %s has no %s yet" % (req.id, req.name))
                return T.TaskOutput(task=req.id, name=req.name, media_type="application/x-ndjson",
                                    text=outputs[req.name], truncated=False)

        return C()

    def test_the_saved_transcript_gives_the_tokens_of_the_verdict(self):
        """verdict.py reads the token use from the transcript that run.py saves."""
        self.run_main(self.outputs_client({"apprentice.transcript": TRANSCRIPT}))
        got = verdict.load_cost(self.out, "cand")
        self.assertEqual(list(got), ["pr2"])
        # The usage of the two records of kind "result" adds up; the usage of
        # the other record does not count.
        self.assertEqual({k: got["pr2"][k] for k in ("prompt_tokens", "completion_tokens", "cached_tokens")},
                         {"prompt_tokens": 11289783 + 1000, "completion_tokens": 56741 + 10,
                          "cached_tokens": 10979488 + 500})
        self.assertEqual(got["pr2"]["model_calls"], 42)

    def test_a_missing_transcript_is_logged_and_is_not_an_error(self):
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.run_main(self.outputs_client({"check.output": "ALL CHECKS PASSED\n"}))
        d = os.path.join(self.out, "cand", "pr2")
        self.assertIn("apprentice.transcript of run_1: ", printed.getvalue())
        self.assertIn("task run_1 has no apprentice.transcript yet", printed.getvalue())
        self.assertFalse(os.path.exists(os.path.join(d, "transcript.ndjson")))
        with open(os.path.join(d, "check.output.txt")) as f:
            self.assertEqual(f.read(), "ALL CHECKS PASSED\n")
        with open(os.path.join(d, "result.json")) as f:
            self.assertEqual(json.load(f)["status"], "waiting")
        # The verdict has no tokens for the case, as before.
        got = verdict.load_cost(self.out, "cand")["pr2"]
        self.assertEqual((got["prompt_tokens"], got["completion_tokens"], got["cached_tokens"]), (None, None, None))

    def test_a_pass_with_readers_that_found_defects(self):
        """The check passed after the round of the checker, but the readers
        found defects: result.json and the summary line tell it."""
        class C:
            def start_task(self, req):
                return task("running", [], "prepare")

            def get_task(self, req):
                return task("waiting", [
                    step("work", "done", WORK_NOTES),
                    step("check", "done", ["Checks passed. The checker started."], outcome="fail-checks"),
                    step("work", "done", WORK_NOTES),
                    step("check", "done", [READERS_NOTE], outcome="pass"),
                    step("review", "waiting"),
                ], "review")

            def get_task_diff(self, req):
                return T.TaskDiff(task=req.id, patch="", truncated=False, files=[])

            def cancel_task(self, req):
                return None

            def get_task_output(self, req):
                raise RpcError(404, "no output")

        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.run_main(C())
        with open(os.path.join(self.out, "cand", "pr2", "result.json")) as f:
            r = json.load(f)
        self.assertEqual(r["check"]["outcome"], "pass")
        self.assertEqual(r["readers"], {"checker": "revise", "model_review": "revise"})
        self.assertIn("pass (2, readers: revise)", printed.getvalue().splitlines()[-1])

    def test_401_stops_the_run_with_a_message(self):
        """The script stops with a clear message when the token expired."""
        class C:
            def start_task(self, req):
                return task("running", [], "prepare")

            def get_task(self, req):
                raise RpcError(401, "no caller")

        with self.assertRaises(R.TokenExpired):
            self.run_main(C())
        self.assertFalse(os.path.exists(os.path.join(self.out, "cand")))
        # cli() turns the 401 into the message that the operator reads.
        with unittest.mock.patch.object(R, "main", side_effect=R.TokenExpired("no caller")):
            with self.assertRaises(SystemExit) as e:
                R.cli()
        self.assertIn("token expired", str(e.exception))
        self.assertIn("no caller", str(e.exception))

    def test_unknown_case_id(self):
        with self.assertRaises(SystemExit):
            self.run_main(None, cases="nope")

    def started(self, cases, extra=()):
        """The ids of the cases that one run starts, by their titles."""
        class C:
            def __init__(self):
                self.titles = []

            def start_task(self, req):
                self.titles.append(req.title)
                return task("running", [], "prepare")

            def get_task(self, req):
                return task("waiting", [step("review", "waiting")], "review")

            def get_task_diff(self, req):
                return T.TaskDiff(task=req.id, patch="", truncated=False, files=[])

            def cancel_task(self, req):
                return None

            def get_task_output(self, req):
                raise RpcError(404, "no check.output")

        c = C()
        self.run_main(c, cases=cases, extra=extra)
        with open(os.path.join(os.path.dirname(__file__), "cases.jsonl")) as f:
            by_title = {json.loads(line)["title"]: json.loads(line)["id"] for line in f if line.strip()}
        return [by_title[t] for t in c.titles]

    def test_no_option_runs_the_short_cases_only(self):
        self.assertEqual(self.started(""), ["pr2", "pr3", "pr4", "pr5", "pr6", "pr7"])

    def test_set_long_runs_the_long_cases(self):
        ids = self.started("", extra=("--set", "long"))
        self.assertEqual(ids[:2], ["long1", "long2"])
        self.assertFalse([i for i in ids if i.startswith("pr")])
        self.assertTrue(os.path.exists(os.path.join(self.out, "cand", "long1", "result.json")))

    def test_cases_runs_one_long_case(self):
        self.assertEqual(self.started("long1"), ["long1"])

    def test_a_run_that_stopped_keeps_its_partial_diff(self):
        """A run that stopped before its checks passed has the change of
        its work directory, and the result says that the diff is partial."""
        class C:
            def start_task(self, req):
                return task("running", [], "work")

            def get_task(self, req):
                return task("waiting", [step("work", "done", WORK_NOTES, outcome="blocked"), step("blocked", "waiting")], "blocked")

            def get_task_diff(self, req):
                return T.TaskDiff(task=req.id, patch="--- a/g\n+++ b/g\n", truncated=False, partial=True,
                                  files=[T.FileChange(path="g", additions=3, deletions=0)])

            def cancel_task(self, req):
                return None

            def get_task_output(self, req):
                raise RpcError(404, "task run_1 has no check.output yet")

        self.run_main(C())
        d = os.path.join(self.out, "cand", "pr2")
        with open(os.path.join(d, "result.json")) as f:
            r = json.load(f)
        self.assertEqual(r["step"], "blocked")
        self.assertTrue(r["diff_partial"])
        self.assertEqual(r["diff_files"], ["g"])
        with open(os.path.join(d, "diff.patch")) as f:
            self.assertEqual(f.read(), "--- a/g\n+++ b/g\n")

    def test_time_limit_writes_a_result(self):
        """A case that does not end in time still gets a result file."""
        class C:
            def start_task(self, req):
                return task("running", [], "work")

            def get_task(self, req):
                return task("running", [step("work", "claimed")], "work")

            def get_task_diff(self, req):
                raise RpcError(409, "the task has no checked change yet")

            def cancel_task(self, req):
                return None

            def get_task_output(self, req):
                raise RpcError(404, "task run_1 has no check.output yet")

        self.run_main(C(), minutes="0")
        with open(os.path.join(self.out, "cand", "pr2", "result.json")) as f:
            r = json.load(f)
        self.assertEqual(r["status"], "running")
        self.assertEqual(r["step"], "work")
        self.assertIn("time limit", r["error"])
        self.assertEqual(r["diff_files"], [])
        with open(os.path.join(os.path.dirname(__file__), "cases.jsonl")) as f:
            changed = json.loads(f.readline())["changed"]
        self.assertEqual(r["files"], sorted(changed))


if __name__ == "__main__":
    unittest.main()
