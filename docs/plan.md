# Plan

Started 2026-10-27. This plan replaces the earlier implementation. The earlier
code was a method of discovery, not a base to keep.

## Goal

Magi is a composable automation and multi-agent system. The first demo shows
that a person can develop Magi through Magi:

1. The person talks to Magi by text or voice, through any client.
2. Magi interprets the request. It answers, records knowledge, or starts work.
3. For a code change, an apprentice works in an isolated environment on Magi's own
   source. Independent checks run. Progress appears in the conversation.
4. The person reads the change and records a decision through the API.
5. Magi merges the change, builds images, and releases them. The release
   controller checks health and rolls back a failed release.

The API is the product. The web page, the command line client, and the
Android client are replaceable clients of the same API.

## Primitives

Each primitive has its own contract, Go module (or crate or package), store,
and process. A primitive does not import another primitive. Another system
can use one primitive without the rest of Magi.

| Primitive | Contract | Purpose |
| --- | --- | --- |
| artifacts | `contracts/artifacts.csil` | Content-addressed evidence: audio, transcripts, patches, logs |
| knowledge | `contracts/knowledge.csil` | Graph of things, external records, relations, and the evidence that supports them |
| conversation | `contracts/conversation.csil` | Conversation graph: streams, utterances, links, visibility, review queue. Access by identity (row-level security). No interpretation |
| workflow | `contracts/workflow.csil` | Definitions and runs. Task steps for workers, human steps for decisions. Uses Corndogs |
| execution | `contracts/execution.csil` | Environments that run commands and hold files. Container now; VM and host later |
| source | `contracts/source.csil` | Hosted Git repositories, diffs, and merges |
| speech | `contracts/speech.csil` | Speech to text and text to speech behind one contract |
| inference | `contracts/inference.csil` | Model engine on demand on a shared machine. It yields when the machine is busy |
| identity | `contracts/identity.csil` | Magi bearer tokens, LinkKeys act-as grants, and roles. People sign in with linkchain |
| credentials | `contracts/credentials.csil` | Encrypted credentials that people give Magi, such as a Longhouse session |
| apprentice | none (worker) | Magi-owned Python harness. Claims workflow tasks, uses a model and execution tools |
| release | `contracts/release.csil` | Rust controller. Applies images, checks health, rolls back |

`magi/` is the composition layer and the only code that uses several
primitives. It owns the persona, interpretation, and the human-facing
`contracts/magi.csil` API.

Shared code is limited to `lib/rpc` (transport) and `lib/authn` (tokens).

## Boundaries kept from earlier work

- LinkKeys authenticates. Each service authorizes its own records.
- CSIL defines every API. Generated clients exist for Go, Python, Rust,
  and TypeScript.
- Corndogs holds workflow task state and claims. No Temporal.
- Execution is separate from inference. The environment apprentice works the same
  way in a container, a VM, or on a host.
- Original interactions, interpretations, and evidence are kept.
- Secret values do not go into evidence or model context.

## Deferred

These remain requirements but do not gate the first demo: cross-domain
federation, signed delegation allowances, speaker estimation, multi-engine
transcription, Windows and macOS VMs, and adaptive interaction modes.

## Slices

Each slice must work through the API before the next one starts.

| Slice | Status on 2026-10-28 |
| --- | --- |
| 1. Text conversation with the model | Works through the public API |
| 2. Knowledge: remember and recall external records with evidence | Works. On 2026-11-06: entities, claims, episodes, procedures, and fix/update/retract changes (`docs/knowledge.md`) |
| 3. Code change: environment, apprentice, checks, diff in the conversation | Works; a chat request produced a checked change |
| 4. Decision through the API, then merge | Works |
| 5. Build and release with health check and rollback | Works; Magi released a change to itself; a bad image rolled back |
| 6. Voice in and out on the same conversation | Works with generated test clips |
| 7. Android client | Builds and passes its unit tests; not yet tried on a phone |
| 8. Conversation graph (no chats), librarian, review queue | Works on 2026-10-30; 150 imported utterances classified by the local model |
| 9. Personas with plans: to-dos, reminders, and plans in order (`docs/plans.md`); the executive assistant (Beatrice) and the engineering manager (Archimedes) | Works on 2026-11-08 through the API and the CLI; `evals/plans` |
| 10. Code changes as pull requests: the release in the development installation, then a pull request on GitHub, then the rollout after the merge | Built on 2026-11-08 and on in the publishing runner; not yet tried with a real change |

`tools/demo-check.sh` repeats slices 1, 2, 3, and 6 against an installation.

## Runners

Code changes run on runners: programs on machines that the person owns.
A runner connects to Magi and claims its steps; the cluster never connects
to it. The cluster connects out only to APIs (the inference host and the
speech engines). See `magi/README.md`.

- Runners now: one linux/amd64 runner that publishes to GitHub, one
  linux/arm64 runner, and one darwin/arm64 runner (Seatbelt sandbox). A
  task can name a runner; the publishing runner pushes.
- Magi updates runners (runner releases) and the Android app (app
  releases). A runner tests a new release and goes back to the old one if
  it fails.

## Decisions

`docs/decisions/` has the decision records and the table of who decides
(code, the model, or a person). Read it before you change the persona
turn, the tools, the evals, or the authority of continued work.

## Next Actions

The goal of this stage: Magi changes itself, and a person does not need
to correct the change. The work is in this order. Each item names its
decision record.

1. Each tool call of a persona goes through `toolGate` (0003). Done.
2. A turn that starts again does not repeat its effects (0004). Done.
3. Refusals explain themselves; the persona prompts get shorter (0005).
   The refusals are done. The prompts are next, with the verdict.
4. A comparison verdict for each prompt or harness change (0006). Done
   for the persona turn (`evals/turn`). Not done: the coding harness, and
   the run of the verdict in the code-change workflow.
5. A dispatch for work that continues later (0007), and one principal
   for each turn (0008). Done.
6. Events start persona turns, with the loop limit (0009). Done for the
   reports of a task. Reminders and to-dos stay notices for the person.
7. A turn yields to new input (0010).
8. A stable prompt prefix in a session (0011). The stall check with a
   configurable interval (0012) is done.
9. Empty the baseline of the architecture check (0001). The import break
   is gone. The private name in the eval data stays until that set gets a
   new version.

Later:

- Try the first change by Archimedes end to end: a code change, the
  review, the release in the development installation, the pull request,
  the merge on GitHub, and the rollout.
- Production: a LinkKeys domain for the production users; a production
  installation that a merged pull request deploys, and a step that
  watches that deploy.
- Calendars: an adapter for CalDAV and Google, so that the executive
  assistant reads and makes events.
- Latency: measure the phases of the turn log with four persona workers;
  then stream the reply into speech (docs/speech-interaction.md).
- Knowledge: investigations (episodes and procedures from workflow runs),
  a human step addressed to named people, groups for shared personas, and
  read-only runners.
- Production: an admin-only way to make runner tokens at install, or
  fleet tokens.
