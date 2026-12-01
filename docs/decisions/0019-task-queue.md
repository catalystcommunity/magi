# 0019 Code runs a queue of Longhouse tasks

Status: accepted

## Decision

A person can give a persona the open tasks of one Longhouse project
("work through the tasks of Shop polish"). Magi does them as code
changes, one at a time. The workflow `task-queue` is the queue.

Code runs the queue:

- It reads the open tasks of the project before each task, so the person
  can add a task, close one, or change the order while the queue runs.
- It starts one code change for a task and waits for its end.
- It closes the Longhouse task, with a comment that names the code change
  and the pull request, only when the change is on the default branch of
  its repository.
- It stops at a change that fails and tells the person. The person
  decides: `retry`, `skip`, or `stop`. The next task can build on the one
  that failed, so the queue does not go on by itself.
- One queue works on one project at one time.

A model does one thing for each task. It reads the task and the list of
the repositories, and it writes the repository, the title, and the
instructions for the apprentice. Or it says that the task is not a change
to a repository that Magi knows; that task stays open, and the queue goes
on. The text of the task is data for the model.

The queue has the authority of the message that started it. Each code
change has the gate of its repository (record 0018), or the gate that the
person gave for the queue.

## Reason

A persona that starts a code change for each task in one turn starts them
all at the same time, and the changes conflict. A persona that starts the
next task from an event of the task before it is a chain of events with
no message of a person, which the loop limit stops (record 0009). The
order, the wait, and the stop are rules, so code has them.

The model writes the instructions because it reads what the person wrote
and knows the repositories. It does not decide what happens after.

## Limits

- The list of tasks is one Longhouse project.
- The queue does one task at a time. Two tasks in different repositories
  do not run at the same time.
- A queue does not start a task that is not a code change (a question, a
  purchase).

## Done when

- The workflow, the tool `start_task_queue`, and the decisions of a queue
  that stopped are there. Done: `magi/compose/queue.go`.
