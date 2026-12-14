"""OpenAI-compatible Chat Completions adapter with tool calling.

Works with llama.cpp llama-server (--jinja) and hosted providers that speak
the same API. Only configuration differs.
"""
from __future__ import annotations

import http.client
import json
import random
import re
import socket
import time
import urllib.error
import urllib.request
import uuid
from dataclasses import dataclass, field
from typing import Any, Callable, Protocol

from .config import ModelConfig

# 520-524: Cloudflare in front of a provider (524: the origin sent nothing for 100 s).
RETRY_STATUS = {408, 409, 425, 429, 500, 502, 503, 504, 520, 521, 522, 523, 524}

# A local inference host stops its engine while the machine is busy (the owner
# uses the GPU, or a compiler runs) and answers 503 with one of these error
# types. That answer is a wait, not a failure: the host serves again when its
# engine is back.
BUSY_TYPES = {"host_busy", "warming"}
BUSY_WAIT_DEFAULT_S = 30.0
BUSY_WAIT_MAX_S = 120.0

# The model is away: a gateway answers in its place, or the connection does
# not open. Magi and the inference hosts start again in normal operation (a
# release, an update), and a task must not stop for that. This is a wait
# too, with its own limit (away_wait_s). A call that got to the model and
# then failed (a timeout, an answer that stopped, a 500, the 504 and 524 of
# a gateway that waited for the model) is not this case: it uses the
# retries.
AWAY_STATUS = {502, 503, 521, 522, 523}
AWAY_WAIT_MAX_S = 30.0
AWAY_REASON = "not reachable"


def away_error(e: BaseException) -> bool:
    """True when the connection to the model did not open or was refused:
    the request did not get to a model."""
    reason = getattr(e, "reason", None)
    for x in (e, reason):
        if isinstance(x, (socket.timeout, TimeoutError)):
            return False
    if isinstance(e, ConnectionError) or isinstance(reason, (ConnectionError, socket.gaierror)):
        return True
    return isinstance(reason, OSError)


def busy_reason(code: int, body: str) -> str | None:
    """The busy error type of a 503 answer, or None when the answer does not
    say that the host is busy."""
    if code != 503:
        return None
    try:
        etype = json.loads(body)["error"]["type"]
    except (ValueError, KeyError, TypeError):
        return None
    return etype if etype in BUSY_TYPES else None


class ModelError(Exception):
    """A model call that failed. kind says what the caller can do:
    "budget" (the account has no money or quota left: a retry cannot work),
    "unavailable" (the endpoint did not answer in the retries: try later),
    or "error" (anything else)."""

    def __init__(self, message: str, kind: str = "error"):
        super().__init__(message)
        self.kind = kind


# Answers that say the account is out of money or quota. A provider sends
# them as 402 or as 429; a 429 for a short rate limit does not match.
BUDGET_TYPES = {"BudgetLimitError", "insufficient_quota", "insufficient_balance", "billing_hard_limit_reached"}


def budget_error(code: int, body: str) -> bool:
    """Whether an error answer says that the money or the quota is used up."""
    if code == 402:
        return True
    if code != 429:
        return False
    try:
        err = json.loads(body).get("error") or {}
    except (ValueError, AttributeError):
        return False
    if not isinstance(err, dict):
        return False
    return err.get("type") in BUDGET_TYPES or err.get("code") in BUDGET_TYPES


# Thinking models send their reasoning next to the content. Providers do not
# agree on the field name, so both are read.
REASONING_FIELDS = ("reasoning_content", "reasoning")

# The fields of an assistant message and of a tool call that this client
# reads. A provider can send more, and it can need them back: Gemini puts the
# thought signature of a tool call in "extra_content", and it refuses the next
# request (400 "Function call is missing a thought_signature") when the call
# comes back without it. The other fields go back unchanged.
MESSAGE_FIELDS = {"role", "content", "tool_calls", *REASONING_FIELDS}
TOOL_CALL_FIELDS = {"index", "id", "type", "function"}


# The JSON Schema keywords whose value is a list. Gemini refuses a null list
# in a tool schema with 400 "value at top-level must be a list" (seen on
# 2026-12-13 with "required": null).
SCHEMA_LISTS = {"required", "enum", "anyOf", "oneOf", "allOf"}


def no_null_lists(v: Any) -> Any:
    """A copy of v in which each null value of SCHEMA_LISTS is an empty
    list, at each depth. A copy: the tool specs are shared."""
    if isinstance(v, dict):
        return {k: [] if x is None and k in SCHEMA_LISTS else no_null_lists(x) for k, x in v.items()}
    if isinstance(v, list):
        return [no_null_lists(x) for x in v]
    return v


def unknown_fields(d: dict, known: set[str]) -> dict:
    """The fields of d that are not in known. A null field holds nothing to
    send back, and OpenAI-style answers have many ("refusal": null)."""
    return {k: v for k, v in d.items() if k not in known and v is not None}


@dataclass
class ToolCall:
    id: str
    name: str
    arguments: str  # JSON text, as the model produced it
    # The fields of the call that this client does not know, for example
    # "extra_content" (unknown_fields). They go back unchanged.
    extra: dict = field(default_factory=dict)


@dataclass
class Reply:
    content: str
    tool_calls: list[ToolCall]
    finish_reason: str = ""
    usage: dict = field(default_factory=dict)
    raw: dict = field(default_factory=dict)
    # The reasoning text of a thinking model, when the provider sends one. It
    # is evidence for the transcript only: message() leaves it out, so the
    # next request does not carry it.
    reasoning: str = ""
    # The fields of the assistant message that this client does not know
    # (unknown_fields). message() sends them back unchanged.
    extra: dict = field(default_factory=dict)

    def message(self) -> dict:
        """The assistant message to append to the conversation."""
        m: dict[str, Any] = {**self.extra, "role": "assistant", "content": self.content or ""}
        if self.tool_calls:
            m["tool_calls"] = [
                {**c.extra, "id": c.id, "type": "function",
                 "function": {"name": c.name, "arguments": _history_args(c.arguments)}}
                for c in self.tool_calls]
        return m


def _history_args(arguments: str) -> str:
    """Providers refuse a history with tool arguments that are not JSON. The
    tool result still reports the original error to the model."""
    try:
        json.loads(arguments)
        return arguments
    except ValueError:
        return "{}"


class Model(Protocol):
    def complete(self, messages: list[dict], tools: list[dict]) -> Reply: ...


# Some servers leave tool calls in the text when their parser misses them.
_XML_CALL = re.compile(r"<tool_call>\s*<function=([\w.-]+)>(.*?)</function>\s*</tool_call>", re.S)
_XML_PARAM = re.compile(r"<parameter=([\w.-]+)>\n?(.*?)\n?</parameter>", re.S)
_JSON_CALL = re.compile(r"<tool_call>\s*(\{.*?\})\s*</tool_call>", re.S)


def parse_text_tool_calls(text: str) -> tuple[str, list[ToolCall]]:
    calls: list[ToolCall] = []
    for name, body in _XML_CALL.findall(text):
        args = {k: v for k, v in _XML_PARAM.findall(body)}
        calls.append(ToolCall(_new_id(), name, json.dumps(args)))
    if not calls:
        for blob in _JSON_CALL.findall(text):
            try:
                d = json.loads(blob)
                a = d.get("arguments", {})
                calls.append(ToolCall(_new_id(), str(d["name"]),
                                      a if isinstance(a, str) else json.dumps(a)))
            except (ValueError, KeyError, TypeError):
                continue
    if calls:
        text = _JSON_CALL.sub("", _XML_CALL.sub("", text)).strip()
    return text, calls


def _new_id() -> str:
    return "call_" + uuid.uuid4().hex[:16]


class CallTimeout(Exception):
    """A streamed answer took more than timeout_s in total."""


def set_read_timeout(resp, seconds: float) -> None:
    """Sets the socket timeout of an open urllib response (http.client)."""
    try:
        resp.fp.raw._sock.settimeout(seconds)
    except AttributeError:
        pass  # not a socket response (tests)


def _json(body: bytes) -> Any:
    """Parse one JSON body. A body that does not parse shows its start in the
    error, so the evidence says what the host sent. Only printable characters
    go in: a host can answer with HTML or binary."""
    try:
        return json.loads(body)
    except ValueError as e:
        head = "".join(c for c in body.decode("utf-8", "replace")[:200] if c.isprintable())
        raise ValueError(f"{e}: {head}") from None


def read_answer(resp, deadline: float) -> dict:
    """The answer as one Chat Completions object. A streamed answer
    ("data: ..." lines) is joined; a plain JSON answer (a provider that does
    not stream) is read as it is."""
    first = resp.readline()
    while first and not first.strip():
        first = resp.readline()
    if not first.startswith(b"data:"):
        return _json(first + resp.read())
    content: list[str] = []
    reasoning: list[str] = []
    calls: dict[int, dict] = {}
    extra: dict = {}  # the unknown fields of the message (unknown_fields)
    out: dict = {"choices": [{"message": {}, "finish_reason": ""}]}
    line = first
    while line:
        if time.monotonic() > deadline:
            raise CallTimeout("the answer took too long")
        line = line.strip()
        if line.startswith(b"data:"):
            data = line[5:].strip()
            if data == b"[DONE]":
                break
            ev = _json(data)
            if ev.get("usage"):
                out["usage"] = ev["usage"]
            for ch in ev.get("choices") or []:
                d = ch.get("delta") or {}
                if d.get("content"):
                    content.append(d["content"])
                for name in REASONING_FIELDS:
                    if d.get(name):
                        reasoning.append(d[name])
                extra.update(unknown_fields(d, MESSAGE_FIELDS))
                for tc in d.get("tool_calls") or []:
                    c = calls.setdefault(tc.get("index", len(calls)), {"id": "", "name": "", "arguments": "", "extra": {}})
                    c["id"] = tc.get("id") or c["id"]
                    fn = tc.get("function") or {}
                    c["name"] += fn.get("name") or ""
                    c["arguments"] += fn.get("arguments") or ""
                    c["extra"].update(unknown_fields(tc, TOOL_CALL_FIELDS))
                if ch.get("finish_reason"):
                    out["choices"][0]["finish_reason"] = ch["finish_reason"]
        line = resp.readline()
    msg = out["choices"][0]["message"]
    msg.update(extra)
    msg["role"], msg["content"] = "assistant", "".join(content)
    if reasoning:
        msg["reasoning_content"] = "".join(reasoning)
    if calls:
        msg["tool_calls"] = [{**c["extra"], "id": c["id"], "type": "function",
                              "function": {"name": c["name"], "arguments": c["arguments"]}}
                             for _, c in sorted(calls.items())]
    return out


class ChatModel:
    """Chat Completions client using urllib only."""

    def __init__(self, cfg: ModelConfig, sleep: Callable[[float], None] = time.sleep,
                 opener: Callable[..., Any] = urllib.request.urlopen,
                 on_wait: Callable[[float, str], None] | None = None):
        self.cfg = cfg
        self._sleep = sleep
        self._open = opener
        self.on_wait = on_wait

    def complete(self, messages: list[dict], tools: list[dict]) -> Reply:
        body: dict[str, Any] = {"model": self.cfg.name, "messages": messages,
                                "max_tokens": self.cfg.max_tokens}
        if tools:
            body["tools"] = no_null_lists(tools)
            body["tool_choice"] = "auto"
        if self.cfg.temperature is not None:
            body["temperature"] = self.cfg.temperature
        if self.cfg.stream:
            body["stream"] = True
            body["stream_options"] = {"include_usage": True}
        body.update(self.cfg.extra)
        data = self._post(json.dumps(body).encode())
        return self._parse(data)

    def _post(self, payload: bytes) -> dict:
        url = self.cfg.base_url.rstrip("/") + "/chat/completions"
        last = ""
        attempt = 0
        waited = 0.0  # seconds spent waiting for a busy host in this call
        away = 0.0  # seconds spent waiting for a model that is not reachable
        away_tries = 0
        while True:
            is_away, away_for = False, 0.0
            req = urllib.request.Request(url, data=payload, method="POST",
                                         headers={"Content-Type": "application/json",
                                                  # Some providers block the default urllib agent.
                                                  "User-Agent": "magi-apprentice/1"})
            if self.cfg.api_key:
                req.add_header("Authorization", "Bearer " + self.cfg.api_key)
            delay = min(30.0, 1.5 * 2 ** attempt) * (0.5 + random.random() / 2)
            try:
                # The socket timeout is first_s until the answer starts,
                # then idle_s for each read of a streamed answer.
                with self._open(req, timeout=self.cfg.first_s if self.cfg.stream else self.cfg.timeout_s) as resp:
                    if self.cfg.stream:
                        set_read_timeout(resp, self.cfg.idle_s)
                    return read_answer(resp, time.monotonic() + self.cfg.timeout_s)
            except urllib.error.HTTPError as e:
                detail = e.read()[:500].decode("utf-8", "replace")
                last = f"HTTP {e.code}: {detail}"
                if budget_error(e.code, detail):
                    raise ModelError(last, kind="budget") from None
                if e.code not in RETRY_STATUS:
                    raise ModelError(last) from None
                ra = e.headers.get("Retry-After") if e.headers else None
                reason = busy_reason(e.code, detail)
                if reason:
                    # A busy host is a wait, not a failure. The wait does not
                    # use up the retries; the busy budget is its only limit.
                    # Retry-After 0 would loop for ever, so it waits the default.
                    wait = (min(BUSY_WAIT_MAX_S, float(ra))
                            if ra and ra.isdigit() and float(ra) > 0 else BUSY_WAIT_DEFAULT_S)
                    if waited + wait > self.cfg.busy_wait_s:
                        raise ModelError(f"the inference host was busy for {int(waited)} s "
                                         f"(the limit is {int(self.cfg.busy_wait_s)} s): {last}",
                                         kind="unavailable") from None
                    waited += wait
                    if self.on_wait:
                        self.on_wait(wait, reason)
                    self._sleep(wait)
                    continue
                if ra and ra.isdigit():
                    delay = min(60.0, float(ra))
                    away_for = delay
                is_away = e.code in AWAY_STATUS
            except (urllib.error.URLError, socket.timeout, TimeoutError, ConnectionError, http.client.HTTPException) as e:
                # HTTPException: the answer stopped in the middle (IncompleteRead).
                last = f"connection: {getattr(e, 'reason', None) or repr(e)}"
                is_away = away_error(e)
            except ValueError as e:
                last = f"bad response: {e}"
            except CallTimeout as e:
                last = str(e)
            if is_away:
                wait = away_for if away_for > 0 else min(AWAY_WAIT_MAX_S, 2.0 * 2 ** min(away_tries, 4))
                if away + wait > self.cfg.away_wait_s:
                    raise ModelError(f"the model was not reachable for {int(away)} s "
                                     f"(the limit is {int(self.cfg.away_wait_s)} s): {last}",
                                     kind="unavailable")
                away += wait
                away_tries += 1
                if self.on_wait:
                    self.on_wait(wait, AWAY_REASON)
                self._sleep(wait)
                continue
            if attempt >= self.cfg.max_retries:
                raise ModelError(f"model request failed after {self.cfg.max_retries + 1} attempts: {last}",
                                 kind="unavailable")
            attempt += 1
            self._sleep(delay)

    @staticmethod
    def _parse(data: dict) -> Reply:
        try:
            choice = data["choices"][0]
            msg = choice.get("message") or {}
        except (KeyError, IndexError, TypeError):
            raise ModelError(f"no choices in response: {str(data)[:300]}") from None
        content = msg.get("content") or ""
        if isinstance(content, list):  # content parts
            content = "".join(p.get("text", "") for p in content if isinstance(p, dict))
        reasoning = ""
        for name in REASONING_FIELDS:
            text = msg.get(name)
            if isinstance(text, list):  # reasoning parts
                text = "".join(p.get("text", "") for p in text if isinstance(p, dict))
            if isinstance(text, str) and text:
                reasoning = text
                break
        calls = []
        for c in msg.get("tool_calls") or []:
            fn = c.get("function") or {}
            args = fn.get("arguments", "{}")
            if not isinstance(args, str):
                args = json.dumps(args)
            calls.append(ToolCall(c.get("id") or _new_id(), fn.get("name", ""), args or "{}",
                                  extra=unknown_fields(c, TOOL_CALL_FIELDS)))
        if not calls and "<tool_call>" in content:
            content, calls = parse_text_tool_calls(content)
        return Reply(content=content, tool_calls=calls,
                     finish_reason=choice.get("finish_reason") or "",
                     usage=data.get("usage") or {}, raw=data, reasoning=reasoning,
                     extra=unknown_fields(msg, MESSAGE_FIELDS))
