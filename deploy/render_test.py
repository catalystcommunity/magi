#!/usr/bin/env python3
"""Tests of deploy/render.py: the named model key GEMINI_KEY, the resources
of the release controller, the release target and the network policy of
the egress proxy, the health port of each release target that the release
controller must reach, and the credentials service."""
import contextlib
import importlib.util
import io
import json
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


def resources_of(objs, name):
    for o in objs:
        if o["kind"] == "Deployment" and o["metadata"]["name"] == name:
            return o["spec"]["template"]["spec"]["containers"][0]["resources"]
    raise AssertionError(f"no Deployment {name}")


class ReleaseResourcesTest(unittest.TestCase):
    def test_release_controller_cpu(self):
        # The controller answers its readiness probe during a release: a
        # limit of one CPU, and a small request.
        objs, _ = run(VALUES)
        self.assertEqual(resources_of(objs, "release"), {"requests": {"cpu": "20m", "memory": "32Mi"},
                                                         "limits": {"cpu": "1", "memory": "128Mi"}})
        # The other services keep their limit.
        self.assertEqual(resources_of(objs, "models")["limits"]["cpu"], "500m")


def targets_of(objs):
    for o in objs:
        if o["kind"] == "ConfigMap" and o["metadata"]["name"] == "release-targets":
            return {t["name"]: t for t in json.loads(o["data"]["targets.json"])["targets"]}
    raise AssertionError("no ConfigMap release-targets")


class EgressReleaseTest(unittest.TestCase):
    """With EGRESS=true the release controller has a target for the egress
    proxy, and the preflight pod of Magi can call the egress API."""

    def test_target_with_egress(self):
        objs, _ = run({**VALUES, "EGRESS": "true"})
        t = targets_of(objs)["egress"]
        self.assertEqual((t["deployment"], t["container"], t["health_path"], t["health_port"]), ("egress", "egress", "/healthz", 8080))
        self.assertNotIn("preflight_args", t)

    def test_no_target_without_egress(self):
        objs, _ = run(VALUES)
        self.assertNotIn("egress", targets_of(objs))
        self.assertIn("workflow", targets_of(objs))

    def test_preflight_reaches_the_api(self):
        objs, _ = run({**VALUES, "EGRESS": "true"})
        pol = next(o for o in objs if o["kind"] == "NetworkPolicy" and o["metadata"]["name"] == "egress")
        api = [r for r in pol["spec"]["ingress"] if r["ports"] == [{"protocol": "TCP", "port": 8080}]]
        self.assertEqual(len(api), 1)
        self.assertIn({"podSelector": {"matchLabels": {"magi.release/preflight": "magi"}}}, api[0]["from"])
        # The environments reach only the proxy port.
        envs = [r for r in pol["spec"]["ingress"] if any("namespaceSelector" in f for f in r["from"])]
        self.assertEqual([r["ports"] for r in envs], [[{"protocol": "TCP", "port": 3128}]])


def pod_labels(objs, name):
    for o in objs:
        if o["kind"] == "Deployment" and o["metadata"]["name"] == name:
            return o["spec"]["template"]["metadata"]["labels"]
    raise AssertionError(f"no Deployment {name}")


def allows(policy, labels, port):
    """True when an ingress rule of `policy` lets a pod of this namespace
    with `labels` reach TCP `port`. A rule without "from" allows each
    source, and a rule without "ports" allows each port."""
    for rule in policy["spec"].get("ingress", []):
        ports = rule.get("ports")
        if ports is not None and not any(p.get("protocol", "TCP") == "TCP" and p.get("port") == port for p in ports):
            continue
        sources = rule.get("from")
        if sources is None:
            return True
        for f in sources:
            sel = f.get("podSelector")
            if "namespaceSelector" in f or sel is None:
                continue
            if sel.get("matchLabels", {}).items() <= labels.items() and not sel.get("matchExpressions"):
                return True
    return False


# Each service that has a NetworkPolicy.
WITH_POLICIES = {**VALUES, "EGRESS": "true", "SEARCH": "true", "SEARCH_IMAGE": "registry.example.local/search:1"}


class ReleaseHealthReachTest(unittest.TestCase):
    """The release controller checks health_port of each new pod of a
    target, so the NetworkPolicy of that service must let it in."""

    def test_controller_reaches_each_health_port(self):
        objs, _ = run(WITH_POLICIES)
        release = pod_labels(objs, "release")
        policies = {}
        for o in objs:
            if o["kind"] == "NetworkPolicy":
                policies[o["spec"]["podSelector"]["matchLabels"].get("app.kubernetes.io/name")] = o
        checked = []
        for t in targets_of(objs).values():
            if "health_port" not in t:
                continue
            labels = pod_labels(objs, t["deployment"])
            pol = policies.get(labels["app.kubernetes.io/name"])
            if pol is None:
                continue
            self.assertTrue(allows(pol, release, t["health_port"]),
                            f"NetworkPolicy {pol['metadata']['name']} blocks the release controller on port {t['health_port']}")
            checked.append(t["name"])
        # The loop must check at least the egress proxy.
        self.assertIn("egress", checked)

    def test_allows_finds_a_block(self):
        # The check fails for a policy that does not let the controller in:
        # only Magi reaches search on 8080, and only workflow reaches corndogs.
        objs, _ = run(WITH_POLICIES)
        release = pod_labels(objs, "release")
        pols = {o["metadata"]["name"]: o for o in objs if o["kind"] == "NetworkPolicy"}
        self.assertFalse(allows(pols["search"], release, 8080))
        self.assertTrue(allows(pols["search"], pod_labels(objs, "magi"), 8080))
        self.assertFalse(allows(pols["corndogs"], release, 5080))
        self.assertFalse(allows(pols["egress"], release, 3128))


def secrets_of(objs, name):
    for o in objs:
        if o["kind"] == "Deployment" and o["metadata"]["name"] == name:
            return {vol["secret"]["secretName"] for vol in o["spec"]["template"]["spec"]["volumes"] if "secret" in vol}
    raise AssertionError(f"no Deployment {name}")


class CredentialsTest(unittest.TestCase):
    def test_grants(self):
        objs, _ = run({**VALUES, "GRANTS": "true", "PUBLIC_ROUTE": "true"})
        cred, ident, magi = env_of(objs, "credentials"), env_of(objs, "identity"), env_of(objs, "magi")
        # The key moved from identity to credentials.
        self.assertEqual(cred["MAGI_CREDENTIAL_KEY"], "/etc/magi/credentials/credential-key.txt")
        self.assertNotIn("MAGI_CREDENTIAL_KEY", ident)
        self.assertIn("magi-credentials", secrets_of(objs, "credentials"))
        self.assertNotIn("magi-credentials", secrets_of(objs, "identity"))
        self.assertNotIn("magi-grants", secrets_of(objs, "credentials"))
        # The copy migration needs the database of identity.
        self.assertEqual(cred["MAGI_DATABASE_URL"], ident["MAGI_DATABASE_URL"])
        self.assertEqual(magi["MAGI_CREDENTIALS_URL"], "http://credentials.magi.svc:8080")
        self.assertIn("credentials", targets_of(objs))
        svc = [o for o in objs if o["kind"] == "Service" and o["metadata"]["name"] == "credentials"]
        self.assertEqual(len(svc), 1)
        route = next(o for o in objs if o["kind"] == "HTTPRoute")
        backends = {r["matches"][0]["path"]["value"]: r["backendRefs"][0]["name"] for r in route["spec"]["rules"]}
        self.assertEqual(backends["/rpc/CredentialsService/"], "credentials")

    def test_no_grants(self):
        objs, _ = run(VALUES)
        self.assertNotIn("MAGI_CREDENTIAL_KEY", env_of(objs, "credentials"))
        self.assertNotIn("magi-credentials", secrets_of(objs, "credentials"))
        self.assertNotIn("MAGI_CREDENTIALS_URL", env_of(objs, "magi"))


def deployments(objs):
    return [o["metadata"]["name"] for o in objs if o["kind"] == "Deployment"]


class LinkchainTest(unittest.TestCase):
    ISSUER, JWKS = "https://linkchain.example.local", "https://linkchain.example.local/jwks.json"

    def test_go_services_and_magi(self):
        objs, _ = run({**VALUES, "EGRESS": "true", "GRANTS": "true", "LINKCHAIN_ISSUER": self.ISSUER, "LINKCHAIN_JWKS": self.JWKS})
        names = deployments(objs)
        # Each Go service is in the manifest, so the loop checks each one.
        self.assertTrue(render.GO_SERVICES <= set(names), render.GO_SERVICES - set(names))
        for name in render.GO_SERVICES:
            env = env_of(objs, name)
            self.assertEqual((env.get("MAGI_LINKCHAIN_ISSUER"), env.get("MAGI_LINKCHAIN_JWKS")), (self.ISSUER, self.JWKS), name)
        # The Rust services are a separate task; the apprentice verifies no tokens.
        for name in ("egress", "release", "apprentice"):
            self.assertIn(name, names)
            self.assertFalse([k for k in env_of(objs, name) if k.startswith("MAGI_LINKCHAIN_")], name)

    def test_absent(self):
        objs, _ = run({**VALUES, "EGRESS": "true", "GRANTS": "true"})
        names = deployments(objs)
        self.assertIn("magi", names)
        for name in names:
            self.assertFalse([k for k in env_of(objs, name) if k.startswith("MAGI_LINKCHAIN_")], name)


if __name__ == "__main__":
    unittest.main()
