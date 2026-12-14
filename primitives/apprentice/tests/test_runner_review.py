import unittest
from unittest import mock

from fakes import FakeModel, MemExecution, call, reply

from magi_apprentice.apprentice import Task
from magi_apprentice.config import Limits, ModelConfig, Price
from magi_apprentice.runner import run_task


class RunTaskModelReviewTest(unittest.TestCase):
    """run_task gives the apprentice the lens review when review_model is set."""

    def run_task(self, review_model):
        calls = []

        def fake_pre_review(model, tools, task, base, lessons="", samples=1):
            calls.append((model.cfg.name, model.cfg.max_tokens, task, base, lessons, samples))
            return {"verdict": "revise", "seconds": 1.0,
                    "blockers": [{"lens": "tests", "file": "a_test.go", "line": 9, "problem": "No test of B."}]}
        model = FakeModel([reply(call("finish", summary="a")), reply(call("finish", summary="b"))])
        task = Task("make A return 3", title="Return 3", review_comment="Add a test.", lessons="- a lesson")
        with mock.patch("magi_apprentice.runner.pre_review", fake_pre_review):
            out = run_task(task, execution=MemExecution(), environment="env_1",
                           model_cfg=ModelConfig(name="worker", api_key="k-abcdef"), limits=Limits(),
                           model=model, review_model=review_model)
        return out, model, calls

    def test_the_review_model_reviews_the_task_with_its_comment(self):
        out, model, calls = self.run_task("qwen-review")
        self.assertEqual(out.result.summary, "b")
        self.assertEqual(calls, [("qwen-review", 12000,
                                  "Return 3\n\nmake A return 3\n\nThe review comment of the earlier round "
                                  "(each item must be done):\nAdd a test.", "HEAD", "- a lesson", 2)])
        self.assertIn("- [tests] a_test.go:9 No test of B.", model.requests[1][-1]["content"])

    def test_the_review_writes_status_lines(self):
        # One review is many model calls and no step of the apprentice.
        notes = []

        def fake_pre_review(model, tools, task, base, lessons="", samples=1):
            model.alive("a model call of the review", now=True)
            return {"verdict": "approve", "seconds": 1.0, "blockers": []}
        model = FakeModel([reply(call("finish", summary="a")), reply(call("finish", summary="b"))])
        with mock.patch("magi_apprentice.runner.pre_review", fake_pre_review):
            run_task(Task("make A return 3"), execution=MemExecution(), environment="env_1",
                     model_cfg=ModelConfig(name="worker", api_key="k-abcdef"), limits=Limits(spec_step=False),
                     model=model, review_model="qwen-review", on_progress=notes.append)
        self.assertIn("working: the review of the change", notes)
        self.assertIn("working: a model call of the review", notes)

    def test_the_calls_of_the_spec_step_and_the_review_count_in_the_cost(self):
        # The worker model and the review model cost 1 dollar for each
        # million prompt tokens. The spec step costs 0.25, each call of the
        # worker 1, and the review 0.5 dollars.
        price = Price(input_per_mtok=1_000_000, output_per_mtok=0)

        def tokens(dollars):
            return {"prompt_tokens": int(dollars * 1_000_000), "completion_tokens": 0}

        def fake_checks(model, instructions):
            model.model = FakeModel([reply(content="1. A check.", usage=tokens(0.25))])
            return model.complete([], []).content, {}

        def fake_pre_review(model, tools, task, base, lessons="", samples=1):
            model.model = FakeModel([reply(content="no blockers", usage=tokens(0.5))])
            model.complete([], [])
            return {"verdict": "approve", "seconds": 1.0, "blockers": []}

        def run(max_cost_usd):
            spent = []
            model = FakeModel([reply(call("finish", summary="a"), usage=tokens(1)),
                               reply(call("finish", summary="b"), usage=tokens(1))])
            with mock.patch("magi_apprentice.runner.pre_review", fake_pre_review), \
                    mock.patch("magi_apprentice.runner.acceptance_checks", fake_checks):
                out = run_task(Task("make A return 3"), execution=MemExecution(), environment="env_1",
                               model_cfg=ModelConfig(name="worker", api_key="k-abcdef", price=price),
                               limits=Limits(test_gate=False, max_cost_usd=max_cost_usd), model=model,
                               review_model="qwen-review", review_price=price, on_cost=spent.append)
            return out.result, spent

        r, spent = run(0.0)
        self.assertEqual((r.status, r.summary), ("finished", "b"))
        self.assertEqual(spent, [1.25, 1.75, 2.75])
        self.assertEqual((r.usage["cost"], r.usage["prompt_tokens"]), (2.75, 2_750_000))
        # The review counts in the cost limit: without it, 1.25 dollars and
        # the next call fit in 1.7.
        r, spent = run(1.7)
        self.assertEqual((r.status, r.usage["cost"], spent), ("cost_limit", 1.75, [1.25, 1.75]))

    def test_no_review_model_keeps_the_checklist(self):
        out, model, calls = self.run_task(None)
        self.assertEqual(calls, [])
        self.assertIn("review your change first", model.requests[1][-1]["content"])


if __name__ == "__main__":
    unittest.main()
