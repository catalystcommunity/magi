"""Tests of the own token of the apprentice from a linkchain credential
(magi_apprentice/linkchain.py), against a fake linkchain that answers
TokenService/exchange with the CBOR of the linkchain contract, as
lib/authn/tokens/tokenstest does for Go."""
import argparse
import base64
import json
import os
import stat
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock

import fakes  # noqa: F401  (the path of magi_apprentice)

from magi_apprentice import __main__ as cli
from magi_apprentice._clients import linkchain as lc, transport
from magi_apprentice.config import ServiceConfig
from magi_apprentice.linkchain import (AUDIENCE, CREDENTIAL_AUDIENCE, CREDENTIAL_TYPE, Linkchain, LinkchainError,
                                       OwnToken, own_token)

# The bytes of the generated Go codec of linkchain: api.EncodeExchangeRequest
# with subject_token "h.c.s", the credential type, and the audience magi.
GO_REQUEST = ("a36861756469656e6365646d6167696d7375626a6563745f746f6b656e65682e632e73727375626a6563745f746f6b656e5f74"
              "797065782375726e3a6c696e6b636861696e3a746f6b656e2d747970653a63726564656e7469616c")
# api.EncodeExchangeResponse of {token "h.t.s", audience magi, subject
# service:egress, scope [magi:egress], expires_ms 1767225600000}.
GO_RESPONSE = ("a56573636f7065816b6d6167693a65677265737365746f6b656e65682e742e73677375626a6563746e736572766963653a65"
               "67726573736861756469656e6365646d6167696a657870697265735f6d731b0000019b76daa800")

T0 = 1_800_000_000.0
DAY = 24 * 3600.0


def jwt(claims):
    e = lambda b: base64.urlsafe_b64encode(b).rstrip(b"=").decode()
    return e(b'{"alg":"ML-DSA-44","typ":"at+jwt"}') + "." + e(json.dumps(claims).encode()) + ".c2ln"


class Clock:
    def __init__(self, t=T0):
        self.t = t

    def __call__(self):
        return self.t


class FakeLinkchain:
    """A fake linkchain on the loopback address. It decodes the request with
    the codec of the contract and answers with it. It does not sign the
    tokens: the apprentice does not check a signature, linkchain does.
    renews=False: it refuses a renewal with 403 (a service credential)."""

    def __init__(self, test, subject="service:apprentice", renews=True, clock=None):
        self.subject, self.renews, self.clock = subject, renews, clock or Clock()
        self.token_life, self.credential_life = 3600.0, 30 * DAY
        self.valid, self.issued, self.seen, self.renewals = set(), [], [], 0
        self.lock = threading.Lock()
        fake = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                if self.path != "/rpc/TokenService/exchange":
                    return self.fail(404, f"not_found: POST {self.path}")
                try:
                    req = lc.ExchangeRequest.from_cbor(body)
                except (ValueError, KeyError) as e:
                    return self.fail(400, f"invalid request: {e}")
                status, out = fake.answer(req, self.headers.get("Authorization"))
                if status != 200:
                    return self.fail(status, out)
                self.send_response(200)
                self.send_header("Content-Type", "application/cbor")
                self.send_header("Content-Length", str(len(out)))
                self.end_headers()
                self.wfile.write(out)

            def fail(self, code, msg):
                b = json.dumps({"code": code, "message": msg}).encode()
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(b)))
                self.end_headers()
                self.wfile.write(b)

        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        test.addCleanup(self.srv.server_close)
        test.addCleanup(self.srv.shutdown)
        self.url = f"http://127.0.0.1:{self.srv.server_address[1]}"

    def credential(self, iat, exp):
        """A credential that the fake accepts, as an admin mints one."""
        with self.lock:
            return self._mint(iat, exp)

    def _mint(self, iat, exp):
        tok = jwt({"iss": self.url, "sub": self.subject, "aud": CREDENTIAL_AUDIENCE, "iat": int(iat), "exp": int(exp),
                   "jti": str(len(self.valid) + 1)})
        self.valid.add(tok)
        return tok

    def write_credential(self, d, iat, exp):
        path = os.path.join(d, "credential")
        with open(path, "w") as f:
            f.write(self.credential(iat, exp) + "\n")
        os.chmod(path, 0o600)
        return path

    def answer(self, req, authorization):
        with self.lock:
            self.seen.append((req.subject_token, req.audience, authorization))
            if req.subject_token_type != CREDENTIAL_TYPE or req.subject_token not in self.valid:
                return 401, "invalid_token: the credential is not valid"
            now = self.clock()
            if req.audience == CREDENTIAL_AUDIENCE:
                if not self.renews:
                    return 403, "subject_not_permitted: a service credential does not renew"
                exp = now + self.credential_life
                self.renewals += 1
                r = lc.ExchangeResponse(token=self._mint(now, exp), audience=req.audience, subject=self.subject,
                                        scope=[], expires_ms=int(exp * 1000))
            else:
                exp = now + self.token_life
                tok = jwt({"iss": self.url, "sub": self.subject, "aud": req.audience, "iat": int(now), "exp": int(exp),
                           "jti": f"t{len(self.issued) + 1}"})
                self.issued.append(tok)
                r = lc.ExchangeResponse(token=tok, audience=req.audience, subject=self.subject, scope=["magi:apprentice"],
                                        expires_ms=int(exp * 1000))
            return 200, r.to_cbor()


def read(path):
    with open(path) as f:
        return f.read()


class CodecTest(unittest.TestCase):
    def test_codec_is_the_codec_of_linkchain(self):
        req = lc.ExchangeRequest(subject_token="h.c.s", subject_token_type=CREDENTIAL_TYPE, audience=AUDIENCE)
        self.assertEqual(req.to_cbor().hex(), GO_REQUEST)
        r = lc.ExchangeResponse.from_cbor(bytes.fromhex(GO_RESPONSE))
        self.assertEqual((r.token, r.audience, r.subject, r.scope, r.expires_ms),
                         ("h.t.s", "magi", "service:egress", ["magi:egress"], 1767225600000))
        self.assertEqual(r.to_cbor().hex(), GO_RESPONSE)


class LinkchainTest(unittest.TestCase):
    def setUp(self):
        d = tempfile.TemporaryDirectory()
        self.addCleanup(d.cleanup)
        self.dir = d.name

    def start(self, renews=True, life=30 * DAY):
        self.clock = Clock()
        self.fake = FakeLinkchain(self, renews=renews, clock=self.clock)
        self.path = self.fake.write_credential(self.dir, T0, T0 + life)
        return Linkchain(self.fake.url, self.path, now=self.clock)

    def test_exchange_and_cache(self):
        l = self.start()
        cred = read(self.path).strip()
        t1 = l.token()
        self.assertEqual(self.fake.issued, [t1])
        # The exchange has no bearer token: the credential is the proof.
        self.assertEqual(self.fake.seen, [(cred, AUDIENCE, None)])
        # Kept until 2/3 of its life (40 of 60 minutes).
        self.clock.t += 39 * 60
        self.assertEqual(l.token(), t1)
        self.assertEqual(len(self.fake.seen), 1)
        self.clock.t += 60
        t2 = l.token()
        self.assertNotEqual(t2, t1)
        self.assertEqual(self.fake.issued, [t1, t2])
        # The credential is not due: no renewal, and the file is the same.
        self.assertEqual(self.fake.renewals, 0)
        self.assertEqual(read(self.path).strip(), cred)

    def test_renewal_writes_the_file(self):
        l = self.start()
        old = read(self.path).strip()
        self.clock.t = T0 + 20 * DAY
        l.token()
        self.assertEqual(self.fake.renewals, 1)
        new = read(self.path)
        self.assertTrue(new.endswith("\n"))
        new = new.strip()
        self.assertNotEqual(new, old)
        self.assertEqual(stat.S_IMODE(os.stat(self.path).st_mode), 0o600)
        self.assertEqual(os.listdir(self.dir), ["credential"], "no temporary file stays")
        self.assertEqual(self.fake.seen, [(old, CREDENTIAL_AUDIENCE, None), (new, AUDIENCE, None)])
        self.assertEqual(l.credential(), new)
        # A new start reads the renewed credential.
        Linkchain(self.fake.url, self.path, now=self.clock)

    def test_renewal_writes_mode_600_with_any_umask(self):
        l = self.start()
        os.chmod(self.path, 0o644)
        self.clock.t = T0 + 20 * DAY
        old = os.umask(0)
        try:
            l.credential()
        finally:
            os.umask(old)
        self.assertEqual(stat.S_IMODE(os.stat(self.path).st_mode), 0o600)

    def test_refused_renewal_keeps_the_credential(self):
        l = self.start(renews=False)
        cred = read(self.path).strip()
        renewals = lambda: sum(1 for s in self.fake.seen if s[1] == CREDENTIAL_AUDIENCE)
        self.clock.t = T0 + 21 * DAY
        l.token()
        self.assertEqual(renewals(), 1)
        self.assertEqual(read(self.path).strip(), cred)
        # The next try only after REFUSED_RETRY (an hour).
        self.clock.t += 59 * 60
        self.assertEqual(l.credential(), cred)
        self.assertEqual(renewals(), 1)
        self.clock.t += 60
        self.assertEqual(l.credential(), cred)
        self.assertEqual(renewals(), 2)

    def test_refused_exchange_is_a_clear_error(self):
        self.clock = Clock()
        self.fake = FakeLinkchain(self, clock=self.clock)
        # A credential of the right form that this linkchain did not mint.
        other = FakeLinkchain(self, clock=self.clock)
        path = other.write_credential(self.dir, T0, T0 + 30 * DAY)
        l = Linkchain(self.fake.url, path, now=self.clock)
        with self.assertRaises(LinkchainError) as e:
            l.token()
        self.assertEqual(str(e.exception),
                         "token of magi: linkchain refused the exchange: 401: invalid_token: the credential is not valid")
        self.assertEqual(len(self.fake.seen), 1)
        self.assertEqual(self.fake.issued, [])

    def test_expired_credential(self):
        l = self.start(renews=False, life=DAY)
        self.clock.t = T0 + DAY
        with self.assertRaises(LinkchainError) as e:
            l.token()
        self.assertTrue(str(e.exception).startswith(
            "the linkchain credential expired, and its renewal failed: linkchain refused the exchange: 403"), e.exception)
        self.assertEqual(self.fake.issued, [])

    def test_a_magi1_token_never_goes_to_linkchain(self):
        self.fake = FakeLinkchain(self)
        path = os.path.join(self.dir, "credential")
        claims = base64.urlsafe_b64encode(b'{"sub":"service:apprentice","iat":1800000000,"exp":1900000000}').decode()
        with open(path, "w") as f:
            f.write(f"magi1.{claims}.c2ln\n")
        with self.assertRaises(LinkchainError) as e:
            Linkchain(self.fake.url, path)
        self.assertIn("it has a magi1 token, not a linkchain credential", str(e.exception))
        self.assertEqual(self.fake.seen, [])

    def test_start_errors(self):
        with self.assertRaises(LinkchainError) as e:
            Linkchain("https://linkchain.example.local", os.path.join(self.dir, "none"))
        self.assertTrue(str(e.exception).startswith("linkchain credential file "), e.exception)
        self.assertIn("No such file", str(e.exception))
        bad = os.path.join(self.dir, "bad")
        with open(bad, "w") as f:
            f.write("not-a-token\n")
        with self.assertRaises(LinkchainError) as e:
            Linkchain("https://linkchain.example.local", bad)
        self.assertTrue(str(e.exception).endswith("not a token (want 3 parts)"), e.exception)
        fake = FakeLinkchain(self)
        good = fake.write_credential(self.dir, T0, T0 + DAY)
        for url, want in [("http://linkchain.example.local", "is not https"),
                          ("linkchain.example.local", "is not an absolute URL"),
                          ("https://u@linkchain.example.local", "is not an absolute URL"),
                          ("https://linkchain.example.local/?a=b", "is not an absolute URL")]:
            with self.assertRaises(LinkchainError) as e:
                Linkchain(url, good)
            self.assertIn(want, str(e.exception), url)
        for url in ["https://linkchain.example.local", "http://127.0.0.1:1", "http://localhost:1", "http://[::1]:1"]:
            Linkchain(url, good)


class MagiServer:
    """A fake service of Magi that keeps the Authorization header of each call."""

    def __init__(self, test):
        self.auth = []
        srv = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                self.rfile.read(int(self.headers.get("Content-Length", 0)))
                srv.auth.append(self.headers.get("Authorization"))
                self.send_response(200)
                self.send_header("Content-Length", "1")
                self.end_headers()
                self.wfile.write(b"\xa0")

        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        test.addCleanup(self.srv.server_close)
        test.addCleanup(self.srv.shutdown)
        self.url = f"http://127.0.0.1:{self.srv.server_address[1]}"


class OwnTokenTest(unittest.TestCase):
    def setUp(self):
        d = tempfile.TemporaryDirectory()
        self.addCleanup(d.cleanup)
        self.dir = d.name
        self.token_file = os.path.join(self.dir, "token")
        with open(self.token_file, "w") as f:
            f.write("loopback-secret\n")

    def test_magi_gets_only_the_access_token(self):
        fake = FakeLinkchain(self)
        cred_file = fake.write_credential(self.dir, T0, T0 + 30 * DAY)
        cred = read(cred_file).strip()
        fake.clock.t = T0
        tok = own_token(self.token_file, fake.url, cred_file, now=fake.clock)
        magi = MagiServer(self)
        t = transport(magi.url, tok)
        t.call("WorkflowService", "claim", b"\xa0")
        t.call("WorkflowService", "claim", b"\xa0")
        self.assertEqual(len(fake.issued), 1, "the second call uses the kept token")
        self.assertEqual(magi.auth, ["Bearer " + fake.issued[0]] * 2)
        # linkchain gets only the credential, never the secret of the file.
        self.assertEqual(fake.seen, [(cred, AUDIENCE, None)])
        self.assertEqual(tok.secrets(), (fake.issued[0], cred))

    def test_linkchain_wins_over_the_token_file(self):
        fake = FakeLinkchain(self)
        cred_file = fake.write_credential(self.dir, T0, T0 + 30 * DAY)
        tok = own_token(self.token_file, fake.url, cred_file)
        self.assertIsNotNone(tok.linkchain)
        self.assertIsNone(tok.token_file)

    def test_token_file_without_linkchain(self):
        # On a runner, the file has the loopback secret of the runner.
        tok = own_token(self.token_file)
        self.assertIsNone(tok.linkchain)
        self.assertEqual(tok(), "loopback-secret")
        self.assertEqual(tok.secrets(), ("loopback-secret",))
        self.assertIsNone(own_token(None)())

    def test_a_magi1_token_file_is_no_token(self):
        with open(self.token_file, "w") as f:
            f.write("magi1.payload.sig\n")
        with self.assertLogs(level="ERROR") as logs:
            self.assertIsNone(own_token(self.token_file)())
        self.assertIn("magi1 tokens are removed", logs.output[0])

    def test_the_worker_needs_linkchain(self):
        env = {"MAGI_LINKCHAIN_URL": "", "MAGI_LINKCHAIN_CREDENTIAL_FILE": "",
               "MAGI_TOKEN_FILE": self.token_file, "MAGI_WORKFLOW_URL": "http://workflow.example.local",
               "MAGI_EXECUTION_URL": "http://execution.example.local"}
        with mock.patch.dict(os.environ, env):
            with self.assertRaises(SystemExit) as e:
                cli.cmd_worker(argparse.Namespace(queue=None, max_tasks=0))
        self.assertEqual(e.exception.code, "magi_apprentice: the worker needs a linkchain credential: "
                         "set MAGI_LINKCHAIN_URL and MAGI_LINKCHAIN_CREDENTIAL_FILE")

    def test_no_token_from_linkchain_is_no_bearer(self):
        fake = FakeLinkchain(self)
        other = FakeLinkchain(self)
        tok = own_token(None, fake.url, other.write_credential(self.dir, T0, T0 + 30 * DAY), now=Clock())
        with self.assertLogs(level="ERROR") as logs:
            self.assertIsNone(tok())
        self.assertIn("own token: token of magi: linkchain refused the exchange: 401", logs.output[0])

    def test_half_configuration_fails(self):
        for url, f in [("https://linkchain.example.local", ""), ("", "/etc/magi/linkchain/credential")]:
            with self.assertRaises(LinkchainError) as e:
                own_token(self.token_file, url, f)
            self.assertEqual(str(e.exception),
                             "linkchain credential: set both MAGI_LINKCHAIN_URL and MAGI_LINKCHAIN_CREDENTIAL_FILE, "
                             f"or neither (MAGI_LINKCHAIN_URL={url!r}, MAGI_LINKCHAIN_CREDENTIAL_FILE={f!r})")

    def test_half_configuration_stops_the_start(self):
        env = {"MAGI_LINKCHAIN_URL": "https://linkchain.example.local", "MAGI_LINKCHAIN_CREDENTIAL_FILE": "",
               "MAGI_TOKEN_FILE": self.token_file, "MAGI_WORKFLOW_URL": "http://workflow.example.local",
               "MAGI_EXECUTION_URL": "http://execution.example.local"}
        with mock.patch.dict(os.environ, env):
            sc = ServiceConfig.from_env()
            self.assertEqual((sc.linkchain_url, sc.credential_file), ("https://linkchain.example.local", ""))
            with self.assertRaises(SystemExit) as e:
                cli.cmd_worker(argparse.Namespace(queue=None, max_tasks=0))
        self.assertTrue(str(e.exception.code).startswith(
            "magi_apprentice: linkchain credential: set both MAGI_LINKCHAIN_URL and MAGI_LINKCHAIN_CREDENTIAL_FILE"),
            e.exception.code)

    def test_a_bad_credential_file_stops_the_start(self):
        with self.assertRaises(LinkchainError) as e:
            own_token(None, "https://linkchain.example.local", os.path.join(self.dir, "none"))
        self.assertTrue(str(e.exception).startswith(
            "linkchain credential (MAGI_LINKCHAIN_URL, MAGI_LINKCHAIN_CREDENTIAL_FILE): linkchain credential file "),
            e.exception)

    def test_own_token_is_an_own_token(self):
        self.assertIsInstance(own_token(None), OwnToken)


if __name__ == "__main__":
    unittest.main()
