"""Run one task end to end: apprentice, transcript, upload."""
from __future__ import annotations

import json
import logging
import math
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, replace
from typing import Any, Callable

from ._clients import artifacts as art
from .apprentice import NO_USAGE, Apprentice, Result, Steering, Task, add_usage, model_wait_recorder
from .config import Limits, ModelConfig, Price
from .model import ChatModel, Model
from .prereview import pre_review
from .spec import acceptance_checks, has_checks, with_checks
from . import tester
from .supervisor import Supervisor
from .tools import Tools, Workspace
from .transcript import Transcript, default_redactor


log = logging.getLogger("magi_apprentice.runner")


@dataclass
class Outcome:
    result: Result
    transcript_digest: str | None
    transcript: Transcript
    upload_error: str | None = None


# The part of the context window of the engine that the conversation can
# use before a compaction. The rest is room for the answer and for the
# error of the token estimate. 60000 of 65536 tokens was the measured value.
CONTEXT_SHARE = 0.915


def fetch_limits(cfg: ModelConfig, opener: Callable[..., Any] = urllib.request.urlopen) -> dict:
    """The limits that the model endpoint tells for the model name of cfg:
    GET <base_url>/models/<name>. Magi answers from the model catalog with
    `context` (the tokens of the context window of the engine) and
    `work_seconds` (the time limit of one work round). An endpoint that does
    not answer, or that answers something else, gives no limits."""
    if not cfg.base_url:
        return {}
    url = cfg.base_url.rstrip("/") + "/models/" + urllib.parse.quote(cfg.name, safe="")
    # The agent of the model calls (model.py): a gateway can refuse the
    # default agent of urllib, and the run then keeps limits that do not
    # fit its model, with no error.
    headers = {"User-Agent": "magi-apprentice/1"}
    if cfg.api_key:
        headers["Authorization"] = f"Bearer {cfg.api_key}"
    try:
        with opener(urllib.request.Request(url, headers=headers), timeout=15) as resp:
            d = json.loads(resp.read(65536))
    except urllib.error.HTTPError as e:
        e.close()
        if e.code != 404:
            # 404: an endpoint that has no such request (a plain provider).
            log.warning("no limits for model %s: the endpoint answered %d", cfg.name, e.code)
        return {}
    except (OSError, ValueError) as e:
        log.warning("no limits for model %s: %s", cfg.name, e)
        return {}
    return d if isinstance(d, dict) else {}


def _positive(v: Any) -> int:
    return v if isinstance(v, int) and not isinstance(v, bool) and v > 0 else 0


def _dollars(v: Any) -> float:
    """A positive amount of dollars, or 0."""
    if isinstance(v, bool) or not isinstance(v, (int, float)) or not math.isfinite(v) or v <= 0:
        return 0.0
    return float(v)


def price_of(cost: Any) -> Price | None:
    """The price of the `cost` answer of the model endpoint, or None when the
    answer has none."""
    if not isinstance(cost, dict):
        return None
    cached = cost.get("cached_input_per_mtok")
    return Price(input_per_mtok=_positive(cost.get("input_per_mtok")),
                 output_per_mtok=_positive(cost.get("output_per_mtok")),
                 cached_input_per_mtok=cached if isinstance(cached, int) and not isinstance(cached, bool)
                 and cached >= 0 else None)


def apply_model_override(cfg: ModelConfig, limits: Limits, value: str | None,
                         endpoint_limits: Callable[[ModelConfig], dict] | None = None) -> tuple[ModelConfig, Limits]:
    """Apply a `model` assignment var. It is a model name, or JSON with name,
    temperature, max_tokens, max_steps, max_seconds, context_tokens,
    max_cost_usd. The base URL and key cannot change here, so task data
    cannot send the key to another host.

    endpoint_limits gives the limits of the model from the endpoint
    (fetch_limits). They set the context and the time of the run when the
    var does not: the limits of a run fit the model that does the run. The
    cost of the model from the endpoint counts the dollars of the run. A
    paid model gets the cost limit of the catalog (max_run_usd) when the var
    has none; a model with no cost has no cost limit."""
    value = (value or "").strip()
    d: dict = {}
    if value.startswith("{"):
        d = json.loads(value)
    elif value:
        d = {"name": value}
    if "name" in d:
        cfg = replace(cfg, name=str(d["name"]))
    if "temperature" in d:
        cfg = replace(cfg, temperature=float(d["temperature"]))
    if "max_tokens" in d:
        cfg = replace(cfg, max_tokens=int(d["max_tokens"]))
    if "max_steps" in d:
        limits = replace(limits, max_steps=int(d["max_steps"]))
    if "max_seconds" in d:
        limits = replace(limits, max_seconds=int(d["max_seconds"]))
    if "context_tokens" in d:
        limits = replace(limits, context_tokens=int(d["context_tokens"]))
    if "max_cost_usd" in d:
        if not _dollars(d["max_cost_usd"]):
            raise ValueError(f"max_cost_usd must be a number of dollars above 0, not {d['max_cost_usd']!r}")
        limits = replace(limits, max_cost_usd=float(d["max_cost_usd"]))
    told = endpoint_limits(cfg) if endpoint_limits else {}
    if "context_tokens" not in d and _positive(told.get("context")):
        limits = replace(limits, context_tokens=int(told["context"] * CONTEXT_SHARE))
    if "max_seconds" not in d and _positive(told.get("work_seconds")):
        limits = replace(limits, max_seconds=told["work_seconds"])
    if (price := price_of(told.get("cost"))) is not None:
        cfg = replace(cfg, price=price)
        if "max_cost_usd" not in d and price.paid() and (default := _dollars(told["cost"].get("max_run_usd"))):
            limits = replace(limits, max_cost_usd=default)
    return cfg, limits


WORK_REVIEW_SAMPLES = 2


def task_text(t: Task) -> str:
    """The task as the reviewer sees it: the title, the instructions, and the
    comment of the earlier round, as the check step of the runner gives it."""
    text = "\n\n".join(x for x in (t.title, t.instructions) if x)
    if t.review_comment:
        text += "\n\nThe review comment of the earlier round (each item must be done):\n" + t.review_comment
    return text


class Metered:
    """A model whose calls write a status line when the run was quiet: one
    review is many model calls, and no step of the apprentice. count gets
    each answer with the price of the model, so that its cost counts in the
    usage and in the cost limit of the task. It gets the role and the name
    of the model too, for the total of the model in the usage (add_usage)."""

    def __init__(self, model: Model, price: Price | None = None, role: str = "", name: str = ""):
        self.model, self.price, self.role, self.name = model, price, role, name
        self.alive: Callable[[str], None] | None = None
        self.count: Callable[[Any, Price | None, str, str], Any] | None = None

    def complete(self, messages: list[dict], tools: list[dict]) -> Any:
        if self.alive:
            self.alive("a model call of the review")
        reply = self.model.complete(messages, tools)
        if self.count:
            self.count(reply, self.price, self.role, self.name)
        return reply

    def __getattr__(self, name: str) -> Any:
        return getattr(self.model, name)


def run_task(task: Task, *, execution: Any, environment: str, model_cfg: ModelConfig,
             limits: Limits, artifacts: Any | None = None, labels: dict[str, str] | None = None,
             model: Model | None = None, steering: Steering | None = None,
             should_stop: Callable[[], str | None] | None = None,
             on_progress: Callable[[str], None] | None = None,
             transcript_path: str | None = None,
             extra_secrets: tuple[str | None, ...] = (),
             supervisor_model: str | None = None,
             review_model: str | None = None,
             review_price: Price | None = None,
             on_cost: Callable[[float], None] | None = None) -> Outcome:
    """Run the task. review_price is the catalog price of review_model:
    the calls of the review count at it. on_cost gets the dollars of the
    task so far after each model call with a cost."""
    redactor = default_redactor(model_cfg.api_key, *extra_secrets)
    tr = Transcript(redactor, transcript_path)
    tr.record("config", model=model_cfg.name, base_url=model_cfg.base_url,
              max_tokens=model_cfg.max_tokens, temperature=model_cfg.temperature,
              price=vars(model_cfg.price) if model_cfg.price else None,
              environment=environment, supervisor_model=supervisor_model, review_model=review_model)
    # The supervisor uses the route and the key of the worker, with its own
    # model name: another engine, so that its calls keep the worker's cache.
    # Its calls count in the usage of the run: the catalog has no price for
    # it, so it costs what the provider tells.
    sm = (Metered(ChatModel(replace(model_cfg, name=supervisor_model, max_tokens=4096, temperature=0.2)),
                  None, "supervisor", supervisor_model) if supervisor_model else None)
    supervisor = Supervisor(sm, limits.max_steps) if sm else None
    reviewer = None
    spec_usage = dict(NO_USAGE)
    if review_model:
        # The lens answers are long: each lens writes out what it checked.
        rm = Metered(ChatModel(replace(model_cfg, name=review_model, max_tokens=max(model_cfg.max_tokens, 12000),
                                       temperature=0.6)), review_price, "review", review_model)

        def reviewer(tools: Tools, t: Task) -> dict:
            # The tester first: its findings come from a run, so they go
            # before the items of the review, which come from a reading.
            found = []
            if limits.tester:
                try:
                    found = tester.run(tester_model, tools, task_text(t), limits, tr)
                except Exception as e:  # the review works without the tester
                    tr.record("tester", error=f"{type(e).__name__}: {e}")
            # Two samples: the blockers of one review differ from run to run.
            rv = pre_review(rm, tools, task_text(t), "HEAD", t.lessons or "", samples=WORK_REVIEW_SAMPLES)
            if found:
                rv = {**rv, "verdict": "revise", "blockers": found + list(rv.get("blockers") or [])}
            return rv
        # The spec step uses the review model: it checks the task, as the
        # review checks the change. Checks that the task has already stay.
        if limits.spec_step and not has_checks(task.instructions):
            if on_progress:
                on_progress("working: the spec step")
            spec = Metered(ChatModel(replace(model_cfg, name=review_model, max_tokens=12000, temperature=0.3)),
                           review_price, "review", review_model)
            spec.count = lambda *call: add_usage(spec_usage, *call)
            checks, rec = acceptance_checks(spec, task.instructions)
            task.instructions = with_checks(task.instructions, checks)
            tr.record("spec_step", model=review_model, **rec)
    worker_model = model or ChatModel(model_cfg, on_wait=model_wait_recorder(tr, on_progress))
    # The tester is the worker model with an empty context.
    tester_model = Metered(worker_model, model_cfg.price, "run", model_cfg.name) if review_model else None
    apprentice = Apprentice(worker_model,
                  Tools(Workspace(execution, environment, task.workdir, limits)),
                  limits, tr, steering=steering, should_stop=should_stop, on_progress=on_progress,
                  supervisor=supervisor, reviewer=reviewer, price=model_cfg.price, on_cost=on_cost,
                  model_name=model_cfg.name)
    if review_model:
        rm.alive = tester_model.alive = apprentice.alive
        rm.count = tester_model.count = apprentice.count
    if sm:
        sm.count = apprentice.count
    try:
        result = apprentice.run(task, spent=spec_usage)
    except Exception as e:  # keep the evidence of a crashed task
        tr.record("crash", error=f"{type(e).__name__}: {e}")
        result = Result(status="error", summary="The apprentice crashed.", error=f"{type(e).__name__}: {e}")
    digest, upload_error = None, None
    if artifacts is not None:
        try:
            a = artifacts.put(art.PutRequest(media_type="application/x-ndjson", body=tr.body(),
                                             labels={"kind": "apprentice-transcript", **(labels or {})}))
            digest = a.digest
        except Exception as e:
            upload_error = f"{type(e).__name__}: {e}"
    tr.close()
    return Outcome(result, digest, tr, upload_error)
