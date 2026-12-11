import json
import shutil
import subprocess
import tempfile
import unittest

from fakes import FakeModel, MemExecution, _res, call, reply

from magi_apprentice._clients import RpcError
from magi_apprentice.apprentice import FINGERPRINT_SCRIPT, Apprentice, Task
from magi_apprentice.config import Limits
from magi_apprentice.guards import ERROR_WINDOW, FINGERPRINT_RULE, Guards, error_signature, outcome_of, round_comment
from magi_apprentice.local import LocalExecution
from magi_apprentice.model import ModelError
from magi_apprentice.tools import Tools, Workspace
from magi_apprentice.transcript import Redactor, Transcript


def bash(cmd: str) -> str:
    return json.dumps({"command": cmd})


class FailingExec(MemExecution):
    """Every command fails with stderr. A {n} in it is the call number, so
    that two attempts differ only in a number."""

    def __init__(self, stderr: str):
        super().__init__()
        self.stderr = stderr

    def exec(self, req):
        self.execs.append(req)
        return _res(1, b"", self.stderr.format(n=len(self.execs)).encode())


def run(script, exec_=None, limits=None, task=None):
    lim = limits or Limits(max_steps=60, self_review=False)
    model = FakeModel(script)
    tr = Transcript(Redactor())
    tools = Tools(Workspace(exec_ or MemExecution(), "env", "/w", lim))
    r = Apprentice(model, tools, lim, tr).run(task or Task("t"))
    return r, model, [x for x in map(json.loads, tr.records) if x["kind"] == "guard"]


class GuardsTest(unittest.TestCase):
    def test_compactions_with_no_change_get_one_note(self):
        g = Guards()
        self.assertIsNone(g.compaction())
        note = g.compaction()
        self.assertIn("one file at a time", note.note)
        self.assertIsNone(note.stop)
        self.assertIsNone(g.compaction())  # one note until the next change
        g.tool("edit_file", json.dumps({"path": "a"}), "edited a", True)
        self.assertIsNone(g.compaction())
        self.assertIsNotNone(g.compaction())

    def test_a_failed_edit_does_not_end_the_count_of_compactions(self):
        g = Guards()
        g.compaction()
        g.tool("edit_file", json.dumps({"path": "a"}), "error: old_string not found", False)
        self.assertIsNotNone(g.compaction())

    def test_status_lines_with_the_same_actions(self):
        g = Guards()
        line = "bash go test -race; bash go test -race"
        self.assertIsNone(g.status(line, 5))
        self.assertIsNone(g.status(line, 5))
        note = g.status(line, 5)
        self.assertEqual((note.reason, note.stop), ("same actions", None))
        self.assertIn("Your last 15 tool calls were the same kind of call:\nbash go test -race\n", note.note)
        self.assertIsNone(g.status(line, 5))  # one note
        end = g.status(line, 5)
        self.assertEqual((end.stop, end.reason), ("loop", "the last 25 tool calls were the same kind of call"))

    def test_a_different_status_line_starts_the_count_again(self):
        g = Guards()
        for _ in range(4):
            g.status("bash go test", 5)
        self.assertIsNone(g.status("edit_file a.go; bash go test", 5))
        self.assertIsNone(g.status("bash go test", 5))
        self.assertIsNone(g.status("bash go test", 5))
        self.assertEqual(g.status("bash go test", 5).reason, "same actions")

    def test_a_question_gets_no_note_about_compactions(self):
        g = Guards(edits=False)
        self.assertEqual([g.compaction() for _ in range(4)], [None] * 4)

    def test_the_same_call_and_result_note_at_3_stop_at_5(self):
        g = Guards()
        got = [g.tool("bash", bash("grep -rn x ."), "exit_code: 0\nsame", True) for _ in range(5)]
        self.assertEqual([a and (a.note is not None, a.stop) for a in got],
                         [None, None, (True, None), None, (False, "loop")])
        self.assertIn("You ran the same command 3 times", got[2].note)

    def test_a_different_result_is_not_a_repeat(self):
        g = Guards()
        got = [g.tool("bash", bash("make"), f"exit_code: 0\nbuild {i}", True) for i in range(6)]
        self.assertEqual(got, [None] * 6)

    def test_old_calls_leave_the_window(self):
        # 2 repeats, 9 other calls, 2 repeats: never 3 in the last 10.
        g = Guards()
        calls = [("ls", "a")] * 2 + [(f"cmd {i}", "b") for i in range(9)] + [("ls", "a")] * 2
        got = [g.tool("bash", bash(c), r, True) for c, r in calls]
        self.assertEqual(got, [None] * 13)

    def test_the_same_error_from_different_commands(self):
        g = Guards()
        err = "exit_code: 101\nerror: failed to compile `x v{n}`, at /tmp/build-{n}/x\n"
        got = [g.tool("bash", bash(f"cargo build -j{i}"), err.format(n=i), False) for i in range(5)]
        self.assertEqual([a and (a.reason, a.stop) for a in got],
                         [None, None, ("error repeat", None), None,
                          ("the same error from 5 different commands", "loop")])
        self.assertIn("error: failed to compile `x v#`, at #", got[2].note)

    def test_errors_far_apart_do_not_stop_the_run(self):
        # The eval run of 2026-12-09: five "old_string not found" misses over
        # 38 steps of real work. Counted only in the last ERROR_WINDOW calls,
        # they are not a loop.
        g = Guards()
        err = "error: old_string not found in /work/repo/host/host.go. Read the file and copy the text exactly."
        got = []
        for i in range(5):
            got.append(g.tool("edit_file", json.dumps({"path": "host/host.go", "old_string": f"x{i}"}), err, False))
            got += [g.tool("bash", bash(f"sed -n {i * 10},{i * 10 + 40}p host/host.go"), f"line {i}-{j}", True)
                    for j in range(8)]
        self.assertFalse(any(a and a.stop for a in got))
        # Five misses close together are still a loop.
        g = Guards()
        close = [g.tool("edit_file", json.dumps({"path": "host/host.go", "old_string": f"y{i}"}), err, False)
                 for i in range(5)]
        self.assertEqual((close[-1].reason, close[-1].stop),
                         ("the same error from 5 different commands", "loop"))

    def test_error_window_is_the_last_20_calls(self):
        err = "error: old_string not found in host/host.go."

        def run(gap: int) -> list:
            g = Guards()
            got = [g.tool("edit_file", json.dumps({"path": "a.go", "old_string": f"x{i}"}), err, False)
                   for i in range(4)]
            got += [g.tool("bash", bash(f"cmd {j}"), f"out {j}", True) for j in range(gap)]
            got.append(g.tool("edit_file", json.dumps({"path": "a.go", "old_string": "x4"}), err, False))
            return got

        # The first miss is call 1 and the fifth miss is call 20: all five
        # are in the last 20 calls.
        at = run(ERROR_WINDOW - 5)
        self.assertEqual(len(at), ERROR_WINDOW)
        self.assertEqual((at[-1].reason, at[-1].stop), ("the same error from 5 different commands", "loop"))
        # The fifth miss is call 21: the first miss is out of the window.
        past = run(ERROR_WINDOW - 4)
        self.assertEqual(len(past), ERROR_WINDOW + 1)
        self.assertIsNone(past[-1])
        self.assertFalse(any(a and a.stop for a in past))

    def test_error_signature_removes_numbers_and_temp_paths(self):
        a = error_signature("exit_code: 1\nerror: failed at /tmp/x-123/y line 45\nok line")
        b = error_signature("exit_code: 1\nerror: failed at /tmp/x-999/y line 7\nok line")
        self.assertEqual(a, "error: failed at # line #")
        self.assertEqual(a, b)
        self.assertIsNone(error_signature("exit_code: 1\nall good\n"))

    def test_an_environment_error_gets_one_note(self):
        g = Guards()
        out = "exit_code: 101\nerror: download of config.json failed (Connection reset by peer)"
        first = g.tool("bash", bash("cargo test"), out, False)
        self.assertEqual(first.reason, "environment")
        self.assertIn("Do not try to fix the environment", first.note)
        self.assertIn("Connection reset by peer", first.note)
        # The same pattern again: no second note (the error rule counts it).
        self.assertIsNone(g.tool("bash", bash("cargo build"), out, False))

    def test_no_edit_note_at_40_stop_at_120_and_an_edit_resets(self):
        g = Guards()
        got = [g.step() for _ in range(40)]
        self.assertEqual([i for i, a in enumerate(got) if a], [39])
        self.assertIn("You changed no file in 40 steps", got[39].note)
        g.tool("edit_file", json.dumps({"path": "a"}), "edited a", True)
        got = [g.step() for _ in range(120)]
        self.assertEqual([(i, a.stop) for i, a in enumerate(got) if a], [(39, None), (119, "no_progress")])

    def test_a_revise_round_has_a_shorter_no_edit_limit(self):
        g = Guards(revise=True)
        got = [g.step() for _ in range(75)]
        self.assertEqual([(i, a.stop) for i, a in enumerate(got) if a], [(24, None), (74, "no_progress")])

    def test_a_fingerprint_change_at_a_compaction_starts_both_counts_again(self):
        prints = iter(["a", "a", "b", "b"])
        g = Guards(fingerprint=lambda: next(prints))
        g.start()
        for _ in range(30):
            g.step()
        self.assertIsNone(g.compaction())  # "a": no change, the first compaction
        self.assertIsNone(g.compaction())  # "b": a change, so the count is 1 again
        self.assertEqual(g.steps_since_edit, 0)
        note = g.compaction()  # "b": two compactions with no change between them
        self.assertEqual(note.reason, "compactions with no edit")

    def test_the_change_of_an_edit_does_not_count_again_at_the_next_check(self):
        # The fingerprint after the edit differs from the one at the start,
        # but the edit already started the count again.
        prints = iter(["a", "b", "b"])
        g = Guards(fingerprint=lambda: next(prints))
        g.start()
        g.tool("edit_file", json.dumps({"path": "a"}), "edited a", True)
        got = [g.step() for _ in range(120)]
        self.assertEqual([(i, a.stop) for i, a in enumerate(got) if a], [(39, None), (119, "no_progress")])

    def test_thinking_cuts_count_over_the_whole_run(self):
        g = Guards()
        self.assertEqual([g.thinking_cut() for _ in range(5)], [None] * 5)
        self.assertEqual(g.thinking_cut().stop, "stalled")


class GuardsInTheLoopTest(unittest.TestCase):
    def test_a_repeated_command_ends_the_run_with_loop(self):
        r, model, guards = run([reply(call("bash", command="grep -rn x ."))] * 20)
        self.assertEqual(r.status, "loop")
        # 5 model calls with the command, then the last call for the summary.
        self.assertEqual((r.steps, len(model.requests)), (5, 6))
        self.assertEqual([(g["rule"], g["stop"]) for g in guards],
                         [("repeat", None), ("the same command ran 5 times with the same result", "loop")])
        # The note is in the request after the third result.
        self.assertIn("You ran the same command 3 times", model.requests[3][-1]["content"])

    def test_one_kind_of_command_with_different_results_ends_the_run_with_loop(self):
        # The command is the same in the first 80 characters, and each result
        # differs: the rule for the same call does not see it.
        class Counting(MemExecution):
            def exec(self, req):
                self.execs.append(req)
                return _res(0, f"ok {len(self.execs)}".encode(), b"")
        prefix = "cd /work/repo/primitives/inference && GOWORK=off go test -count=1 -race -timeout 60s -run "
        script = [reply(call("bash", command=prefix + f"Test{i}")) for i in range(40)]
        r, model, guards = run(script, exec_=Counting())
        self.assertEqual((r.status, r.steps), ("loop", 25))
        self.assertEqual([(g["rule"], g["stop"]) for g in guards],
                         [("same actions", None), ("the last 25 tool calls were the same kind of call", "loop")])
        self.assertIn("Your last 15 tool calls were the same kind of call", model.requests[15][-1]["content"])

    def test_an_environment_error_note_reaches_the_model(self):
        ex = FailingExec("error: download of config.json failed (Connection reset by peer)")
        r, model, guards = run([reply(call("bash", command="cargo test"))] + [reply(call("finish", summary="blocked"))],
                               exec_=ex)
        self.assertEqual(r.status, "finished")
        self.assertEqual([g["rule"] for g in guards], ["environment"])
        self.assertIn("This error comes from the environment", model.requests[1][-1]["content"])

    def test_six_thinking_cuts_in_separate_streaks_end_the_run(self):
        cut = reply(finish_reason="length", reasoning="x" * 100)
        script = []
        for i in range(5):
            script += [cut, reply(call("bash", command=f"step {i}"))]
        r, _, guards = run(script + [cut])
        self.assertEqual((r.status, r.steps), ("stalled", 11))
        self.assertEqual(guards[-1]["stop"], "stalled")

    def test_a_budget_error_is_blocked_provider(self):
        class Broke:
            requests = 0

            def complete(self, messages, tools):
                Broke.requests += 1
                raise ModelError("HTTP 429: BudgetLimitError", kind="budget")
        lim = Limits(max_steps=10, self_review=False)
        r = Apprentice(Broke(), Tools(Workspace(MemExecution(), "env", "/w", lim)), lim,
                       Transcript(Redactor())).run(Task("t"))
        self.assertEqual((r.status, r.error, Broke.requests), ("blocked_provider", "HTTP 429: BudgetLimitError", 1))

    def test_an_unavailable_endpoint_is_model_unavailable(self):
        class Down:
            def complete(self, messages, tools):
                raise ModelError("model request failed after 6 attempts: HTTP 524", kind="unavailable")
        lim = Limits(max_steps=10, self_review=False)
        r = Apprentice(Down(), Tools(Workspace(MemExecution(), "env", "/w", lim)), lim,
                       Transcript(Redactor())).run(Task("t"))
        self.assertEqual(r.status, "model_unavailable")


class GitSandbox(LocalExecution):
    """The sandbox of the harness on a temporary git repository: each
    command runs there, and the sandbox keeps each request. With
    fail_fingerprint, the fingerprint command fails as a sandbox error."""

    def __init__(self, fail_fingerprint: bool = False):
        super().__init__()
        self.fail_fingerprint = fail_fingerprint
        self.execs = []
        self.dir = tempfile.mkdtemp()
        git = ["git", "-c", "user.name=t", "-c", "user.email=t@example.local"]
        with open(f"{self.dir}/a.txt", "w") as f:
            f.write("x\n")
        with open(f"{self.dir}/.gitignore", "w") as f:
            f.write("build/\n")
        for args in (["init", "-q"], ["add", "-A"], ["commit", "-qm", "start"]):
            subprocess.run(git + args, cwd=self.dir, check=True, env=self.env)

    def exec(self, req):
        self.execs.append(req)
        if self.fail_fingerprint and req.argv[-1] == FINGERPRINT_SCRIPT:
            raise RpcError(503, "environment env is not reachable")
        return super().exec(req)

    def fingerprints(self) -> int:
        return sum(1 for r in self.execs if r.argv[-1] == FINGERPRINT_SCRIPT)


def reads(start: int, end: int) -> list:
    """Replies that read a file, each with a different command, so that the
    repeat rule does not end the run."""
    return [reply(call("bash", command=f"cat a.txt # read {i}")) for i in range(start, end)]


def file_reads(start: int, end: int) -> list:
    """Replies that read a file with read_file, not with bash."""
    return [reply(call("read_file", path="a.txt", limit=i + 1)) for i in range(start, end)]


class WorkTreeFingerprintTest(unittest.TestCase):
    """The rule for steps with no change, with the fingerprint of a real
    git work tree."""

    def run_in(self, sandbox, script):
        self.addCleanup(shutil.rmtree, sandbox.dir, True)
        lim = Limits(max_steps=200, self_review=False, test_gate=False, diff_gate=False)
        tr = Transcript(Redactor())
        tools = Tools(Workspace(sandbox, "env", sandbox.dir, lim))
        r = Apprentice(FakeModel(script), tools, lim, tr).run(Task("t", workdir=sandbox.dir))
        recs = [json.loads(x) for x in tr.records]
        checks = [x for x in recs if x["kind"] == "guard" and x["rule"] == FINGERPRINT_RULE]
        return r, recs, checks

    def test_changes_made_only_with_bash_are_progress(self):
        sed = reply(call("bash", command="sed -i 's/x/y/' a.txt"))
        heredoc = reply(call("bash", command="cat > new.py <<'EOF'\nprint(1)\nEOF"))
        script = reads(0, 29) + [sed] + reads(30, 59) + [heredoc] + reads(60, 149)
        sandbox = GitSandbox()
        r, recs, checks = self.run_in(sandbox, script + [reply(call("finish", summary="done"))])
        # The rule of the tool names stops this run with no_progress after 119 steps.
        self.assertEqual((r.status, r.steps), ("finished", 150))
        self.assertEqual([(c["step"], c["at"], c["changed"]) for c in checks],
                         [(40, "note", True), (80, "note", True), (120, "note", False)])
        for c in checks:
            self.assertIsInstance(c["ms"], int)
            self.assertGreaterEqual(c["ms"], 0)
            self.assertIsNone(c["error"])
        self.assertEqual([x["rule"] for x in recs if x["kind"] == "guard" and x["rule"] != FINGERPRINT_RULE],
                         ["no edit"])
        self.assertEqual(sandbox.fingerprints(), 4)  # the start and the three checks

    def test_a_run_that_only_reads_stops_at_the_same_step(self):
        sandbox = GitSandbox()
        r, recs, checks = self.run_in(sandbox, reads(0, 130))
        self.assertEqual((r.status, r.steps), ("no_progress", 119))
        self.assertEqual([(c["step"], c["at"], c["changed"]) for c in checks],
                         [(40, "note", False), (120, "stop", False)])
        # The fingerprint is taken at the start and at the two limits, not after each call.
        self.assertEqual(sandbox.fingerprints(), 3)
        self.assertEqual([(x["step"], x["error"]) for x in recs if x["kind"] == "fingerprint"], [(0, None)])

    def test_a_change_of_an_ignored_file_is_not_progress(self):
        build = reply(call("bash", command="mkdir -p build && echo 1 > build/out.txt"))
        sandbox = GitSandbox()
        r, _, checks = self.run_in(sandbox, reads(0, 29) + [build] + reads(30, 130))
        self.assertEqual((r.status, r.steps), ("no_progress", 119))
        self.assertEqual([c["changed"] for c in checks], [False, False])

    def test_a_failed_fingerprint_command_uses_the_rule_of_the_tool_names(self):
        sed = reply(call("bash", command="sed -i 's/x/y/' a.txt"))
        sandbox = GitSandbox(fail_fingerprint=True)
        r, recs, checks = self.run_in(sandbox, reads(0, 29) + [sed] + reads(30, 130))
        # The bash change does not count: the run stops as with the rule of the tool names.
        self.assertEqual((r.status, r.steps), ("no_progress", 119))
        self.assertEqual([(c["step"], c["at"], c["changed"]) for c in checks],
                         [(40, "note", False), (120, "stop", False)])
        for c in checks:
            self.assertEqual(c["error"], "RpcError: rpc 503: environment env is not reachable")
        start = [x for x in recs if x["kind"] == "fingerprint"]
        self.assertEqual([(x["step"], x["error"]) for x in start],
                         [(0, "RpcError: rpc 503: environment env is not reachable")])
        with open(f"{sandbox.dir}/a.txt") as f:
            self.assertEqual(f.read(), "y\n")  # the sed ran

    def test_edit_file_resets_the_count_with_no_fingerprint(self):
        edit = reply(call("edit_file", path="a.txt", old_string="x", new_string="z"))
        sandbox = GitSandbox()
        # Without the edit, step 40 has a check.
        r, recs, checks = self.run_in(sandbox, reads(0, 35) + [edit] + reads(36, 66)
                                      + [reply(call("finish", summary="done"))])
        self.assertEqual((r.status, r.steps), ("finished", 67))
        self.assertEqual(checks, [])
        # The one at the start, and the base before the first bash call after the edit.
        self.assertEqual(sandbox.fingerprints(), 2)
        self.assertEqual([x["step"] for x in recs if x["kind"] == "fingerprint"], [0, 37])
        self.assertFalse([x for x in recs if x["kind"] == "guard"])
        with open(f"{sandbox.dir}/a.txt") as f:
            self.assertEqual(f.read(), "z\n")

    def test_a_bash_change_after_an_edit_counts_at_the_next_check(self):
        edit = reply(call("edit_file", path="a.txt", old_string="x", new_string="z"))
        sed = reply(call("bash", command="sed -i 's/z/y/' a.txt"))
        sandbox = GitSandbox()
        script = reads(0, 9) + [edit] + file_reads(11, 20) + [sed] + reads(21, 60)
        r, recs, checks = self.run_in(sandbox, script + [reply(call("finish", summary="done"))])
        self.assertEqual((r.status, r.steps), ("finished", 60))
        # The edit at step 10 starts the count again, so the check is at step 50.
        # The base of the check is the tree before the sed, after the edit.
        self.assertEqual([(c["step"], c["at"], c["changed"]) for c in checks], [(50, "note", True)])
        self.assertEqual([(x["step"], x["error"]) for x in recs if x["kind"] == "fingerprint"],
                         [(0, None), (20, None)])
        self.assertEqual([x["rule"] for x in recs if x["kind"] == "guard" and x["rule"] != FINGERPRINT_RULE], [])
        with open(f"{sandbox.dir}/a.txt") as f:
            self.assertEqual(f.read(), "y\n")

    def test_one_base_for_each_edit_that_a_bash_call_follows(self):
        def edit(old, new):
            return call("edit_file", path="a.txt", old_string=old, new_string=new)
        script = [
            reply(edit("x", "a")),                      # 1
            reply(call("read_file", path="a.txt")),     # 2: not bash, no base
            reply(call("bash", command="cat a.txt")),   # 3: the base of the edit at 1
            reply(call("bash", command="ls")),          # 4
            reply(call("bash", command="pwd")),         # 5
            reply(edit("a", "b")),                      # 6
            reply(edit("b", "c")),                      # 7
            reply(call("bash", command="cat a.txt")),   # 8: one base for the edits at 6 and 7
            reply(edit("c", "d")),                      # 9: no bash follows before 10
            reply(call("list_files", path=".")),        # 10
            reply(edit("d", "e"), call("bash", command="wc -l a.txt")),  # 11: in the same reply
            reply(call("finish", summary="done")),
        ]
        sandbox = GitSandbox()
        r, recs, checks = self.run_in(sandbox, script)
        self.assertEqual((r.status, r.steps), ("finished", 12))
        self.assertEqual(checks, [])
        self.assertEqual(sandbox.fingerprints(), 4)  # the start and three bases
        self.assertEqual([x["step"] for x in recs if x["kind"] == "fingerprint"], [0, 3, 8, 11])
        # The base comes before the bash call that follows the edit.
        kinds = [(x["kind"], x.get("name")) for x in recs if x["kind"] in ("fingerprint", "tool_call")]
        self.assertEqual(kinds[-4:-1], [("tool_call", "edit_file"), ("fingerprint", None), ("tool_call", "bash")])

    def test_a_failed_base_after_an_edit_does_not_stop_the_run(self):
        edit = reply(call("edit_file", path="a.txt", old_string="x", new_string="z"))
        sed = reply(call("bash", command="sed -i 's/z/y/' a.txt"))
        sandbox = GitSandbox(fail_fingerprint=True)
        r, recs, checks = self.run_in(sandbox, [edit, sed, reply(call("bash", command="cat a.txt")),
                                                reply(call("finish", summary="done"))])
        self.assertEqual((r.status, r.steps), ("finished", 4))
        # One attempt for the edit, not one for each bash call after it.
        self.assertEqual(sandbox.fingerprints(), 2)
        self.assertEqual([(x["step"], x["error"]) for x in recs if x["kind"] == "fingerprint"],
                         [(0, "RpcError: rpc 503: environment env is not reachable"),
                          (2, "RpcError: rpc 503: environment env is not reachable")])
        with open(f"{sandbox.dir}/a.txt") as f:
            self.assertEqual(f.read(), "y\n")  # the sed ran

    def test_a_question_takes_no_fingerprint(self):
        sandbox = GitSandbox()
        self.addCleanup(shutil.rmtree, sandbox.dir, True)
        lim = Limits(max_steps=10, self_review=False)
        tools = Tools(Workspace(sandbox, "env", sandbox.dir, lim))
        Apprentice(FakeModel([reply(call("finish", summary="See a.txt:1."))]), tools, lim,
                   Transcript(Redactor())).run(Task("q?", workdir=sandbox.dir, mode="question"))
        self.assertEqual(sandbox.fingerprints(), 0)


class OutcomeTest(unittest.TestCase):
    def test_each_status_has_its_outcome(self):
        got = {s: outcome_of(s) for s in ("finished", "step_limit", "time_limit", "error", "stopped", "loop",
                                         "no_progress", "stalled", "blocked_provider", "model_unavailable",
                                         "supervisor_stop", "escalated")}
        self.assertEqual(got, {"finished": "done", "step_limit": "done", "time_limit": "done", "error": "fail",
                               "stopped": "retry", "loop": "blocked", "no_progress": "blocked",
                               "stalled": "blocked", "blocked_provider": "blocked", "model_unavailable": "blocked",
                               "supervisor_stop": "blocked", "escalated": "blocked"})

    def test_the_comment_of_the_next_round(self):
        v = {"review.comment": "fix the test", "blocked.comment": "use the cache"}
        self.assertEqual(round_comment({**v, "apprentice.blocked": ""}), "fix the test")
        self.assertEqual(round_comment({**v, "apprentice.blocked": "true"}), "use the cache")
        self.assertIsNone(round_comment({"apprentice.blocked": "true", "review.comment": "old"}))
        self.assertIsNone(round_comment({}))


if __name__ == "__main__":
    unittest.main()
