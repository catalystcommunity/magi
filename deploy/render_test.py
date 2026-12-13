#!/usr/bin/env python3
"""Tests of deploy/render.py: the named model key GEMINI_KEY."""
import contextlib
import importlib.util
import io
import os
import unittest
from collections import defaultdict

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("render", os.path.join(HERE, "render.py"))
render = importlib.util.module_from_spec(spec)
spec.loader.exec_module(render)

VALUES = {"NAMESPACE": "magi", "ENV_NAMESPACE": "magi-envs", "PUBLIC_HOST": "magi.example.local",
          "MODEL_BASE_URL": "http://model.example.local:8091/v1", "MODEL_NAME": "magi-coder",
          "SPEECH_STT_URL": "http://speech.example.local:8092", "SPEECH_TTS_URL": "http://speech.example.local:8093",
          "ALLOWED_DOMAINS": "example.local", "GATEWAY_NAME": "gw", "GATEWAY_NAMESPACE": "gw", "GATEWAY_SECTION": "http",
          "ENV_IMAGE": "registry.example.local/dev-env:1"}


def env_of(objs, name):
    for o in objs:
        if o["kind"] == "Deployment" and o["metadata"]["name"] == name:
            return {e["name"]: e.get("value") for e in o["spec"]["template"]["spec"]["containers"][0]["env"]}
    raise AssertionError(f"no Deployment {name}")


def run(values):
    err = io.StringIO()
    with contextlib.redirect_stderr(err):
        objs = render.render(defaultdict(lambda: "MISSING"), values)
    return objs, err.getvalue()


class GeminiKeyTest(unittest.TestCase):
    def test_placeholder_on_magi_only(self):
        objs, err = run({**VALUES, "EGRESS": "true", "MODEL_EGRESS": "true", "GEMINI_KEY": "magi-secret-gemini"})
        self.assertEqual(env_of(objs, "magi")["MAGI_MODEL_KEY_GEMINI"], "magi-secret-gemini")
        # The apprentice calls catalog models through the proxy of magi.
        self.assertNotIn("MAGI_MODEL_KEY_GEMINI", env_of(objs, "apprentice"))
        self.assertEqual(err, "")

    def test_absent(self):
        objs, _ = run(VALUES)
        self.assertFalse([k for k in env_of(objs, "magi") if k.startswith("MAGI_MODEL_KEY_")])

    def test_not_a_placeholder_warns(self):
        objs, err = run({**VALUES, "GEMINI_KEY": "plain-value"})
        self.assertEqual(env_of(objs, "magi")["MAGI_MODEL_KEY_GEMINI"], "plain-value")
        self.assertIn("not a placeholder", err)


if __name__ == "__main__":
    unittest.main()
