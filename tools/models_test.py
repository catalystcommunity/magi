#!/usr/bin/env python3
"""Tests of tools/models.py: convert turns a catalog of the earlier form
(one entry for each model on each inference host) into the form with no
host, and apply puts it and removes the old entries."""
import importlib.util
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("models_tool", os.path.join(HERE, "models.py"))
tool = importlib.util.module_from_spec(spec)
spec.loader.exec_module(tool)

SHA = "ab" * 32


def entry(name, host, model, **kw):
    m = {"name": name, "description": "", "endpoint": {"base_url": f"http://{host}.revconn/v1", "model": model, "key_ref": "inference"},
         "tags": ["local"], "attributes": {}, "enabled": True}
    m.update(kw)
    return m


# The catalog of the earlier form: gemma on two hosts, its note taker
# adapter on one, a coding model on one, a Claude agent, and a hosted model.
OLD = {
    "models": [
        entry("gemma-4-12b-studio", "studio", "gemma-4-12b", tags=["local", "tools"],
              attributes={"host": "studio", "gpu": "rtx4080", "context": "32768", "gpu_mib": "9000"},
              scores={"turn/core-v3": 0.9}),
        entry("gemma-4-12b-lab", "lab", "gemma-4-12b", tags=["local", "schema"],
              attributes={"host": "lab", "gpu": "rtx3090", "context": "32768"},
              scores={"turn/core-v3": 0.8, "notetaker/data5-test": 0.7}, enabled=False),
        entry("gemma-4-12b-notetaker-studio", "studio", "gemma-4-12b-notetaker", attributes={"host": "studio", "base": "gemma-4-12b"}),
        entry("qwen3.6-35b-a3b-lab", "lab", "qwen3.6-35b-a3b", tags=["local", "tools", "coder"], attributes={"context": "65536"}),
        entry("claude-opus-5-5-cli", "studio", "claude-opus-5-5", tags=["agent", "tools"]),
        {"name": "glm-5.3", "description": "", "endpoint": {"base_url": "https://zen.example.local/v1", "model": "glm-5.3", "key_ref": "zen"},
         "tags": ["hosted"], "attributes": {}, "enabled": True},
    ],
    "tasks": [
        {"task": "step.code-change.work", "selector": {"name": "qwen3.6-35b-a3b-lab", "all": ["coder"]}},
        {"task": "persona-turn", "selector": {"name": "claude-opus-5-5-cli", "all": ["tools"], "none": ["hosted"]}},
        {"task": "note-taker", "selector": {"all": ["notetaker"], "attributes": {"host": "studio"}}},
    ],
}


class ConvertTest(unittest.TestCase):
    def setUp(self):
        self.warnings = []
        self.new = tool.convert(json.loads(json.dumps(OLD)), warn=self.warnings.append)
        self.by = {m["name"]: m for m in self.new["models"]}

    def test_one_model_with_no_host(self):
        g = self.by["gemma-4-12b"]
        self.assertNotIn("base_url", g["endpoint"])
        self.assertEqual(g["endpoint"], {"model": "gemma-4-12b", "key_ref": "inference"})
        self.assertEqual(g["inference"], {"need_mib": 9000, "adapters": ["gemma-4-12b-notetaker"]})
        self.assertEqual(g["attributes"], {"context": "32768"})
        self.assertEqual(g["tags"], ["local", "schema", "tools"])
        self.assertEqual(g["scores"], {"turn/core-v3": 0.8, "notetaker/data5-test": 0.7})
        self.assertTrue(g["enabled"])
        self.assertEqual(self.by["gemma-4-12b-notetaker"]["inference"], {})
        self.assertEqual(self.by["qwen3.6-35b-a3b"]["inference"], {})

    def test_a_score_that_differs_is_a_warning(self):
        self.assertIn("gemma-4-12b: scores turn/core-v3 is 0.8 on lab and 0.9 on studio; kept 0.8", self.warnings)

    def test_an_agent_keeps_its_host_as_a_pin(self):
        a = self.by["claude-opus-5-5-cli"]
        self.assertEqual(a["inference"], {"host": "studio"})
        self.assertEqual(a["endpoint"]["model"], "claude-opus-5-5")

    def test_a_hosted_model_stays(self):
        self.assertEqual(self.by["glm-5.3"], OLD["models"][5])

    def test_routes_name_the_new_models(self):
        tasks = {t["task"]: t["selector"] for t in self.new["tasks"]}
        self.assertEqual(tasks["step.code-change.work"], {"name": "qwen3.6-35b-a3b", "all": ["coder"]})
        self.assertEqual(tasks["persona-turn"]["name"], "claude-opus-5-5-cli")
        self.assertIn("task note-taker: the selector names the attribute host, which a model with no host does not have", self.warnings)

    def test_remove_has_the_old_names(self):
        self.assertEqual(self.new["remove"], ["gemma-4-12b-lab", "gemma-4-12b-notetaker-studio", "gemma-4-12b-studio", "qwen3.6-35b-a3b-lab"])
        self.assertEqual(sorted(self.by), ["claude-opus-5-5-cli", "gemma-4-12b", "gemma-4-12b-notetaker", "glm-5.3", "qwen3.6-35b-a3b"])

    def test_a_pin_of_the_operator(self):
        new = tool.convert(json.loads(json.dumps(OLD)), pins=["qwen3.6-35b-a3b"], warn=self.warnings.append)
        q = {m["name"]: m for m in new["models"]}["qwen3.6-35b-a3b"]
        self.assertEqual(q["inference"], {"host": "lab"})

    def test_a_different_engine_model_is_not_merged(self):
        old = {"models": [entry("coder-lab", "lab", "qwen3.6-35b-a3b"), entry("coder-studio", "studio", "qwen3.8-27b-gsq")]}
        warnings = []
        new = tool.convert(old, warn=warnings.append)
        self.assertEqual([(m["name"], m["endpoint"]["model"], m["inference"]) for m in new["models"]],
                         [("coder-studio", "qwen3.8-27b-gsq", {"host": "studio"}), ("coder", "qwen3.6-35b-a3b", {})])
        self.assertEqual(new["remove"], ["coder-lab"])
        self.assertEqual(warnings, ["coder-studio: a different engine model than coder-lab; it keeps its name, pinned to studio"])

    def test_a_name_with_the_last_part_of_the_host(self):
        # The hosts are rig0-lab and rig0-studio; the names end with lab
        # and studio only.
        old = {"models": [entry("gemma-4-12b-studio", "rig0-studio", "gemma-4-12b", attributes={"gpu_mib": "9000"}),
                          entry("gemma-4-12b-lab", "rig0-lab", "gemma-4-12b"),
                          entry("qwen3.6-35b-a3b-lab", "rig0-lab", "qwen3.6-35b-a3b"),
                          entry("claude-opus-5-5-cli", "rig0-studio", "claude-opus-5-5", tags=["agent"])],
               "tasks": [{"task": "persona-turn", "selector": {"name": "gemma-4-12b-lab"}},
                         {"task": "step.code-change.work", "selector": {"name": "qwen3.6-35b-a3b-lab"}}]}
        warnings = []
        new = tool.convert(old, warn=warnings.append)
        by = {m["name"]: m for m in new["models"]}
        self.assertEqual(sorted(by), ["claude-opus-5-5-cli", "gemma-4-12b", "qwen3.6-35b-a3b"])
        self.assertEqual(by["gemma-4-12b"]["inference"], {"need_mib": 9000})
        self.assertEqual(by["claude-opus-5-5-cli"]["inference"], {"host": "rig0-studio"})
        self.assertEqual([t["selector"]["name"] for t in new["tasks"]], ["gemma-4-12b", "qwen3.6-35b-a3b"])
        self.assertEqual(new["remove"], ["gemma-4-12b-lab", "gemma-4-12b-studio", "qwen3.6-35b-a3b-lab"])
        self.assertEqual(warnings, [])

    def test_a_name_with_no_part_of_the_host_is_a_warning(self):
        old = {"models": [entry("gemma-big", "rig0-lab", "gemma-4-12b"), entry("gemma-4-12b", "rig0-studio", "gemma-4-12b")]}
        warnings = []
        new = tool.convert(old, warn=warnings.append)
        self.assertEqual(sorted(m["name"] for m in new["models"]), ["gemma-4-12b", "gemma-big"])
        self.assertEqual(warnings, ["gemma-big: the name has no part of the host rig0-lab; it keeps its name"])

    def test_the_output_is_a_valid_catalog(self):
        # Each model of the new form builds with the types of the client,
        # with a model file too.
        g = dict(self.by["gemma-4-12b"])
        g["inference"] = dict(g["inference"], file={"artifact": "sha256:" + SHA, "sha256": SHA, "size": 7 << 30})
        m = tool.model(g)
        self.assertIsNone(m.endpoint.base_url)
        self.assertEqual(m.inference.file.sha_256, SHA)
        self.assertEqual(m.inference.need_mib, 9000)
        for d in self.new["models"]:
            tool.model(d)

    def test_command(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "old.json")
            with open(path, "w") as f:
                json.dump(OLD, f)
            out = subprocess.run([sys.executable, os.path.join(HERE, "models.py"), "convert", path], capture_output=True, text=True, check=True)
        self.assertEqual(json.loads(out.stdout)["remove"], self.new["remove"])
        self.assertIn("convert: task note-taker", out.stderr)


class FakeClient:
    def __init__(self):
        self.calls = []

    def put_model(self, req):
        self.calls.append(("put", req.model.name))

    def put_task(self, req):
        self.calls.append(("task", req.task.task))
        self.tasks = getattr(self, "tasks", []) + [req.task]

    def delete_model(self, req):
        self.calls.append(("delete", req.name))
        return tool.T.DeleteResponse(deleted=req.name != "gone")


class ApplyTest(unittest.TestCase):
    def test_apply_removes_after_the_puts(self):
        new = tool.convert(json.loads(json.dumps(OLD)), warn=lambda s: None)
        new["remove"].append("gone")
        c, out = FakeClient(), io.StringIO()
        tool.apply(c, new, out=lambda *a: print(*a, file=out))
        kinds = [k for k, _ in c.calls]
        self.assertEqual(kinds, ["put"] * 5 + ["task"] * 3 + ["delete"] * 5)
        self.assertEqual([n for k, n in c.calls if k == "delete"], new["remove"])
        self.assertIn("not there gone", out.getvalue())
        self.assertIn("removed gemma-4-12b-lab", out.getvalue())

    def test_apply_puts_the_importance_of_a_task(self):
        cat = {"tasks": [{"task": "librarian", "selector": {"all": ["chat"]}, "importance": 90},
                         {"task": "note-taker", "selector": {"all": ["notetaker"]}}]}
        c = FakeClient()
        tool.apply(c, cat, out=lambda *a: None)
        self.assertEqual([(t.task, t.importance) for t in c.tasks], [("librarian", 90), ("note-taker", None)])
        self.assertEqual(c.tasks[0].to_dict()["importance"], 90)
        self.assertNotIn("importance", c.tasks[1].to_dict())

    def test_a_model_with_a_measured_need(self):
        m = tool.model({"name": "gemma-4-12b", "endpoint": {"model": "gemma-4-12b", "key_ref": "inference"},
                        "inference": {"need_mib": 9512, "need_measured": {"mib": 9000, "at_ms": 1800000000000}}})
        self.assertEqual(m.inference.need_measured.mib, 9000)
        self.assertEqual(m.to_dict()["inference"]["need_measured"], {"mib": 9000, "at_ms": 1800000000000})


class ResetClient:
    """A catalog whose reset_need answers was."""

    def __init__(self, was):
        self.was, self.names = was, []

    def reset_need(self, req):
        self.names.append(req.name)
        model = tool.model({"name": req.name, "endpoint": {"model": req.name, "key_ref": "inference"}, "inference": {}})
        return tool.T.ResetNeedResponse(model=model, was=self.was)


class ResetNeedTest(unittest.TestCase):
    def test_reset_tells_the_measure_that_it_removed(self):
        c, out = ResetClient(tool.T.NeedMeasure(mib=15000, at_ms=1800000000000)), []
        tool.reset_need(c, "gemma-4-12b", out=out.append)
        self.assertEqual(c.names, ["gemma-4-12b"])
        self.assertEqual(out, ["reset the learned need of gemma-4-12b (the measure was 15000 MiB)"])

    def test_reset_with_no_learned_need(self):
        c, out = ResetClient(None), []
        tool.reset_need(c, "qwen", out=out.append)
        self.assertEqual(c.names, ["qwen"])
        self.assertEqual(out, ["qwen had no learned need"])

    def test_the_command_needs_a_name(self):
        out = subprocess.run([sys.executable, os.path.join(HERE, "models.py"), "--url", "http://example.local", "--token-file", "t", "reset-need"],
                             capture_output=True, text=True)
        self.assertEqual(out.returncode, 2)
        self.assertIn("the following arguments are required: name", out.stderr)


if __name__ == "__main__":
    unittest.main()
