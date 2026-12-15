import json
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

    def test_a_paid_model_and_a_free_review_model_give_two_totals(self):
        # The worker model costs 1 dollar for each million prompt tokens.
        # The review model has no price: its tokens do not cost. The spec
        # step counts the review model before the first call of the run.
        price = Price(input_per_mtok=1_000_000, output_per_mtok=0)

        def tokens(prompt, completion, cached=0):
            return {"prompt_tokens": prompt, "completion_tokens": completion,
                    "prompt_tokens_details": {"cached_tokens": cached}}

        def fake_checks(model, instructions):
            model.model = FakeModel([reply(content="1. A check.", usage=tokens(30_000, 4_000))])
            return model.complete([], []).content, {}

        def fake_pre_review(model, tools, task, base, lessons="", samples=1):
            model.model = FakeModel([reply(content="no blockers", usage=tokens(88_000, 50_000))])
            model.complete([], [])
            return {"verdict": "approve", "seconds": 1.0, "blockers": []}

        model = FakeModel([reply(call("finish", summary="a"), usage=tokens(200_000, 3_000, 150_000)),
                           reply(call("finish", summary="b"), usage=tokens(232_000, 4_600, 225_000))])
        with mock.patch("magi_apprentice.runner.pre_review", fake_pre_review), \
                mock.patch("magi_apprentice.runner.acceptance_checks", fake_checks):
            out = run_task(Task("make A return 3"), execution=MemExecution(), environment="env_1",
                           model_cfg=ModelConfig(name="gemini-4-neon", api_key="k-abcdef", price=price),
                           limits=Limits(test_gate=False), model=model, review_model="qwen3.6-35b-a3b")
        r = out.result
        self.assertEqual((r.status, r.summary), ("finished", "b"))
        want = [{"role": "run", "model": "gemini-4-neon", "prompt_tokens": 432_000, "completion_tokens": 7_600,
                 "cached_tokens": 375_000, "cost": 0.432},
                {"role": "review", "model": "qwen3.6-35b-a3b", "prompt_tokens": 118_000, "completion_tokens": 54_000,
                 "cached_tokens": 0, "cost": 0.0}]
        # The costs are sums of floats.
        self.assertEqual([{**m, "cost": round(m["cost"], 9)} for m in r.usage["models"]], want)
        # The cost of the round is the cost of the paid model. The token
        # totals of the round stay for their readers.
        self.assertEqual(r.usage["cost"], r.usage["models"][0]["cost"])
        self.assertAlmostEqual(r.usage["cost"], 0.432, places=9)
        self.assertEqual((r.usage["prompt_tokens"], r.usage["completion_tokens"], r.usage["cached_tokens"]),
                         (550_000, 61_600, 375_000))
        results = [json.loads(line) for line in out.transcript.records if json.loads(line)["kind"] == "result"]
        self.assertEqual(len(results), 1)
        self.assertEqual(results[0]["usage"]["models"], r.usage["models"])

    def test_the_calls_of_the_supervisor_count_in_its_own_total(self):
        # max_steps 4: the supervisor looks once, at 25% of the budget.
        def fake_chat_model(cfg, **kw):
            self.assertEqual(cfg.name, "sup-model")
            return FakeModel([reply(content='{"verdict": "continue", "message": ""}',
                                    usage={"prompt_tokens": 3_000, "completion_tokens": 50, "cost": 0.002})])
        model = FakeModel([reply(call("write_file", path="a.py", content="A = 3\n")),
                           reply(call("finish", summary="done"))])
        with mock.patch("magi_apprentice.runner.ChatModel", fake_chat_model):
            out = run_task(Task("make A return 3"), execution=MemExecution(), environment="env_1",
                           model_cfg=ModelConfig(name="worker", api_key="k-abcdef"),
                           limits=Limits(max_steps=4, self_review=False, test_gate=False), model=model,
                           supervisor_model="sup-model")
        r = out.result
        self.assertEqual(r.status, "finished")
        self.assertEqual(r.usage["models"], [
            {"role": "run", "model": "worker", "prompt_tokens": 200, "completion_tokens": 20,
             "cached_tokens": 0, "cost": 0.0},
            {"role": "supervisor", "model": "sup-model", "prompt_tokens": 3_000, "completion_tokens": 50,
             "cached_tokens": 0, "cost": 0.002}])
        self.assertEqual((r.usage["prompt_tokens"], r.usage["cost"]), (3_200, 0.002))

    def test_no_review_model_keeps_the_checklist(self):
        out, model, calls = self.run_task(None)
        self.assertEqual(calls, [])
        self.assertIn("review your change first", model.requests[1][-1]["content"])


if __name__ == "__main__":
    unittest.main()
