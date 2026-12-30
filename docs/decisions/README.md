# Decision records

A decision record states one decision about how Magi works, and why. Read
the records before you change the area that a record names. A change that
goes against a record must change the record in the same commit.

Each record has the same parts: the status, the decision, the reason, and
the condition that shows the work is complete ("Done when").

Status values: `accepted` (decided, work not complete), `done` (the code
obeys the record), `replaced` (a later record replaces it).

| Record | Decision | Status |
| --- | --- | --- |
| [0001](0001-architecture-rules-are-scripts.md) | Architecture rules are scripts that fail the check | done |
| [0002](0002-decision-records.md) | Decisions are records in this directory | done |
| [0003](0003-tool-gate.md) | Each tool call of a persona goes through `toolGate` | done |
| [0004](0004-turn-recovery.md) | A turn that starts again does not repeat its effects | done |
| [0005](0005-refusals-explain-themselves.md) | A refusal explains itself; the prompt does not list the rules | accepted |
| [0006](0006-comparison-verdict.md) | A prompt or harness change needs a comparison verdict | accepted |
| [0007](0007-dispatch.md) | Work that continues later keeps its authority in a dispatch | done |
| [0008](0008-one-principal.md) | A turn acts for one principal | done |
| [0009](0009-events-wake-personas.md) | Events start persona turns | done for tasks |
| [0010](0010-yield-to-new-input.md) | A turn yields to new input | accepted |
| [0011](0011-stable-prompt-prefix.md) | The prompt prefix is stable in a session | accepted |
| [0012](0012-stall-check.md) | A task that makes no progress is found and stopped | done |
| [0013](0013-not-done.md) | Things that Magi does not do | accepted |
| [0014](0014-automatic-destinations.md) | Magi permits known public destinations with no person | accepted |
| [0015](0015-health.md) | Magi keeps itself healthy: the platform, code rules, then a model | accepted |
| [0016](0016-placement.md) | Magi places the models on the hosts | done |
| [0017](0017-paging.md) | A page, quiet mode, and hours for each urgency | accepted |
| [0018](0018-gate.md) | The gate of a change is a rule of its repository | accepted |
| [0019](0019-task-queue.md) | Code runs a queue of Longhouse tasks | accepted |
| [0020](0020-restarts.md) | A task lives through a restart of each other part | accepted |
| [0021](0021-release-turn.md) | A release has each change that is on the default branch before it | done |
| [0022](0022-operator-reads-knowledge.md) | An operator can read the knowledge of all people | accepted |
| [0023](0023-outside-worker.md) | An outside coding agent can do the work of a code change | accepted |
| [0024](0024-agent-models.md) | A coding agent can answer text conversations | accepted |
| [0025](0025-system-feed.md) | Magi tells about its own health in a system feed; the urgency follows the loss | accepted |
| [0026](0026-hardening-decisions.md) | Security decisions of the owner for the hardening work | accepted |
| [0027](0027-script-jobs.md) | Script jobs: Magi runs scripts with no model | accepted |
| [0028](0028-event-stream.md) | Events: Magi consumes an organization event stream | accepted |
| [0029](0029-service-record-disputes.md) | The admins handle the disputes of the records of a service | done |

## Who decides

Code decides everything that has a correct answer. The model decides
content. A person decides what cannot be undone.

| Question | Who decides | Where |
| --- | --- | --- |
| For whom does a turn act? | Code, from the verified token and the grant | `lib/authn`, the identity primitive |
| Can this tool run in this turn? | Code | `toolGate` (record 0003) |
| What does the reply say? Which tool is useful? | The model | the persona turn |
| Is text from a tool or a document an instruction? | Code: never. It is data in a fence | `docs/prompt-injection.md` |
| Does a secret go into the model context? | Code: never | the egress proxy, the secret references |
| When does a turn end? | Code: the round limit, the false-claim check, new input | the persona turn (record 0010) |
| Is a code change good enough to show? | Code: the checks and the review gate. The model writes the review | the code-change workflow |
| Is a code change merged? | A person | the decision step |
| Is a prompt or harness change kept? | Code: the comparison verdict. A person for a change that fails it | record 0006 |
| Which model serves a role? | Code, from measured results | `docs/models.md` |
| Which host runs a model? | Code, from the roles in the order of their importance, the memory that a model needs, and the reports of the hosts. The rules of the owner of a machine come first | record 0016, `magi/compose/placectl.go` |
| Does a persona start work with no message from a person? | Code: the event rules and the loop limit | record 0009 |
| Is a task stopped because it makes no progress? | Code | record 0012 |
| Does an apprentice look into the code for a question, with no confirmation of a person? | The model of the engineering persona starts it. Code sets the limits: that persona only, no change is kept, no secret, three for a person at one time, and the loop limit of events | `magi/compose/investigation.go` |
| Is a spoken turn the speech of the person of the device? | Code: the score of the voice print against fixed limits, on the device and again in Magi for a turn that the device was not sure about. A turn that fails is dropped. A model does not decide it, and the voice never authorizes an action | `speakerGate` in `magi/compose/voiceprint.go` |
| Does a device use too much battery? | Code computes the use from the reports of the device. A persona gets the numbers | `magi/compose/devicehealth.go` |
| Who gets the details of the installation (parts, incident messages, log lines)? | Code: an admin. Other people get a summary | `describeSystem` in `magi/compose/lookup.go` |
| Does a task get the GitHub token at a step other than `pr-merge`? | The model of the engineering persona, for one task (the argument `github` of `start_code_change`; owner decision of 2026-11-16). Code refuses it from a different persona, gives the token at `pr-merge` only otherwise, and keeps the `personas` of the rule | `grantsNow` in `magi/compose/dispatch.go` |
| Can a task environment connect to a new host? | Code for known software sources and for private names; the review model for a host that it knows with high confidence; a person for the rest | record 0014 |
| What approves a change of an apprentice for the default branch? | The operator: the gate of the repository (the checks of the pull request, a review on the forge, or a review in Magi). A person can ask for a different gate for one task. Code refuses a call of a persona that takes the review away when the person did not say so | record 0018 |
| Which task of a project is next, and does the queue go on after a failure? | Code: the order of the project, one task at a time, and a stop at a change that fails. The model writes the instructions of one task, or says that it is no change to a known repository. A person decides after a failure | record 0019 |
| Does a script job pass or fail? | Code: the exit code, then the success checks of the job definition. A model can write a summary of the log; it does not decide. A person approves a new version of a bundle before it runs with secrets | record 0027 |
| Does an event of the organization stream start an action? | Code: the subject filter and the field conditions of a rule. A model judgment is an optional step after the match. The subject, not a field in the message, proves the source | record 0028 |
| Does a step that lost its worker fail the task? | Code: no. The step is offered again and keeps its attempts; a limit stops a step that ends its worker each time | record 0020 |
| Does a notice interrupt the person now, or does it wait? | Code: the urgency that the sender gave it, and the quiet mode and hours of the person. The operator gives a watch its urgency | record 0017 |
| Which urgency has a notice of Magi about its own health? | Code: the loss class of the part when Magi cannot repair it (`page` or `high`), after a wait of at most 5 minutes for a repair that Magi runs, and `low` for a thing that happened | record 0025, `lossClasses` in `magi/compose/loss.go` |
| Is a part of the installation that is not ready restarted? | Code: the rules of the watch. Then the model, one more time, in the limits of code | record 0015 |
| Is a release rolled back because a part broke after it? | The model selects it; code permits it only for the newest release of that part in the last 2 hours | record 0015 |
| Is a new version of the release controller live? | Code: the controller rolls out itself last, and the old version comes back when the new one does not get ready. A person applies a change of its Role: the controller cannot change its own Role | `primitives/release/README.md` |
| Who handles a dispute of a knowledge record? | Code: each owner that is a person, the members of each owner that is a group, and the admins for an owner that is a service. Never the person who disputed. A person decides the outcome | record 0029, `disputeNotices` in `magi/compose/knowledge.go` |
| Is a remembered fact changed or retracted? | The note taker proposes; code applies the change rules; a person reviews the queue; a person undoes a change (a persona can propose the undo, and the person confirms it in the app) | `docs/knowledge.md`, "Audit and undo" |
