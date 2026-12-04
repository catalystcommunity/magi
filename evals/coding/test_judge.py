import json
import os
import subprocess
import tempfile
import unittest
from unittest import mock

import judge


def sh(repo, *args):
    subprocess.run(["git", "-C", repo, *args], check=True, capture_output=True)


class Done:
    """The answer of subprocess.run."""

    def __init__(self, stdout="", returncode=0):
        self.stdout, self.stderr, self.returncode = stdout, "", returncode


GRADE = {"grade": "small_comments", "sentences": [{"n": 1, "status": "done", "note": "a.txt"}],
         "defects": [{"severity": "quality", "file": "a.txt", "problem": "x"}], "summary": "ok"}


class JudgeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        t = self.tmp.name
        # A repository with a base commit and the approved change.
        self.repo = os.path.join(t, "repo")
        os.makedirs(self.repo)
        sh(self.repo, "init", "-q")
        sh(self.repo, "config", "user.email", "t@example.local")
        sh(self.repo, "config", "user.name", "t")
        sh(self.repo, "config", "commit.gpgsign", "false")
        with open(os.path.join(self.repo, "a.txt"), "w") as f:
            f.write("one\n")
        sh(self.repo, "add", "-A")
        sh(self.repo, "commit", "-q", "-m", "base")
        base = subprocess.run(["git", "-C", self.repo, "rev-parse", "HEAD"], capture_output=True, text=True).stdout.strip()
        with open(os.path.join(self.repo, "a.txt"), "w") as f:
            f.write("one\ntwo\n")
        sh(self.repo, "commit", "-q", "-am", "approved")
        approved = subprocess.run(["git", "-C", self.repo, "rev-parse", "HEAD"], capture_output=True, text=True).stdout.strip()
        self.cases = {"pr7": {"id": "pr7", "base": base, "approved": approved}}
        # Two runs of one label: one with a diff, one with no diff.
        self.results = os.path.join(t, "results")
        for case, diff in (("pr7", "--- a/a.txt\n+++ b/a.txt\n@@ -1 +1,2 @@\n one\n+2\n"), ("pr6", "")):
            d = os.path.join(self.results, "m-r1", case)
            os.makedirs(d)
            with open(os.path.join(d, "result.json"), "w") as f:
                json.dump({"id": case}, f)
            with open(os.path.join(d, "diff.patch"), "w") as f:
                f.write(diff)
        self.out = os.path.join(t, "judge")

    def prepare(self):
        return judge.prepare(self.results, self.out, ["m-r1"], self.cases, repo=self.repo)

    def test_an_item_is_blind_and_has_the_files_of_the_judge(self):
        ids = self.prepare()
        self.assertEqual(len(ids), 1)
        item = os.path.join(self.out, "items", ids[0])
        self.assertEqual(sorted(os.listdir(item)), ["approved.diff", "candidate.diff", "instructions.md", "lessons.md", "requirements.md", "tree"])
        # The tree is the base with the diff of the run, not the approved change.
        with open(os.path.join(item, "tree", "a.txt")) as f:
            self.assertEqual(f.read(), "one\n2\n")
        with open(os.path.join(item, "approved.diff")) as f:
            self.assertIn("+two", f.read())
        with open(os.path.join(item, "requirements.md")) as f:
            self.assertTrue(f.read().startswith("1. "))
        # The label is only in the map, outside the items.
        for root, _, files in os.walk(os.path.join(self.out, "items")):
            for name in files:
                with open(os.path.join(root, name), "rb") as f:
                    self.assertNotIn(b"m-r1", f.read(), name)
        with open(os.path.join(self.out, "map.json")) as f:
            m = json.load(f)
        self.assertEqual(m[ids[0]], {"label": "m-r1", "case": "pr7", "applied": True})
        self.assertEqual(m["nodiff-m-r1-pr6"], {"label": "m-r1", "case": "pr6", "nodiff": True})

    def test_a_second_prepare_makes_no_new_items(self):
        self.prepare()
        self.assertEqual(self.prepare(), [])

    def test_claude_grades_read_only_with_opus(self):
        iid = self.prepare()[0]
        calls = []

        def run(cmd, **kw):
            calls.append((cmd, kw))
            return Done(json.dumps({"structured_output": GRADE}))

        self.assertEqual(judge.grade(self.out, iid, "claude", run=run), "small_comments")
        cmd, kw = calls[0]
        self.assertEqual(cmd[cmd.index("--model") + 1], "claude-opus-5-5")
        self.assertEqual(cmd[cmd.index("--tools") + 1], "Read,Grep,Glob")
        self.assertEqual(kw["cwd"], os.path.join(self.out, "items", iid))
        self.assertIn("requirements.md", kw["input"])
        # A graded item is not graded again.
        self.assertEqual(judge.grade(self.out, iid, "claude", run=run), "have")
        self.assertEqual(len(calls), 1)

    def test_an_answer_with_no_grade_is_an_error_and_is_tried_again(self):
        iid = self.prepare()[0]
        self.assertTrue(judge.grade(self.out, iid, "claude", run=lambda cmd, **kw: Done("not json", 1)).startswith("error"))
        self.assertFalse(os.path.exists(os.path.join(self.out, "items", iid, "grade-claude.json")))
        self.assertEqual(judge.grade(self.out, iid, "claude", run=lambda cmd, **kw: Done(json.dumps({"structured_output": GRADE}))), "small_comments")

    def test_codex_grades_in_a_copy_and_writes_its_answer_to_a_file(self):
        iid = self.prepare()[0]
        seen = {}

        def run(cmd, **kw):
            seen["cmd"], seen["cwd"] = cmd, kw["cwd"]
            with open(cmd[cmd.index("-o") + 1], "w") as f:
                json.dump(GRADE, f)
            return Done()

        # A copy from an attempt that failed is replaced.
        os.makedirs(os.path.join(self.out, "work", iid, "old"))
        self.assertEqual(judge.grade(self.out, iid, "codex", run=run), "small_comments")
        cmd = seen["cmd"]
        self.assertEqual(cmd[cmd.index("-m") + 1], "gpt-6.2-astra")
        self.assertEqual(cmd[cmd.index("-s") + 1], "workspace-write")
        self.assertNotIn("..", cmd[cmd.index("-o") + 1])
        self.assertEqual(seen["cwd"], os.path.join(self.out, "work", iid))
        self.assertFalse(os.path.exists(os.path.join(self.out, "work", iid, "old")))

    def test_the_table_counts_a_run_with_no_diff_as_reject(self):
        iid = self.prepare()[0]
        judge.grade(self.out, iid, "claude", run=lambda cmd, **kw: Done(json.dumps({"structured_output": GRADE})))
        rows = judge.table(self.out)
        claude = [r for r in rows if r.startswith("m-r1") and "claude" in r][0]
        self.assertIn("0 / 1 / 0 / 1", claude)

    def test_each_case_has_a_requirement_list(self):
        for case in judge.load_cases():
            if case.startswith("long"):
                continue
            with open(judge.requirements_file(case)) as f:
                reqs = json.load(f)
            self.assertTrue(reqs and all(isinstance(r, str) and r for r in reqs), case)


if __name__ == "__main__":
    unittest.main()
