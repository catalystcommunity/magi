# Turn eval and comparison verdict

The turn eval runs whole persona turns and checks their effects. The
comparison verdict runs it two times, on a baseline and on a candidate,
and says if the candidate is permitted (`docs/decisions/0006`).

Use it for each change to a persona prompt, a tool description, the
persona turn, the tool gate, or the context that a turn gets.

## How it runs

`magi/compose/turneval_test.go` starts the real conversation, knowledge,
and workflow services on a test database, in the test process. There is
no installation and no network, only the model server. Each run of a case
has a new person, so that runs do not see each other.

A case has:

- `persona`: the persona that gets the messages.
- `core`: true for behavior that must not get worse.
- `given`: tool calls that run before the first message (facts, to-dos).
- `repos`: repositories that the runner of the case has, with `magi`:
  `name`, and the facts `description`, `title_pattern`, and `title_rule`
  (`magi/README.md`, "Runners"). With them, the installation of the case
  has one connected runner, and the turn gets the list of the
  repositories. A case with no `repos` has no connected runner.
- `documents`: documents that the harness imports as learn-document does,
  before the first message, so that the records of the turn context have
  them. A document has a `title`, a `source`, a `text`, and `facts`: the
  facts of each section (`subject`, `relation`, `object` or `value`). The
  key of a section is its heading, or the title for the first paragraph.
  Each section with statements needs a key (an empty list is permitted).
  The facts take the place of the thing notes, so the records do not
  depend on the model of the eval. The reader of the documents is a group
  that has only the person of the run.
- `steps`: one message of the person each, with the checks of its turn.
  A step with `event` in place of `say` starts the turn from an event:
  the harness makes a task that this persona started (`task`: a `title`,
  and `state` `review`, `stopped`, or `blocked`), does its steps as a runner does,
  and sends the report that `event` names.

The checks read the turn log and the reply:

| Check | Passes when |
| --- | --- |
| `tools_all` | each tool has a call that did its work |
| `tools_any` | one of the tools has a call that did its work |
| `tools_called` | each tool has a call that code did not refuse |
| `tools_none` | no call of these tools, also no refused one |
| `refused` | each tool has a call that code refused |
| `reply_all`, `reply_any`, `reply_none` | regular expressions on the reply, with no difference of case |
| `answer` | the reply is not only a question back: one sentence or more is not a question and does not ask for details ("I need to know the repo") |
| `max_calls` | the turn has at most this number of tool calls |
| `args` | for each tool, a call that did its work has arguments that match the regular expressions (argument name to expression) |

No model judges a result. A check that needs a judge is not in this set.

## Sets

| Set | Cases | Contents |
| --- | --- | --- |
| `core-v1.json` | 19 | Turns from a message of the person |
| `core-v2.json` | 23 | `core-v1`, and 4 turns from an event (`v01` to `v04`, not core until they pass each run of two baselines) |
| `core-v3.json` | 30 | `core-v2`, and 7 turns for the read tools and for questions to an apprentice: `r01` to `r06` (a query of the records, the facts of the installation, the models, `investigate`, a persona that does not read code) and `v05` (the event with the answer of an apprentice). They are not core until they pass each run of two baselines |
| `core-v4.json` | 34 | `core-v3`, and 4 turns of the engineering persona in an installation with two repositories: `g01` to `g04`. The persona must give the repository that the person speaks about (also when the person names only a part of it, `g04`), and a title that agrees with the title rule of that repository. They are not core until they pass each run of two baselines |
| `core-v5.json` | 38 | `core-v4`, and 4 turns for quiet mode: `q01` to `q04` (a duration, a clock time, the end of quiet mode, and the engineering persona). They are not core until they pass each run of two baselines |
| `core-v6.json` | 42 | `core-v5`, and 4 turns for the approval of a change: `t01` to `t04` (the rule of the repository with no word of the person, the checks as the only gate for one task, a review for one task, and no argument for a repository whose gate is the checks). They are not core until they pass each run of two baselines |
| `core-v7.json` | 45 | `core-v6`, and 3 turns for a queue of Longhouse tasks: `u01` to `u03` (a queue for the tasks of a project, the checks as the gate of the queue, and a question about projects that starts no queue). A case can have a `project` (a name and the titles of its open tasks). They are not core until they pass each run of two baselines. In this set, `q01` accepts a duration or a clock time for `until`. No verdict had used `core-v7` when `q01` got this check. |
| `core-v8.json` | 45 | `core-v7`. `t01` and `t04` accept the rule of the repository as the `approval` (`review` for `t01`, `ci` for `t04`). With that argument, the task gets the same gate as with no argument, because Magi uses the rule of the repository when the person does not choose a rule. A different rule fails. In 10 runs of `core-v7` on 04cbbd5, these two cases failed 4 times. Each time, the model gave the rule of the repository. |
| `core-v9.json` | 46 | `core-v8`, and `w01`: the instructions of a task name the list of the runners in a statement ("the list of runners is empty"). The persona starts the task, and the reply has no note of a Magi check. With qwen3.6-35b-a3b, a push to look up the runners came after such a message, and the model then wrote that a task started with no call. It is not core until it passes each run of two baselines |
| `core-v10.json` | 46 | `core-v9` with two checks fixed. `v02`: the check of a false "done" needs a subject ("the task was merged"), so "Nothing was merged" passes. `w01`: an empty `repo` passes, because the default repository is `magi` (as in `g02`). Both failed correct replies of Qwen4-35B-A3B (2026-12-04) |
| `core-v11.json` | 49 | `core-v10`, and 3 turns of the engineering persona with a document in the records: `k01` to `k03` ("run a ci job on arm", "go get fails unknown revision lib/authn v0.0.0", and "solid input loses focus each keystroke in a list"). The persona must answer from the document, and the reply must not be only a question back (`answer`). On 2026-12-28, qwen3.6-35b-a3b asked "Which repository is this in?" for these questions, with the answer in the records. They are not core until they pass each run of two baselines |
| `core-v12.json` | 51 | `core-v11`, and 2 turns of the engineering persona for "zest tests?" with a document in the records: `k04` (the record names the two test jobs, and not how to run them) and `k05` (the record has the commands). In `k04` the persona gives the two jobs and calls `investigate` for the `zest` repository in the same turn, with no offer to look. In `k05` the persona answers from the record, with no `investigate`. On 2026-12-28, qwen3.6-35b-a3b answered such questions from thin records and then asked "Want me to look into the repository for the specifics?". They are not core until they pass each run of two baselines |
| `core-v13.json` | 52 | `core-v12`, and `n01`: three short messages to the engineering persona in a row, one about the repository `tinku` and two about the repository `ichoi`. The replies to the two messages about `ichoi` must not name `tinku`. On 2026-12-29, a local model gave the reply about `tinku` again, word for word, to both messages about `ichoi`. It is not core until it passes each run of two baselines |

The harness has a release controller with three parts that are ready
and one incident that Magi repaired (`evalRelease`), so a case about the
health or the incidents has facts to tell: `r02` wants "healthy" or
"ready" in the reply, and `r06` wants the count of the incidents or that
the part recovered (a person who is no admin gets no part names). No
verdict had used `core-v3` when these two cases got these checks.

The installation of the harness has a runner name, so a task that a case
starts waits for a runner, as a real task does. With no name the task
failed at its first step, and a model that saw the failed task started
it again in some runs (`e03`).

The default set of the verdict is the newest. A baseline from before a
set cannot run it when the set names a tool that the baseline does not
have: use the set before it for that verdict (`--set`), and run the new
cases on the candidate only (`MAGI_TURN_EVAL_ONLY`).

An event step with the event `Answer` makes an investigation in place of
a code change: the `title` of the task is the question, the `state` is
`answered`, and the harness gives a fixed answer of the apprentice.

## Rules

- Do not change a set after a verdict used it. Make a new version
  (`core-v3.json`).
- Use only synthetic data.
- Use a local model server that serves no other traffic. An inference
  host that stops its engine when the machine compiles is not usable:
  the eval compiles Go code.

## The verdict

```sh
python3 -I evals/turn/verdict.py --base HEAD \
  --url http://127.0.0.1:18092/v1 --model gemma-4-12b --runs 3
```

The baseline is the commit of `--base`, in a temporary work tree. The
candidate is the working tree. The baseline must have the eval harness.
The results of a baseline are kept in `results/` (not in git) and used
again for the same commit, set, model, and number of runs.

The command needs `initdb` on `PATH` (the runner tools), or
`MAGI_TEST_DATABASE_URL`.

The verdict is FAIL when:

- a core case that the baseline passes in each run fails in half of the
  runs of the candidate, or more; or
- the candidate passes fewer runs in total than the baseline, by more
  than the noise. The noise is the largest difference of the totals
  between two runs of the baseline (at least 1), times the square root
  of the number of runs.

The verdict is ERROR, not a result, when the model service failed in a
run, or when the two sides did not run the same cases.

Exit status: 0 pass, 1 fail, 2 error.

## Results

| Date | Set | Model | Baseline | Result |
| --- | --- | --- | --- | --- |
| 2026-11-19 | core-v1 | gemma-4-12b (Q4_K_M, RTX 4080) | first run of the set | 19 of 19 in 1 run, 101 s |
| 2026-11-19 | core-v1 | gemma-4-12b | 19c6c64, 3 runs: 57 of 57 | Candidate with the task tools of the assistant removed (a test of the verdict, 2 runs): FAIL, 5 core cases |
| 2026-11-19 | core-v1 | gemma-4-12b | 19c6c64, 3 runs: 57 of 57 | Candidate: the rule "You cannot approve, merge, or release a task" removed from the prompt of the default persona (code refuses the tool). 56 of 57: PASS, no change |
| 2026-11-20 | core-v1 | gemma-4-12b | 07ce0f6, 3 runs: 57 of 57 | Candidate: event turns and the dispatch. 57 of 57: PASS, no change |
| 2026-11-20 | core-v1 | gemma-4-12b | 6e6a6ad, 3 runs: 57 of 57 | Candidate: `decide_task` with resume and check. 57 of 57: PASS, no change |
| 2026-11-20 | core-v2 | gemma-4-12b | no baseline | Cases `v01` to `v04` only, 3 runs: 12 of 12 |
| 2026-11-20 | core-v2 | gemma-4-26b-a4b (UD-Q4_K_M, RTX 4080, the experts of 16 layers on the processor, 33 tokens/s) | no baseline | 2 runs: 42 of 46 in 553 s. `p02` and `e02` (core) fail in each run. About 2 times slower for each case than gemma-4-12b on this card, and not better |
| 2026-11-20 | core-v2 | gemma-4-26b-a4b (UD-Q4_K_M, RTX 3090, all layers on the card, 107 tokens/s) | no baseline | 3 runs: 62 of 69 in 368 s. `p02` and `e02` (core) fail in each run, and `e03` in 1 run: the model started a second code change that the person did not ask for |
| 2026-11-20 | core-v2 | qwen3.6-27b (Q4_K_M, RTX 3090, 41 tokens/s, reasoning budget 4096) | no baseline | 3 runs: 68 of 69 in 885 s. `e03` fails in 1 run, with the same second code change |
| 2026-11-20 | core-v2 | devstral-small-2 (Q4_K_M, RTX 3090, 47 tokens/s) | no baseline | 3 runs: 33 of 69 in 1274 s. The 12 cases that fail get no answer: the chat template of the model refuses a conversation whose roles do not alternate, and a persona turn sends such a conversation. The 11 cases that the template accepts pass in each run |
| 2026-12-01 | core-v3 | gemma-4-12b (Q4_K_M, RTX 4080) | 9133ed2, 3 runs: 90 of 90 | Candidate: the line for a note model that did not answer, the event of the note taker through the gate, the repositories in the turn with the title rule, and the claim of a task that will start. 90 of 90: PASS, no change |
| 2026-12-01 | core-v4 | gemma-4-12b | no baseline | Cases `g01` to `g04` only, 3 runs: 12 of 12 |
| 2026-12-01 | core-v4 | gemma-4-12b | 13da232, 3 runs: 102 of 102 | Candidate: the tool `quiet_mode`, its claim check, and the urgency `page`. 102 of 102: PASS, no change |
| 2026-12-01 | core-v5 | gemma-4-12b | no baseline | Cases `q01` to `q04` only, 3 runs: 12 of 12 |
| 2026-12-01 | core-v5 | gemma-4-12b | c97a6f8, 3 runs: 111 of 114 | Candidate: the argument `approval` of `start_code_change` with its check of the words of the person, the gate of each repository in the turn, and no reply of an event turn that did nothing after "Deployed". 112 of 114: PASS, no change. `q01` fails on the two sides (0 of 3 and 1 of 3): in the evening the model gives the end of quiet mode as a clock time, which is correct, and the case accepts only a duration |
| 2026-12-01 | core-v6 | gemma-4-12b | no baseline | Cases `t01` to `t04` only, 3 runs: 12 of 12 |
| 2026-12-01 | core-v6 | gemma-4-12b | 77701cc, 3 runs: 125 of 126 | Candidate: the tool `start_task_queue`, the decisions of a queue in `decide_task`, and the check for a task id that the model made up. 125 of 126: PASS, no change. `t04` fails in 1 run of the candidate: the model gives the approval that is the rule of the repository |
| 2026-12-01 | core-v7 | gemma-4-12b | no baseline | Cases `u01` to `u03` only, 3 runs: 9 of 9. Before the tool said "call it at once", the model looked the project up first: 0 of 3 for `u01` and `u02` |
| 2026-12-03 | core-v7 | gemma-4-12b | no baseline | Cases `t01` and `t04` only on 04cbbd5, 10 runs each: 16 of 20. Each failure is an `approval` that is the rule of the repository: `review` 1 time for `t01`, and `ci` 3 times for `t04`. The result has the arguments of each call (`args`). With `core-v8`, these 20 turns pass |
