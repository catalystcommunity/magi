"""Configuration from MAGI_* environment variables."""
from __future__ import annotations

import os
from dataclasses import dataclass, field, replace
from pathlib import Path


def _env(name: str, default: str = "") -> str:
    return os.environ.get(name, default)


def _int(name: str, default: int) -> int:
    v = os.environ.get(name)
    return int(v) if v else default


def _float(name: str, default: float | None) -> float | None:
    v = os.environ.get(name)
    return float(v) if v else default


@dataclass
class Price:
    """The cost of a model in the catalog of Magi, in micro-dollars for each
    million tokens (contracts/models.csil, Cost). With no cached price,
    cached input costs as much as other input."""
    input_per_mtok: int = 0
    output_per_mtok: int = 0
    cached_input_per_mtok: int | None = None

    def paid(self) -> bool:
        return self.input_per_mtok > 0 or self.output_per_mtok > 0

    def dollars(self, prompt: int, cached: int, completion: int) -> float:
        """The cost of one model call. prompt includes the cached tokens, as
        the usage of a Chat Completions answer gives them."""
        cached = min(max(cached, 0), prompt)
        cached_price = self.input_per_mtok if self.cached_input_per_mtok is None else self.cached_input_per_mtok
        micro = ((prompt - cached) * self.input_per_mtok + cached * cached_price
                 + completion * self.output_per_mtok)
        return micro / 1e12


@dataclass
class ModelConfig:
    base_url: str = ""
    name: str = "magi-coder"
    api_key: str | None = field(default=None, repr=False)
    # timeout_s: the most time for one model call. idle_s: the most time
    # between two chunks of a streamed answer; a provider that stops
    # sending is retried after idle_s, not after timeout_s.
    # first_s: the most time until the answer starts. Some providers (Zen)
    # send nothing until the answer is complete, so this is long.
    timeout_s: float = 900.0
    first_s: float = 600.0
    idle_s: float = 90.0
    stream: bool = True
    max_retries: int = 5
    # The most time that one call waits for a busy inference host. A host that
    # stops its engine while the machine is busy answers 503 with a wait, not
    # with a failure. These waits do not use up the retries.
    busy_wait_s: float = 1800.0
    # The most time that one call waits for a model that is not reachable:
    # the connection does not open, or a gateway answers in the place of
    # the model (502, 503, 504). That is what a call sees while Magi or the
    # inference host starts again. These waits do not use up the retries.
    away_wait_s: float = 1800.0
    max_tokens: int = 4096
    temperature: float | None = 0.2
    # Extra fields merged into each request body (for example top_p).
    extra: dict = field(default_factory=dict)
    # The cost of the model from the catalog (the model endpoint of Magi);
    # None when the endpoint tells none.
    price: Price | None = None

    @classmethod
    def from_env(cls) -> "ModelConfig":
        key = None
        key_file = _env("MAGI_MODEL_API_KEY_FILE")
        if key_file:
            key = Path(key_file).read_text().strip() or None
        elif _env("MAGI_MODEL_API_KEY"):
            key = _env("MAGI_MODEL_API_KEY").strip()
        base_url = _env("MAGI_MODEL_BASE_URL")
        if not base_url:
            raise ValueError("MAGI_MODEL_BASE_URL is required")
        return cls(
            base_url=base_url,
            name=_env("MAGI_MODEL_NAME", cls.name),
            api_key=key,
            timeout_s=float(_env("MAGI_MODEL_TIMEOUT", "900")),
            first_s=float(_env("MAGI_MODEL_FIRST_TIMEOUT", "600")),
            idle_s=float(_env("MAGI_MODEL_IDLE_TIMEOUT", "90")),
            stream=_env("MAGI_MODEL_STREAM", "true") != "false",
            max_retries=_int("MAGI_MODEL_MAX_RETRIES", 5),
            busy_wait_s=float(_env("MAGI_MODEL_BUSY_WAIT_S", "1800")),
            away_wait_s=float(_env("MAGI_MODEL_AWAY_WAIT_S", "1800")),
            max_tokens=_int("MAGI_MODEL_MAX_TOKENS", 4096),
            temperature=_float("MAGI_MODEL_TEMPERATURE", 0.2),
        )


@dataclass
class Limits:
    max_steps: int = 60               # model calls per task
    max_seconds: int = 1800           # wall clock per task
    context_tokens: int = 24000       # compaction threshold (estimate)
    tool_output_chars: int = 8000     # per tool result in context
    exec_output_bytes: int = 1048576  # cap requested from the environment
    bash_timeout_s: int = 300         # default bash timeout
    bash_timeout_max_s: int = 1200
    progress_every: int = 5           # progress note every N tool calls
    alive_every_s: int = 180          # a "working" note when no note was written for this time
    check_retries: int = 3            # finish attempts rejected by a failed check
    self_review: bool = True          # one review request before the first accepted finish
    test_gate: bool = True            # new tests run once on the code without the change (testgate.py)
    spec_step: bool = True            # acceptance checks from the instructions before the work (spec.py)
    diff_gate: bool = True            # the rules on the diff at finish (diffgate.py)
    tester: bool = False              # tests from the task text, run before the review (tester.py)
    max_cost_usd: float = 0.0         # dollars of model calls per task; 0: no limit

    @classmethod
    def from_env(cls) -> "Limits":
        d = cls()
        return replace(
            d,
            max_steps=_int("MAGI_APPRENTICE_MAX_STEPS", d.max_steps),
            max_seconds=_int("MAGI_APPRENTICE_MAX_SECONDS", d.max_seconds),
            context_tokens=_int("MAGI_APPRENTICE_CONTEXT_TOKENS", d.context_tokens),
            tool_output_chars=_int("MAGI_APPRENTICE_TOOL_OUTPUT_CHARS", d.tool_output_chars),
            bash_timeout_s=_int("MAGI_APPRENTICE_BASH_TIMEOUT", d.bash_timeout_s),
            progress_every=_int("MAGI_APPRENTICE_PROGRESS_EVERY", d.progress_every),
            alive_every_s=_int("MAGI_APPRENTICE_ALIVE_EVERY", d.alive_every_s),
            check_retries=_int("MAGI_APPRENTICE_CHECK_RETRIES", d.check_retries),
            self_review=_env("MAGI_APPRENTICE_SELF_REVIEW", "true") != "false",
            test_gate=_env("MAGI_APPRENTICE_TEST_GATE", "true") != "false",
            spec_step=_env("MAGI_APPRENTICE_SPEC_STEP", "true") != "false",
            tester=_env("MAGI_APPRENTICE_TESTER", "false") == "true",
        )


@dataclass
class ServiceConfig:
    workflow_url: str = ""
    execution_url: str = ""
    artifacts_url: str = ""
    # The bearer secret of the loopback execution API of a runner
    # (MAGI_TOKEN_FILE of magi/runner). The worker does not use it.
    token_file: str | None = None
    # The linkchain form of the own token (magi_apprentice/linkchain.py).
    # The worker needs it. With the two values, it wins over token_file.
    linkchain_url: str = ""
    credential_file: str = ""
    queue: str = "apprentice"
    worker_id: str = ""

    @classmethod
    def from_env(cls) -> "ServiceConfig":
        return cls(
            workflow_url=_env("MAGI_WORKFLOW_URL"),
            execution_url=_env("MAGI_EXECUTION_URL"),
            artifacts_url=_env("MAGI_ARTIFACTS_URL"),
            token_file=_env("MAGI_TOKEN_FILE") or None,
            linkchain_url=_env("MAGI_LINKCHAIN_URL"),
            credential_file=_env("MAGI_LINKCHAIN_CREDENTIAL_FILE"),
            queue=_env("MAGI_APPRENTICE_QUEUE", "apprentice"),
            worker_id=_env("MAGI_APPRENTICE_WORKER_ID") or f"apprentice-{os.uname().nodename}-{os.getpid()}",
        )
