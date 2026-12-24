#!/usr/bin/env python3
"""Tests of deploy/render.py: the named model key GEMINI_KEY, the resources
of the release controller, the release target and the network policy of
the egress proxy, the targets of execution and source, the health port of
each release target that the release controller must reach, the
credentials service, the archive retention and the image pin of Corndogs,
the render of a release, and the entries that server-side apply refuses
twice."""
import contextlib
import importlib.util
import io
import json
import os
import re
import sys
import tempfile
import unittest
from collections import defaultdict

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("render", os.path.join(HERE, "render.py"))
render = importlib.util.module_from_spec(spec)
spec.loader.exec_module(render)

VALUES = {"NAMESPACE": "magi", "ENV_NAMESPACE": "magi-envs", "PUBLIC_HOST": "magi.example.local",
          "MODEL_BASE_URL": "http://model.example.local:8091/v1", "MODEL_NAME": "magi-coder",
          "SPEECH_STT_URL": "http://speech.example.local:8092", "SPEECH_TTS_URL": "http://speech.example.local:8093",
          "GATEWAY_NAME": "gw", "GATEWAY_NAMESPACE": "gw", "GATEWAY_SECTION": "http",
          "ENV_IMAGE": "registry.example.local/dev-env:1", "LINKCHAIN_URL": "https://linkchain.example.local"}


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

    def test_magi_memory(self):
        # The release step in magi makes and pushes the image of one
        # service at a time: the limit has room for the largest build, and
        # the request is what magi uses at rest.
        objs, _ = run(VALUES)
        self.assertEqual(resources_of(objs, "magi"), {"requests": {"cpu": "20m", "memory": "128Mi"},
                                                      "limits": {"cpu": "500m", "memory": "1Gi"}})
        # The other services keep their request.
        self.assertEqual(resources_of(objs, "models")["requests"]["memory"], "32Mi")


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


class DockerfileServicesReleaseTest(unittest.TestCase):
    """A release rolls out execution and source like the other Go
    services: each has a release target with the health check /healthz on
    port 8080 (autoServices in magi/compose/release.go)."""

    def test_targets(self):
        objs, _ = run(VALUES)
        targets = targets_of(objs)
        for name in ("execution", "source"):
            t = targets[name]
            self.assertEqual((t["deployment"], t["container"], t["health_path"], t["health_port"]), (name, name, "/healthz", 8080))
            self.assertNotIn("preflight_args", t)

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


def go_duration(text):
    """Seconds of a Go duration with the units h, m and s, such as "720h"
    or "1h30m"."""
    m = re.fullmatch(r"(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?", text)
    if not text or not m:
        raise ValueError(f"not a duration: {text!r}")
    h, mins, s = (int(g or 0) for g in m.groups())
    return h * 3600 + mins * 60 + s


def corndogs_pin():
    with open(os.path.join(HERE, "..", "tools", "build-images.sh")) as f:
        m = re.search(r"^corndogs=\$\{MAGI_CORNDOGS_IMAGE:-([^}]+)\}$", f.read(), re.M)
    if not m:
        raise AssertionError("tools/build-images.sh has no default of MAGI_CORNDOGS_IMAGE")
    return m.group(1)


class CorndogsTest(unittest.TestCase):
    def test_archive_keeps_tasks_for_30_days(self):
        env = env_of(run(VALUES)[0], "corndogs")
        self.assertEqual(env["CORNDOGS_ARCHIVE_RETENTION"], "720h")
        self.assertEqual(go_duration(env["CORNDOGS_ARCHIVE_RETENTION"]), 30 * 24 * 3600)
        # A replayed submit finds its task through the receipt: the archive
        # must keep the task at least as long (default receipt retention 1h).
        receipt = go_duration(env.get("CORNDOGS_RECEIPT_RETENTION") or "1h")
        self.assertGreaterEqual(go_duration(env["CORNDOGS_ARCHIVE_RETENTION"]), receipt)

    def test_no_auth_token(self):
        # The workflow client sends no token: an empty value means no auth.
        env = env_of(run(VALUES)[0], "corndogs")
        self.assertNotIn("CORNDOGS_AUTH_TOKEN_FILE", env)
        self.assertEqual(env["STORAGE_BACKEND"], "file")

    def test_go_duration(self):
        self.assertEqual(go_duration("1h30m5s"), 5405)
        for bad in ("", "30d", "h"):
            with self.subTest(text=bad), self.assertRaisesRegex(ValueError, "not a duration"):
                go_duration(bad)

    def test_image_pin(self):
        pin = corndogs_pin()
        m = re.fullmatch(r"containers\.catalystsquad\.com/public/catalystcommunity/corndogs:(\d+)\.(\d+)\.(\d+)@sha256:[0-9a-f]{64}", pin)
        self.assertIsNotNone(m, pin)
        # CORNDOGS_ARCHIVE_RETENTION came in 0.8.4. The claim that changes
        # nothing writes nothing from 0.9.1 on.
        self.assertGreaterEqual(tuple(int(g) for g in m.groups()), (0, 9, 1))
        # The development command of the workflow README uses the same image.
        with open(os.path.join(HERE, "..", "primitives", "workflow", "README.md")) as f:
            self.assertIn(pin, f.read())


def deployments(objs):
    return [o["metadata"]["name"] for o in objs if o["kind"] == "Deployment"]


class LinkchainTest(unittest.TestCase):
    ISSUER, JWKS = "https://linkchain.example.local", "https://linkchain.example.local/jwks.json"

    def test_token_services(self):
        objs, _ = run({**VALUES, "EGRESS": "true", "GRANTS": "true", "LINKCHAIN_ISSUER": self.ISSUER, "LINKCHAIN_JWKS": self.JWKS})
        names = deployments(objs)
        # Each service that verifies tokens is in the manifest, so the loop
        # checks each one. The Rust services verify with lib/authn-rs.
        self.assertTrue({"egress", "release"} <= render.TOKEN_SERVICES)
        self.assertTrue(render.TOKEN_SERVICES <= set(names), render.TOKEN_SERVICES - set(names))
        for name in render.TOKEN_SERVICES:
            env = env_of(objs, name)
            self.assertEqual((env.get("MAGI_LINKCHAIN_ISSUER"), env.get("MAGI_LINKCHAIN_JWKS")), (self.ISSUER, self.JWKS), name)
        # The apprentice verifies no tokens.
        self.assertIn("apprentice", names)
        self.assertFalse([k for k in env_of(objs, "apprentice") if k.startswith("MAGI_LINKCHAIN_")])

    def test_absent(self):
        objs, _ = run({**VALUES, "EGRESS": "true", "GRANTS": "true"})
        names = deployments(objs)
        self.assertIn("magi", names)
        # LINKCHAIN_URL is required (the sign-in of people): only magi has
        # the values of it, and no service verifies linkchain tokens.
        for name in names:
            want = ["MAGI_LINKCHAIN_URL", "MAGI_LINKCHAIN_CREDENTIAL_FILE", "MAGI_LINKCHAIN_PUBLIC_URL"] if name == "magi" else []
            self.assertEqual(sorted(k for k in env_of(objs, name) if k.startswith("MAGI_LINKCHAIN_")), sorted(want), name)
            if name != "magi":
                self.assertNotIn(render.LINKCHAIN_SECRET, secrets_of(objs, name), name)


def mounts_of(objs, name):
    for o in objs:
        if o["kind"] == "Deployment" and o["metadata"]["name"] == name:
            return {m["name"]: m["mountPath"] for m in o["spec"]["template"]["spec"]["containers"][0]["volumeMounts"]}
    raise AssertionError(f"no Deployment {name}")


class LinkchainCredentialTest(unittest.TestCase):
    """LINKCHAIN_URL: magi gets its own tokens from linkchain with the
    service credential in the Secret magi-linkchain-magi."""
    URL = "https://linkchain.example.local"

    def test_magi_mounts_the_secret(self):
        objs, _ = run({**VALUES, "EGRESS": "true", "GRANTS": "true", "LINKCHAIN_URL": self.URL})
        env = env_of(objs, "magi")
        self.assertEqual(env.get("MAGI_LINKCHAIN_URL"), self.URL)
        self.assertEqual(env.get("MAGI_LINKCHAIN_CREDENTIAL_FILE"), "/etc/magi/linkchain/credential")
        self.assertIn("magi-linkchain-magi", secrets_of(objs, "magi"))
        self.assertEqual(mounts_of(objs, "magi").get("magi-linkchain-magi"), "/etc/magi/linkchain")
        # The token file stays: magi reads it when the linkchain values are gone.
        self.assertEqual(env.get("MAGI_SERVICE_TOKEN_FILE"), "/etc/magi/token/token")
        # Render only references the Secret, as each Secret that a person makes.
        self.assertFalse([o for o in objs if o["kind"] == "Secret"])
        # The other services keep their token files in this change.
        names = deployments(objs)
        for name in ("egress", "apprentice", "release", "workflow"):
            self.assertIn(name, names)
            self.assertNotIn("MAGI_LINKCHAIN_URL", env_of(objs, name), name)
            self.assertNotIn("magi-linkchain-magi", secrets_of(objs, name), name)

    def test_the_release_controller_needs_the_secret(self):
        # The release controller stops a release when a needed Secret is
        # missing; an optional reference would start magi with no file.
        objs, _ = run({**VALUES, "LINKCHAIN_URL": self.URL})
        for o in objs:
            if o["kind"] == "Deployment" and o["metadata"]["name"] == "magi":
                vols = [vol for vol in o["spec"]["template"]["spec"]["volumes"] if vol.get("secret", {}).get("secretName") == "magi-linkchain-magi"]
        self.assertEqual(len(vols), 1)
        self.assertNotIn("optional", vols[0]["secret"])


class OwnLinkchainCredentialTest(unittest.TestCase):
    """EGRESS_LINKCHAIN_SECRET and APPRENTICE_LINKCHAIN_SECRET: the egress
    proxy and the apprentice get their own tokens from linkchain with the
    credential in the named Secret, as magi does."""
    URL = "https://linkchain.example.local"
    SECRETS = {"egress": "magi-linkchain-egress", "apprentice": "magi-linkchain-apprentice"}
    VALUES = {**VALUES, "EGRESS": "true", "LINKCHAIN_URL": URL,
              "EGRESS_LINKCHAIN_SECRET": "magi-linkchain-egress", "APPRENTICE_LINKCHAIN_SECRET": "magi-linkchain-apprentice"}

    def test_egress_and_apprentice_mount_their_secrets(self):
        objs, _ = run(self.VALUES)
        token_files = {"egress": "MAGI_EGRESS_TOKEN_FILE", "apprentice": "MAGI_TOKEN_FILE"}
        for name, secret in self.SECRETS.items():
            env = env_of(objs, name)
            self.assertEqual(env.get("MAGI_LINKCHAIN_URL"), self.URL, name)
            self.assertEqual(env.get("MAGI_LINKCHAIN_CREDENTIAL_FILE"), "/etc/magi/linkchain/credential", name)
            self.assertEqual(mounts_of(objs, name).get(secret), "/etc/magi/linkchain", name)
            # The token file stays for this stage: the program reads it when
            # the value is removed.
            self.assertEqual(env.get(token_files[name]), "/etc/magi/token/token", name)
            self.assertIn(f"magi-token-{name}", secrets_of(objs, name), name)
            # Each program mounts only its own credential.
            other = [s for n, s in self.SECRETS.items() if n != name] + ["magi-linkchain-magi"]
            for s in other:
                self.assertNotIn(s, secrets_of(objs, name), name)
        self.assertNotIn("magi-linkchain-egress", secrets_of(objs, "magi"))
        self.assertNotIn("magi-linkchain-apprentice", secrets_of(objs, "magi"))
        self.assertFalse([o for o in objs if o["kind"] == "Secret"])

    def test_the_release_controller_needs_the_secrets(self):
        objs, _ = run(self.VALUES)
        for name, secret in self.SECRETS.items():
            o = next(o for o in objs if o["kind"] == "Deployment" and o["metadata"]["name"] == name)
            vols = [vol for vol in o["spec"]["template"]["spec"]["volumes"] if vol.get("secret", {}).get("secretName") == secret]
            self.assertEqual(len(vols), 1, name)
            self.assertNotIn("optional", vols[0]["secret"])

    def test_one_value_changes_one_program(self):
        objs, _ = run({**self.VALUES, "APPRENTICE_LINKCHAIN_SECRET": ""})
        self.assertIn("MAGI_LINKCHAIN_URL", env_of(objs, "egress"))
        self.assertNotIn("MAGI_LINKCHAIN_URL", env_of(objs, "apprentice"))
        self.assertNotIn("MAGI_LINKCHAIN_CREDENTIAL_FILE", env_of(objs, "apprentice"))
        self.assertNotIn("magi-linkchain-apprentice", secrets_of(objs, "apprentice"))

    def test_without_the_values_render_as_before(self):
        values = {k: v for k, v in self.VALUES.items() if not k.endswith("_LINKCHAIN_SECRET")}
        objs, _ = run(values)
        for name in self.SECRETS:
            self.assertNotIn("MAGI_LINKCHAIN_URL", env_of(objs, name), name)
            self.assertNotIn("MAGI_LINKCHAIN_CREDENTIAL_FILE", env_of(objs, name), name)
            self.assertNotIn("/etc/magi/linkchain", mounts_of(objs, name).values(), name)

    def test_a_secret_needs_the_linkchain_url(self):
        with self.assertRaises(SystemExit) as e:
            render.own_linkchain_credential({"EGRESS_LINKCHAIN_SECRET": "magi-linkchain-egress"}, "egress")
        self.assertEqual(str(e.exception.code),
                         "EGRESS_LINKCHAIN_SECRET needs LINKCHAIN_URL: egress gets its tokens from linkchain at this URL")


class SignInTest(unittest.TestCase):
    """LINKCHAIN_URL: people sign in through linkchain, and magi gives its
    URL to the web client, the CLI, and the Android app."""
    URL = "https://linkchain.example.local"

    def test_magi_gives_the_url(self):
        objs, _ = run(VALUES)
        env = env_of(objs, "magi")
        self.assertEqual(env.get("MAGI_LINKCHAIN_PUBLIC_URL"), self.URL)
        for name in ("magi", "identity", "workflow"):
            self.assertNotIn("MAGI_SIGNIN", env_of(objs, name), name)

    def test_no_url_stops_the_render(self):
        v = dict(VALUES)
        del v["LINKCHAIN_URL"]
        for values in (v, {**v, "LINKCHAIN_URL": ""}):
            with self.subTest(values=values.get("LINKCHAIN_URL")), self.assertRaises(SystemExit):
                run(values)

    def test_identity_has_no_sign_in(self):
        # identity needs LinkKeys only for the act-as grants.
        objs, _ = run({**VALUES, "PUBLIC_ROUTE": "true"})
        env = env_of(objs, "identity")
        for k in ("MAGI_ALLOWED_DOMAINS", "MAGI_LINKKEYS_RUNTIME", "MAGI_APP_KEYS"):
            self.assertNotIn(k, env)
        self.assertIn("magi-issuer", secrets_of(objs, "identity"))
        self.assertNotIn("magi-linkkeys", secrets_of(objs, "identity"))
        self.assertNotIn("magi-grants", secrets_of(objs, "identity"))
        objs, _ = run({**VALUES, "GRANTS": "true", "PUBLIC_ROUTE": "true"})
        env = env_of(objs, "identity")
        self.assertEqual(env.get("MAGI_LINKKEYS_RUNTIME"), "/etc/magi/linkkeys/runtime.json")
        self.assertEqual(env.get("MAGI_APP_KEYS"), "/etc/magi/grants/app-keys.json")
        self.assertNotIn("MAGI_ALLOWED_DOMAINS", env)
        self.assertLessEqual({"magi-linkkeys", "magi-grants"}, secrets_of(objs, "identity"))
        # The public route of identity is only the grant callback.
        route = next(o for o in objs if o["kind"] == "HTTPRoute")
        backends = {r["matches"][0]["path"]["value"]: r["backendRefs"][0]["name"] for r in route["spec"]["rules"]}
        self.assertEqual(backends["/login/grant/"], "identity")
        self.assertNotIn("/login/", backends)


class ReleaseRenderTest(unittest.TestCase):
    """The release of a change renders the released commit with the values
    of the installation (ConfigMap magi-render-values) and placeholder
    images (--release)."""

    def main(self, *args):
        out, err = io.StringIO(), io.StringIO()
        old = sys.argv
        sys.argv = ["render.py", *args]
        try:
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                render.main()
        finally:
            sys.argv = old
        return json.loads(out.getvalue())

    def test_the_values_are_in_a_configmap_that_magi_mounts(self):
        v = {**VALUES, "GRANTS": "true"}
        objs, _ = run(v)
        cm = next(o for o in objs if o["kind"] == "ConfigMap" and o["metadata"]["name"] == "magi-render-values")
        text = cm["data"]["values.env"]
        self.assertEqual(text.splitlines()[0], "ENV_IMAGE=registry.example.local/dev-env:1")
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "values.env")
            with open(path, "w") as f:
                f.write(text)
            self.assertEqual(render.load_env(path), v)
        self.assertEqual(env_of(objs, "magi")["MAGI_RENDER_VALUES"], "/etc/magi/render/values.env")
        magi = next(o for o in objs if o["kind"] == "Deployment" and o["metadata"]["name"] == "magi")
        self.assertIn({"name": "magi-render-values", "configMap": {"name": "magi-render-values"}}, magi["spec"]["template"]["spec"]["volumes"])

    def test_release_render_has_placeholder_images(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "values.env")
            with open(path, "w") as f:
                f.write("".join(f"{k}={v}\n" for k, v in {**VALUES, "GRANTS": "true"}.items()))
            out = self.main("--release", "--values", path)
            with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                self.main("--release", "--images", path, "--values", path)
        self.assertEqual(out["kind"], "List")
        images = {}
        for o in out["items"]:
            if o["kind"] == "Deployment":
                for c in o["spec"]["template"]["spec"]["containers"]:
                    images[(o["metadata"]["name"], c["name"])] = c["image"]
        self.assertEqual(images[("credentials", "credentials")], "magi-release-image/credentials")
        self.assertEqual(images[("corndogs", "probe")], "magi-release-image/workflow")
        self.assertTrue(all(i.startswith("magi-release-image/") for i in images.values()), images)
        self.assertIn("credentials", targets_of(out["items"]))

    def test_no_entry_is_there_twice(self):
        # Server-side apply refuses a list with a key twice; kubectl
        # client-side apply merged MAGI_MODELS_URL of magi silently
        # (rel_0I5z3TAr5Vog3TXZ).
        with tempfile.TemporaryDirectory() as d:
            for v in VARIANTS:
                path = os.path.join(d, "values.env")
                with open(path, "w") as f:
                    f.write(render.values_text(v))
                items = self.main("--release", "--values", path)["items"]
                with self.subTest(values=len(v)):
                    self.assertIn("magi", [c["name"] for _, c in containers(items)])
                    self.assertEqual(duplicates(items), [])

    def test_a_duplicate_is_found(self):
        objs, _ = run(VALUES)
        magi = next(o for o in objs if o["kind"] == "Deployment" and o["metadata"]["name"] == "magi")
        pod = magi["spec"]["template"]["spec"]
        c = pod["containers"][0]
        c["env"].append({"name": "MAGI_MODELS_URL", "value": "http://models.magi.svc:8080"})
        c["volumeMounts"].append({"name": "other", "mountPath": "/etc/magi/token"})
        c["ports"].append({"name": "http", "containerPort": 9090})
        pod["volumes"].append({"name": "auth-public", "emptyDir": {}})
        pod["initContainers"] = [{"name": "init", "env": [{"name": "A"}, {"name": "A"}]}]
        self.assertEqual(duplicates(objs), [
            "Deployment/magi: volume auth-public comes twice",
            "Deployment/magi container init: env A comes twice",
            "Deployment/magi container magi: env MAGI_MODELS_URL comes twice",
            "Deployment/magi container magi: volumeMount /etc/magi/token comes twice",
            "Deployment/magi container magi: port http comes twice",
        ])


# The kinds that the release controller applies (primitives/release/src/render.rs, KINDS).
RELEASE_KINDS = {"Deployment", "Service", "ConfigMap", "PersistentVolumeClaim", "NetworkPolicy", "HTTPRoute"}
# The Deployments with a service account and its token, as the live
# installation has them: the release refuses a new one.
ACCOUNTS = {"execution": "execution", "release": "release"}
FULL = {**VALUES, "EGRESS": "true", "EGRESS_SSH": "true", "EGRESS_RULES": "true", "MODEL_EGRESS": "true", "SEARCH": "true",
        "SEARCH_IMAGE": "registry.example.local/searxng:1", "GRANTS": "true", "PUBLIC_ROUTE": "true", "WATCHES": "true",
        "PERSONA_LOCAL_URL": "http://inference.example.local/v1", "DETECTOR_URL": "http://speech.example.local:8094"}
# The values of the tests of this file, and the optional values that they
# do not set.
VARIANTS = [VALUES, WITH_POLICIES, FULL, {**VALUES, "EGRESS": "true", "GRANTS": "true"},
            {**FULL, "GEMINI_KEY": "magi-secret-gemini", "LINKCHAIN_ISSUER": "https://linkchain.example.local",
             "LINKCHAIN_JWKS": "https://linkchain.example.local/jwks.json", "LINKCHAIN_URL": "https://linkchain.example.local",
             "SPEECH_TURN_URL": "http://speech.example.local:8095",
             "SPEECH_SPEAKER_URL": "http://speech.example.local:8096", "SESSION_IDLE": "12h", "PERSONA_PROVIDER_FIRST": "true",
             "LIBRARIAN_PROVIDER": "true", "EGRESS_LINKCHAIN_SECRET": "magi-linkchain-egress",
             "APPRENTICE_LINKCHAIN_SECRET": "magi-linkchain-apprentice"}]
# The kinds with a pod template, and the keyed lists of a container that
# server-side apply merges by key: (field, key, label).
POD_KINDS = {"Deployment", "StatefulSet", "Job"}
CONTAINER_KEYS = [("env", "name", "env"), ("volumeMounts", "mountPath", "volumeMount"), ("ports", "name", "port")]


def containers(items):
    """(object, container) of each container and initContainer of a pod kind."""
    for o in items:
        if o["kind"] in POD_KINDS:
            pod = o["spec"]["template"]["spec"]
            for c in pod.get("initContainers", []) + pod["containers"]:
                yield o, c


def twice(entries, key):
    """The values of `key` that come more than one time, in their order."""
    counts = {}
    for e in entries:
        if key in e:
            counts[e[key]] = counts.get(e[key], 0) + 1
    return [k for k, n in counts.items() if n > 1]


def duplicates(items):
    """Each volume name, env name, volumeMount mountPath, and port name that
    a pod or a container has twice, with the object and the container."""
    out = []
    for o in items:
        if o["kind"] in POD_KINDS:
            out += [f"{o['kind']}/{o['metadata']['name']}: volume {k} comes twice" for k in twice(o["spec"]["template"]["spec"].get("volumes", []), "name")]
    for o, c in containers(items):
        for field, key, label in CONTAINER_KEYS:
            out += [f"{o['kind']}/{o['metadata']['name']} container {c['name']}: {label} {k} comes twice" for k in twice(c.get(field, []), key)]
    return out


class ReleaseGuardTest(unittest.TestCase):
    """The release controller refuses a render that asks for more than the
    installation gives (primitives/release/README.md, "Guards"). The render
    of this commit must pass each guard, else no release can apply it."""

    def renders(self):
        for v in (VALUES, FULL):
            objs, _ = run(v)
            yield v, objs

    def test_pods_have_no_privilege(self):
        for v, objs in self.renders():
            for d in (o for o in objs if o["kind"] == "Deployment"):
                name, pod = d["metadata"]["name"], d["spec"]["template"]["spec"]
                with self.subTest(values=len(v), deployment=name):
                    for k in ("hostNetwork", "hostPID", "hostIPC"):
                        self.assertFalse(pod.get(k), k)
                    self.assertFalse([vol for vol in pod["volumes"] if "hostPath" in vol])
                    for c in pod["containers"] + pod.get("initContainers", []):
                        sc = c["securityContext"]
                        self.assertFalse(sc.get("privileged"), c["name"])
                        # Not set means true in Kubernetes: the guard needs false.
                        self.assertIs(sc["allowPrivilegeEscalation"], False, c["name"])
                        self.assertLessEqual(set(sc.get("capabilities", {}).get("add", [])), {"NET_BIND_SERVICE"})
                        self.assertFalse([p for p in c.get("ports", []) if p.get("hostPort")], c["name"])

    def test_only_the_known_accounts_mount_a_token(self):
        for v, objs in self.renders():
            for d in (o for o in objs if o["kind"] == "Deployment"):
                name, pod = d["metadata"]["name"], d["spec"]["template"]["spec"]
                with self.subTest(values=len(v), deployment=name):
                    self.assertEqual(pod.get("serviceAccountName", "default"), ACCOUNTS.get(name, "default"))
                    # Not set means true in Kubernetes: each other pod says false.
                    self.assertIs(pod["automountServiceAccountToken"], name in ACCOUNTS)

    def test_routes_go_to_services_of_the_render(self):
        objs, _ = run(FULL)
        services = {o["metadata"]["name"] for o in objs if o["kind"] == "Service"}
        routes = [o for o in objs if o["kind"] == "HTTPRoute"]
        self.assertEqual([r["metadata"]["name"] for r in routes], ["magi"])
        spec = routes[0]["spec"]
        self.assertEqual(spec["hostnames"], ["magi.example.local"])
        self.assertEqual(spec["parentRefs"], [{"name": "gw", "namespace": "gw", "sectionName": "http"}])
        for rule in spec["rules"]:
            self.assertTrue(rule["backendRefs"], rule)
            for b in rule["backendRefs"]:
                self.assertIn(b["name"], services)
                self.assertNotIn("namespace", b)
        # Without PUBLIC_ROUTE there is no route: the release cannot add one.
        objs, _ = run(VALUES)
        self.assertFalse([o for o in objs if o["kind"] == "HTTPRoute"])

    def test_the_release_applies_only_its_kinds(self):
        for v, objs in self.renders():
            self.assertLessEqual({o["kind"] for o in objs}, RELEASE_KINDS)
            self.assertFalse([o for o in objs if o["kind"] == "Namespace"])

    def test_the_namespace_is_in_base_with_pod_security(self):
        text = render.base({**VALUES, "NAMESPACE": "magi-test"})
        ns = json.loads(text.split("\n---\n")[0])
        self.assertEqual(ns, {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "magi-test", "labels": {
            "pod-security.kubernetes.io/enforce": "baseline",
            "pod-security.kubernetes.io/warn": "restricted",
            "pod-security.kubernetes.io/audit": "restricted"}}})
        # The PostgreSQL cluster and the registry follow.
        self.assertIn("kind: Cluster", text)
        self.assertIn("namespace: magi-test", text)


if __name__ == "__main__":
    unittest.main()
