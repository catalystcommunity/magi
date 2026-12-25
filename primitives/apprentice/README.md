# apprentice

The apprentice is the Magi coding harness: a model loop with tools in an
execution environment. Magi owns this code. It does not wrap another agent
product.

"Apprentice" is the name of this component only. The program on a machine
that connects to Magi and runs steps is a runner. The identity that a
person talks to is a persona.

## Purpose

The apprentice does one coding task in a Magi execution environment:

1. It gets a task from the workflow queue (worker mode) or from the command
   line (one-shot mode).
2. It sends the task to a model through the OpenAI-compatible Chat Completions
   API with tool calling.
3. It runs the tools that the model selects. All effects go through the
   ExecutionService (`exec`, `read-file`, `write-file`).
4. It records each model request, model response, tool call, and tool result
   as JSONL. At the end, it uploads this transcript to the ArtifactService.
5. It completes the workflow step with a summary.

The apprentice does not commit or push. Separate workflow steps do git operations,
unless the task instructions tell the apprentice to do them.

## Context at the start

Before the first model call, the harness reads the work directory and adds
sections to the first user message:

- **Project instructions.** The text of `AGENTS.md` in the work directory. When
  there is no `AGENTS.md`, the harness reads `CLAUDE.md`. The text is cut at
  20000 characters; a note says how much is not shown. When neither file is
  there, the section is left out. A missing file is not an error.
- **Repository.** The output of `git status --short` (at most 50 lines), of
  `git log --oneline -5`, and the top-level entries of the work directory on one
  line. One `exec` call gives all three. A part whose command failed is left out.
  A clean work tree gives the line `(no changes)`.
- **Lessons.** The review lessons of this repository that relate to the task,
  from the `lessons` var. The section is left out when the var is empty.

The harness reads the files and runs the command through the ExecutionService,
in the same way as the tools. It does not read the files of the host that the
harness runs on.

After the work directory line, the first user message states the budget. See
the section "Limits and budget".

The system prompt says that the project instructions are the rules of the
repository owner, and that the agent must follow them, unless the task
instructions say otherwise.

## Spec step

When a review model is set (`--review-model`), the harness makes one call to
that model before the work starts. The model reads only the task
instructions. It writes one acceptance check for each sentence that asks for
a behavior: the quote, a result that a test can compare, and the entry point
where a test sees the result. The harness adds the checks at the end of the
instructions, under "Acceptance checks:". The worker, the diff rules, the
self-review, and the work review then read them as a part of the task.

The prompt is in `magi_apprentice/spec.py`. The call uses temperature 0.3
and at most 12000 output tokens. The transcript gets a `spec_step` record
with the model, the length of the checks, and the time. A failed call gives
no checks, and the task continues without them. A task that already has a
line "Acceptance checks:" keeps its own checks. Set
`MAGI_APPRENTICE_SPEC_STEP` to `false` to turn the step off.

Why: in the coding eval (`evals/coding`, pass 4), the checks cut the task
sentences that the change did differently from 9 to 3 on six cases.

## Tools

| Tool | Function |
| --- | --- |
| `bash` | Runs `bash -lc <command>` in the work directory. Has a timeout. Returns the exit code, stdout, and stderr. |
| `read_file` | Reads a file with line numbers. `offset` and `limit` select lines. |
| `write_file` | Creates or replaces a file. Creates parent directories. |
| `edit_file` | Replaces an exact string. The string must be unique, unless `replace_all` is true. |
| `list_files` | Lists files below a directory (skips `.git`). An optional glob filters them. |
| `search` | Searches file contents with ripgrep (or `grep -rE` if ripgrep is not installed). |
| `finish` | Stops the task with a summary. |

When a check command is set, the harness runs it when the model calls
`finish`. If the check fails, the harness rejects `finish` and shows the
output to the model. After `MAGI_APPRENTICE_CHECK_RETRIES` failures, the task
finishes with `apprentice.check_passed` = `false`.

## Context management

- Each tool result in the context is cut to `MAGI_APPRENTICE_TOOL_OUTPUT_CHARS`.
  The head and the tail stay; the middle is removed.
- The harness estimates the prompt size. It calibrates the estimate with the
  token counts that the server returns. When the estimate is more than
  `MAGI_APPRENTICE_CONTEXT_TOKENS`, the harness compacts the context. The
  system prompt and the task always stay.
- A compaction ends at 50 % of `MAGI_APPRENTICE_CONTEXT_TOKENS`, not at the
  limit. A context that stays near the limit is compacted again after one or
  two results, and the model then reads the same files again. In two runs
  of 2026-11-28 with a 64K engine, the context had 7 compactions in 12
  minutes, and no file changed in 120 steps.
- A compaction removes content in this sequence, and it stops at the target:
  1. A result that a later call with the same arguments gave again.
  2. Old tool results and old large tool arguments, the oldest first. A short
     note replaces each one. The newest results stay whole, so the model
     keeps the files that it read last. The arguments of `finish` calls stay
     whole. A `finish` summary that is a compaction stub is rejected.
  3. The oldest turns. One note replaces them. It names the files that
     these turns read and the files that they changed, and it tells the
     model to read only the part that it needs for the next step.
- When the context has two compactions and no file changed between them, the
  model gets a note: work on one file at a time, and make the first change
  now. The transcript records it as `guard` with the rule `compactions with
  no edit`. The next change of a file starts the count again. A change is an
  `edit_file` or `write_file` call, or a change of the fingerprint of the
  work tree since the last compaction ("Run guards").
- Before each model call, the harness calls a steering hook. The hook returns
  operator notes. The default hook returns no notes, because the workflow
  service cannot send messages to a worker yet.

## Limits and budget

The first user message states the budget. It gives the number of model calls
and the time limit.

The harness sends a budget note as a user message before a model call. It sends
a note at these points:

- 80% of the model calls are used.
- 5 model calls are left.
- 80% of the time limit is used.

Each note goes in once. The note says how many model calls and how many seconds
are left. It tells the model to finish the necessary work, run the check, and
call `finish` with a summary. It also tells the model not to start new
improvements. The transcript records each note as `budget_note`.

When a limit stops the loop and the model did not call `finish`, the harness
makes one more model call. This call has no tools. The message asks for the
finish summary: what changed, how it was verified, and what is left undone. The
reply becomes `apprentice.summary`. The status stays `step_limit` or
`time_limit`. When that call fails, the harness keeps the summary text that
says that the task stopped at the limit.

### Cost limit

A run on a paid model has a cost limit in dollars (`max_cost_usd` of the
`model` var, else `cost.max_run_usd` of the catalog; `docs/models.md`,
"Cost limit of a run"). The model endpoint of Magi gives the cost of the
model ("Limits from the model endpoint").

- The harness counts the cost of each model call from the usage of the
  answer: the prompt tokens, the cached prompt tokens, and the completion
  tokens, at the prices of the catalog. A cached token costs
  `cached_input_per_mtok`; without it, a cached token costs
  `input_per_mtok`. A thinking token that only `total_tokens` counts costs
  as a completion token. The transcript records the cost of each call in
  `model_response` (`cost_usd`).
- A model with no cost in the catalog costs what the provider reports in
  `usage.cost`, or 0.
- The first message gives the limit with the budget, for example "Budget:
  150 model calls, 3600 seconds, 2.00 dollars."
- At 80% of the limit, the budget note starts with the cost: "Cost: 1.60 of
  2.00 dollars of the cost limit are used."
- Before each model call, the harness estimates the cost of the call: the
  tokens of the context, at the input price. When the cost so far and the
  estimate are more than the limit, the harness does not make the call.
  It records `cost_limit`, and the run ends with the status `cost_limit`
  and the summary "Stopped: cost limit: N of M dollars." The last call for
  the summary also has the estimate: a last call that passes the limit
  does not go out. The work stays: the outcome is `done`, as after the
  step limit.
- The limit is for the task, not for one run. Magi gives each work round
  the rest of the limit of the task as `max_cost_usd` of the `model` var.
- The calls of the spec step, of the review, and of the tester count in
  the cost of the run and in its limit. They cost the price of their model:
  `run` asks the model endpoint for the price of `--review-model`.
- The harness reports the dollars of the run while it runs, after each
  model call with a cost. `run` logs the line `spent_usd: 0.512000`. The
  runner sends the newest value with each progress note of the step. The
  worker sends it in `cost_usd` of each progress request. Magi keeps the
  newest value of the round, so a round whose worker is lost keeps its
  spend in the task.
- `review` (the model review of the check step) prints `cost_usd` when its
  model has a cost.

## Question mode

In question mode the task is a question about the repository, not a
change. The summary of `finish` is the answer. Magi uses this mode for an
investigation (`magi/README.md`, "Investigation workflow").

- The system prompt tells the model to answer from the repository: search,
  read, and run commands, and give the conclusion first, then the evidence
  with `path:line` or the command and its output, then what it did not
  find.
- The run has no check command, no diff rules, no test of new tests, no
  self-review, and no spec step. The guard for steps with no change to a
  file is off. The other guards apply.
- The first `finish` whose answer names no file with a line is rejected one
  time, with a request for the evidence. The second answer is accepted, so
  "I did not find it" is a possible answer.
- At a limit, the last model call asks for the answer from what the model
  found, and for what is still open.
- The model can write a temporary file or a small test. The environment is
  removed after the answer, thus no change is kept.

Start it with `--question` in one-shot mode, or with the run variable
`mode` with the value `question` in worker mode. A worker gives a question
at most 60 model calls and 900 seconds.

## Thinking cuts

A thinking model can spend the whole output limit on reasoning. The reply then
has `finish_reason` `length`, no content, and no tool call. A server with a
reasoning budget ends the thinking itself: the reply then stops normally, but it
has reasoning, no content, and no tool call. The harness handles the two cases
the same way. It answers
with a note that tells the model not to think about the whole task again, and to
call one tool now. A cut reply that has content keeps the note about writing
large files in parts. The transcript records the reply as `thinking_cut`, with
the step and the size of the reasoning in characters. The `model_response`
record holds the size, and the first and the last 400 characters of the
reasoning when it is longer than 800 characters. The reasoning does not go back
to the model. After a thinking cut, the harness compacts the context when the
estimate is above 60% of `MAGI_APPRENTICE_CONTEXT_TOKENS`, because a long
context makes long thinking more likely. Three replies in a row without a tool
call still end the task as `stalled`. The summary then says that the replies
were cut while the model was thinking, and how many times. Six thinking cuts
in one run also end the task as `stalled`, also when tool calls come between
them.

## Run guards

Rules in code (`guards.py`) stop a run that goes wrong. They do not call a
model. Each rule first sends a note to the model, and then ends the run when
the model does not change its approach. The transcript records each rule as
`guard`.

| Rule | Note | End |
| --- | --- | --- |
| The same tool call with the same result, in the last 10 calls | at 3 | at 5, status `loop` |
| The same error lines from different commands (numbers and `/tmp` paths removed) in the last 20 tool calls | at 3 | at 5, status `loop` |
| No change of the work tree (see below) | after 40 steps (25 in a round with a review comment) | after 120 steps (75), status `no_progress` |
| An environment error in a failed tool result (for example `Connection reset by peer`, `no space left on device`) | once for each kind: do not fix the environment, report it | none |
| Compactions of the context with no change of the work tree between them | at 2: work on one file at a time | none; the rule for steps with no change ends the run |
| Status lines with the same actions, one after the other. A status line has the last 5 tool calls | at 3 lines (15 calls) | at 5 lines (25 calls), status `loop` |

The end of a run by a rule makes one more model call without tools, for the
summary, as at a limit.

The rule for steps with no change counts a change of the work tree, not
only a call of `edit_file` or `write_file`. Some models change files with
`bash` (`sed -i`, a heredoc, `gofmt -w`, `tools/gen.sh`). The rule works as
follows:

- A successful `edit_file` or `write_file` call starts the count again at
  once. It takes no fingerprint.
- The harness takes a fingerprint of the work tree with one command in the
  environment. The fingerprint is a hash of `git status`, of
  `git diff HEAD`, and of the content of the untracked files. Files that
  `.gitignore` ignores do not count.
- The harness takes a fingerprint at the start of the run, when the count
  gets to the note limit, before a stop, and at each compaction. It takes
  no fingerprint after each tool call, because that doubles the commands
  that go to the environment.
- A fingerprint that is different from the last one counts as an edit: the
  count of steps and the count of compactions start again. A stop with
  `no_progress` occurs only when the fingerprint did not change.
- After a successful `edit_file` or `write_file` call, the harness takes a
  new base fingerprint before the next `bash` call runs. The edit already
  started the count again, so its change does not count two times. A later
  `bash` change is compared with the work tree after the edit, so it is
  not lost. The harness takes one base for each edit that a `bash` call
  follows, not one for each `bash` call. Other tools do not change the
  work tree, so they take no base. When no `bash` call follows the edit,
  the harness takes no base.
- When the fingerprint command fails, the run continues. The check counts
  no change, so only `edit_file` and `write_file` count for that check. A
  failed base gives the next check no base, so that check also counts no
  change.
- The transcript records each check as `guard` with the rule `work tree
  fingerprint`, with `step`, `at` (`note`, `stop`, or `compaction`),
  `changed`, `ms`, and `error`. Each base fingerprint (at the start, and
  after an edit) is the record `fingerprint`, with `step` (0 at the start),
  `ms`, and `error`.

The rule for status lines finds a model that runs one kind of command again
and again with different results, for example a test that fails only in
some runs. The stall check of the server finds a task at 6 such lines: it
asks the runner to stop the apprentice, and it cancels the task when the
runner does not answer. A stopped apprentice writes no summary, and a
cancelled task loses its work. This rule ends the run one line before
that, so the model writes its summary and the task goes on as after each
`loop`.

## Diff rules

When the model calls `finish`, the harness checks the diff of the work
directory with fixed rules (`diffgate.py`) before the check command. Each
rule comes from a correction that a reviewer made more than once.

| Rule | Instruction to the model |
| --- | --- |
| A file lost its executable bit (`git diff --summary` shows `100755 => 100644`) | run `chmod 755` on the file |
| The change deletes a test file, and the task does not say to remove tests | restore the file, or tell why it must go |
| The change adds the same block of 4 code lines in two places of one file (tests, generated files, and error boilerplate are not counted) | put the code in one helper or constant, or tell why the copies must stay |
| A Python test file of the change adds a class with `Fake`, `Mock`, or `Stub` in its name | add a test that goes through the real object, or tell why no real object can be used |

The copy rule is a hint. The harness gives it one time in a run. On the
last 300 commits of main, it found 5 commits of approved code.

The fake rule is a hint too. A test on a fake that the change wrote agrees
with the change, not with the real object. In evals/coding pr2, a change
passed its tests, the check, and the review, and stopped with a
`TypeError` on the real `Tools` object: its tests used a new fake. In 90
days of main, only two large first commits added such a class.

A rejection by these rules does not use up a check retry. After 2
rejections in one run, the harness accepts the finish, so that a rule
cannot hold a run. The transcript records each rejection as `diff_gate`.

## Test of the new tests

After the first finish that passes the check, the harness runs the new
tests of the change on the code without the change (`testgate.py`). It
makes a git worktree of HEAD, copies the changed test files into it, runs
only the new test functions (Go `TestX`, Python `test_x`), and removes the
worktree. The work directory does not change. A new test that passes there
does not test the change. The harness sends the names to the model one
time in a run. The model fixes each test, or says in the summary why the
test can stay. A test that fails or does not compile without the change is
good.

The transcript records the result as `test_gate`. Set
`MAGI_APPRENTICE_TEST_GATE` to `false` to turn it off.

On the coding eval, the gate finds the tests that copy the logic of the
code (pr5, two runs) and a test whose input never reaches the change (pr7).
On the 38 cases of evals/review, it also finds a test in 2 of the 22
changes that a person approved: tests that check that something does not
happen.

## Model errors

A model error has a kind. A 402, or a 429 whose error type says that the money
or the quota is used up (for example `BudgetLimitError`), ends the call at
once with no retry: status `blocked_provider`. A call that fails after all its
retries is `model_unavailable`. Other errors are `error`.

## Self-review

When the model calls `finish` for the first time, and the check passed (or
there is no check command), the harness does not end the task. The harness runs
one `exec` call in the work directory. The call puts new files in the git index
with `git add --intent-to-add --all`. Then it runs `git diff --stat` and
`git diff`. This way the diff also shows new files. At the end, the call runs
`git reset -q`, so the index is as it was before the review. The diff is cut to
`MAGI_APPRENTICE_TOOL_OUTPUT_CHARS` characters.

The harness rejects the `finish` call. The tool result has the diff and a
review text. The text tells the model to review the change as a strict reviewer
of the repository: each part of the task instructions, the project
instructions, no unrelated change, no debug output, tests for each new
behavior, and clear names and comments. Then the model calls `finish` again
with the summary. When it changes files, it runs the check again first.

The second `finish` call ends the task as usual. The check gate applies to it.
The review happens once in each run. The transcript records the review as
`self_review`, with the size of the diff in characters.

The review does not happen in these cases:

- `MAGI_APPRENTICE_SELF_REVIEW` is `false`.
- Fewer than 5 model calls are left.
- 80% of the time limit is used.

In the last two cases, the first `finish` call ends the task. The transcript
records the review as skipped near a limit.

## Reviewers

Two reviewers give a verdict on a finished change: `approve` or `revise`.
`evals/review` measures them against the decisions of a person.

- `review.py` reads the task, the review lessons, and the diff. Generated
  files are named, but their diff is not shown. The model gives its verdict
  in a JSON block.
- `review_agent.py` gets the same text, and read-only tools on a checkout
  of the change: `read_file`, `list_files`, `search`, and `git` with `show`,
  `log`, `diff`, `blame`, `grep`, and `ls-files`. It cannot edit, build, or
  run tests. It gives its verdict with the tool `verdict`.

The same rules apply to both. A blocker or an unmet requirement makes the
verdict `revise`. An answer with no valid verdict is `invalid`, and it
cannot approve. With more than one sample, the change is approved only
when every sample approves.

### Model review before the review of a person

`python -m magi_apprentice review --base COMMIT --instructions @FILE
--environment ENV --model NAME` reviews the change from COMMIT to the work
directory (`prereview.py`). The runner runs it in the check step, after
the checks pass, when `apprentice.review_model` is set in its
configuration. The summary goes into the review request, and the verdict
goes into the output `review.model_verdict`. A person still decides.

- The harness collects the context (`review_context.py`).
- Each lens of `review.py` gets one call: requirements, text, logic,
  tests, scope. The prompt does not say that the checks passed: with that
  text, the reviewer trusted the change and approved 7 of 16 changes that
  a person sent back (evals/review).
- The harness makes a blocker minor when the checks disprove it: a compile
  error or an undefined name, or a file mode that the patch does not change.
- A failed review is a summary that says so. The check step goes on.

The same review can run in the work round. `python -m magi_apprentice run
--review-model NAME` reviews the first finish that passes the check gate,
instead of the checklist of `SELF_REVIEW`. The apprentice gets the
blockers of two review samples, and then the checklist. It fixes a real
blocker, and it says in the finish summary why a false one is false. An
approval, a failed review, or a revise with no blockers gets the checklist
only: an approval of one review is not reliable.

With `--tester` (or `MAGI_APPRENTICE_TESTER=true`) and a review model, the
tester runs before the work review (`tester.py`). The tester is a second
run of the worker model with an empty context. It gets the sentences of
the task with a number each (S1, S2, ...), and the work directory with the
change. It writes one test file (`test_tester_probe.py` or
`tester_probe_test.go`) and runs it. It has 40 model calls and 20 minutes.
The harness does these parts itself:

- The finish of the tester goes back when a sentence has no test and no
  line that says why it has none, or when a Python test file of the
  tester has a fake, a stub, or a mock of its own.
- The harness runs the test file. The report of the tester is not used.
- A finding is a test that stops with an exception in a file of the
  change (a Go panic, or a Python traceback through such a file that does
  not end in a test file and is not an `AssertionError`). The tests that
  fail in a different way stay in the transcript only.
- The harness puts the work directory back as it was before the tester,
  so the tester cannot change the work.

Each finding goes to the apprentice before the blockers of the review,
with the sentence of the task, the failure, and the source of the test.
The transcript has the records of the tester with the prefix `tester_`,
and one record `tester` with the failed tests and the findings. The tester
is off by default. The runner passes the flag when `apprentice.tester` is
true and the work review is on.

Why only an exception is a finding: on fixed changes with known defects
(2026-11-21, the worker model on an RTX 3090), the tests of the tester
that failed on an assertion were wrong each time, also on two changes
that a person approved. In three of three runs, the tester found a change
that passed its check and its review and stopped with a `TypeError` on the
real `Tools` object (the tests of that change used a fake). It gave no
finding on nine other changes, four of them approved by a person. It did
not find the defects where the code runs and gives a wrong value.

Why it is off by default: in a comparison of two runs with the tester and
two runs without it, on three cases (2026-11-22), the tester gave no
finding in six runs and the verdict was no change. Each run of the tester
added 5 to 20 minutes.

Before a review round (the test gate, the work review, or the checklist),
the harness keeps the change that passed the check as a git tree object
(`git write-tree`). When the run then ends without a passing check (a loop,
a limit, a failed check), the harness restores that change and finishes
with its summary and a note. Thus a review round cannot lose a change that
passed the check. In evals/coding pr6, 10 review blockers made the
apprentice break its edits, and the run stopped in a loop with no change. The runner passes the flag
when `apprentice.work_review` is true and `apprentice.review_model` is set.

## Worker mode

```sh
python -m magi_apprentice worker [--queue apprentice] [--max-tasks N]
```

The worker claims a step from the queue, sends heartbeats on a background
thread, and sends progress notes: at the start, after each
`MAGI_APPRENTICE_PROGRESS_EVERY` tool calls, and at the end. The check
command and the review of the change write a note that starts with
"working:" when they start. A model call or a tool call also writes one
when there was no note for `MAGI_APPRENTICE_ALIVE_EVERY` seconds. The
stall check of Magi stops a task that writes no note for too long, so the
longest time with no note is this time plus one operation.

Assignment vars:

| Var | Use |
| --- | --- |
| `environment` | Execution environment ID. Required. |
| `instructions` | Task text. Required. |
| `workdir` | Work directory. Default `/work/repo`. |
| `title` | Short task title. Optional. |
| `check_command` | Check command. Default `MAGI_APPRENTICE_CHECK_COMMAND`. |
| `check_output` | Output of a failed check from an earlier attempt. |
| `review.comment` | Changes that a reviewer asked for. |
| `lessons` | Review lessons of this repository that relate to the task. The first message shows them before the task instructions. |
| `model` | A model name, or JSON with `name`, `temperature`, `max_tokens`, `max_steps`, `max_seconds`, `context_tokens`, `max_cost_usd` (dollars above 0, the rest of the limit of the task; see "Cost limit"). The base URL and the key cannot change through vars. See "Limits from the model endpoint". |

Outputs: `apprentice.summary`, `apprentice.transcript` (artifact digest), `apprentice.steps`,
`apprentice.status`, `apprentice.tool_calls`, `apprentice.check_passed` (when a check
ran), and `apprentice.blocked` (`true` after a blocked round, empty after the others). The
runner also writes `apprentice.prompt_tokens`, `apprentice.completion_tokens`, and
`apprentice.cached_tokens` when the value is more than 0. A local model with no cost also
gets these outputs. The runner and the worker write `apprentice.cost_usd` only when the cost
is more than 0, and the note of the round then shows it, for example "(cost $1.994)". The
token outputs are the totals of the round. The note of the work step shows each model
alone, the model of the run first, with the tokens in a short form, for example
"gemini-4-neon: 432k prompt (375k cached), 7.6k completion, $0.389; review
qwen3.6-35b-a3b: 118k prompt, 54k completion, $0". After
a blocked round, the next round gets `blocked.comment` (the comment of the person's
decision) in place of `review.comment`.

Outcomes:

- `done`: the apprentice finished, or it stopped at a step, time, or cost
  limit (`apprentice.status` tells which). The workflow checks are the independent
  judgment.
- `blocked`: status `loop`, `no_progress`, `stalled`, `blocked_provider`, or
  `model_unavailable`. The work stays in the environment. The code-change
  workflow starts a round with the backup model (step `backup`), or a person
  decides (step `blocked`). `apprentice.error` has the error of the model
  call.
- `fail`: an error that the apprentice cannot recover from, for example a model
  that does not answer. `error` has the cause.
- `retry`: the worker got SIGTERM during the task.
- No completion: the claim was lost (for example, the run was cancelled).

## Limits from the model endpoint

The limits of a run must fit the model that does the run. A compaction
limit above the context window of the engine makes each long call fail,
and a slow model needs more time for the same work.

Before a run, the apprentice asks the model endpoint for the limits of its
model name: `GET <base URL>/models/<name>`. Magi answers from the model
catalog (`docs/models.md`, "Limits of a run"):

| Field | Limit of the run |
| --- | --- |
| `context` | The tokens of the context window of the engine. The compaction limit is 91.5 % of it: 59965 for 65536. |
| `work_seconds` | The time limit of one work round. |
| `cost` | The cost of a paid model: `input_per_mtok`, `output_per_mtok`, `cached_input_per_mtok` (micro-dollars for each million tokens), and `max_run_usd`, the cost limit when the `model` var has no `max_cost_usd`. A model with no `cost` has no cost limit. |

The sequence is: a key of the `model` var (`context_tokens`,
`max_seconds`), then the limit of the endpoint, then the setting of the
worker (`MAGI_APPRENTICE_CONTEXT_TOKENS`, `MAGI_APPRENTICE_MAX_SECONDS`).
An endpoint that does not answer this request gives no limits. A question
keeps its own limits (60 model calls, 900 seconds).

## One-shot mode

```sh
# In an execution environment:
python -m magi_apprentice run --environment env_123 --instructions "Fix the failing test"
# On this host, in a directory (no isolation; for tests only):
python -m magi_apprentice run --local /tmp/work --instructions @task.txt \
  --check-command "python3 -m unittest" --transcript /tmp/t.jsonl
```

With `--question`, the instructions are a question, and the summary of the
result is the answer (see "Question mode").

The command prints a JSON result. The exit code is 0 when the task finished
and no check failed. The result has `usage` with the totals of the task:
`prompt_tokens`, `completion_tokens`, `cached_tokens`, and `cost` in US
dollars. `usage.models` has the same totals for each model of the task, the
model of the run first. Each item has `role` (`run`, `review`, or
`supervisor`) and `model`. The `result` record of the transcript has the
same `usage`.

## Configuration

| Variable | Default | Use |
| --- | --- | --- |
| `MAGI_MODEL_BASE_URL` | none (required) | Chat Completions base URL |
| `MAGI_MODEL_NAME` | `magi-coder` | Model name |
| `MAGI_MODEL_API_KEY_FILE` | none | File with the model API key |
| `MAGI_MODEL_API_KEY` | none | Key value, if no key file is set |
| `MAGI_MODEL_TIMEOUT` | `900` | The most time for one model call, in seconds |
| `MAGI_MODEL_FIRST_TIMEOUT` | `600` | The most time until the answer starts. Zen sends nothing until its answer is complete |
| `MAGI_MODEL_IDLE_TIMEOUT` | `90` | The most time between two chunks of a streamed answer. A provider that stops sending is retried after this time |
| `MAGI_MODEL_STREAM` | `true` | Stream the answers; `false` waits for the full answer (then the idle limit is the call limit) |
| `MAGI_MODEL_MAX_RETRIES` | `5` | Retries on 429, 5xx, connection errors, and idle or call timeouts |
| `MAGI_MODEL_BUSY_WAIT_S` | `1800` | The most time that one model call waits for a busy inference host. A host that stops its engine while the machine is busy answers 503 with `error.type` `host_busy` or `warming`. The apprentice waits the `Retry-After` seconds. It waits 30 s when the header is missing, and 120 s at most. These waits do not count as retries. The transcript records each wait as `model_wait` |
| `MAGI_MODEL_MAX_TOKENS` | `4096` | Output tokens for each reply |
| `MAGI_MODEL_TEMPERATURE` | `0.2` | Sampling temperature |
| `MAGI_WORKFLOW_URL` | none | WorkflowService base URL (worker mode) |
| `MAGI_EXECUTION_URL` | none | ExecutionService base URL |
| `MAGI_ARTIFACTS_URL` | none | ArtifactService base URL. If not set, no upload |
| `MAGI_TOKEN_FILE` | none | `run` on a runner: the file with the bearer secret of the execution API of the runner on loopback (`magi/runner/local.go`). The apprentice reads it again for each call. The worker does not use it |
| `MAGI_LINKCHAIN_URL` | none | The public URL of linkchain, for the own token of the apprentice (see "Own token for Magi") |
| `MAGI_LINKCHAIN_CREDENTIAL_FILE` | none | The file with the linkchain credential of the apprentice (see "Own token for Magi") |
| `MAGI_APPRENTICE_QUEUE` | `apprentice` | Workflow queue |
| `MAGI_APPRENTICE_WORKER_ID` | `apprentice-<host>-<pid>` | Worker name for claims |
| `MAGI_APPRENTICE_CHECK_COMMAND` | `./tools/check.sh` | Default check command (worker mode). Empty disables it |
| `MAGI_APPRENTICE_MAX_STEPS` | `60` | Model calls for each task |
| `MAGI_APPRENTICE_MAX_SECONDS` | `1800` | Wall-clock limit for each task |
| `MAGI_APPRENTICE_CONTEXT_TOKENS` | `24000` | Compaction threshold (estimate) |
| `MAGI_APPRENTICE_TOOL_OUTPUT_CHARS` | `8000` | Tool result size in the context |
| `MAGI_APPRENTICE_BASH_TIMEOUT` | `300` | Default bash timeout in seconds (maximum 1200) |
| `MAGI_APPRENTICE_PROGRESS_EVERY` | `5` | Tool calls between progress notes |
| `MAGI_APPRENTICE_ALIVE_EVERY` | `180` | Seconds with no progress note before an operation writes a "working:" note |
| `MAGI_APPRENTICE_CHECK_RETRIES` | `3` | Failed checks before `finish` is accepted |
| `MAGI_APPRENTICE_SELF_REVIEW` | `true` | One review request before the first accepted `finish`; `false` turns it off |
| `MAGI_APPRENTICE_TEST_GATE` | `true` | The new tests run once on the code without the change; `false` turns it off |
| `MAGI_APPRENTICE_SPEC_STEP` | `true` | With a review model: acceptance checks from the instructions before the work; `false` turns it off |
| `MAGI_APPRENTICE_TESTER` | `false` | With a review model: tests from the task text, run on the change before the work review |

### Own token for Magi

The apprentice sends a bearer token with each call to Magi (workflow,
execution, artifacts). The worker gets the token from a linkchain
credential (`MAGI_LINKCHAIN_URL` and `MAGI_LINKCHAIN_CREDENTIAL_FILE`).
This is the behavior of the Go programs (`lib/authn/README.md`, "Own
tokens").

`run` on a runner calls only the execution API of the runner on
loopback. It sends the bearer secret of `MAGI_TOKEN_FILE`, which the
runner writes. The secret is not a token of linkchain, and it never goes
to Magi.

The rules of the configuration:

- The worker needs the two linkchain values. Without them, the worker
  does not start. The message names the two variables.
- Set the two linkchain values together. When only one is set, the
  apprentice does not start. The message names the two variables.
- With the two values, the linkchain form wins over `MAGI_TOKEN_FILE`.
- A magi1 token in `MAGI_TOKEN_FILE` is no token: the apprentice logs
  that magi1 tokens are removed, and sends no bearer token.
- The URL must be `https`. Only a test can use `http` with a loopback
  host.
- A credential file that is not there, or that has no credential, stops
  the start.

The linkchain form (`magi_apprentice/linkchain.py`) does these steps:

1. It exchanges the credential for a token of the audience `magi`
   (`TokenService/exchange` of the linkchain contract, with the generated
   client `clients/python/magi_linkchain` and the CBOR transport
   `magi_rpc`). The exchange has no bearer token.
2. It keeps the token, and gets a new one at 2/3 of its life, before the
   token expires. When a new token fails, it uses the kept token while it
   is valid.
3. At 2/3 of the life of the credential, it renews the credential with an
   exchange for the audience `linkchain`. It writes the new credential to
   the file atomically, with mode 600, before it uses it.
4. When linkchain refuses the renewal (an HTTP 4xx other than 429), it
   tries again after one hour. After another failure, it tries again after
   one minute. The current credential stays in use until it expires. A
   service credential does not renew: an admin writes a new file, and the
   apprentice starts again.

Only the token of the audience `magi` goes to Magi. The credential goes
only to linkchain. A magi1 token in the credential file stops the start,
so a magi1 token never goes to linkchain.

When the apprentice gets no token, the call to Magi has no bearer token
and fails with 401. The log tells the error of linkchain.

`deploy/render.py` sets the two variables, and mounts the credential from
the Secret `magi-linkchain-apprentice` (`deploy/README.md`, "Linkchain
credentials").

### Known follow-up

The apprentice keeps its model key file (`MAGI_MODEL_API_KEY_FILE`).

- A runner with a linkchain credential writes its current linkchain token
  to `<state_dir>/magi-token` before each apprentice starts. It gives this
  file as `MAGI_MODEL_API_KEY_FILE`.
- The apprentice reads `MAGI_MODEL_API_KEY_FILE` once, at its start. A
  linkchain token lives for a short time (one hour). A run that is longer
  than the remaining life of the token gets 401 on its model calls.
- A later change makes the apprentice read the key file again for each
  call.

For llama.cpp, start `llama-server` with `--jinja`. For a hosted provider,
change only the base URL, the model name, and the key file.

## Secrets

The transcript and the model context do not contain these values:

- The model API key, the Magi bearer token, and the linkchain credential.
- The values of environment variables with `TOKEN`, `KEY`, `SECRET`,
  `PASSWORD`, `PASSWD`, or `CREDENTIAL` in the name.

The harness replaces each of these values with `[REDACTED]`. Values shorter
than 6 characters are not replaced.

## Image

```sh
docker build -f primitives/apprentice/Dockerfile -t magi-apprentice .
```

Build from the repository root. The image copies the generated clients from
`clients/python`. It runs as user 10001. The default command is `worker`.

`tools/build-images.sh` builds the first image. After that, the release of
a change rolls out the apprentice when the change touches a file that the
Dockerfile copies (`apprenticeService` in `magi/compose/release.go`). The
build of the release is an archive of these Python files. The release
puts the files on the image that the apprentice runs now, and hides each
file that the change removes. Python, the user, and the environment of
that image stay. A change of the base image or of the build steps (for
example a new Python, or a change of `RUN`, `ENV`, or `USER`) needs a hand
build. The release then leaves the apprentice out, and the health event
of the release tells the steps (`deploy/README.md`, "Services that a
release rolls out"). A new COPY line also needs a hand build. Change
`apprenticeCopies` in `magi/compose/release.go` with it. A test of
`magi/compose` keeps `apprenticeCopies` equal to the COPY lines of the
Dockerfile.

## Tests

```sh
cd primitives/apprentice
python3 -m unittest discover -s tests          # or: .venv/bin/python -m pytest
```

The unit tests use a scripted model, an in-memory execution client, and a
fake workflow and artifact service behind the generated clients. One test
uses the real HTTP transport.

`tests/test_linkchain.py` tests the own token against a fake linkchain on
the loopback address. The fake decodes and answers `TokenService/exchange`
with the generated codec of the linkchain contract, as
`lib/authn/tokens/tokenstest` does for Go. A fixture of the Go codec of
linkchain checks the bytes of the request and of the answer. The tests
cover the exchange, the kept token, the renewal of the file, a refused
exchange, a refused renewal, a magi1 token in the credential file or in
`MAGI_TOKEN_FILE`, a worker with no credential, and a configuration with
only one of the two values.

Live test with a real model. The tools run as local subprocesses in a
temporary directory:

```sh
MAGI_TEST_MODEL=1 MAGI_MODEL_BASE_URL=http://model.example.local/v1 \
MAGI_MODEL_API_KEY_FILE=/path/to/key python3 -m unittest discover -s tests -p test_live.py
```

## Known limits

- No streaming. A long reply waits for the full response.
- The environment cuts long output from the end. If a command writes more
  than 1 MiB, the end is lost; the tool result tells the model this.
- The token estimate is approximate before the first server response.
- The steering hook has no source in the workflow service yet.
- The apprentice does one task at a time. Run more workers for more parallel
  tasks.
- `--local` mode has no isolation. Use it only for tests.
