"""Run guards: rules in code that stop a run that goes wrong, before it uses
its whole budget.

The guards look at the tool calls and their results, and at a fingerprint of
the work tree at a few limits. They do not call a model, so they cost little
and give the same answer each time. Each rule
first sends a steering note to the model, then ends the run when the model
does not change its approach. The thresholds come from the runs of
2026-11-15 and 2026-11-16: one grep ran 68 times, one command 94 times, and
one run made its first edit at step 138 of 150.
"""
from __future__ import annotations

import hashlib
import json
import re
import time
from collections import deque
from dataclasses import dataclass
from typing import Callable

# The same call with the same result: a note at REPEAT_NOTE, the end at
# REPEAT_STOP, counted in the last REPEAT_WINDOW calls.
REPEAT_WINDOW = 10
REPEAT_NOTE = 3
REPEAT_STOP = 5
# The same error from different commands, counted in the last ERROR_WINDOW
# calls. Over the whole run, five unrelated misses of one kind (for example
# "old_string not found" over 38 steps of real edits) stopped a run that
# made progress.
ERROR_WINDOW = 20
ERROR_NOTE = 3
ERROR_STOP = 5
# Steps with no change to the work tree: a note at the limit, the end at
# NO_EDIT_STOP times the limit. A revise round has a shorter limit: the review
# comment says what to change. The end is at 3x, not 2x: a replay of the
# published runs of 2026-11-16 showed a run that verified for 80 steps
# without an edit and then finished well.
NO_EDIT_STEPS = 40
NO_EDIT_STEPS_REVISE = 25
NO_EDIT_STOP = 3
# Thinking cuts over the whole run, not only in one streak of replies. A
# published run had 3 cuts by step 17 and then finished, so the limit is 6.
THINKING_CUTS_STOP = 6

# Compactions with no change to a file between them: the model reads, the
# context fills, and the compaction removes what it read. A note at this count.
COMPACTIONS_NO_EDIT = 2

# Status lines with the same actions: the model runs one kind of call again
# and again, and the results differ, so the rule for the same call does not
# see it. The stall check of the server (magi/compose/stall.go) cancels a
# task at 6 such lines, and a cancelled task loses its work and gets no
# backup round. This rule ends the run one line before that.
STATUS_NOTE = 3
STATUS_STOP = 5

EDIT_TOOLS = {"edit_file", "write_file"}
# The rule of the transcript record of a fingerprint check.
FINGERPRINT_RULE = "work tree fingerprint"

REPEAT = ("You ran {what} {n} times, and it gave the same result each time. Do not run it "
          "again. Change the approach, or call finish and report what blocks you.")
ERROR = ("The same error came {n} times from different commands:\n{line}\nDo not try more "
         "variants of the same step. Find the cause in the code, or call finish and report "
         "the error and what you tried.")
NO_EDIT = ("You changed no file in {n} steps. Write your plan as a short list of files and "
           "changes, and make the first change now. If you cannot, call finish and say why.")
READ_AGAIN = ("The context was compacted {n} times, and you changed no file between. The files of "
              "this task do not all fit in the context at one time. Work on one file at a time: "
              "read the part that you need, make the change, then go to the next file. Make the "
              "first change now.")
SAME_ACTIONS = ("Your last {n} tool calls were the same kind of call:\n{what}\nMore runs of it do not "
                "change the result. Read the output of the last run and find the cause in the code. "
                "Then change the code, or call finish and report what blocks you.")
ENVIRONMENT = ("This error comes from the environment, not from the code: {line}\nDo not try to "
               "fix the environment (no installs, no downloads, no changes outside the "
               "repository). Continue with the work that does not need it, and name the error in "
               "the finish summary.")

# Error lines that the environment causes. A match adds the ENVIRONMENT note
# to the tool result once for each pattern.
ENVIRONMENT_PATTERNS = [
    re.compile(p, re.I) for p in (
        r"connection reset by peer",
        r"connection refused",
        r"could not resolve host|temporary failure in name resolution|no such host",
        r"CONNECT tunnel failed",
        r"unable to update registry|download of \S+ failed",
        r"no space left on device",
        r"virtiofsd did not start",
        r"read-only file system",
    )
]

ERROR_LINE = re.compile(r"error|fail|denied|refused|reset|not found|cannot|unable|panic|fatal", re.I)
# Parts of an error line that change between attempts of the same step.
VOLATILE = re.compile(r"/tmp/\S+|0x[0-9a-f]+|\b[0-9a-f]{12,}\b|\d+(\.\d+)*", re.I)


# The step outcome of each apprentice status. "blocked" stops the task and
# asks a person (later the supervisor): the endpoint or the money is gone, or
# the run went wrong. The work stays in the environment. A guard stop does not
# go to the check, because a check failure would start another work round.
# One exception is in the runner (magi/runner/steps.go): a "loop" stop with a
# change in the work tree goes to the check, and a failed check then goes to
# a person.
BLOCKED_STATUSES = {"blocked_provider", "model_unavailable", "loop", "no_progress", "stalled",
                    "supervisor_stop", "escalated"}


def outcome_of(status: str) -> str:
    """The workflow outcome of the work step for an apprentice status."""
    if status == "error":
        return "fail"
    if status == "stopped":  # worker shutdown: another worker retries
        return "retry"
    if status in BLOCKED_STATUSES:
        return "blocked"
    return "done"


def round_comment(vars: dict) -> str | None:
    """The comment of a person for the next work round. After a blocked
    round (the work step sets apprentice.blocked), it is the comment of the
    "blocked" decision (resume); otherwise the review comment (revise). The
    runner (magi/runner/steps.go) has the same rule."""
    if vars.get("apprentice.blocked") == "true":
        return vars.get("blocked.comment") or None
    return vars.get("review.comment") or None


@dataclass
class Action:
    """What the loop does after a tool result. note goes to the model as a
    user message; stop, when set, is the status that ends the run."""
    note: str | None = None
    stop: str | None = None
    reason: str = ""


def _digest(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8", "replace")).hexdigest()[:16]


def _call_key(name: str, arguments: str) -> str:
    try:
        args = json.dumps(json.loads(arguments or "{}"), sort_keys=True)
    except ValueError:
        args = (arguments or "").strip()
    return name + " " + args


def error_signature(content: str) -> str | None:
    """The normalized error lines of a failed tool result, or None when it
    has none. Numbers, addresses, and temporary paths are removed, so that the
    same error from two attempts has the same signature."""
    lines = []
    for line in content.splitlines():
        line = line.strip()
        if line.startswith("exit_code:") or not ERROR_LINE.search(line):
            continue
        lines.append(VOLATILE.sub("#", line)[:200])
    return "\n".join(lines[-5:]) or None


def environment_line(content: str) -> tuple[int, str] | None:
    """The first environment pattern in content: its index and the line."""
    for line in content.splitlines():
        for i, p in enumerate(ENVIRONMENT_PATTERNS):
            if p.search(line):
                return i, line.strip()[:300]
    return None


class Guards:
    """The guards of one run. The loop calls start() before the first model
    call, step() before each model call, and tool() after each tool result.

    Progress is a change of the work tree, not the name of a tool: a model
    can change files with bash (sed -i, a heredoc, gofmt -w). A fingerprint
    after each call doubles the commands that go to the environment, so
    fingerprint() runs only at the start, at the limits of the rule for
    steps with no change, at a compaction, and before the first bash call
    after an edit. It returns a text that changes when the work tree
    changes, and it raises when it fails. record writes a transcript
    record: record(kind, **fields)."""

    def __init__(self, revise: bool = False, edits: bool = True,
                 fingerprint: Callable[[], str] | None = None,
                 record: Callable[..., None] | None = None):
        # edits is False for a run that changes no file (a question): the
        # rule for steps with no change does not apply to it.
        self.edits = edits
        self.fingerprint = fingerprint if edits else None
        self.record = record or (lambda kind, **fields: None)
        # The last fingerprint. None when there is no base for a comparison:
        # the command failed, or an edit_file call came after it. The edit
        # already reset the counts, so its change must not count again.
        self.last_fingerprint: str | None = None
        # An edit came after the last fingerprint. The first bash call after
        # it takes a new base first; else a bash change after the edit is
        # lost, because the next check has no base.
        self.base_after_edit = False
        self.model_calls = 0
        self.no_edit_limit = NO_EDIT_STEPS_REVISE if revise else NO_EDIT_STEPS
        self.calls: deque[tuple[str, str]] = deque(maxlen=REPEAT_WINDOW)
        self.noted_repeat: set[str] = set()
        self.errors: dict[str, list[tuple[int, str]]] = {}
        self.tool_calls = 0
        self.noted_error: set[str] = set()
        self.noted_env: set[int] = set()
        self.steps_since_edit = 0
        self.noted_no_edit = False
        self.thinking_cuts = 0
        self.compactions_since_edit = 0
        self.noted_compaction = False
        self.last_actions = ""
        self.same_status = 0
        self.noted_status = False

    def start(self) -> None:
        """Take the first fingerprint, the base of the first check."""
        if self.fingerprint is None:
            return
        self._base(0)

    def _base(self, step: int) -> None:
        """Take a fingerprint as the base of the next check. It is not a
        check: the record is "fingerprint", not "guard"."""
        fingerprint, ms, error = self._take()
        self.last_fingerprint = fingerprint
        self.base_after_edit = False
        self.record("fingerprint", step=step, ms=ms, error=error)

    def before_tool(self, name: str) -> None:
        """Called before each tool call. The first bash call after an edit
        takes a new base before it runs. Other tools do not change the work
        tree, so they take none."""
        if name == "bash" and self.base_after_edit and self.fingerprint is not None:
            self._base(self.model_calls)

    def _take(self) -> tuple[str | None, int, str | None]:
        t0 = time.monotonic()
        try:
            fingerprint, error = self.fingerprint(), None
        except Exception as e:  # a failed check is not a change; the run goes on
            fingerprint, error = None, f"{type(e).__name__}: {e}"[:300]
        return fingerprint, int((time.monotonic() - t0) * 1000), error

    def _work_tree_changed(self, at: str) -> bool:
        """Take a fingerprint and compare it with the last one. A change
        counts as an edit. A failed command counts as no change: the rule
        then only sees edit_file and write_file."""
        if self.fingerprint is None:
            return False
        fingerprint, ms, error = self._take()
        changed = None not in (fingerprint, self.last_fingerprint) and fingerprint != self.last_fingerprint
        if fingerprint is not None:
            self.last_fingerprint, self.base_after_edit = fingerprint, False
        self.record("guard", rule=FINGERPRINT_RULE, note=None, stop=None, step=self.model_calls, at=at,
                    changed=changed, ms=ms, error=error)
        if changed:
            self._reset()
        return changed

    def _reset(self) -> None:
        self.steps_since_edit, self.noted_no_edit = 0, False
        self.compactions_since_edit, self.noted_compaction = 0, False

    def step(self) -> Action | None:
        """Count one model call. A run with no change to the work tree gets a
        note at the limit and ends at NO_EDIT_STOP times the limit. At each
        of the two, a change of the fingerprint starts the count again."""
        self.model_calls += 1
        if not self.edits:
            return None
        self.steps_since_edit += 1
        n = self.steps_since_edit
        if n >= NO_EDIT_STOP * self.no_edit_limit:
            if self._work_tree_changed("stop"):
                return None
            return Action(stop="no_progress", reason=f"no file changed in {n} steps")
        if n >= self.no_edit_limit and not self.noted_no_edit:
            if self._work_tree_changed("note"):
                return None
            self.noted_no_edit = True
            return Action(note=NO_EDIT.format(n=n), reason="no edit")
        return None

    def compaction(self) -> Action | None:
        """Count one compaction of the context. A run that has compactions
        and no change to the work tree between them gets a note, one time
        until its next change. A fingerprint change since the last
        compaction starts the count again, as an edit_file call does."""
        if not self.edits:
            return None
        self._work_tree_changed("compaction")
        self.compactions_since_edit += 1
        n = self.compactions_since_edit
        if n >= COMPACTIONS_NO_EDIT and not self.noted_compaction:
            self.noted_compaction = True
            return Action(note=READ_AGAIN.format(n=n), reason="compactions with no edit")
        return None

    def status(self, actions: str, calls: int) -> Action | None:
        """Look at one status line: the actions of the last calls tool calls.
        Lines with the same actions, one after the other, get a note at
        STATUS_NOTE and end the run at STATUS_STOP."""
        if actions != self.last_actions:
            self.last_actions, self.same_status, self.noted_status = actions, 0, False
        self.same_status += 1
        n = self.same_status
        if n >= STATUS_STOP:
            return Action(stop="loop", reason=f"the last {n * calls} tool calls were the same kind of call")
        if n >= STATUS_NOTE and not self.noted_status:
            self.noted_status = True
            what = actions.split("; ")[-1]
            return Action(note=SAME_ACTIONS.format(n=n * calls, what=what), reason="same actions")
        return None

    def thinking_cut(self) -> Action | None:
        self.thinking_cuts += 1
        if self.thinking_cuts >= THINKING_CUTS_STOP:
            return Action(stop="stalled", reason=f"{self.thinking_cuts} replies cut while thinking")
        return None

    def tool(self, name: str, arguments: str, content: str, ok: bool) -> Action | None:
        """Look at one tool result. Returns the first rule that fires."""
        if name in EDIT_TOOLS and ok:
            self._reset()
            self.last_fingerprint, self.base_after_edit = None, True
        self.tool_calls += 1
        key = _call_key(name, arguments)
        result = _digest(content)
        self.calls.append((key, result))
        same = sum(1 for k, r in self.calls if k == key and r == result)
        what = f"{name} with the same arguments" if name != "bash" else "the same command"
        if same >= REPEAT_STOP:
            return Action(stop="loop", reason=f"{what} ran {same} times with the same result")
        if same >= REPEAT_NOTE and key not in self.noted_repeat:
            self.noted_repeat.add(key)
            return Action(note=REPEAT.format(what=what, n=same), reason="repeat")
        if ok:
            return None
        if env := environment_line(content):
            if env[0] not in self.noted_env:
                self.noted_env.add(env[0])
                return Action(note=ENVIRONMENT.format(line=env[1]), reason="environment")
        sig = error_signature(content)
        if sig is None:
            return None
        at = self.tool_calls
        seen = [(i, k) for i, k in self.errors.get(sig, []) if i > at - ERROR_WINDOW] + [(at, key)]
        self.errors[sig] = seen
        keys = {k for _, k in seen}
        if len(keys) >= ERROR_STOP:
            return Action(stop="loop", reason=f"the same error from {len(keys)} different commands")
        if len(keys) >= ERROR_NOTE and sig not in self.noted_error:
            self.noted_error.add(sig)
            return Action(note=ERROR.format(n=len(keys), line=sig.splitlines()[-1]), reason="error repeat")
        return None
