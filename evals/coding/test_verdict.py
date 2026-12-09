import contextlib
import io
import json
import os
import tempfile
import unittest

import verdict


def run(**cases):
    """One run: case id -> (passed probes, failed probes)."""
    return {c: {"passed": set(p.split()), "failed": set(f.split())} for c, (p, f) in cases.items()}


class CompareTest(unittest.TestCase):
    def test_a_gain_larger_than_the_spread_of_the_baseline_is_a_pass(self):
        v = verdict.compare([run(pr2=("a b", "c d")), run(pr2=("a b c", "d"))],
                            [run(pr2=("a b c d", "")), run(pr2=("a b c d", ""))])
        self.assertEqual(v["verdict"], "pass")
        self.assertEqual((v["baseline"], v["candidate"], v["spread"]), ([0.5, 0.75], [1.0, 1.0], 0.25))

    def test_a_difference_inside_the_spread_is_no_change(self):
        v = verdict.compare([run(pr2=("a", "b c d")), run(pr2=("a b c", "d"))], [run(pr2=("a b c d", ""))])
        self.assertEqual(v["verdict"], "no change")

    def test_the_spread_is_by_case_and_of_the_side_that_has_more(self):
        # The totals of the baseline runs are equal: one case goes up and one goes down.
        base = [run(pr2=("a b", ""), pr3=("", "x y")), run(pr2=("", "a b"), pr3=("x y", ""))]
        v = verdict.compare(base, [run(pr2=("a b", ""), pr3=("x y", ""))])
        self.assertEqual((v["baseline"], v["spread"], v["verdict"]), ([1.0, 1.0], 2.0, "no change"))
        # The baseline runs are equal and the candidate runs are not.
        base = [run(pr2=("a", "b c d")), run(pr2=("a", "b c d"))]
        v = verdict.compare(base, [run(pr2=("a b c d", "")), run(pr2=("a", "b c d"))])
        self.assertEqual((v["spread"], v["verdict"]), (0.75, "no change"))

    def test_a_loss_larger_than_the_spread_is_a_fail(self):
        v = verdict.compare([run(pr2=("a b c", "d")), run(pr2=("a b d", "c"))], [run(pr2=("a", "b c d"))])
        self.assertEqual(v["verdict"], "fail")

    def test_a_probe_that_the_baseline_always_passes_and_the_candidate_never_is_a_fail(self):
        # The total of the candidate is higher, and the floor still decides.
        v = verdict.compare([run(pr2=("a", "b c d")), run(pr2=("a", "b c d"))],
                            [run(pr2=("b c d", "a")), run(pr2=("b c d", "a"))])
        self.assertEqual(v["verdict"], "fail")
        self.assertEqual(v["floor"], ["pr2:a"])

    def test_one_baseline_run_gives_no_verdict(self):
        v = verdict.compare([run(pr2=("a", "b"))], [run(pr2=("a b", ""))])
        self.assertEqual(v["verdict"], "no verdict")

    def test_each_case_counts_the_same_and_a_run_with_no_diff_scores_0(self):
        base = [run(pr2=("a", "b"), pr6=("x y z w", "")), run(pr2=("a", "b"), pr6=("", ""))]
        v = verdict.compare(base, [run(pr2=("a b", ""), pr6=("x y z w", ""))])
        self.assertEqual(v["baseline"], [1.5, 0.5])
        self.assertEqual(v["candidate"], [2.0])

    def test_only_the_cases_that_each_run_has(self):
        v = verdict.compare([run(pr2=("a", "b"), pr3=("a", "")), run(pr2=("a", "b"))], [run(pr2=("a", "b"))],)
        self.assertEqual(v["cases"], ["pr2"])
        v = verdict.compare([run(pr2=("a", "b"), pr3=("a", "")), run(pr2=("a", "b"), pr3=("a", ""))],
                            [run(pr2=("a", "b"), pr3=("a", ""))], cases=["pr3"])
        self.assertEqual(v["cases"], ["pr3"])


class CommandTest(unittest.TestCase):
    def test_the_command_reads_the_probe_results_and_states_the_runs(self):
        with tempfile.TemporaryDirectory() as d:
            for label, passed, failed in (("b1", ["a"], ["b"]), ("b2", ["a"], ["b"]), ("c1", ["a", "b"], [])):
                os.makedirs(os.path.join(d, label, "pr2"))
                with open(os.path.join(d, label, "pr2", "result.json"), "w") as f:
                    f.write("{}")
                with open(os.path.join(d, label, "pr2", "probe.json"), "w") as f:
                    json.dump({"passed": passed, "failed": [{"probe": p, "sentence": "s"} for p in failed]}, f)
            # A case with a result and no probe result: no diff.
            os.makedirs(os.path.join(d, "c1", "pr9"))
            with open(os.path.join(d, "c1", "pr9", "result.json"), "w") as f:
                f.write("{}")
            self.assertEqual(verdict.load(d, "c1")["pr9"], {"passed": set(), "failed": set()})
            v = verdict.compare([verdict.load(d, "b1"), verdict.load(d, "b2")], [verdict.load(d, "c1")])
            self.assertEqual(v["verdict"], "pass")
            text = verdict.report(v)
            self.assertIn("verdict: pass", text)
            self.assertIn("runs: 2 of the baseline, 1 of the candidate; cases: pr2", text)
            self.assertEqual(verdict.main(["--baseline", "b1,b2", "--candidate", "c1", "--results", d]), 0)
            self.assertEqual(verdict.main(["--baseline", "b1", "--candidate", "c1", "--results", d]), 3)


def write_case(root, label, case, minutes, steps=10, tool_calls=20, usage=None, passed=("a",), failed=("b",)):
    """One case of one run in the result directory root. usage is a list of
    the usage of each record of kind "result" in the transcript; None
    writes no transcript."""
    d = os.path.join(root, label, case)
    os.makedirs(d)
    with open(os.path.join(d, "result.json"), "w") as f:
        json.dump({"minutes": minutes, "apprentice": {"steps": steps, "tool_calls": tool_calls}}, f)
    with open(os.path.join(d, "probe.json"), "w") as f:
        json.dump({"passed": list(passed), "failed": [{"probe": p, "sentence": "s"} for p in failed]}, f)
    if usage is not None:
        with open(os.path.join(d, "transcript.ndjson"), "w") as f:
            f.write(json.dumps({"kind": "assistant", "usage": {"prompt_tokens": 999}}) + "\n")
            for u in usage:
                f.write(json.dumps({"kind": "result", "status": "finished", "usage": u}) + "\n")


def tokens(prompt, completion=0, cached=0):
    return {"prompt_tokens": prompt, "completion_tokens": completion, "cached_tokens": cached, "cost": 0.0}


def run_main(argv):
    out = io.StringIO()
    with contextlib.redirect_stdout(out):
        status = verdict.main(argv)
    return status, out.getvalue()


class CostTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.root = self.dir.name

    def cost_of(self, base, cand):
        """The output for the runs base and cand (label -> minutes of pr2), in a new directory."""
        root = tempfile.mkdtemp(dir=self.root)
        for label, minutes in list(base.items()) + list(cand.items()):
            write_case(root, label, "pr2", minutes, usage=[tokens(100)])
        status, text = run_main(["--baseline", ",".join(base), "--candidate", ",".join(cand), "--results", root])
        return text

    def test_the_means_for_each_case_and_in_total(self):
        write_case(self.root, "b1", "pr2", 4.0, steps=10, tool_calls=20, usage=[tokens(1000, 100, 500)])
        write_case(self.root, "b1", "pr3", 6.0, steps=30, tool_calls=40, usage=[tokens(3000, 300, 1500)])
        write_case(self.root, "b2", "pr2", 8.0, steps=20, tool_calls=30, usage=[tokens(2000, 200, 1000)])
        write_case(self.root, "b2", "pr3", 10.0, steps=50, tool_calls=60, usage=[tokens(5000, 500, 2500)])
        # Two work steps: the usage of the two result records adds up.
        write_case(self.root, "c1", "pr2", 9.0, steps=15, tool_calls=25,
                   usage=[tokens(1000, 10, 100), tokens(500, 5, 50)])
        write_case(self.root, "c1", "pr3", 9.0, steps=45, tool_calls=55, usage=[tokens(4500, 450, 2250)])
        self.assertEqual(verdict.load_cost(self.root, "c1")["pr2"],
                         {"minutes": 9.0, "model_calls": 15, "tool_calls": 25, "prompt_tokens": 1500,
                          "completion_tokens": 15, "cached_tokens": 150})
        c = verdict.cost([verdict.load_cost(self.root, "b1"), verdict.load_cost(self.root, "b2")],
                         [verdict.load_cost(self.root, "c1")], ["pr2", "pr3"])
        m = c["measures"]
        self.assertEqual(sorted(m), ["cached_tokens", "completion_tokens", "minutes", "model_calls",
                                     "prompt_tokens", "tool_calls"])
        self.assertEqual(m["minutes"]["baseline"]["by_case"], {"pr2": {"mean": 6.0, "runs": 2},
                                                               "pr3": {"mean": 8.0, "runs": 2}})
        self.assertEqual((m["minutes"]["baseline"]["total"], m["minutes"]["baseline"]["runs"]), (14.0, 2))
        self.assertEqual((m["minutes"]["candidate"]["total"], m["minutes"]["candidate"]["runs"]), (18.0, 1))
        self.assertAlmostEqual(m["minutes"]["percent"], 4 / 14 * 100)
        self.assertEqual((m["model_calls"]["baseline"]["total"], m["model_calls"]["candidate"]["total"]), (55.0, 60.0))
        self.assertEqual((m["tool_calls"]["baseline"]["total"], m["tool_calls"]["candidate"]["total"]), (75.0, 80.0))
        self.assertEqual(m["prompt_tokens"]["baseline"]["by_case"]["pr3"], {"mean": 4000.0, "runs": 2})
        self.assertEqual((m["prompt_tokens"]["baseline"]["total"], m["prompt_tokens"]["candidate"]["total"]),
                         (5500.0, 6000.0))
        self.assertEqual((m["completion_tokens"]["baseline"]["total"], m["completion_tokens"]["candidate"]["total"]),
                         (550.0, 465.0))
        self.assertEqual((m["cached_tokens"]["baseline"]["total"], m["cached_tokens"]["candidate"]["total"]),
                         (2750.0, 2400.0))
        # Minutes +28.6% is past the limit of 25%.
        self.assertEqual(c["change"], "higher")
        status, text = run_main(["--baseline", "b1,b2", "--candidate", "c1", "--results", self.root])
        self.assertIn("\ncost: higher\n", text)
        self.assertIn("  minutes           14.0 [2] -> 18.0 [1]  +28.6%", text)
        self.assertIn("    pr2             6.0 [2] -> 9.0 [1]", text)
        self.assertIn("  prompt_tokens     5500.0 [2] -> 6000.0 [1]  +9.1%", text)

    def test_a_run_with_no_transcript_is_not_in_the_mean_of_the_tokens(self):
        write_case(self.root, "b1", "pr2", 4.0, usage=[tokens(1000)])
        write_case(self.root, "b2", "pr2", 4.0, usage=None)
        write_case(self.root, "c1", "pr2", 4.0, usage=[tokens(1000)])
        self.assertEqual(verdict.load_cost(self.root, "b2")["pr2"]["prompt_tokens"], None)
        self.assertEqual(verdict.load_cost(self.root, "b2")["pr2"]["minutes"], 4.0)
        c = verdict.cost([verdict.load_cost(self.root, "b1"), verdict.load_cost(self.root, "b2")],
                         [verdict.load_cost(self.root, "c1")], ["pr2"])
        p = c["measures"]["prompt_tokens"]["baseline"]
        self.assertEqual((p["total"], p["runs"], p["by_case"]["pr2"]), (1000.0, 1, {"mean": 1000.0, "runs": 1}))
        self.assertEqual(c["measures"]["minutes"]["baseline"]["runs"], 2)
        status, text = run_main(["--baseline", "b1,b2", "--candidate", "c1", "--results", self.root])
        self.assertIn("  prompt_tokens     1000.0 [1] -> 1000.0 [1]  +0.0%", text)
        self.assertIn("  minutes           4.0 [2] -> 4.0 [1]  +0.0%", text)

    def test_no_transcript_on_a_side_gives_no_change_in_percent(self):
        write_case(self.root, "b1", "pr2", 4.0, usage=None)
        write_case(self.root, "b2", "pr2", 4.0, usage=None)
        write_case(self.root, "c1", "pr2", 4.0, usage=[tokens(1000)])
        status, text = run_main(["--baseline", "b1,b2", "--candidate", "c1", "--results", self.root])
        self.assertIn("  prompt_tokens     - [0] -> 1000.0 [1]  -", text)
        self.assertIn("\ncost: same\n", text)

    def test_the_cost_line_at_the_limit_and_past_it(self):
        # Minutes 10 -> 12.5 is 25% above: the same. 12.6 is past 25%: higher.
        self.assertIn("\ncost: same\n", self.cost_of({"b1": 10.0, "b2": 10.0}, {"c1": 12.5}))
        self.assertIn("\ncost: higher\n", self.cost_of({"b1": 10.0, "b2": 10.0}, {"c1": 12.6}))
        # 7.5 is 25% below: the same. 7.4 is past 25%: lower.
        self.assertIn("\ncost: same\n", self.cost_of({"b1": 10.0, "b2": 10.0}, {"c1": 7.5}))
        self.assertIn("\ncost: lower\n", self.cost_of({"b1": 10.0, "b2": 10.0}, {"c1": 7.4}))

    def test_prompt_tokens_past_the_limit_make_the_cost_higher_with_the_same_minutes(self):
        for label, prompt in (("b1", 1000), ("b2", 1000), ("c1", 1260)):
            write_case(self.root, label, "pr2", 10.0, usage=[tokens(prompt)])
        status, text = run_main(["--baseline", "b1,b2", "--candidate", "c1", "--results", self.root])
        self.assertIn("\ncost: higher\n", text)
        self.assertIn("  minutes           10.0 [2] -> 10.0 [1]  +0.0%", text)
        self.assertIn("  prompt_tokens     1000.0 [2] -> 1260.0 [1]  +26.0%", text)

    def test_prompt_tokens_past_the_limit_below_make_the_cost_lower(self):
        for label, prompt in (("b1", 1000), ("b2", 1000), ("c1", 740)):
            write_case(self.root, label, "pr2", 10.0, usage=[tokens(prompt)])
        status, text = run_main(["--baseline", "b1,b2", "--candidate", "c1", "--results", self.root])
        self.assertIn("\ncost: lower\n", text)

    def test_the_cost_does_not_change_the_verdict_or_the_exit_status(self):
        # The candidate passes more probes and takes four times the minutes.
        write_case(self.root, "b1", "pr2", 10.0, usage=[tokens(1000)])
        write_case(self.root, "b2", "pr2", 10.0, usage=[tokens(1000)])
        write_case(self.root, "c1", "pr2", 40.0, usage=[tokens(4000)], passed=("a", "b"), failed=())
        status, text = run_main(["--baseline", "b1,b2", "--candidate", "c1", "--results", self.root])
        self.assertEqual(status, 0)
        self.assertTrue(text.startswith("verdict: pass\n"))
        self.assertIn("\ncost: higher\n", text)

    def test_json_prints_the_verdict_the_scores_and_the_cost(self):
        write_case(self.root, "b1", "pr2", 10.0, usage=[tokens(1000, 100, 400)])
        write_case(self.root, "b2", "pr2", 10.0, usage=None)
        write_case(self.root, "c1", "pr2", 5.0, usage=[tokens(500, 50, 200)], passed=("a", "b"), failed=())
        status, text = run_main(["--baseline", "b1,b2", "--candidate", "c1", "--results", self.root, "--json"])
        self.assertEqual(status, 0)
        j = json.loads(text)
        self.assertEqual(j["verdict"], "pass")
        self.assertEqual((j["baseline"], j["candidate"], j["cases"]), ([0.5, 0.5], [1.0], ["pr2"]))
        self.assertEqual(j["by_case"], {"pr2": [0.5, 1.0]})
        self.assertEqual(j["cost"]["change"], "lower")
        m = j["cost"]["measures"]
        self.assertEqual(m["minutes"]["baseline"], {"total": 10.0, "runs": 2,
                                                    "by_case": {"pr2": {"mean": 10.0, "runs": 2}}})
        self.assertEqual(m["minutes"]["percent"], -50.0)
        self.assertEqual(m["prompt_tokens"]["baseline"]["runs"], 1)
        self.assertEqual(m["prompt_tokens"]["candidate"]["total"], 500.0)
        self.assertEqual(m["cached_tokens"]["percent"], -50.0)
        self.assertEqual(m["model_calls"]["candidate"]["total"], 10.0)
        self.assertEqual(m["tool_calls"]["baseline"]["total"], 20.0)


if __name__ == "__main__":
    unittest.main()
