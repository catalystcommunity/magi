# 0020 A task lives through a restart of each other part

Status: accepted

## Decision

A task (a run of a code change, of an investigation, or of a task queue)
must not fail, and must not stop for all time, because a different part
of the installation started again. The parts are Magi, the workflow
service, a runner, an inference host, and a database.

- A step whose worker is gone is given to a worker again. The task goes
  on from the work that is kept.
- A worker that is lost is not a failure of the step. It does not use the
  attempts of the step.
- A result that a worker has is not thrown away. The worker sends it
  until the workflow service has it.
- No task stays `running` with no worker and no person that it waits
  for. Magi finds such a task and tells the person.
- No environment stays alive for a task that ended.

"Do not release Magi while a task works" is not a rule of the
installation. An installation that needs that rule has a defect.

## Rules of the lease

| Rule | Where |
| --- | --- |
| A step of a runner has a lease of 5 minutes. Each call of the runner for the step starts the lease again. The runner sends a heartbeat each 30 seconds, with a time limit for each heartbeat. | `runnerLease` in `magi/compose/runner.go`, `heartbeatEvery` in `magi/runner/runner.go` |
| A lease that is over does not end a claim. Only the sweep of the workflow service ends it. Until then a late heartbeat keeps the step, and a result is good. | `primitives/workflow/store`, `claimed` in `primitives/workflow/server` |
| After the sweep was blind (the service started, the database did not answer, or the database made a pass wait for 5 seconds at the list of tasks or at the lock of a run), it ends no lease for 90 seconds. In that time the workers could not send heartbeats either. A queue that is slow does not count. | `Sweep` in `primitives/workflow/server/sweep.go` |
| An attempt that lost its worker ends as `expired` (the lease) or `lost` (the worker gave the step back). The step is offered again. These attempts do not count against `max_attempts`. More than 10 of them for one entry of a step fail the run: such a step ends its worker each time. A definition cannot map `lost` to a next step. | `retry` in `primitives/workflow/server/engine.go` |
| A worker that stops (Magi at a release, a runner at a stop) completes each of its steps with the outcome `lost`. The next worker gets the step at once. A runner waits 20 seconds for that before it ends, and Magi 15 seconds. A step that ends at that same moment is given back too. | `magi/compose/worker.go`, `handle` in `magi/runner/runner.go` |
| A runner keeps the claim of each step that it works on in a file. A runner process that ends with no word (a kill, a loss of power) leaves the files, and the next process gives those steps back when it starts. Without that, such a step waits for the end of its lease (5 minutes). | `keepClaim`, `giveBackOld` in `magi/runner/runner.go` |
| A worker sends the result of a step until the service has it or refuses it, for 30 minutes. The heartbeats go on in that time. A worker that stops in that time sends the result one more time. | the same |
| A step of a runner that got no answer of Magi after that wait did not fail. The runner gives it back. | `notReached` in `magi/runner/runner.go` |
| A client sends a request again while the service has no open port: the request was not sent, so a second try is safe for each operation. Magi does this for 30 seconds for the primitives that the steps of a task use. A client does not send a request again after a different error: the service can have done the work, also when a gateway answers 502. | `Retry` in `lib/rpc` |
| A call of a step of a runner waits for Magi for 10 minutes: no connection, the answer of a gateway, or an error of Magi that is not about the request (5xx). Only the operations that are safe to do two times wait in this way: the reads, and the write of an artifact. A status line and a message of a step do not wait: Magi can have them from the first try. They are lost while Magi is away. | `Transport` in `magi/runner/runner.go` |
| Only Magi itself can say that a run or a claim is gone (404, 409). An answer is of a service when it has the error form of the RPC library with the code of the HTTP status. Each other answer is of a gateway, and it changes nothing: a runner does not remove the work of a run, does not throw a result away, and does not give a sandbox the host network because of it. A service that forwards the answer of a gateway gives 502. A 4xx of a gateway about the request itself (400, 401, 403, 413) ends the tries. | `rpc.FromService`, `rpc.Refused` |
| A runner installs an update only when no step runs and no claim is open. While the update waits, the runner claims the steps of its runs in flight: the runs with an environment on this runner (check, merge, publish, pr-*, deploy, cleanup, and the next work round). Thus the update waits only for the end of these runs, and no run waits behind the update for a step that it needs. The runner does not claim a step that starts a new run: it opens no claim of prepare. A claim can give a step of a run with no environment on this runner, for example a publish of a run that a different runner worked on. The runner holds that step with heartbeats and does not run it, and it gives the step back once when the update starts. It does not give the step back at each claim: the workflow service fails a run whose step lost its worker more than MaxLost times. After 1 minute the runner claims no step. After 1 minute more it gives back each work, investigate, study, and check step that still runs, and the new release runs them again. Thus a new run waits approximately 2 minutes for an update, and not for the longest step of a different run: with 25 minutes, a check held an investigation until Magi stopped it (2026-12-30). The runners list and the log of the runner tell "update waiting: N runs in flight". Before this rule, a waiting update stopped all claims: the check steps of three runs waited for more than 45 minutes behind the work steps of other runs (2026-12-13). | `openClaim`, `claimAndRun`, `hold`, `updateGrace` in `magi/runner/runner.go`, `update`, `status`, `updateStepWait`, `giveBackLong` in `magi/runner/update.go` |
| An inference host switches to a new version only when no request is in flight. It waits for a moment with no request, then refuses new requests with the type `warming`, so that Magi uses a different provider for them. After 10 minutes with requests in flight all the time, it refuses new requests at once and waits for the requests in flight. | `Drain` in `primitives/inference/host`, `primitives/inference/update` |

## State

| Part | State |
| --- | --- |
| The lease, the result, and the hand-back (the table above) | Done |
| A step that runs again goes on where it was | Done (`magi/runner/resume.go`). The check step does not run the check command, the checker, or the model review again when that part is done for the same files. The work step uses the plan that is there, and the apprentice learns that the files have the work until then, with the list of the last 40 tool calls of the attempt before (from its transcript, which is in the directory of the environment). The apprentice does not get the conversation of the attempt before. An outside worker works on a copy of the tree in the state directory of the runner (`workers/<run>.<step>`). When the runner stops during the step, it applies the diff of the copy in the work directory of the task before it gives the step back, and it removes the copy. The service unit of the runner has `KillMode=mixed`: at a stop, systemd sends SIGTERM to the runner first, and the task VMs run until the runner ended. The runner removes a copy only when the work directory has its diff, or when the copy has no diff. When the apply fails (for example, the VM stopped first), the copy stays. The next attempt of the step applies it before it makes its own copy, and starts the VM again for that. A runner process that ended with no word leaves the copy; the next process applies its diff when it gives the old steps back, before its loops start. A diff that the work directory has already is not applied again. The step gets the status line "The runner stopped; the work of the outside worker until then is kept". The next attempt starts from that work, and the worker gets the note that the work started before (`keepCopy`, `keepOldCopies` in `magi/runner`). When git apply refuses the diff of a copy at the start of an attempt, the runner sets the copy aside for a person (`workers/<run>.<step>.failed-<time>`), the step gets a status line about it, and the attempt starts from the tree of the task. The copies of a run whose environment the runner removes are set aside too. The runner removes a copy that was set aside after 7 days (`setCopyAside`, `dropAsideCopies`). |
| A model that is away for some minutes does not block a task for a person | Done. The apprentice waits up to 30 minutes for a model that is not reachable, with a status line each minute, and these waits do not use the retries (`primitives/apprentice/magi_apprentice/model.py`). After a longer outage the task waits at "blocked" with the status `model_unavailable`; Magi then asks the model of the work each minute, and when it answers, Magi resumes the task itself, at most 3 times for one task, and tells the owner (`magi/compose/modelback.go`). |
| Magi finds a task that nobody works on and tells its owner, one time for each attempt of a step: a step that no worker took for 10 minutes (the runner is not connected; or the runner is connected with no work, which is a defect; or a step of Magi itself did not start), a step that waits behind a different task of its runner for 3 hours, and a step that a worker holds for 3 hours with no news | Done (`magi/compose/unattended.go`). Magi tells the person; it does not move the task to a different runner, and it does not put a task back that the queue lost. |
| Tests with real restarts of each part in each step | Done (2026-12-08, development installation, real tasks). The workflow service at prepare, the Magi server at work, a delete of the database primary at work (the standby took over during check), the queue while a task waited at review, a runner at merge, Magi itself at its own release (the new process resumed the same release), and a runner at the work of an outside worker: a stop with `systemctl restart` and a `kill -9` of the runner process. Each step went on or ran again with the work kept. The tests found two defects, now repaired: the work of an outside worker was lost when the runner stopped, and the release controller could not release itself (`primitives/release`, "The release of the controller itself"). Not tested: a restart of an inference host during a step that uses a local model. |

## Why

The person gives a task and goes away. A release of Magi is a normal
event: Magi releases itself after each of its own changes, and a runner
updates itself after that. Before this record, a step of a runner had a
lease of 60 seconds after its first heartbeat and sent a heartbeat each
40 seconds, so one slow heartbeat ended the step. The long steps had 2
attempts, and an attempt that lost its worker used one. A result was sent
one time. Each failed call of a step failed the run.
