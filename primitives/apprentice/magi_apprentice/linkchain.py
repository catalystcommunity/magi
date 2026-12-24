"""The tokens of the apprentice for its calls to Magi, from a linkchain
credential.

This is the behavior of the linkchain form of the Go programs
(lib/authn/tokens, Linkchain, with
github.com/catalystcommunity/linkchain/tokensource):

- The credential (a token of the audience linkchain) is in a file. At 2/3 of
  its life, the apprentice renews it with an exchange to linkchain, and
  writes the new credential to the file atomically, with mode 600.
- A token of the audience magi comes from an exchange of the credential.
  The apprentice keeps it, and gets a new one at 2/3 of its life, before it
  expires.
- A refused renewal (a service credential does not renew) is tried again
  after REFUSED_RETRY, another failure after FAILED_RETRY. The current
  credential stays in use until it expires.

The call is TokenService/exchange of the linkchain contract
(contracts/linkchain.csil) with the generated client magi_linkchain and the
CBOR transport of the calls to Magi (magi_rpc.HttpTransport). The exchange
has no bearer token: the credential is the proof. Only the token of the
audience magi goes to Magi.

The magi1 tokens are removed (lib/authn/README.md): a magi1 token in the
credential file stops the start, so a magi1 token never goes to linkchain.
"""
from __future__ import annotations

import base64
import json
import logging
import os
import tempfile
import threading
import time
import urllib.parse
from dataclasses import dataclass
from typing import Callable

from ._clients import HttpTransport, RpcError, linkchain as lc

# The environment variables of the linkchain form, the same as the Go
# programs (tokens.EnvLinkchainURL, tokens.EnvLinkchainCredentialFile).
ENV_URL = "MAGI_LINKCHAIN_URL"
ENV_CREDENTIAL_FILE = "MAGI_LINKCHAIN_CREDENTIAL_FILE"
AUDIENCE = "magi"
# The audience of a credential. An exchange for it is a renewal.
CREDENTIAL_AUDIENCE = "linkchain"
CREDENTIAL_TYPE = "urn:linkchain:token-type:credential"
# Seconds (tokensource.RefusedRetry, FailedRetry, CallTimeout).
REFUSED_RETRY = 3600.0
FAILED_RETRY = 60.0
CALL_TIMEOUT = 30.0
MAGI1_PREFIX = "magi1."


class LinkchainError(Exception):
    """The apprentice has no token from linkchain."""


class CallError(Exception):
    """One exchange failed. refused: linkchain refused the request, so a
    second try soon gets the same answer."""

    def __init__(self, message: str, refused: bool = False):
        super().__init__(message)
        self.refused = refused


@dataclass
class _Held:
    token: str
    start: float
    exp: float

    def due(self, now: float) -> bool:
        """At or after 2/3 of the life."""
        return now >= self.start + (self.exp - self.start) * 2 / 3


def check_url(base: str) -> None:
    """The URL must be absolute with a host, and https. Only a test can use
    http with a loopback host."""
    u = urllib.parse.urlsplit(base)
    if not u.scheme or not u.hostname or "@" in u.netloc or u.query or u.fragment:
        raise LinkchainError(f"linkchain URL {base!r} is not an absolute URL with a host")
    if u.scheme == "https" or (u.scheme == "http" and u.hostname.lower() in ("127.0.0.1", "::1", "localhost")):
        return
    raise LinkchainError(f"linkchain URL {base!r} is not https (http only for 127.0.0.1 or localhost)")


def parse_credential(tok: str) -> _Held:
    """Reads iat and exp of a credential. The apprentice does not check the
    signature: linkchain checks it at each exchange."""
    if tok.startswith(MAGI1_PREFIX):
        raise ValueError("it has a magi1 token, not a linkchain credential. A magi1 token never goes to "
                         "linkchain: put a linkchain credential in the file")
    parts = tok.split(".")
    if len(parts) != 3:
        raise ValueError("not a token (want 3 parts)")
    try:
        claims = json.loads(base64.urlsafe_b64decode(parts[1] + "=" * (-len(parts[1]) % 4)))
    except (ValueError, TypeError) as e:
        raise ValueError(f"token claims: {e}") from None
    iat, exp = (claims.get("iat"), claims.get("exp")) if isinstance(claims, dict) else (None, None)
    if not all(isinstance(x, int) and not isinstance(x, bool) for x in (iat, exp)) or exp <= iat:
        raise ValueError("the token has no iat and exp with exp after iat")
    return _Held(tok, float(iat), float(exp))


def write_atomic(path: str, data: bytes) -> None:
    """Writes data to a new file of mode 600 in the directory of path, and
    renames it to path: a reader sees the old file or the new one, never a
    part."""
    d = os.path.dirname(path) or "."
    fd, tmp = tempfile.mkstemp(dir=d, prefix=f".{os.path.basename(path)}.tmp-")
    try:
        with os.fdopen(fd, "wb") as f:
            # mkstemp makes mode 600; fchmod makes it exact for any umask.
            os.fchmod(f.fileno(), 0o600)
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


class Linkchain:
    """Gives the tokens of the audience magi from a linkchain credential. It
    is safe for concurrent use: one exchange at a time."""

    def __init__(self, base_url: str, credential_file: str, *, now: Callable[[], float] = time.time,
                 transport=None):
        """It reads the credential file now: a file that is not there, that
        has no credential, or that has a magi1 token is an error."""
        check_url(base_url)
        self.path = credential_file
        self._now = now
        try:
            with open(credential_file) as f:
                self._cred = parse_credential(f.read().strip())
        except (OSError, ValueError) as e:
            raise LinkchainError(f"linkchain credential file {credential_file}: {e}") from None
        self._client = lc.TokenClient(transport or HttpTransport(base_url, token=None, timeout=CALL_TIMEOUT))
        self._renew_after = 0.0
        self._token: _Held | None = None
        self._lock = threading.Lock()

    def token(self) -> str:
        """A token of the audience magi. It is kept until 2/3 of its life.
        When a new one fails, the kept token is used while it is still valid."""
        with self._lock:
            now = self._now()
            kept = self._token
            if kept and not kept.due(now):
                return kept.token
            try:
                return self._new_token(now)
            except LinkchainError:
                if kept and now < kept.exp:
                    return kept.token
                raise

    def credential(self) -> str:
        """The credential, renewed first when 2/3 of its life has passed."""
        with self._lock:
            return self._credential()

    def _new_token(self, now: float) -> str:
        cred = self._credential()
        try:
            r = self._exchange(cred, AUDIENCE)
        except CallError as e:
            raise LinkchainError(f"token of {AUDIENCE}: {e}") from None
        exp = r.expires_ms / 1000
        if exp <= now:
            raise LinkchainError(f"token of {AUDIENCE}: linkchain gave a token that expires at once")
        if r.token.startswith(MAGI1_PREFIX) or r.token == cred:
            raise LinkchainError(f"token of {AUDIENCE}: linkchain gave no access token")
        self._token = _Held(r.token, now, exp)
        return r.token

    def _credential(self) -> str:
        now = self._now()
        c = self._cred
        if now < self._renew_after or not c.due(now):
            if now >= c.exp:
                raise LinkchainError(f"the linkchain credential expired at Unix time {int(c.exp)}")
            return c.token
        try:
            self._renew()
        except CallError as e:
            self._renew_after = now + (REFUSED_RETRY if e.refused else FAILED_RETRY)
            if now < c.exp:
                return c.token
            raise LinkchainError(f"the linkchain credential expired, and its renewal failed: {e}") from None
        self._renew_after = 0.0
        return self._cred.token

    def _renew(self) -> None:
        """Exchanges the credential for a new one, and writes it to the file
        before it uses it."""
        r = self._exchange(self._cred.token, CREDENTIAL_AUDIENCE)
        try:
            h = parse_credential(r.token)
        except ValueError as e:
            raise CallError(f"linkchain: renewal: {e}") from None
        try:
            write_atomic(self.path, (r.token + "\n").encode())
        except OSError as e:
            raise CallError(f"linkchain: write the credential file {self.path}: {e}") from None
        self._cred = h

    def _exchange(self, subject_token: str, audience: str):
        req = lc.ExchangeRequest(subject_token=subject_token, subject_token_type=CREDENTIAL_TYPE, audience=audience)
        try:
            return self._client.exchange(req)
        except RpcError as e:
            raise CallError(f"linkchain refused the exchange: {e.code}: {e.message}",
                            refused=400 <= e.code < 500 and e.code != 429) from None
        except (OSError, ValueError, KeyError, TypeError) as e:
            raise CallError(f"linkchain: {e}") from None

    def current_credential(self) -> str:
        """The credential in use now, with no call to linkchain."""
        with self._lock:
            return self._cred.token


class OwnToken:
    """The bearer token of the apprentice for Magi. Call it at each call to
    Magi, so that a renewed token is used without a restart. It has one of
    two forms: a linkchain credential (linkchain; the worker of a cluster),
    or a file with the bearer secret of the loopback execution API of a
    runner (token_file; `run` on a runner), which it reads at each call. A
    magi1 token in the file is no token: magi1 tokens are removed."""

    def __init__(self, token_file: str | None = None, linkchain: Linkchain | None = None):
        self.token_file = token_file
        self.linkchain = linkchain

    def __call__(self) -> str | None:
        """The token, or None: the call then fails with 401, and the log
        tells why."""
        if self.linkchain:
            try:
                return self.linkchain.token()
            except LinkchainError as e:
                logging.error("own token: %s", e)
                return None
        if not self.token_file:
            return None
        try:
            with open(self.token_file) as f:
                tok = f.read().strip() or None
        except OSError:
            return None
        if tok and tok.startswith(MAGI1_PREFIX):
            logging.error("own token: %s has a magi1 token; magi1 tokens are removed", self.token_file)
            return None
        return tok

    def secrets(self) -> tuple[str | None, ...]:
        """The values that a transcript must not show: the token, and the
        linkchain credential."""
        if self.linkchain:
            return self(), self.linkchain.current_credential()
        return (self(),)


def own_token(token_file: str | None, linkchain_url: str = "", credential_file: str = "",
              **opts) -> OwnToken:
    """The linkchain form when linkchain_url and credential_file are set,
    else the token file (the loopback secret of a runner). Only one of the
    two linkchain values, or a credential file that cannot be read, is a
    LinkchainError: the apprentice does not start. opts go to Linkchain
    (tests: a clock)."""
    if linkchain_url and credential_file:
        try:
            return OwnToken(linkchain=Linkchain(linkchain_url, credential_file, **opts))
        except LinkchainError as e:
            raise LinkchainError(f"linkchain credential ({ENV_URL}, {ENV_CREDENTIAL_FILE}): {e}") from None
    if linkchain_url or credential_file:
        raise LinkchainError(f"linkchain credential: set both {ENV_URL} and {ENV_CREDENTIAL_FILE}, or neither "
                             f"({ENV_URL}={linkchain_url!r}, {ENV_CREDENTIAL_FILE}={credential_file!r})")
    return OwnToken(token_file=token_file)
