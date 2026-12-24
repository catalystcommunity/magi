# workflow

The workflow primitive keeps workflow definitions and runs. A task step goes
to a worker through a Corndogs queue. A human step waits for a decision.

## API

Contract: `contracts/workflow.csil`, service `WorkflowService`.

| Operation | Who can call | What it does |
| --- | --- | --- |
| `put-definition` | Any caller. The first writer of a name owns it. Later writers must be the owner or have `workflow:act-as` or `workflow:admin`. | Validates the definition and stores the next revision. |
| `get-definition` | Any caller | Returns the latest revision. |
| `start` | Any caller. Set `owner` only with `workflow:act-as` or `workflow:admin`. | Starts a run on the latest revision. The run keeps that revision. The same `owner` and `key` return the same run. |
| `get-run`, `watch-run` | The owner, a decider of the waiting step, or `workflow:act-as`, `workflow:admin`, `workflow:decide`, `workflow:worker` | `watch-run` waits up to 30 seconds for `updated_ms` to become greater than `after_ms`. |
| `list-runs` | Any caller | Returns the caller's runs. With `workflow:act-as` or `workflow:admin`, returns all runs. With `waiting_for_me`, returns the runs that wait for a decision of the caller. With `active`, returns only the runs that are running or waiting, in one read. With `var` (`key=value`), returns only the runs whose var has that value. |
| `claim`, `heartbeat`, `progress`, `complete` | `workflow:worker` or `workflow:admin` | Claim takes a task from a queue and waits up to `wait_ms` (maximum 30 seconds). The lease is `lease_ms` (default 60 seconds). Complete with `exclusive` (`key=value`, and the outputs set that var) is refused (409) when a different active run of the definition has that var value. The service checks one such completion for each pair at a time. Progress with `cost_usd` keeps the dollars that the attempt spent so far in its progress note; the newest value counts, also after the worker is lost. |
| `decide` | The owner, a decider of the step, or `workflow:decide`, `workflow:act-as`, `workflow:admin` | Decides a waiting human step. The comment goes into `vars` as `<step>.comment`. The `vars` of the request merge into the run vars; a start variable or a `workflow.` variable cannot change (400). |
| `cancel` | The owner, or `workflow:act-as`, `workflow:admin` | Cancels the run and closes its queue tasks. |
| `reopen` | `workflow:act-as`, `workflow:admin` | Starts a run that succeeded or failed again at `step`. The run moves to the newest revision of its definition, which must have the step. `vars` merge into the run vars first; a start variable or a `workflow.` variable cannot change. `reason` becomes the first progress note of the step. A run that did not end, or a cancelled run, is refused (409). |

Step rules:

- An outcome that `next` does not map, or that maps to `""`, finishes the run
  as `succeeded`.
- Outcome `fail` without a mapping fails the run.
- Outcome `retry` without a mapping offers the task step again. After
  `max_attempts` (default 3) the run fails.
- When a lease expires, the sweep ends the attempt as `expired` and offers
  the step again with the next attempt. A worker that stops completes its
  step with the outcome `lost`: the step is offered again at once. These
  attempts lost their worker. They do not count against `max_attempts`.
  After more than 10 of them for one entry of a step, the run fails.
- A lease that is over does not end the claim: the sweep does. Until then a
  heartbeat keeps the step, and the service takes the result.
- After the service starts, and after its database did not answer, the
  sweep ends no lease for 90 seconds. The workers could not send heartbeats
  in that time.
- A claim token is good for one attempt only. A stale token gets error 409.
- Task outputs merge into `vars`. An output cannot change a variable that
  the run started with: those say for whom and where the run works, and a
  worker on a less trusted machine completes steps. `workflow.start` has
  their names. Names that start with `workflow.` are for the service.
- A human step can name `deciders`: subjects, or run variables as
  `${name}`. The run lists them in `waiting_for` while it waits. A decider
  can read the run and decide the step; after the step, the decider cannot
  read the run. An investigation uses this to ask another person.
- A human step with `wait_ms` ends after that time with `timeout_outcome`
  (default `timeout`). `decided_by` is `workflow:timeout`. The sweep does
  this.
- `wait_until` is a time (Unix milliseconds), or a run variable as
  `${name}` that holds one. The wait of the step ends then. An empty
  variable gives no time. With `wait_ms` too, the earlier time ends the
  wait. A time in the past ends the wait on the next sweep.
- `MemQueue` (`server/memqueue.go`) is a queue in memory for the tests of
  other modules. It is not for a service.

## Design

- PostgreSQL holds definitions, runs, task attempts, and leases. A transition
  locks the run row, so many replicas can run at the same time.
- Corndogs holds the queue tasks and their claims. The service uses only
  keyed submissions and guarded operations (Corndogs 0.8.0 or later). The
  submission key is `<run>/<history index>`. The Corndogs tasks have no
  timeout. This service controls the lease.
- Each replica runs a sweep every 500 ms. The sweep sends queue work again
  after a failure, expires leases, and returns a queue task to pending when
  a claim got to Corndogs but not to the database.

## How a claim waits

A claim with `wait_ms` waits for a task in its queue. It does not ask
Corndogs again and again.

- First, the claim asks Corndogs for a task. When the queue has no task,
  the claim waits.
- When this replica sends a task to a queue, it wakes all claims that wait
  on that queue. A request, the sweep, and the release of an unrecorded
  claim do this. A woken claim asks Corndogs at once.
- Only one woken claim gets the task. The other claims wait again.
- The claim registers before it asks Corndogs. Thus a submit between an
  empty answer and the start of the wait also wakes it.
- Some tasks become claimable with no submit of this replica: Corndogs
  ends a time-out or a backoff, or a different replica sends the task.
  For these tasks, the claim also asks Corndogs after a time. The first
  time is 1 second (`ClaimPoll`). After each empty answer, the time
  doubles, up to 5 seconds (`ClaimPollMax`). When the claim gets a task,
  the time is 1 second again.
- In a wait of 10 seconds with no task, a claim asks Corndogs 5 times: at
  0, 1, 3, 7, and 10 seconds.

## Start

The service checks the features of Corndogs at start. Corndogs can be
away for some seconds, for example when its pod restarts during a
release. Thus the service waits for the queue and does not stop.

- The HTTP server listens before the check.
- When the check fails, the service logs a warning with the error. Then
  it tries again. The first wait is 1 second. Each wait doubles, up to
  15 seconds.
- Until a check passes, `/healthz` answers 503. Kubernetes and the
  release controller see a pod that is not ready, not a crash. The
  release controller waits for a pod that is not ready until the time of
  the rollout ends. It rolls back a release at once for a container in
  `CrashLoopBackOff` (`primitives/release`).
- Until a check passes, `claim` answers 503 ("the queue is not ready").
  The other operations write their queue work only in the database. The
  sweep starts after the check, and it sends that work to the queue.
- The service stops only when Corndogs answers that it does not have a
  feature (a server before 0.8.0). Each later try gets the same answer.
  An error of the connection is not a reason to stop.
- A stop signal ends the wait.

## Configuration

| Flag | Variable | Default |
| --- | --- | --- |
| `-listen` | `MAGI_LISTEN` | `:8080` |
| | `MAGI_LINKCHAIN_ISSUER`, `MAGI_LINKCHAIN_JWKS` | required; the issuer of the linkchain tokens and its JWKS (`lib/authn/README.md`) |
| `-database-url` | `MAGI_DATABASE_URL` | required |
| `-corndogs-url` | `MAGI_CORNDOGS_URL` | required; comma-separated `host:port` (a `tcp://` prefix is permitted) |
| `-corndogs-queue-prefix` | `MAGI_CORNDOGS_QUEUE_PREFIX` | `magi.workflow.` |

Use one Corndogs installation, or one queue prefix, for each workflow
database.

## Write probe

`workflow probe-queue` is a second container in the pod of Corndogs
(`deploy/render.py`). Corndogs can accept connections and fail each
write, for example when its volume has an input/output error. Then the
TCP readiness probe of Corndogs passes.

- The queue `magi.probe.write` has one open probe task. For each
  `GET /healthz/write`, the probe writes that task again in its place
  (an update with the same state). Thus each probe is a write to the
  volume, and the file of the queue does not grow.
- The probe finds its task with a fixed submission key. When the task is
  gone, for example after a restore of the queue, the probe submits it
  again. A restart of the probe container finds the same task.
- The task has no timeout, so the clean-up of timed-out tasks does not
  touch it. No workflow uses the prefix `magi.probe.`, so no worker
  claims the task.
- The probe does not close its task. The file store of Corndogs keeps
  each closed task, and one closed task for each probe fills the volume.
- The status is 200 when the write ends in 5 seconds. Else the status is
  503, and the body gives the error.
- The readiness probe of the container calls it each 20 seconds. After 3
  failures the pod is not ready. The watch of the release controller
  restarts a pod that stays not ready (`docs/decisions/0015-health.md`).
- The probe does not check the features of Corndogs at start. Corndogs
  can start after the probe.

| Flag | Variable | Default |
| --- | --- | --- |
| `-listen` | `MAGI_LISTEN` | `:8081` |
| `-corndogs-url` | `MAGI_CORNDOGS_URL` | `127.0.0.1:5080` |

The release controller changes only the `workflow` container of the
`workflow` Deployment. The probe container gets a new image when you apply
the output of `deploy/render.py`.

## Run

```sh
go run ./cmd/workflow
```

Corndogs for development (file storage in memory):

```sh
docker run -d --name magi-test-corndogs --cpus 1 --memory 512m \
  -p 127.0.0.1:55080:5080 --tmpfs /data:uid=65532,gid=65532,size=64m \
  -e STORAGE_BACKEND=file -e CORNDOGS_FILESTORE_DIR=/data \
  -e CORNDOGS_SUBMISSION_KEY_POLICY=required -e CORNDOGS_TASK_GUARD_POLICY=required \
  containers.catalystsquad.com/public/catalystcommunity/corndogs:0.9.1@sha256:c5d7753e2cb4537a88271c7a42e0e3681822cccfa6730ce8472129ed9548c2aa
```

## Test

```sh
MAGI_TEST_DATABASE_URL='postgres://magi:magi-test@127.0.0.1:55432/postgres?sslmode=disable' \
MAGI_TEST_CORNDOGS_URL=127.0.0.1:55080 go test -race ./...
```

The tests run each case with an in-memory queue and with Corndogs. A test
skips when its variable is not set.

## Known limits

- `watch-run` reads the database every 500 ms. It does not use LISTEN/NOTIFY.
- A claim finds a task of a different replica, or the end of a time-out
  in Corndogs, only at its next poll: up to 5 seconds later.
- A lease expires on the next sweep, up to 500 ms after the lease ends.
- Corndogs keeps submission receipts for `CORNDOGS_RECEIPT_RETENTION`
  (default 1 hour). If Corndogs is unavailable for longer than that, a
  repeated submit can make a second queue task. The service closes a queue
  task that does not match the current attempt.
- There is no limit on definition size or the number of runs.
