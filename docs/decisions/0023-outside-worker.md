# 0023 An outside coding agent can do the work of a code change

Status: accepted

## Decision

The work rounds of a code change can go to an outside worker: a coding
agent of the person who owns the runner (Claude Code, Codex), on the
runner host. The apprentice with a model of the catalog stays for the
other runs.

- The runner configuration names the workers (`workers`) and the order of
  choice for a run that names no model (`apprentice.workers`). A run whose
  model var names a worker gets that worker. A run that names a model of
  the catalog (an eval run) gets the apprentice. A question always gets
  the apprentice.
- The worker runs in the view of the checker: an empty home directory, no
  variables of the runner, a copy of the tree of the task. It never runs
  in the sandbox of the task, and its sign-in never goes into the sandbox.
  The runner reads the sign-in from a file and gives it only to the
  command.
- The runner takes the diff of the copy and applies it in the work
  directory of the task. The git directory of the copy is outside the
  view, so the agent cannot write a git configuration that runs on the
  host.
- After a round, the steps are the same as after a round of the
  apprentice: the check, the checker, the gate, and the review of a
  person. A failed check gives the worker a new round with the output of
  the check. The local review model does not review the work of a worker:
  the checker does.
- A worker with `public_only` works only on a repository with `public`.
  Code enforces this rule, also when a run names the worker.
- The worker has no network. Its Go modules come only from the module
  cache of the runner, read-only in the view. The worker writes "NEED
  MODULE: <module path>@<version>" in its summary for each module that is
  not in the cache. With `module_fetch` in the configuration of the
  worker, the runner downloads each such module on the host (at most 20
  for each round, only canonical versions), and the worker gets another
  round. That round counts as a failed check does. Without
  `module_fetch`, the runner downloads nothing.

## Reason

The GPU of the coding model is also the GPU of the model evals. A local
model eval takes the GPU for a day. With an outside worker, Magi changes
its own code while the eval runs, and the evals measure the local models
with no other load. The person owns the sign-in of each agent, and an
unchanged binary of the agent does the work, so Magi brokers no
credential.

The view of a worker has no network: a worker cannot download code that
it then runs on the host. The runner downloads only exact module
versions, through the module proxy and the checksum database of the
configuration, with a fixed environment. The worker reads them from the
cache. Before `module_fetch`, an operator had to
download each new module by hand.

## Done when

- A code change of the magi repository with no model finishes with the
  Claude Code worker while an eval run uses the local model on the same
  runner.
- A run that names the Codex worker on a private repository fails, and a
  run with no model on a private repository never gets Codex.
