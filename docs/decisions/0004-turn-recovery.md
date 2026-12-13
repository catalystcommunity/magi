# 0004 A turn that starts again does not repeat its effects

Status: done

## Decision

A persona turn can stop before it completes: the process stops, or the
worker loses its claim. The turn then starts again. The second start
must not repeat an effect of the first.

- The reply has a key made from the utterance that it answers
  (`PostRequest.key`). A second post with the key writes nothing.
- A turn that posted its reply records that on the utterance. A start
  that finds the record does nothing more.
- Each tool call that changes something has a key made from the tool and
  its arguments. `toolGate` keeps the result on the utterance of the turn
  (annotation kind `effect`). The same call in a later start, or a second
  time in the same start, gets the first result and does not run.
- A task that a turn starts has the key of its effect, so that the start
  is safe when Magi stops between the start and the record.
- Before a tool call with an effect runs, `toolGate` writes an annotation
  of kind `intent` (`{key, tool, args, started_ms}`) on the utterance.
  When that write fails, the gate refuses the call (record 0005). A call
  with no intent record does not run. A refusal, a request for a
  confirmation, or "Not recorded" closes the intent (`intent-gone`). An
  error does not close it: the change can be there and its answer lost.
- At the start of a turn, Magi settles each intent that has no effect,
  with the arguments of the intent, before the model runs
  (`magi/compose/settle.go`). The table `toolSettle` has one entry for
  each tool with an effect, and a test fails when a tool has no entry.
  There are three kinds:
  - again: the handler runs again, and its key turns the run into a
    look-up. These are the workflow starts, `create_event`,
    `send_notice`, and the tools that record one time for one input
    (`remember`, `record_event`, `make_page`, `quiet_mode`,
    `connect_account`). `record_event` sends the key of the effect in
    `RecordEpisodeRequest.key`. `send_notice` looks for a notice of the
    utterance of its key, and sends the notice when there is none.
  - find: Magi looks in Longhouse for the task, the project, or the
    comment, by the member of the person, after the intent started.
  - state: Magi reads the target (`decide_task`, `cancel_task`,
    `finish_todo`, `change_todo`, `change_event`, `cancel_event`,
    `change_knowledge`, the fields of `update_longhouse_task`). When the
    target has the requested state, the result is "Complete".
- A settle that finds the effect keeps it as an effect. When it finds no
  effect, Magi closes the intent, and the model decides again. When the
  settle cannot know, the action is in doubt: the gate refuses the same
  call in this turn, and the model gets the text "Magi does not know if
  this action is complete. Tell the person."
- A turn that starts again tells the model which actions are complete.
- A turn starts at most two times. When the second start fails, the
  persona posts a short message that says that it could not complete the
  request.
- A worker that loses its claim stops its work on the step and reports
  nothing.

## Reason

A turn that starts again from the beginning can post a second reply or
start a second task. A person then sees double work, and a task costs
model time two times.

## Done when

A test stops a turn after each effect, starts it again, and counts each
effect exactly one time. Done: `magi/compose/turn_recovery_test.go`,
`worker_test.go`.

A test stops a turn after an external change and before its answer (a
Longhouse task, project, and comment, `create_event`, `send_notice`),
starts it again, and counts each change exactly one time. Done:
`magi/compose/turn_recovery_test.go`. A person must also do a real
restart after the deploy: delete the pod, and kill the process during
`add_longhouse_task`. Then count the tasks.

## Open

- When the process stops during the second start, the run fails and the
  person gets no message. The event work (record 0009) closes this: a
  failed run is an event.
- The settle of an external change cannot close these cases:
  - A look-up fails because the external system does not answer at the
    restart. Magi keeps the action in doubt: the gate does not run it
    again in the turn, and the model tells the person.
  - A look-up of Longhouse reads one page of 500 records. Longhouse pages
    with an offset, and a delete between two pages can hide a record.
    When the page is full and does not have the effect, Magi keeps the
    action in doubt.
  - A look-up finds an action of the person that is the same as the
    action of Magi (the same title in the same minutes). Magi then counts
    the task of the person as its own.
  - The person deletes or renames the effect before the restart. Magi
    then does not find it, and the model can make the change again.
  - A new external system that has no key and no look-up. Its tool must
    have an entry in `toolSettle`, but only a look-up of that system
    makes the entry correct.
- A new message of the person starts a new turn. A request in it to do
  the action again runs.
