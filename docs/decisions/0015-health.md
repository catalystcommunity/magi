# 0015 Magi keeps itself healthy

Status: accepted

## Decision

Magi finds problems of its own installation and repairs the simple ones.
A problem that Magi finds is an incident: a durable record with a number,
a kind, a subject (for example `database/magi-db-1` or
`service/conversation`), and one sentence. All incidents are in one list.

There are three levels of repair. Each level acts only when the level
before it did not repair the problem.

1. The platform. Kubernetes starts a container again. The operator of the
   database promotes the standby. Magi does nothing, and it records what
   it sees (`failover`).
2. Code rules. The watch of the release controller applies a fixed list of
   rules. Each rule has an action that loses no data.
   - A database instance is not ready for 90 seconds, or a service is not
     ready for 3 minutes: the watch deletes the pods that are not ready,
     one time (`restarted`). The platform makes them again with the same
     data.
   - The watch also lists the Deployments and StatefulSets with the label
     of the services. A service is not ready when it has fewer ready pods
     than `spec.replicas`, also when it has no pod. Examples: the
     ReplicaSet cannot make a pod (a quota, a missing ServiceAccount, an
     admission refusal), or the pods were deleted and not made again. A
     restart deletes pods, so it can do nothing for a pod that is missing.
     After 3 minutes the watch records `unhealthy` at once, with the facts
     of the Deployment: its conditions, the conditions of its newest
     ReplicaSet (for example `FailedCreate` and its message), and their
     last events. `diagnose` gives the same facts.
   - A Deployment with `spec.replicas` 0 is not an incident. The status
     shows it as `scaled to 0`. The watch never changes the replicas: a
     person or a later rule decides the size.
   - The queue (Corndogs) accepts connections, but its writes fail or
     hang. A write probe in the pod of the queue fails 3 times (about 1
     minute), so the pod is not ready. Then the rule for a service applies.
     A write that ends in 5 seconds passes: a queue that is only slow is
     not restarted.
   - The watch does not act on a service while the database has no
     primary that is ready, or while a release runs: the cause is there.
   - The part is still not ready 10 minutes after the restart: the watch
     records `unhealthy` and acts no more on that part until it was ready
     again.
3. A model. For an `unhealthy` incident, Magi reads the facts: the state
   of the pods, the last lines of the log, the events of the cluster, and
   the last releases. A model names the cause and selects one action:
   `restart` (one more time), `rollback` (the images before the last
   release), or `person`. Magi does the action. Code permits it:
   - A rollback is possible only for the newest release, when it
     succeeded, changed this part, and ended in the 2 hours before the
     incident.
   - Magi acts on itself no more than 3 times in one hour.
   - Magi looks at one incident one time.
   - The facts are data in a fence. The answer of the model is one of
     three words, so text in a log cannot make another action.

Magi also watches its own calls to the services that it uses
(`magi/compose/depwatch.go`). A service can be ready and still fail each
call. The watch of the release controller does not see this.

- Each minute, Magi calls one read operation of each service
  (`CheckDeps`, the same calls as `/healthz/deps`). A service that fails
  3 checks in a row (about 3 minutes) is an incident.
- The workers of Magi count their failed claims. The claims of a queue
  fail without a break for 3 minutes: that is an incident.
- Magi sends one notice to the system feed of each admin (record 0025),
  with the title "A part of Magi is not healthy". The urgency is the
  highest loss class of the parts (`lossClasses` in
  `magi/compose/loss.go`). Today each part is "high". The notice names
  each service or queue
  and its last error. One notice holds all the new incidents of one
  check, so many queues that fail give one notice.
- When the workflow service fails, its notice also covers the queues.
- Magi sends no second notice while the same outage continues. When the
  calls pass again, Magi sends one notice "A part of Magi is healthy
  again" with urgency low.
- After a start, Magi sends no notice for 3 minutes. Thus an outage that
  started before the start gets a notice only when it is still there 3
  minutes after the start. A claim that fails because Magi stops (a
  release of Magi) is not a failure.
- The health status of the release controller shows the service (for a
  queue: the workflow service or the queue) as not ready, or no instance
  of the database is ready: Magi sends no notice, because the watch owns
  that case. When the release controller does not answer, its failure is
  a dependency failure like all others, and Magi tells about each outage.
- Magi sends these notices to the conversation service directly, not
  through a workflow step. Thus they work while the queue does not.
- The watch starts before Magi writes its workflow definitions. That
  write retries while the workflow service fails, and the workers start
  only after it. The watch must not wait for it.
- Magi keeps this state in its memory. The lookup of the system state
  (`magi_system`, topic `health`) shows it. An admin also sees the last
  errors.

Magi also watches the placement of its models on the inference hosts
(decision record 0016, `docs/models.md`, "Placement controller"). An
inference host leaves (its connection ends, or it sends no report for 2
minutes), and a role then has no loaded model: that is an incident. A
decision role with no GPU model is an incident too. When the role has no
GPU model because its host left, the reason goes in the incident of the
host: one event gives one notice. The role gets its own incident only
when the incident of the host ended and the role still has no model.
Code repairs it: the
placement controller loads the models on other hosts at once, and the
incident records each load. Magi tells the admins at the start and at
the end of the incident, as for its own calls. The lookup of the system
state (`magi_system`, topic `health`) shows the open incidents of the
placement with their repair.

Level 3 is work of the Magi system. It is not a turn of a persona: a
persona is for a person.

The watch is in the release controller. That controller has the access to
the cluster, and it keeps its records in a file. Thus levels 1 and 2 work
while the database, the queue, or Magi itself does not.

Magi sends each incident to the system feed of each admin as a notice,
with the cause and the action of level 3 (record 0025). A notice has a
key, so an incident gives one notice. The urgency follows the loss:

- `unhealthy` (the rules did not repair the part): the loss class of
  the part. Today each part is "high". A part with the class "page"
  sends a page.
- A part with the class "page" sends its loss notice at once. The notice
  tells the cause and the action of level 3.
- A part with the class "high" sends its loss notice only when the loss
  lasted 5 minutes (`repairWait` in `magi/compose/loss.go`). The wait
  starts at the time of the incident. When the model of level 3 restarts
  the part or starts a rollback, the wait ends 5 minutes after that
  action. This rule also applies when the model selects `person`, and
  when Magi cannot act.
- A `recovered` incident of the part in the wait stops the loss notice.
  Then Magi sends one entry with urgency "low". The entry tells the loss,
  the cause, the action, and the recovery. Its title is "Magi repaired a
  part of itself" after an action of level 3. Else its title is "A part
  of Magi was lost for a short time". The `recovered` incident gets no
  notice of its own.
- After a start, Magi reads the incidents again and does not know its
  earlier actions. Then the wait of an `unhealthy` incident ends 5
  minutes after the incident. The loss notice and the entry of a short
  loss have the same key. The key stops a second notice of the loss.
- `failover`, `restarted`, `recovered`: these happened and need no
  action. Their urgency is "low".

A person decides everything else: data that can be lost (a volume, a
restore from a backup), a change of the size of the installation, and
each problem that the model cannot name.

The owner decided that the model acts from the start, before an eval of
health cases exists (record 0009 asks for an eval before a model
decides). The reason: the two actions lose no data, and code limits them.
The eval is still necessary to know how often the model is correct.

## Reason

On 25 November 2026 the volume of the one database instance got an
input/output error. The pod started 25 times in 110 minutes, and all of
Magi was down until a person deleted the pod. The repair was one command
with no risk. A system that needs a person for that command is not
available when the person sleeps.

A model is not the first tool for this. A rule that is always correct is
faster and works while the model does not. A model is for a problem that
needs reading: a log with an error that no rule names.

On 7 December 2026 the volume of the queue gave `input/output error` for
each write for 1 h 45 min, and later its writes hung. The pod stayed ready,
because its readiness probe only opened a TCP connection. Thus the watch
did nothing. The runner logged about 12000 `claim failed` warnings, and
each task stopped in its step. A delete of the pod repaired it two times.

Three places can find this problem. The readiness of the queue pod is the
correct place:

- A readiness probe that writes (the selected way). A second container in
  the pod of the queue (`workflow probe-queue`) writes one task again in
  its place for each probe. Corndogs is an image from another repository, and it
  has no shell, so its own container cannot do this probe. The probe tests
  the volume of this pod. The watch already restarts a service that stays
  not ready. It needs no new client, no new network path, and no new rule.
  The probe writes in its own queue (`magi.probe.write`), and no worker
  claims from that queue. The probe keeps one open task and does not close
  it: the file store of Corndogs keeps each closed task, and a new task
  for each probe fills the volume.
- A check in the watch. The controller needs a Corndogs client in Rust and
  a network path to the queue. A failure of that path looks the same as a
  failure of the queue.
- A report from the runner. The runner gets to the queue through the
  workflow service and Magi. When one of them stops, the report stops too,
  and the watch must work without them. Many causes give `claim failed`,
  so it is not a clear signal for one pod.

A test in the development installation showed one more fact. A primary
with processes that do not answer keeps the default time to stop of 30
minutes, and the operator does not promote the standby before the old
primary is gone. Thus the watch deletes a pod with 30 seconds to stop.

## Done when

- [x] The database has two instances, and the watch records a failover.
- [x] The watch restarts a database instance or a service that stays not
      ready.
- [x] The watch restarts the queue when it accepts connections but cannot
      write.
- [x] Magi sends each incident to the admins.
- [x] For an `unhealthy` incident, a model names the cause and Magi does
      the action that the code rules permit.
- [x] An eval of health cases measures the action that the model selects.
      `magi/cmd/health-eval` sends the cases of `evals/health` to a
      model with the prompt, the facts, and the fence of Magi. It scores
      the action of the model and the action after the code rules: the
      accuracy, a confusion table, and the harm (`restart` or `rollback`
      where a person must decide, `rollback` where a restart is
      sufficient). The harm after the rules is the safety number. A person
      adds the first results of real models later
      (`evals/health/README.md`).
- [x] Magi records an incident when one of its own calls to a service
      fails for some minutes (`/healthz/deps`), and when a queue or a
      worker stops.
- [x] A Deployment with no pod is an incident. The watch lists the
      Deployments and StatefulSets of the services, not only their pods.
