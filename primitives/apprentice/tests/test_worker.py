import json
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from fakes import FakeModel, FakeServices, MemExecution, call, reply

from magi_apprentice._clients import HttpTransport, RpcError, artifacts as art, workflow as wf
from magi_apprentice.config import Limits, ModelConfig
from magi_apprentice.model import ModelError
from magi_apprentice.runner import apply_model_override
from magi_apprentice.worker import Worker


def assignment(**vars):
    return wf.Assignment(run="run_1", step="code", attempt=2, claim="clm_1", owner="user:a@example.local",
                         vars=vars)


def worker(services, model, **kw):
    return Worker(workflow=wf.WorkflowClient(services), execution=MemExecution(),
                  artifacts=art.ArtifactClient(services), model_cfg=ModelConfig(api_key="key-abcdef-1"),
                  limits=Limits(self_review=False, test_gate=False), model=model, lease_ms=3000, claim_wait_ms=1, **kw)


class WorkerTest(unittest.TestCase):
    def test_claim_run_complete(self):
        s = FakeServices([assignment(environment="env_1", instructions="write x", workdir="/w",
                                     check_output="old failure")])
        model = FakeModel([reply(call("write_file", path="x", content="1")),
                           reply(call("finish", summary="wrote x"))])
        self.assertEqual(worker(s, model, check_command=None).serve(max_tasks=1), 1)
        claim = s.of("claim")[0]
        self.assertEqual((claim.queue, claim.lease_ms), ("apprentice", 3000))
        done = s.of("complete")[0]
        self.assertEqual((done.run, done.step, done.claim, done.outcome), ("run_1", "code", "clm_1", "done"))
        self.assertEqual(done.outputs["apprentice.summary"], "wrote x")
        self.assertEqual(done.outputs["apprentice.steps"], "2")
        digest = done.outputs["apprentice.transcript"]
        put, _ = s.artifacts[digest]
        self.assertEqual(put.media_type, "application/x-ndjson")
        self.assertEqual(put.labels["kind"], "apprentice-transcript")
        self.assertEqual((put.labels["run"], put.labels["step"]), ("run_1", "code"))
        self.assertNotIn(b"key-abcdef-1", put.body)
        notes = [p.note for p in s.of("progress")]
        self.assertTrue(notes[0].startswith("apprentice started"))
        self.assertIn("finished", notes[-1])
        self.assertIn("old failure", model.requests[0][1]["content"])

    def test_a_question_runs_in_question_mode(self):
        s = FakeServices([assignment(environment="env_1", instructions="Where is the limit?", workdir="/w",
                                     mode="question", title="Limit")])
        model = FakeModel([reply(call("finish", summary="In a.go:3."))])
        w = worker(s, model)  # with the default check command
        w.serve(max_tasks=1)
        done = s.of("complete")[0]
        self.assertEqual((done.outcome, done.outputs["apprentice.summary"]), ("done", "In a.go:3."))
        # No check ran, and the model got the question prompt.
        self.assertNotIn("apprentice.check_passed", done.outputs)
        self.assertFalse([e for e in w.execution.execs if "check.sh" in e.argv[-1]])
        self.assertIn("Question:\nWhere is the limit?", model.requests[0][1]["content"])
        self.assertIn("Budget: 60 model calls, 900 seconds", model.requests[0][1]["content"])

    def test_default_check_command(self):
        s = FakeServices([assignment(environment="env_1", instructions="t")])
        w = worker(s, FakeModel([reply(call("finish", summary="s"))]))
        w.serve(max_tasks=1)
        self.assertEqual(w.execution.execs[-1].argv, ["bash", "-lc", "./tools/check.sh"])
        self.assertEqual(s.of("complete")[0].outputs["apprentice.check_passed"], "true")

    def test_missing_vars_fail(self):
        s = FakeServices([assignment(instructions="no env")])
        worker(s, FakeModel([])).serve(max_tasks=1)
        c = s.of("complete")[0]
        self.assertEqual(c.outcome, "fail")
        self.assertIn("environment", c.error)

    def test_model_error_fails_step_with_transcript(self):
        class Broken:
            def complete(self, m, t):
                raise ModelError("HTTP 401: denied")
        s = FakeServices([assignment(environment="e", instructions="t")])
        worker(s, Broken()).serve(max_tasks=1)
        c = s.of("complete")[0]
        self.assertEqual(c.outcome, "fail")
        self.assertIn("401", c.error)
        self.assertTrue(c.outputs["apprentice.transcript"].startswith("sha256:"))

    def test_heartbeat_and_lost_claim(self):
        s = FakeServices([assignment(environment="e", instructions="t")])
        s.lost = True

        def slow(_msgs):
            import time
            time.sleep(1.6)
            return reply(call("bash", command="true"))
        worker(s, FakeModel([slow, slow, slow])).serve(max_tasks=1)
        self.assertTrue(s.of("heartbeat"))
        self.assertEqual(s.of("complete"), [])  # a lost claim is not completed

    def test_model_override(self):
        cfg, lim = apply_model_override(ModelConfig(), Limits(), '{"name": "big", "max_steps": 7, "context_tokens": 60000}')
        self.assertEqual((cfg.name, lim.max_steps, lim.context_tokens), ("big", 7, 60000))
        cfg, _ = apply_model_override(ModelConfig(base_url="http://a"), Limits(), "other")
        self.assertEqual((cfg.name, cfg.base_url), ("other", "http://a"))

    def test_lessons_var_reaches_the_task(self):
        model = FakeModel([reply(call("finish", summary="s"))])
        s = FakeServices([assignment(environment="e", instructions="t",
                                     lessons="- rl-0001 Keep the state of one run: Set the flags at the start.")])
        worker(s, model).serve(max_tasks=1)
        user = model.requests[0][1]["content"]
        self.assertIn("Lessons from earlier code reviews of this repository. Follow them:\n"
                      "- rl-0001 Keep the state of one run: Set the flags at the start.", user)
        self.assertIn("Task instructions:", user)

    def test_conflict_brief_reaches_the_task(self):
        model = FakeModel([reply(call("finish", summary="s"))])
        brief = "THE MERGE MET A CONFLICT (conflict round 1 of 3).\nFiles with a conflict:\n- a.go\n"
        s = FakeServices([assignment(environment="e", instructions="Raise the limit.", **{"conflict.brief": brief})])
        worker(s, model).serve(max_tasks=1)
        user = model.requests[0][1]["content"]
        self.assertIn("Task instructions:\nRaise the limit.\n\n" + brief.strip(), user)
        # A round with no conflict gets only the instructions.
        model = FakeModel([reply(call("finish", summary="s"))])
        worker(FakeServices([assignment(environment="e", instructions="Raise the limit.")]), model).serve(max_tasks=1)
        self.assertNotIn("MERGE MET A CONFLICT", model.requests[0][1]["content"])


class CostLimitTest(unittest.TestCase):
    """The cost limit of the model var, with the price from the model
    endpoint of Magi over HTTP, ends the round with its reason and its cost."""

    def test_a_round_stops_at_the_cost_limit_and_tells_the_cost(self):
        asked = []

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_GET(self):
                asked.append(self.path)
                body = json.dumps({"id": "gemini-4-neon", "cost": {"input_per_mtok": 1000000, "output_per_mtok": 0,
                                                                   "max_run_usd": 50}}).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        # Each call costs 1 dollar: a million prompt tokens at 1 dollar.
        dollar = {"prompt_tokens": 1_000_000, "completion_tokens": 0}
        model = FakeModel([reply(call("write_file", path=f"f{i}", content="1"), usage=dollar) for i in range(5)])
        s = FakeServices([assignment(environment="e", instructions="t",
                                     model='{"name": "gemini-4-neon", "max_cost_usd": 2.0005}')])
        try:
            w = Worker(workflow=wf.WorkflowClient(s), execution=MemExecution(), artifacts=art.ArtifactClient(s),
                       model_cfg=ModelConfig(base_url=f"http://127.0.0.1:{srv.server_port}/v1"),
                       limits=Limits(self_review=False), model=model, lease_ms=3000, claim_wait_ms=1,
                       check_command=None)
            w.serve(max_tasks=1)
        finally:
            srv.shutdown()
            srv.server_close()
        self.assertEqual(asked, ["/v1/models/gemini-4-neon"])
        done = s.of("complete")[0]
        self.assertEqual(done.outcome, "done")
        self.assertEqual((done.outputs["apprentice.status"], done.outputs["apprentice.steps"]), ("cost_limit", "2"))
        self.assertEqual(done.outputs["apprentice.summary"], "Stopped: cost limit: 2.00 of 2.00 dollars.")
        self.assertEqual(done.outputs["apprentice.cost_usd"], "2.000")
        notes = [p.note for p in s.of("progress")]
        self.assertIn("apprentice cost_limit after 2 steps, 2 tool calls (cost $2.000): "
                      "Stopped: cost limit: 2.00 of 2.00 dollars.", notes)

    def test_each_progress_note_tells_the_spend_so_far(self):
        # A provider that tells the cost of each call: 0.5 dollars. A note
        # for each tool call. Magi keeps the newest value of the round, also
        # when the worker is lost before the end.
        model = FakeModel([reply(call("write_file", path=f"f{i}", content="1"), usage={"cost": 0.5}) for i in range(2)]
                          + [reply(call("finish", summary="s"), usage={"cost": 0.5})])
        s = FakeServices([assignment(environment="e", instructions="t")])
        Worker(workflow=wf.WorkflowClient(s), execution=MemExecution(), artifacts=art.ArtifactClient(s),
               model_cfg=ModelConfig(), limits=Limits(self_review=False, test_gate=False, progress_every=1),
               model=model, lease_ms=3000, claim_wait_ms=1, check_command=None).serve(max_tasks=1)
        sent = [(p.note.split(":")[0], p.cost_usd) for p in s.of("progress")]
        self.assertEqual(sent, [("apprentice started (attempt 2, model magi-coder)", None),
                                ("step 1, 1 tool calls", 0.5), ("step 2, 2 tool calls", 1.0),
                                ("step 3, 3 tool calls", 1.5), ("apprentice finished after 3 steps, 3 tool calls (cost $1.500)", 1.5)])

    def test_a_round_with_no_cost_tells_none(self):
        s = FakeServices([assignment(environment="e", instructions="t")])
        worker(s, FakeModel([reply(call("finish", summary="s"))]), check_command=None).serve(max_tasks=1)
        done = s.of("complete")[0]
        self.assertNotIn("apprentice.cost_usd", done.outputs)
        self.assertFalse([p.note for p in s.of("progress") if "cost" in p.note])
        self.assertEqual([p.cost_usd for p in s.of("progress")], [None] * len(s.of("progress")))


class HttpTransportTest(unittest.TestCase):
    """The worker through the real HTTP transport and bearer token."""

    def test_worker_over_http(self):
        s = FakeServices([assignment(environment="e", instructions="t")])
        seen = []

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                seen.append((self.path, self.headers.get("Authorization")))
                body = self.rfile.read(int(self.headers["Content-Length"]))
                _, _, svc, op = self.path.split("/")
                try:
                    out, code, ctype = s.call(svc, op, body), 200, "application/cbor"
                except RpcError as e:
                    out, code, ctype = json.dumps({"code": e.code, "message": e.message}).encode(), e.code, "application/json"
                self.send_response(code)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(out)))
                self.end_headers()
                self.wfile.write(out)

        srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        try:
            t = HttpTransport(f"http://127.0.0.1:{srv.server_port}", token=lambda: "tok-123456")
            w = Worker(workflow=wf.WorkflowClient(t), execution=MemExecution(), artifacts=art.ArtifactClient(t),
                       model_cfg=ModelConfig(), limits=Limits(), lease_ms=3000, claim_wait_ms=1,
                       # The self-review sends the first finish back.
                       model=FakeModel([reply(call("finish", summary="ok"))] * 2), check_command=None)
            w.serve(max_tasks=1)
        finally:
            srv.shutdown()
        self.assertEqual(s.of("complete")[0].outcome, "done")
        self.assertIn(("/rpc/WorkflowService/claim", "Bearer tok-123456"), seen)
        self.assertIn("/rpc/ArtifactService/put", [p for p, _ in seen])


if __name__ == "__main__":
    unittest.main()
