# 0012 A task that makes no progress is found and stopped

Status: done

## Decision

A check above the coding harness looks at each task that runs. A task
writes a status line at a regular interval. The check finds a task that
wrote no line, or that repeats the same actions, and stops it or tells
the persona that started it.

The check interval and the loop limit are settings of the task, so that
a task that wastes model time is stopped sooner where capacity is small.

## Reason

A task in a loop holds a runner and the local model for hours. Nothing
above the harness sees it.

## Done when

A test runs a task that repeats one action, and the task stops within
the configured time with a reason that the persona can read.

## Progress

Done (`magi/compose/stall.go`). Each minute (`MAGI_STALL_EVERY`) Magi
looks at each task whose apprentice works. It stops a task when:

- the apprentice wrote no status line for `MAGI_STALL_AFTER` (default
  `30m`); the run variable `stall_ms` of a task replaces the time; or
- the last `MAGI_STALL_REPEAT` status lines (default 6) have the same
  actions; the run variable `stall_repeat` replaces the number.

The default time is longer than one operation of the apprentice (a check
command can run for 20 minutes). The apprentice writes a "working:" line
when the check or the review starts, and when an operation starts after 3
minutes with no line. Before that, the check stopped three tasks of a
slow model (41 tokens/s) while their review ran.

The time of a quiet task starts when the check first sees the step with
a worker, because a step can wait in the queue of a runner.

A stalled code change on a runner is not cancelled at once (2026-11-30).
Magi asks the runner to end the work step, in the answer to the next
heartbeat. The runner stops the apprentice and completes the step with
the status `stalled`. The work stays in the environment, and the
workflow goes on as after a stop of a guard: the checks decide about a
change, then the backup model gets a round, then a person decides.
Before, the cancel removed the environment: one eval run lost 2 hours of
work, and it got no round with the backup model.

When the runner does not end the step in 5 minutes, the run is cancelled
with the reason. The person gets a notice, and the persona that started
the task gets the event (record 0009).

A question to an apprentice (an investigation) has the same check. A
person waits for its answer, so two times are shorter, and code sets
them:

- The quiet time is 20 minutes at most. The apprentice of a question
  stops itself after 15 minutes.
- A question that no runner takes for 15 minutes is stopped (the runner
  is off, or it is busy). A code change can wait for a runner.

A stalled question is cancelled at once. The person gets "I stopped the
question ...: there is no answer", with the reason.

Tests: `TestStallCheckStopsATaskThatRepeats`,
`TestStallCheckStopsAQuietTask`, `TestStallCheckStopsAQuestion`,
`TestStallCheckAsksTheRunnerFirst`, and
`TestStopRequestEndsTheApprenticeAndCompletesTheStep` (the runner).

Open: no request sets `stall_ms` or `stall_repeat` of one task yet. The
settings of the installation apply to all tasks.
