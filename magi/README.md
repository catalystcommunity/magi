# magi (composition layer)

This module connects the primitives into one system for people. It is the
only code that uses more than one primitive. It provides the human-facing
API in `contracts/magi.csil`, two clients, and the background workers.

## Parts

| Path | Purpose |
| --- | --- |
| `compose/conversation.go` | `MagiService`: say, read, search, trace, links, visibility, reviews, personas |
| `compose/service.go` | `MagiService`: tasks, decisions, knowledge, voice |
| `compose/context.go` | The context of a persona turn: related earlier utterances |
| `compose/librarian.go` | The librarian: links and visibility of each utterance |
| `compose/persona.go` | Workflow `persona-turn`: interprets one utterance with the model and replies |
| `compose/codechange.go` | Workflow `code-change` and its step workers |
| `compose/personas.go` | The personas: `persona:magi` (general), `persona:assistant` (executive assistant), `persona:engineering` (engineering manager), with their prompts and tools |
| `compose/plans.go` | Workflow `todo`: to-dos, reminders, and plans of a person (`docs/plans.md`) |
| `compose/release.go` | Release step: build, push, and release through the release controller |
| `compose/worker.go` | Claim loop with heartbeats and progress notes |
| `model/` | OpenAI-compatible Chat Completions client |
| `cmd/magi-server` | The service process (API, web client, workers) |
| `cmd/magi` | Command-line client |
| `web/` | Browser client (SolidJS without Node; `tools/build-web.sh`, see `web/README.md`) |

## How a message flows

1. A client calls `say` with text or audio. Audio is stored as an artifact
   and transcribed by the speech service. A client with a voice print of
   its person sends its check with the audio (`speaker`). For a turn that
   the client was not sure about, Magi checks the audio again with the
   voice profile of the person (`compose/voiceprint.go`,
   `docs/speech-interaction.md`, 3.2): the speech service gives the score
   of the audio, and of the audio with the other voices removed. With a
   score of 0.40 or more, Magi takes the turn and uses the audio with the
   better score. Else it keeps nothing of the turn (`ignored`). The
   message of a turn with a check has the annotation `speaker`.
   `get-voice-profile`, `put-voice-profile`, and `delete-voice-profile`
   read and change the profile of the caller in the speech service.
2. Magi posts the utterance to the stream of the person with the persona
   (default `persona:magi`), with the person's token. There are no chats:
   each person has one stream with each persona. Magi then starts a
   `persona-turn` run keyed by the utterance id.
3. A worker claims the step. It reads as the person through the persona
   (`person` and `persona` in each conversation call), so it sees only what
   this person told this persona, and what the audience of the persona
   shares. The model gets the newest 30 turns and "earlier, related"
   utterances: matches of the words of the new message, with the
   utterances that they link to and from. Each persona has the read
   tools (`docs/attention.md`, 4.1): the records of the person, the
   earlier conversation, the web, the tasks, and the facts of the
   installation. Each persona also has the tools of its work
   (`compose/personas.go`). The knowledge tools follow
   `docs/knowledge.md`: a correction is a `fix`, `update`, or `retract` of
   the record, not a second record.
4. The reply goes to the stream as a persona utterance, with a `reply-to`
   link, and a `started` link to each task that it started. The turn log
   is kept as an `interpretation` annotation on the person's utterance
   (`turnLog` in `compose/persona.go`). It has these fields:
   - `calls`: the tool calls, with their arguments and results.
   - `reply`: the text of the reply.
   - `models`: one entry for each model call: the model that answered,
     the endpoints that Magi skipped, and the time.
   - `notes` and `gate`: the model call of the note taker and the answer
     of the note gate, when they ran.
   - `untrusted` and `carried`: what the turn read that other people or
     systems wrote, and the mark of the turn before.
   - `phases`: the time of each part of the turn, in milliseconds.
   - `context`: the knowledge records that the turn put into the prompt.
     Each entry has the `query` of the search, the `records` in the order
     of the prompt (`id`, `type`, `kind`, `label`, and `score` when a
     search hit gave the record), and `chars`, the length of the context
     in characters. A second entry is the search after the changes of the
     note taker; the last entry is the one in the prompt. An entry with no
     records means that the search found nothing. An empty list means that
     the turn did not search (no `recall` tool). The field has no text of
     a fact: a fact can be a claim of another person. See
     `docs/knowledge.md`, "What a turn got".
5. The librarian classifies both utterances (see below).
   With `speak_reply`, the reply is spoken in parts (`compose/speech.go`):
   Magi posts the text at once, with modality `voice`. Then it synthesizes
   the first clause, then each sentence, and adds each part as a
   `speech-part` annotation (audio digest, offsets in the text, word
   times). `listen` gives the parts to a client while Magi makes them; the
   first part is ready about 350 ms after the text. When all parts are
   made, the message gets the whole audio (`set-audio`) for clients that do
   not listen. `stop-speech` stops the parts that are not made yet, and
   `report-delivery` records how much of the reply the client played
   (`delivery` annotation; see `docs/speech-interaction.md`, 2.3.1).

## Code-change workflow

```text
prepare -> work (apprentice) -> check --pass--> review (human) --approve--> merge -> release -> cleanup
              ^              |                   | revise                  |
              +-- fail-checks+                   +--> work                 +-- conflict -> work (rebase round)
```

After a failed release (with a runner):

```text
release --rolled-back--> keep (push magi/<run>) -> cleanup
magi retry-release RUN -> retry-turn -> retry --fast-forward--> release
                                            +--main moved--> merge (rebase)
```

- `prepare` creates an environment, moves the repository in as a Git bundle,
  and makes branch `task/<run>`. One envd write takes at most 48 MiB. The
  runner writes a bundle larger than 16 MiB in parts. Before the clone, it
  compares the size and the sha256 of the file in the environment with the
  bundle.
- `work` is done by the apprentice (queue `apprentice`).
- Each work round after the first (a revise, a round after failed checks,
  a rebase after a merge conflict) starts on the newest default branch.
  The runner fetches the default branch and rebases the commits of the
  task onto it. The uncommitted work of the tree goes along and stays
  uncommitted. The new base is the output `base_commit`, so the review
  diff has only the change of the task. When the rebase meets a conflict,
  the runner aborts it. It then makes the tree that the merge step makes
  after a merge conflict (`compose.ConflictScript`, below): the newest
  default branch with the change of the task applied as far as it
  applies, and conflict markers in the files with a conflict. The ref
  `refs/magi/round-start` keeps the tree before the rebase. The newest
  default branch is the output `base_commit`. The worker of the round
  gets a brief of the same kind as after a merge conflict
  (`compose.RoundConflict`): the files with a conflict, the conflict
  hunks, and the commits of the default branch. The worker keeps the
  intent of the change and the commits of the default branch, and removes
  the markers. It does not need a git command, so an outside worker with
  no git directory can do it. A generated file with a conflict is made
  again from its source with the generate command of the repository (in
  this repository, `tools/gen.sh`), not merged by hand. The brief is for
  this round only. An eval run stays on its base. (2026-12-14: a tree that
  was hours behind the default branch made the checker call a true
  statement about a newer commit false. A later note told the worker to
  rebase with git, and an outside worker could not run git.)
- `check` runs `./tools/check.sh`. On success it commits and moves the branch
  out as a bundle (`push-bundle`). After three failures, the run goes to
  `backup`. A failure with an environment error in the output (for example
  `Connection reset by peer`) goes to `blocked`, and does not count as a
  failure. The commit message is the title of the task and the finish
  summary of the apprentice (`compose.CommitMessage`). To credit a
  co-author, put the line `Co-authored-by: Name <email>` in the
  instructions of the task: the commit message ends with it as a trailer.
- `backup` runs when the model of the run could not finish the change: the
  checks failed three times, or a guard stopped the apprentice (a loop, no
  progress, a stall). One time for each run, it starts a work round with
  the backup model (`docs/models.md`, "Backup model"). With no backup
  model, or after the backup round, the task stops (three failed checks) or
  waits in `blocked`. Code decides this; the step makes no model call. A
  run with a model that an operator named gets no backup round.
- `blocked` waits for `decide` from the run owner when the apprentice stopped
  without a result (a guard stop, a model endpoint that is down, or no money
  or quota left at the provider), or when the environment broke the check.
  `resume` starts another work round with the comment, `check` runs the
  checks on the work as it is, and `reject` ends the task. The work stays in
  the environment.
- A task that stops before its checks pass keeps the change of its work
  directory as a patch (the outputs `work.patch` and `work.patch.files`).
  The runner stores it when the work ends blocked, and when the check ends
  with a guard stop or with three failures. `get-task-diff` gives this
  patch with `partial` true, so that the person who decides can see what
  the work did: `magi diff RUN`, and "Show the change" in the web app and
  the Android app. A later checked change replaces it. A persona does not
  get it: the tool `task_diff` gives a checked change only.
- `review` waits for `decide` from the run owner. A message is not a
  decision.
- `merge` merges the change onto the newest default branch. When a
  different task merged first and changed the same code, the merge has a
  conflict, and the task goes back to `work` (`compose/conflict.go`):
  - The merge step moves the branch of the task to the newest default
    branch. It applies the change of the task on it with a three-way
    merge: a file with a conflict gets conflict markers. When the
    three-way merge cannot start, it applies the hunks that apply.
  - The work round gets the files with a conflict, the conflict hunks
    (at most 6000 bytes), the commits of the default branch since the
    base of the task with the files that each changed, and the
    instruction to rebase the change and keep its intent
    (`conflict.brief`). The ref `refs/magi/approved` and the var
    `conflict.approved_head` keep the approved change.
  - The task gives back the turn of its repository
    (`docs/decisions/0021-release-turn.md`).
  - The rebased change goes through `check` and `review` again. The
    review request says that the change is a rebase after a conflict. It
    shows the range diff between the approved patch and the new patch
    (`git range-diff`, also the artifact `rebase.range_diff`).
  - After 3 such rounds, the next conflict sends the task to `blocked`
    with the reason. `resume` starts one more round, `reject` ends the
    task.
  - A task keeps the revision of the workflow of its start. A task that
    started before this change still ends at a conflict, with the result
    `conflict`.
- `release` builds `magi-server` in the environment, pushes an image, and
  asks the release controller to roll it out. The controller rolls back a
  failed version. The step can resume after Magi itself restarts.
- With a runner, `release` also releases each Go service that the change
  touches (`primitives/<name>`, `contracts/<name>.csil`, all of them for
  `lib/` but not for `lib/authn-rs`): artifacts, conversation,
  credentials, execution, identity, knowledge, models, source, speech,
  workflow. The services go first in the release, then Magi. When one of
  them has no build or no release target, nothing is released: a new Magi
  in front of an old service can fail. When the release keeps a newer
  release of Magi, the message names the services of the change.
- execution and source have a Dockerfile for the first install
  (`tools/build-images.sh`). A release keeps the base of each image:
  - The runner builds execution as a gzip tar archive with
    `/usr/local/bin/execution` and envd for linux/amd64 and linux/arm64 in
    `/usr/local/lib/magi/envd/`. Magi puts these files on the static base
    (`MAGI_IMAGE_BASE`, the distroless base of the Dockerfile). It sets
    the entrypoint and `MAGI_EXEC_ENVD_DIR`. Before the push, the step
    makes sure that the archive has each of the three files. If a file is
    missing, nothing is released.
  - Magi puts the new source binary on the image that source runs now
    (the release controller gives it). Thus the image keeps debian, git,
    and the user 10001. The binary replaces the top layer of that image
    when that layer has only the binary, so the image does not grow with
    each release. If source does not run an image of the registry of
    Magi, nothing is released.

  On 2026-12-15 a person rebuilt execution and source by hand: they had
  run images of 2026-11-23, without the linkchain token support of
  `lib/`.
- The release step holds the build of one service at a time
  (`serviceImages`). First, it checks each build and keeps no bytes: the
  labels of each build, the archive of execution, and the static binaries
  of cargo. Then, for each service, it reads the build, makes the image,
  pushes it, and lets the bytes go before the next service. It pushes a
  build with a check of its bytes first, and checks it just before that
  push. Thus nothing is pushed before each check passed, and the step
  reads each build of a change of `lib/` once. The tar of a layer and its
  gzip form are streams, not copies in memory. Magi reads its own build
  last. The memory limit of magi is 1Gi (`deploy/render.py`): room for
  the largest build. On 2026-12-16 the release of a change of `lib/`
  (run_tr3Y) read all builds at once, and the 512Mi limit killed Magi
  three times (OOMKilled).
- A runner with `magi:publish` also renders the deploy manifests of the
  released commit (`compose.RenderScript`: `deploy/render.py --release`).
  Magi gives the values of the installation (`MAGI_RENDER_VALUES`, the
  ConfigMap `magi-render-values`) to the merge and rebuild steps of that
  runner only. The runner uploads the render (`build.render`). With a
  render, the services of the release are the services of the change that
  have a target in the ConfigMap `release-targets` of the render, not the
  targets of the running controller. Thus a change that adds a primitive
  releases its image. Magi gives the render to the controller, which
  applies the new and changed objects before the images
  (`primitives/release/README.md`, "Render"). The step tells the person
  the objects that the release applied and the objects that the render no
  longer has (`release.applied`, `release.not_rendered`). With no render
  (no values, an older runner), the release uses the live targets.
- For each service that the release leaves out, the step also sends a
  health event to the system feed of each admin (record 0025). Its
  urgency is `normal`, not a page. Its title is "Deploy by hand:" and the
  names. Its text has the commands that deploy the services by hand
  (`deploy/README.md`, "Services that a release rolls out"). With no
  admins, the owner of the task gets it. While an event that names a
  service is open (not acknowledged), a later release that leaves the
  same service out sends no second event about it. Before this event,
  only the message in the task told it: on 2026-12-13 the egress proxy
  had run an image of 2026-11-23 for three weeks, because nobody read
  that message.
- The release makes the images of the apprentice, execution, source, and
  egress with no docker build: it puts a layer of the new files on a base
  image. It follows only some COPY lines of their Dockerfiles. The merge
  step of the runner reads the diff of these Dockerfiles from the default
  branch to the merged commit (`compose.HandBuilds`). It records each
  service with a changed line that is not a COPY line of that list
  (`merge.hand_build`). The release leaves these services out, and the
  health event tells the hand build. Without this check, the release
  rolls out the old base with the new files, and the change seems
  released.
- A change of the egress proxy (`primitives/egress`,
  `contracts/egress.csil`, `contracts/egress.wit`) releases it too, before
  Magi: Magi is its client. The runner builds only the proxy binary
  `magi-egress`, with cargo, as a static binary for
  `x86_64-unknown-linux-musl`. Magi makes the image: the static base, the
  binary, and the plugins of `/opt/magi/plugins` from the image that
  egress runs now (the release controller gives it). The image has the
  paths, the environment, the user, and the entrypoint of
  `primitives/egress/Dockerfile`. The plugins keep their bytes, because the
  policy grants each plugin by its SHA-256. Before the push, the step
  makes sure that the binary is static. The release leaves egress out
  (and the health event names it) when the change touches the plugins
  (`primitives/egress/plugins/`, `contracts/egress.wit`), when the release
  controller has no target `egress` (no `EGRESS=true`), or when egress
  does not run an image of the registry of Magi. The preflight of Magi
  calls `list-flows` of the new proxy (`CheckDeps`).
- A change of the release controller (`primitives/release`,
  `contracts/release.csil`) releases it too. The runner builds it with
  cargo as a static binary for `x86_64-unknown-linux-musl`. The binary
  does not use the C library of the runner host. Magi puts it on the
  static base of the Go services (`MAGI_IMAGE_BASE`). When the rustc of
  the sandbox has no musl target, the build fails, and its message names
  that rustc and the fix ("Runner tools"). Before the push, the release step
  makes sure that the binary is static: it has no program interpreter and
  no needed shared library. When it is not static, no release starts, and
  the step tells the person. The controller rolls out
  itself last, after each other item passed (`primitives/release/README.md`,
  "Release of the controller itself"). When its new version does not get
  ready, the old version comes back, restores the other items, and the
  release is `failed`.
- While the controller rolls out itself, it does not answer for some
  seconds. A call of the release step that does not reach the controller
  is not a failure: the step waits. After 10 minutes with no answer, the
  step tells the person that the result is not known, and it does not
  publish the change. An error that the controller gives (for example, an
  unknown release) is not a wait: the step fails with it. When the step
  resumes after a restart of Magi, it finds its release in the same way:
  a controller that does not answer does not give a second release.
- The controller cannot change its own Role. When the change changes
  `primitives/release/deploy/rbac.yaml`, the release step tells the
  person: "The Role of the release controller changed: apply
  primitives/release/deploy/rbac.yaml". The image still rolls out.
- `/healthz/deps` and the preflight call each service that Magi uses:
  workflow, conversation, knowledge, artifacts, execution, source, speech,
  and, when Magi uses them, egress, credentials (`list-credentials`), and
  the release controller.
- A release can fail for a cause outside the change, for example a
  release controller that does not answer. The approved change is not
  lost (`compose/retry.go`):
  - With a runner, a failed release goes to the step `keep` before
    `cleanup`. A failed release is a release that rolled back, failed,
    has no known result, or did not build (`release-rolled-back`,
    `release-failed`, `release-unknown`, `build-failed`), at `merge` or
    at `release`. `keep` runs on the publishing runner. It pushes the
    merged commit to the branch `magi/<run>` of the forge, as `publish`
    does for a pull request. It opens no pull request. The default
    branch does not change.
  - The person gets the notice "Release failed: <cause>. The change is
    kept on branch magi/<run>. Run magi retry-release <run> after the
    cause is fixed." `magi task RUN` shows the same text.
  - When the push fails, the notice tells why. The merge bundle of the
    task (`merge.bundle`) still has the commit.
  - After the cause is fixed, an operator runs `magi retry-release RUN`
    (operation `retry-release`, scope `magi:operate`). The workflow
    service starts the ended task again at `retry-turn` (operation
    `reopen`).
  - `retry-turn` takes the turn of the repository, as `merge-turn` does.
    When another task holds the repository, the task waits in
    `retry-wait`.
  - The runner step `retry` gets an environment with the kept commit. It
    uses the environment of the task when it is still there. Else it
    makes a new one. The commit comes from the merge bundle of the task:
    it is the commit on `magi/<run>`.
  - When the commit is still a fast-forward of the newest default branch,
    `retry` goes to `release`, which releases the build of the merge step
    again. The new release has its own reason (`run:<run>/retry-<n>`).
  - When the default branch moved, `retry` goes to `merge`. The merge
    step rebases the commit onto the newest default branch and builds it.
    A clean rebase needs no new review. A conflict goes to `work`, as
    after a normal merge. A failed build at the merge step also goes to
    `merge`.
  - After the release, the task goes on as after a normal release:
    `publish`, the `pr-*` steps, `rollout`, `deploy`, and `cleanup`. When
    the release fails again, `keep` pushes the new commit to the same
    branch.
  - `retry-release` refuses (409, with the reason) a task that did not
    end, a task that ended in a different state, a task with no runner,
    a task with no merged commit, and a task with the gate `ci` or
    `review`: that change is on the default branch already.
  - Without runners, a failed release goes to `cleanup` as before.
- A failed step shows its output in the task: the build output of a
  build that failed (`release.output`), or the reason of a failed check.
  `get-task` gives it in the field `output` of the step, as plain text
  with no escape sequences and no control characters. `magi task RUN`
  shows the last 40 lines, and `magi task -full RUN` shows all lines. The
  task page of the web app shows the last 40 lines, and a button shows
  all lines. The page shows the text as text, never as markup.

Environments never receive Git or registry credentials.

## Investigation workflow

An investigation is one question about a repository. An apprentice
answers it in an environment. The engineering persona starts it with the
tool `investigate` (`compose/investigation.go`).

```text
prepare -> investigate (apprentice, question mode) -> answer -> cleanup
   |                |                                  ^
   +---- fail ------+---- fail, blocked ---------------+
```

- `prepare` is the step of a code change: an environment with a clone of
  the repository. The run has the variable `mode` with the value
  `question`.
- `investigate` runs the apprentice in question mode
  (`primitives/apprentice/README.md`, "Question mode"). The apprentice
  reads the code and runs commands. Its summary is the answer, with the
  files and the lines that support it. The limits are 60 model calls and
  15 minutes.
- `answer` is a step of Magi. It keeps the answer as a page of the
  person. Then it starts a turn of the persona that asked (an event,
  `docs/decisions/0009-events-wake-personas.md`). The turn gets the
  answer and the link to the page, and it tells the person. When no turn
  can start, the person gets a notice with the link. Then the step
  starts a document import of a finished answer (`docs/knowledge.md`,
  "Answers of investigations").
- `cleanup` removes the environment.

An investigation keeps no change. It has no check, no review, no merge,
no release, and no pull request. Its dispatch has no grants, thus its
environment gets no secret (no GitHub token). A failure of the
environment or of the apprentice goes to `answer`, which tells the person
that there is no answer. A person has at most three investigations at one
time. `list_tasks`, `task_status`, and `cancel_task` show and stop an
investigation.

On a runner, the step of the apprentice has the name `investigate`, not
`work`. A runner release from before this workflow does not claim it, so
it cannot make a change for a question. The run waits until the runner
has the new release.

## Study workflow

A study reads a repository and keeps what Magi learned in the knowledge
graph (`compose/study.go`, `docs/knowledge.md`, "Studies"). An operator
starts it. No persona tool starts a study.

```text
prepare -> study (apprentice, question mode) -> learn -> cleanup
   |              |                              ^
   +---- fail ----+---- fail, blocked -----------+
```

- `prepare` is the step of an investigation: an environment with a clone
  of the default branch. The step records the commit (`base_commit`) and
  the upstream address with no user name and no password (`upstream`).
- `study` runs the apprentice in question mode with the study prompt of
  the repository (`studyPrompt`), not with text of the caller. The
  apprentice reads the README, the docs, the manifests (`go.mod`,
  `Cargo.toml`, `package.json`, `Dockerfile`, deploy files, CI files), and
  the top-level layout. It writes a project brief in Markdown to the file
  `BRIEF.md` at the root of the clone, and ends with a short final
  message. The limits are those of an investigation: 60 model calls and
  15 minutes. After the apprentice, the runner reads `BRIEF.md` from the
  environment and gives it in the output `study.brief`. The runner keeps
  at most 100 KB of the file and tells in a note when it cut the file.
  When the file is not there, `study.brief` is the summary.
- `learn` is a step of Magi. It reads `study.brief`, or the summary when
  `study.brief` is not there. It keeps the brief as a page of the person
  who started the study. Then it turns the brief into knowledge records
  and tells the person the counts of the records. A brief with no section
  other than "What it is" is a failure: the result is `no-sections`, Magi
  keeps no records, and it tells the person with the link to the page.
- `cleanup` removes the environment.

A study keeps no change. Its dispatch has no grants, thus its
environment gets no secret. At most two studies run at one time, for all
people. A connected runner must have the repository. On a runner, the
step of the apprentice has the name `study`. A runner release from
before this workflow does not claim it, so the run waits until the
runner has the new release.

Start a study with the operation `start-study` (scope `magi:operate`, or
a subject in `MAGI_ADMINS`), or with the CLI:

```sh
magi study widgets                                  # you are the reader
magi study widgets -readers user:kim@example.local,group:family
```

The command prints the task id. `magi tasks` lists the study, and
`magi task ID` shows its steps, as for a code change. `magi cancel ID`
stops it.

## Documents

Magi learns a document (for example a Markdown file of notes) into the
knowledge graph with the operation `learn-document` (scope
`magi:operate`, or a subject in `MAGI_ADMINS`). The import is a workflow
run of Magi in the background (`document-import`, one step `import` on
the queue `magi.document`; `compose/document.go`, `docs/knowledge.md`,
"Documents"). It needs no runner. The call answers at once with the id
of the import. The operation `get-document-import` tells its state and,
at the end, the counts of the records.

```text
learn-document -> import (Magi: thing notes, at most 3 calls at one time)
```

An import has at most 30 minutes. An import that fails does not run
again: its episode tells that it is incomplete and why. Send the
document again to repair it.

```sh
magi learn -file notes/hose.md                       # you are the reader
magi learn -file notes/hose.md -title "Garden hose" -source garden/hose.md
magi learn -file notes/hose.md -readers user:kim@example.local,group:family
magi learn -dir notes                                # each .md file of notes
```

- The title is the first Markdown heading of the file. When the file
  has no heading, the title is the file name.
- The source is the file name. Give the same source again to update the
  records of an earlier import of the document.
- The command waits for the end of each import, and then prints its
  line. It looks at the import every 2 seconds.
- `-no-wait` prints the id of the import and does not wait. With `-dir`,
  the line of each file is `FILE: ID`. `magi task ID` shows the import
  later.
- `-dir` sends each `.md` file of the directory, one import for each
  file, in the order of the names. It prints one line for each file: the
  records, or the error. When a file fails, the command continues with
  the next file and exits with an error at the end.

The line of a file is, for example:

```text
hose.md: 13 records (7 entities, 5 new facts, 0 changed facts, 0 ended facts, 1 procedures), 1 statements dropped, episode epi_...
```

When the knowledge store refused a procedure, the line tells it, for
example `..., 1 statements dropped, 1 procedures dropped, episode epi_...`.
The import keeps its facts (`docs/knowledge.md`, "Long procedures").

The line of a failed import is, for example:

```text
hose.md: error: the import run_... failed: step import failed: read the section "Parts": HTTP 503 ...
```

## Task queue

The workflow `task-queue` does the open tasks of one Longhouse project as
code changes, one at a time (`docs/decisions/0019-task-queue.md`,
`compose/queue.go`). The engineering persona starts it with
`start_task_queue` when the person asks for the tasks of a project.

| Step | Kind | What happens |
| --- | --- | --- |
| `next` | Magi | Reads the open tasks of the project and takes the first that the queue did not take before. With none, the queue ends. |
| `start` | Magi | The model of the persona reads the task and the repositories. It gives the repository, the title, and the instructions, and Magi starts the code change. A task that is not a change to a known repository stays open, and the queue goes on. |
| `wait`, `look` | Magi | Each minute Magi reads the code change. When the change is on the default branch (`task.result` is `published`), Magi closes the Longhouse task with a comment that names the code change and the pull request. |
| `stopped` | A person | A code change failed or did not start. The person decides: `retry`, `skip`, or `stop`. |
| `finish` | Magi | The person gets the count of the tasks that are done and the list of the tasks that the queue did not do. |

- One queue works on a project at one time.
- `tasks` of `start_task_queue` limits the queue to some tasks, and
  `approval` gives each code change a gate, as for `start_code_change`.
- `list_tasks`, `task_status`, `cancel_task`, and `decide_task` work on a
  queue. A stop of the queue does not stop the code change that it
  started.
- The Longhouse calls use the connection of the person (`connect_account`).

## Runners

A runner is a program on another machine that does the steps of code
changes there. It connects to Magi; Magi never connects to it, and it does
not listen on the network. Set `RUNNER` (`MAGI_RUNNER`) to the default
runner. A task can name another runner (`start -runner NAME`, or the
person names the machine to the persona).

```text
prepare -> work -> check --> review --> merge (and build) -> release -> publish -> rollout -> deploy -> cleanup
  runner   runner   runner    person       runner            Magi      publisher    Magi    publisher   runner
```

- The runner says hello to Magi every 15 seconds with its release, platform,
  repositories, and the repositories that it can publish. `magi runners`
  lists the connected runners, and `can publish` tells whether the token
  of each runner has the scope `magi:publish`. With no runners, it tells
  when Magi started and that runners say hello every 15 seconds.
- The runner claims steps from its own queues (`runner.<name>.<step>`)
  through `RunnerService` with a runner token (subject `runner:<name>`,
  scope `magi:runner`). It can act only on a step that it holds a claim for.
  The queues come from run variables (`runner.${runner}.prepare`), so one
  workflow definition serves all runners.
- Release builds and the publish step need the scope `magi:publish` on
  the runner token too (decision record 0026, decision 10). A release
  build becomes the running Magi, its services, the app, and the release
  of each runner. A runner machine reports its own configuration, so Magi
  does not trust it for that: the token decides.
  - Magi refuses a runner without the scope with 403: a claim of the
    `publish` queue, a release artifact (kind `build`, `app-build`, or
    `<program>-package-build`), and a step result with an output that
    names one (`build.binary`, `build.service.<name>`, `app.package`,
    `<program>.packages`).
  - Magi labels each release artifact of an approved runner. The release
    step releases only a build with that label.
  - Magi picks as publisher only a runner with the scope and with
    `"publish": true` for the repository. A `PUBLISHER` that is connected
    without the scope stops the start of the task.
  - A runner without the scope logs one line at start. It then does no
    release builds and does not claim the `publish` step. Its merge
    step merges with no release build. The steps `pr-check` and
    `pr-merge` need no other scope.
  - Give `runner:<name>` the scope `magi:publish` in linkchain for a
    runner that builds releases or publishes (a role of the subject in
    the audience `magi`). The next token of the runner has the scope. A
    restart is not necessary.
- A runner gets its tokens from linkchain (`lib/authn/README.md`, "Own
  tokens"). `linkchain_url` and `credential_file` are required in the
  runner configuration:

  ```json
  "linkchain_url": "https://linkchain.example.local",
  "credential_file": "~/.config/magi-runner/magi.example.local.credential"
  ```

  - `linkchain_url` is the public URL of linkchain. The runner is outside
    the cluster, and it connects out to linkchain.
  - `credential_file` has the machine credential of `runner:<name>` from
    the operation `mint` of linkchain. The runner renews the credential
    at 2/3 of its life and writes the new credential to the file (mode
    600). The account of the runner must be able to write the directory
    of the file.
  - The runner sends a token of the audience `magi` to Magi. The scopes
    come from the roles of `runner:<name>` in linkchain.
  - When one of the two values is not set, the runner does not start. A
    magi1 token in the credential file also stops the start. The runner
    does not read `token_file` and `no_renew`: remove them. To move a
    runner that had a magi1 token, mint a machine credential of
    `runner:<name>` in linkchain, and put it in the credential file.
  - The apprentice on the runner calls the model proxy of Magi with the
    current token of the runner. The runner writes it to
    `<state_dir>/magi-token` before each apprentice starts
    (`primitives/apprentice/README.md`, "Known follow-up").
  - The apprentice calls the execution API of the runner on loopback
    with a random bearer secret of 32 bytes. The runner makes a new
    secret each time that it starts the loopback server. It writes the
    secret to `apprentice-token-<hex>` (mode 600), and gives the
    apprentice the file in `MAGI_TOKEN_FILE`. The loopback server
    compares the secret in constant time and refuses each other token
    with 401, also a token of linkchain. The secret never leaves the
    machine.
- Each step has claim loops. A loop claims one step, runs it, and then
  claims the next one. The default is one loop for each step, so the
  runner runs one step of each kind at a time. `loops` in the runner
  configuration sets the number of loops of a step by its name:

  ```json
  "loops": {"work": 3, "check": 2}
  ```

  - Each loop obeys the same rules before a claim. For example, no loop
    claims while the runner installs an update.
  - A check (`tools/check.sh`) uses much CPU for 20 to 40 minutes. On a
    machine with no free cores, two checks at the same time do not end
    sooner, and each check takes longer. Set more check loops only on a
    machine with free cores.
  - A step name that the runner does not have, or a number less than 1,
    is an error of the configuration. The runner does not start.
- Each task gets a sandbox (`primitives/execution/sandbox`): a task VM
  (Cloud Hypervisor) on Linux when `sandbox.vm.kernel` is set, otherwise
  bubblewrap; Seatbelt (`sandbox-exec`) on macOS. The sandbox sees its work
  directory and read-only system and tool directories, not the home
  directory of the runner user. The runner reads and writes sandbox files
  only through envd, inside the sandbox.
- `sandbox.preflight` in the runner configuration is an optional shell
  command that runs in the sandbox before each work round, for example
  `curl -fsS -o /dev/null --max-time 20 https://proxy.golang.org/`. When it
  fails, the round does not start (outcome `environment`), and the task
  waits in step `blocked` with the output in `apprentice.error`.
- `sandbox.allow_host_network` in the runner configuration lets a sandbox
  use the network of the runner machine. Without it, the prepare step
  fails before the sandbox starts when Magi has no egress proxy, or when
  the sandbox kind cannot use the proxy (Seatbelt). The default is false.
- A repository in `repos` can tell facts about itself, and the runner
  gives them to Magi in its hello (`repo_facts`):
  - `description`: what the repository is, in a sentence or two.
  - `title_pattern` and `title_rule`: a regular expression that the title
    of a task must match, and the rule in words. The title is the subject
    of the commits of the task. Magi does not start a code change in the
    repository with another title: the persona gets the rule and gives a
    new title. Use it for a repository whose CI checks the commit
    subjects.
  - `read_only` (default `false`): the repository is for investigations
    and studies only. Magi refuses a code change, a task queue item, and
    a release for it, with a message that tells why. The prepare step of
    the runner also refuses each step that is not a question. The
    environment of an investigation or a study gets no grants and no
    secrets.

  When the connected runners have more than one repository, each turn of
  a persona that can start a task gets the list of the repositories with
  these facts, so that the persona gives the right `repo`. `list_runners`
  shows the repositories of each runner. With no runner in the request,
  the default runner does the work when it has the repository; otherwise
  a connected runner that has it does.
- `check_command` on a repository in `repos` replaces the global
  `MAGI_CHECK_COMMAND` (default `./tools/check.sh`) for that repository.
  The check step and the apprentice work step use it instead of the global
  value. An empty or missing field keeps the check command of the run.
- The apprentice runs from the runner release (not from a checkout that a
  task can change). Its tools use the sandbox through an execution API on
  loopback. Its model calls go to `/runner/v1/chat/completions` on Magi,
  which adds Magi's provider key. The runner machine holds no provider key.
- The runner keeps a mirror of each repository with an upstream. It syncs
  before prepare and before merge. `merge` merges the reviewed branch onto
  the newest upstream commit in the sandbox, builds `magi-server` and the
  Go services that the change touches for the cluster (linux/amd64) and the
  runner packages, and uploads the merge as a Git bundle. Magi releases the build.
- `publish` runs on a runner that publishes the repository (`"publish":
  true` and a token with the scope `magi:publish`, or `PUBLISHER`). It pushes the merge bundle with that machine's Git
  credentials, only after the release stayed healthy, and only as a
  fast-forward. If the release rolls back, nothing is pushed. So a runner
  without Git credentials (a Raspberry Pi, a laptop) can do the work.
- With `"pull_requests": true` on the repository of the publishing runner,
  `publish` pushes the merge to the branch `magi/<task>` of the upstream
  and opens a pull request on the forge of the upstream: on GitHub with
  the `gh` command of that machine, or on VCSStar (see the next item).
  `pr-merge` merges the pull request when its checks are green. It tries a
  merge commit first, then a rebase, then a squash, because a repository
  can permit only some of these. When that merge fails (a conflict, a
  review rule of the repository, no token or grant), the task waits in
  `pr-wait`.
- When the upstream of a repository changes in the configuration (the
  repository moved to a different forge), the runner moves its mirror to
  the new upstream at its next start. The branches of the mirror stay.
- A repository can have its pull requests on VCSStar in place of GitHub.
  Name the host of the instance in `"forges"` of the runner
  configuration:

  ```json
  "forges": {"vcsstar.example.local": {"kind": "vcsstar", "token_file": "~/.config/magi-runner/vcsstar.token", "grant": "VCSSTAR_TOKEN"}}
  ```

  A repository whose `upstream` is `https://vcsstar.example.local/<org>/<name>.git`
  then uses that forge for each step of a pull request (open, state,
  reviews, checks, merge).
  - The runner calls VCSStar itself, with the token of `token_file`. The
    calls do not go through the sandbox of the task: all operations of
    VCSStar have one address, so the egress proxy cannot limit a token to
    one repository. The apprentice gets no VCSStar credential.
  - Git fetches and pushes over HTTPS with the same token. The runner
    writes a helper for Git (`git-askpass.sh` in its state directory) that
    has the path of the token file, not the token. The helper answers
    only for the exact address of a forge of the runner.
  - `grant` names the variable of a grant rule in the egress rules of
    Magi. A grant rule is a permission with no secret: its placeholder
    starts with `magi-grant-`, and it has `env` and can have `personas`
    and `owners`, but no secret, host, or place:

    ```json
    {"placeholder": "magi-grant-vcsstar", "personas": ["persona:engineering"], "env": "VCSSTAR_TOKEN"}
    ```

    The tasks of those personas get the grant in their dispatch, as for a
    secret rule, and the egress proxy puts nothing in. `pr-merge` merges
    only for a task that has the grant (Magi gives the variables of the
    grants with the egress access of the task). The token stays on the
    runner. With no `grant`, no task merges. The runner merges only the
    pull request of the task: in its repository, from the branch
    `magi/<task>`, into the default branch, and only when it read the
    checks as green.
  - The host must have HTTPS. The runner follows no redirect, and no
    error text has the token.
  - The merge kind is the first of merge, rebase, squash that all branch
    rules of the base permit. The required checks are those of the branch
    rules and those of `checks` of the repository.
  - A review or a comment goes to the apprentice only when its author has
    the role write or more on the repository and is not the author of the
    pull request.
  - A pull request that a person opens on GitHub comes to VCSStar through
    its sync and is a pull request there.
- `"gate"` on the repository of the publishing runner tells what approves
  a change of the repository before it is on the default branch
  (`docs/decisions/0018-gate.md`):

  | Gate | What approves the change | Needs |
  | --- | --- | --- |
  | `task` | A person, at the review step of the task in Magi. Then Magi merges, releases, and publishes. | Nothing. The default with no pull requests. |
  | `review` | A person, on the pull request on the forge of the repository (GitHub or VCSStar). | `pull_requests`. The default with pull requests. |
  | `ci` | The checks of the pull request. No person reviews it. | `pull_requests` and `checks`. |

  - The runner tells the gate and the gates that the repository permits
    in its hello. Magi writes the gate of a task into the var `gate` at
    its start. The start can ask for a different gate that the repository
    permits (`gate` of `start-task`, `approval` of `start_code_change`).
    A persona can make the checks the only gate only when the newest
    message of the person says so.
  - With `ci` or `review` the check step has the outcome `gated`: the
    task has no review step, and the change goes to a pull request. The
    pull request tells its reader the gate and the findings of the
    checker.
  - With `ci`, the checker of the runner must approve the change. When it
    does not, or when it fails, the gate of the task changes to `review`.
  - With `review`, the task waits in `pr-wait`, and `pr-check` reads the
    reviews and the comments each 2 minutes. Only an owner, a member, or a
    collaborator of the repository counts. A merge accepts the change. An
    approving review of the head commit accepts it also, and Magi merges
    when the checks are green. A review that asks for changes, a review
    with comments, or a comment goes to the apprentice as the review
    comment of a new work round, and `publish` updates the pull request.
    A close rejects the change. The account that opened a pull request
    cannot approve it on GitHub: its owner accepts with a merge.
  - A change with the gate `ci` or `review` releases after the merge of
    its pull request (step `pr-release`), not before: nothing approved it
    before.
  - An eval run always ends at the review step of the task.
  - An eval run releases its environment when it gets to review. The
    release is the same as at the end of a task. A runner removes the
    environment at its next look at the runs (`run-status` gives
    `release`). Without runners, the check step of Magi removes it. The
    diff, the check output, and the transcript of the apprentice stay:
    they are in artifacts and on the task branch. Magi refuses approve
    and revise on an eval run, because a revise needs the environment.
    Reject and cancel work. `evals/coding/run.py` cancels each task
    after it saves the result. That cancel is now a second guard.
  - A task that is not an eval run keeps its environment at review. A
    revise needs it.
- A change with the gate `task` merges, builds, and releases before it is
  on the default branch. Two such changes of one repository at the same
  time build from the same default branch, and each build does not have
  the change of the other. So the step `merge-turn` comes before `merge`:
  - The task that gets the turn holds the repository (var `turn.held`)
    until its change is on the default branch (`rollout` and
    `pr-release` clear the var) or until the task ends.
  - A task at `pr-wait` waits for a person or the CI of the forge. It
    keeps the hold only when its release step released its change into
    the running Magi (`release.status` is `succeeded`). Then its change
    runs in Magi, and a merge without it would take it out. A task whose
    release step released nothing ends the hold when it goes to
    `pr-wait`. Examples are a repository that Magi does not build or
    deploy, and a release that Magi kept (`release.kept`). Nothing of
    its change runs, so the other tasks of the repository can merge. One
    of them can fix the cause of the wait, for example a flaky test of
    the default branch that fails the CI of the forge.
  - The workflow service gives the turn: it takes the result `go` of
    `merge-turn` only when no other active task has `turn.held` for the
    repository (`complete` with `exclusive`). It checks one such result
    at a time, also when two processes of Magi run at once in a rollout.
  - A task that does not get the turn waits in `merge-wait` and looks
    again after one minute (`merge.after` names the task that holds the
    repository). Then its merge has the change before it. After 30
    looks, the person gets a notice.
  - A task keeps the revision of the workflow of its start, so a task
    that started before `merge-turn` existed does not take the turn.
    Before you deploy this change, start no task, and wait until each
    such task ends, or cancel it. This includes tasks with the gate `ci`
    or `review`: on the old revision they release at `pr-release` with
    no turn.
  - A change with the gate `ci` or `review` releases after the merge of
    its pull request. Its build from the merge step is old then: other
    changes reached the default branch after it. So after `pr-check`
    says merged, `rebuild-turn` gives it the turn of the repository
    (`rebuild-wait` when another task holds it), and the runner step
    `rebuild` builds magi-server, the services that the change touches,
    and the runner packages from the newest default branch
    (`rebuild.commit`). `pr-release` releases that build and clears the
    turn. A change with the gate `task` released before: it skips these
    steps.
  - A change with the gate `ci` or `review` does not wait.
- A release step does not replace a release of Magi that succeeded after
  the build of the task (`release.kept`). The running Magi then does not
  have the change, and the person gets a message.
- Before the merge, `pr-merge` reads the commit statuses and the check
  runs of the head commit of the pull request, with the GitHub token of
  the task. A repository with no checks is green.
  - A check that runs gives the outcome `pending`: the task waits one
    minute in `pr-ci`, and `pr-merge` looks again. The task shows the
    checks that are not done (`pr.ci`).
  - `"checks": ["NAME", ...]` on the repository names checks that must
    report a success. A check of the list that did not report is not
    done. Use it when the CI starts some seconds after the pull request
    opens, or when two workflows report with one name.
  - A failed check gives `checks-failed`. The person gets the notice
    "Checks failed" with the names of the checks, and the task waits in
    `pr-wait`.
  - After 60 waits the outcome is `ci-timeout`: the person gets the
    notice "Checks not done", and the task waits in `pr-wait`.
  - When Magi cannot read the checks, it asks for the merge. A refusal of
    GitHub for a required status check is `pending` or `checks-failed`.
- Each 2 minutes
  `pr-check` reads the pull request on the same runner: merged goes to
  `rebuild-turn`, `rebuild`, `pr-release`, and `rollout`, closed goes to
  `cleanup`, open waits again. The owner can
  decide `pr-wait` with `merge` (Magi tries again), `merged` (Magi checks
  it), or `closed`. A new push to the branch replaces it only when no one
  else pushed to it.
- `rollout` makes the new runner packages the runner release, when they
  differ from the current release. See "Runner updates".
- `deploy` is for a repository that its own CI deploys after a merge.
  Magi does not deploy it. `"deploy"` on the repository of the publishing
  runner tells where the proof of the deployment is:

  ```json
  "deploy": {"release": true, "status": "CI Jobs", "where": "https://app.example.local", "minutes": 60}
  ```

  - `release`: the change is deployed when a GitHub release has the
    merged commit. Use it when the release job runs after the deployment
    job.
  - `status`: the name of a commit status of the merged commit. A failure
    of it is a failed deployment. Without `release`, its success is the
    deployment.
  - `where` is the place of the deployment, for the notice. `minutes` is
    the time limit (default 60).

  The publishing runner looks with the `gh` command of that machine. While
  there is no proof, the task waits 2 minutes in `deploy-wait`, and
  `deploy` looks again. The person gets one notice: "Deployed", "Deploy
  failed", or "Not deployed" (the time limit). Each of them starts a turn
  of the persona that started the task, so the persona tells the person.
  A repository with no `deploy` field skips the step.
- The review diff is the patch that the runner uploads.
- A runner removes the environments of runs that ended, also after a cancel.
  It also removes the environment of an eval run that waits at review.
- The commits of a task have the author in `author` (`name`, `email`) of
  the runner configuration. `tools/install-runner.sh` sets
  `Magi <magi@MAGI_HOST>`.

### Install a runner

Install one runner for each Magi installation. Names come from the Magi
host, so dev and production runners on one machine do not share files.

1. Install the sandbox toolchains (Go, Rust, and Python 3.11 or later when
   the system Python is older) on the runner machine, without root:
   `ssh USER@HOST 'bash -s' < tools/install-runner-tools.sh`. On Linux,
   bubblewrap must be installed (`apt install bubblewrap`). The script also
   installs PostgreSQL for the database tests of `tools/test-db.sh`, Cloud
   Hypervisor, and virtiofsd when the system has none, for task VMs.
2. Make the machine credential of the runner in linkchain: the subject
   `runner:NAME`, with a role that has the scope `magi:runner` in the
   audience `magi`. For a runner that builds releases or publishes, the
   role also has `magi:publish` (see the scope `magi:publish` above). Use
   the operation `mint` of linkchain (`deploy/README.md`, "Linkchain
   credentials"). Write the credential to a file with mode 600.
3. Install the runner:

   ```sh
   tools/install-runner.sh magi.example.local --ssh USER@HOST \
     --linkchain https://linkchain.example.local --credential runner-NAME.credential \
     [--upstream URL] [--publish] [--service]
   ```

   Without `--ssh` it installs on this machine. The script copies the
   credential to `~/.config/magi-runner/<host>.credential` on the target
   when the target has none. Delete the local file after that.
   `--publish` is only for a machine whose Git credentials can push to
   the upstream. Such a runner also needs the scope `magi:publish`. A
   machine without them can fetch a public upstream over HTTPS.
4. Start the service. `--service` does it; or by hand:
   - Linux: copy `deploy/runner/magi-runner@.service` to
     `~/.config/systemd/user/`, then `systemctl --user enable --now
     magi-runner@magi.example.com`. For a machine without a login session,
     also `loginctl enable-linger USER` as root.
   - macOS: `--service` over SSH as the user, with root SSH to the same
     machine, installs `deploy/runner/magi-runner.plist` as a launchd
     daemon that runs as the user at boot.

An update of the runner release does not change the service unit. Only
`tools/install-runner.sh --service` installs the unit. When
`deploy/runner/magi-runner@.service` changes, update each installed Linux
host:

1. Run `tools/install-runner.sh` again with `--service`. It copies the
   unit, reloads systemd, and restarts the runner. Or do these steps by
   hand:
   - Copy `deploy/runner/magi-runner@.service` to `~/.config/systemd/user/`.
   - Run `systemctl --user daemon-reload`.
   - Run `systemctl --user restart magi-runner@magi.example.com`.
2. Make sure that the unit has the new settings, for example `systemctl
   --user show -p KillMode magi-runner@magi.example.com`. The unit must
   have `KillMode=mixed`. Without it, a stop of the runner also stops the
   task VMs at the same moment. The work of an outside worker then goes
   to the task only at the next attempt of the step.

To see the log of a runner, run `journalctl --user -u magi-runner@<magi
host>` (Linux) or read `~/Library/Logs/magi-runner-<magi host>.log`
(macOS).

### Runner tools

The sandbox must use the toolchains of the runner tools (TOOLS is
`~/.local/share/magi-runner-tools`). The guest root of a task VM is a view
of the host `/usr`. Without these settings, `rustc` and `cargo` are those
of the host, which do not have the Rust targets of the repository.

The Rust toolchain of the runner tools must have each Rust target that
the repository builds. The list with the reason of each target is
`compose.RustTargets` (`magi/compose/release.go`), and `magi-runner
rust-targets` prints it:

| Target | Build | Runners |
| --- | --- | --- |
| `x86_64-unknown-linux-musl` | the release controller, a static binary | runners that build and publish the releases of the magi repository |
| `wasm32-wasip2` | the egress plugins, in the check | each runner that checks the magi repository |

`tools/install-runner.sh` adds the targets with each run. The self-test
of a runner release checks the targets in its sandbox. When a target is
missing, the update stops, and `magi runners` shows the error with the
cause.

`tools/install-runner.sh` writes these settings into a new configuration.
A configuration that exists keeps its settings. To add them to it, do
these steps:

1. Put `TOOLS/cargo/bin` first in `sandbox.env.PATH`.
2. Set `sandbox.env.RUSTUP_HOME` to `TOOLS/rustup`.
3. Set `sandbox.env.CARGO_HOME` to a cache that the sandbox can write,
   for example `~/.cache/magi-runner/<magi host>/cargo`.
4. Add that cache to `sandbox.shared`.
5. Add `TOOLS/cargo` and `TOOLS/rustup` to `sandbox.read_only`.
6. Add `TOOLS/postgres/bin` and `TOOLS/csilgen/bin` to
   `sandbox.env.PATH`, and `TOOLS/postgres` and `TOOLS/csilgen` to
   `sandbox.read_only`, for the database tests and `tools/gen.sh`.
7. Run `tools/install-runner.sh` again. It adds the Rust targets.

Use full paths: the runner changes only `~/` at the start of a path.

```json
"sandbox": {
  "read_only": ["~/.local/share/magi-runner-tools/cargo", "~/.local/share/magi-runner-tools/rustup"],
  "shared": ["~/.cache/magi-runner/magi.example.com/cargo"],
  "env": {"PATH": "~/.local/share/magi-runner-tools/cargo/bin:/usr/local/bin:/usr/bin:/bin",
          "RUSTUP_HOME": "~/.local/share/magi-runner-tools/rustup",
          "CARGO_HOME": "~/.cache/magi-runner/magi.example.com/cargo"}
}
```

The checker and each outside worker get the same Rust settings: the
runner puts the directory of `rustup` from `sandbox.env.PATH` first on
their `PATH`, and it sets `RUSTUP_HOME` and `CARGO_HOME`. Their view gets
these directories, and the cache can be written when it is in
`sandbox.shared`. Thus a check of an agent builds with the same toolchain
as the sandbox and the release build. An agent with `RUSTUP_HOME` in its
own `env` keeps its settings.

#### Browser of the browser tests

The browser tests of the web client (`magi/web/*browser_test.go`) need
Chromium. The guest root of a task VM is a view of the host `/usr`. A
Chrome in `/opt` (for example `/usr/bin/google-chrome-stable`, a wrapper
of `/opt/google/chrome`) does not start in a task VM. Thus
`tools/install-runner-tools.sh` puts a browser in `TOOLS/browser`, and
`TOOLS/browser/chrome` is the browser:

- On linux/amd64, the script installs `chrome-headless-shell` of Chrome
  for Testing (`CHS_VERSION`). It downloads the zip with curl, checks its
  SHA-256 (`CHS_SHA`), and extracts it. It needs no Node.js.
- On linux/arm64 and macOS, there is no such build. The script links a
  Chromium of the system, for example `/usr/bin/chromium` on Debian. When
  the system has no Chromium, the script installs no browser and tells
  you. Then the browser tests skip on this runner.

The browser needs shared libraries of the system (nss, atk, cups, drm,
gbm, xkbcommon, pango, cairo, asound, and others). The script checks with
`ldd` that each library is in `/usr`. When a library is missing, the
script names it, and it gives the packages for Arch and Debian. Install
these packages. Then run the script again.

The runner sets `sandbox.env.MAGI_TEST_BROWSER` to `TOOLS/browser/chrome`
when that file is in a directory of `sandbox.read_only`. The browser runs
in the task VM through that directory, and the VM needs no `/opt`. A new
configuration has `TOOLS/browser` in `sandbox.read_only`. To add it to a
configuration that exists, add
`~/.local/share/magi-runner-tools/browser` to `sandbox.read_only`. A
`MAGI_TEST_BROWSER` in `sandbox.env` stays as it is.

The checker and each outside worker get the same browser: the runner
sets their `MAGI_TEST_BROWSER` to the value of `sandbox.env`, and it adds
the directory of the browser to their view. Without it, their browser
tests find `/usr/bin/google-chrome-stable` on the `PATH`. That Chrome
stops at its start in the sandbox of a coding agent: the sandbox refuses
the Unix socket of its process singleton. Then each browser test fails.
An agent with its own `MAGI_TEST_BROWSER` in `env` keeps it.

The runner gives the browser only to a tree whose browser tests can
start it. Before commit 01326d9, the harness of `magi/web/browser_test.go`
started the browser with `--headless=new`, and without `--no-sandbox` and
`--disable-dev-shm-usage`. `chrome-headless-shell` does not start with
these flags in a task VM, and each browser test then fails with "no result
in 30 s". The cases of the coding eval start at such old base commits. The
runner examines `magi/web/browser_test.go` of the task tree
(`browserTreeScript` in `magi/runner/steps.go`). It does this in the check
step, at the start of each work round of the apprentice, and before the
checker or an outside worker starts:

- The harness has the function `headlessFlag`, `"--no-sandbox"`, and
  `"--disable-dev-shm-usage"`: the check gets `MAGI_TEST_BROWSER`. The
  note is `browser tests: runner browser (TOOLS/browser/chrome).`
- The harness does not have all three: the check runs with no
  `MAGI_TEST_BROWSER` and no `MAGI_REQUIRE_BROWSER`. The old browser
  tests then find no browser that starts, and they skip, as before
  01326d9. The note is `browser tests: the tree is older than the runner
  browser; they skip.`, with the reason.
- The tree has no `magi/web/browser_test.go`: the check runs with no
  `MAGI_TEST_BROWSER`, and there is no note.

A tree with no harness of the runner browser also takes the browser away
from the other commands of the task:

- Each command of the apprentice gets an empty `MAGI_TEST_BROWSER` and an
  empty `MAGI_REQUIRE_BROWSER`. The finish gate of the apprentice runs the
  check command in this way, so the old browser tests do not fail there.
  The runner sets these variables in each call of its execution API.
- The checker and each outside worker get no `MAGI_TEST_BROWSER` from the
  runner. A worker with its own `MAGI_TEST_BROWSER` in `env` keeps it.

The check step of a change in `magi/web/` on a tree with the harness sets
`MAGI_REQUIRE_BROWSER=1` when the runner has the browser. Then a browser
test with no browser fails. It does not skip. On a runner with no browser,
the step tells it in a note. `tools/check.sh` writes one line about the
browser tests: run, run and required, or skipped.

Keep `TOOLS/browser` in `sandbox.read_only` also for an eval. Do not
remove it for the cases on old base commits: the runner does this for
each task.

The work round of a task cannot install the browser: the sandbox of the
task has no network to the downloads, and it cannot write TOOLS. After
the merge of this change, do these steps on each runner:

1. Run `tools/install-runner-tools.sh` on the runner.
2. When the script names missing libraries, install their packages, and
   run the script again.
3. In a configuration that exists, add the browser directory to
   `sandbox.read_only`.
4. Restart the runner. It reads its configuration when it starts.

The next check of a change in `magi/web/` then shows
`browser tests: run and required` in its output.

### App build

A runner with the Android toolchains can build the Android app of a
merged change. Set `app` in the configuration of the runner:

```json
"app": {
  "sdk": "~/Android/Sdk",
  "gradle": "~/gradle-8.11.1",
  "java_home": "~/jdk17",
  "dep_cache": "~/.gradle/caches",
  "voice": "~/.cache/magi/android-voice",
  "keystore": "~/.android/debug.keystore"
}
```

- The merge step builds the app when the change touched `android/` or
  `clients/kotlin/`. The rollout step of Magi makes the build the app
  release. A phone with an older build then downloads it and asks its
  owner to install it (`docs/attention.md`, section 7).
- The build runs code of the change (Gradle scripts). It runs in a view
  of the host with no network and an empty home directory, as the checker
  does. The view has `sdk`, `gradle`, `java_home`, and the directory
  `modules-2` of `dep_cache`, all read-only.
- The build is offline. `dep_cache` is a Gradle cache directory that has
  the dependencies of the app. Build the app one time on the host to fill
  it (`tools/build-android.sh`).
- `voice` is the directory with the speech library and the voice models
  of the app. They are not in the repository. Run
  `tools/fetch-android-voice.sh` on the host one time, and again when
  `android/voice-pins.txt` changes. The view has the directory read-only.
  With no `voice`, or with old files, the build stops and the person gets
  the notice "App not built".
- The signing key is not in the view. The runner signs the package after
  the build. An update of an installed app needs the same key each time,
  so one runner builds the app. `keystore_pass_file` names a file with
  the password of the keystore. Without it, the password is that of an
  Android debug keystore. `key_alias` defaults to `androiddebugkey`.
- A change that touches the app on a runner with no `app` gets a note,
  and no app build.
- A build that fails does not stop the merge. The person gets the notice
  "App not built".
- `MAGI_TEST_APP_BUILD` (a JSON object as above) runs a real build in the
  tests of `magi/runner`.

### Checker

A runner can run a checker: a command of the runner host that checks a
change after its checks pass. The command is a coding agent of the person
who owns the runner, for example Codex, with the sign-in that this person
made on the host. The runner only starts the command. It does not read,
keep, or send the credentials of the command.

Set the command in the configuration of the runner:

```json
"checker": {
  "command": ["codex", "exec", "-m", "MODEL", "-c", "model_reasoning_effort=\"high\"", "-s", "workspace-write", "--skip-git-repo-check", "--ephemeral", "--ignore-user-config",
              "--ignore-rules", "--color", "never", "--output-schema", "{schema}", "-o", "{out}", "-"],
  "timeout_minutes": 20,
  "writable": ["~/.codex"],
  "read_only": ["~/.cache/gomod"],
  "env": {"GOMODCACHE": "~/.cache/gomod", "GOPROXY": "off"},
  "env_files": {"AGENT_TOKEN": "~/.config/magi-runner/agent-token"}
}
```

- `--ignore-user-config` keeps the settings of the person out of the
  check, so name the model and the reasoning effort in the command.
- The command runs in a copy of the tree of the change, outside the
  sandbox of the task. `{dir}` is that directory, `{diff}` is the file with
  the diff, `{schema}` is the JSON Schema of the result, and `{out}` is the
  file where the command must write the result.
- The task and the instructions for the checker come on standard input
  (`runner/checker-prompt.md`). The task is the title, the instructions,
  the words of the person, and each earlier comment of the person in
  review, oldest first (`review.comments`). The instructions name the base
  commit of the tree and the commits of the newest default branch that the
  tree does not have (at most 50, short hash and subject), so that the
  checker does not call their code missing (`compose.CheckerBaseNote`).
- Magi keeps each comment of a person on the task with its decision in
  the var `review.comments`, a JSON list: a revise, an approve, an answer
  at the step "blocked", and a review of the pull request. The var
  `review.comment` has only the newest comment. The checker, the planner,
  and the worker get the comments under the heading "The person changed
  the task in review". An approve comment that is empty or only the title
  of the task is not a change of the task, so they do not get it
  (2026-12-14: after a revise that added a button, an approve, and a merge
  conflict, the checker got only the approve message and called the
  button "out of scope").
- The result has a verdict (`approve` or `revise`) and findings. Each
  finding has a severity, a file, a line, the sentence of the task, the
  problem, and the evidence. The severity is `requirement` (a sentence of
  the task is not done for an ordinary input) or `edge` (an unusual input,
  a weak test, a setting of one host).
- The first `requirement` findings go back to the apprentice as the output
  of a failed check, one time. This does not count as a failed check.
- Each review comment of a person (the decision revise, or a review of the
  pull request) starts one new round. The checker reads the comments, and
  when an item of a comment is not done, the change goes back to the
  apprentice and not to the person again (2026-12-02: a change came back
  to its reviewer with five of six items not done, and the findings of
  the checker named them).
- After that round, the findings are a hint in the review request. The
  `edge` findings are always only a hint: on fixed changes that a person
  approved (2026-11-22), a coding agent as checker named 4 to 6 findings
  for each change, and 0 or 1 of them had the severity `requirement`. A
  failure of the checker is also a hint. The checker does not stop a task.

The checker runs code of the change on the runner host. On Linux, the
runner starts the command in a view of the host (bubblewrap):

- The view has the system programs (`/usr`), the files of `/etc` for names
  and certificates, and the directory of the check.
- The home directory of the user is empty in the view. The command does
  not see keys, repositories, or other sign-ins.
- `writable` are the paths that the command can change: the directory
  where the coding agent keeps its sign-in. `read_only` are more paths
  that it can read: toolchains and a module cache, so that it can run the
  tests of the change.
- The command gets `HOME`, `PATH`, `USER`, `LANG`, `TERM`, and the
  variables of `env`. It does not get the variables of the runner.
- `env_files` gives a variable the text of a file of the host, for a
  coding agent that signs in with a token in a variable. Keep the file
  readable only by the user of the runner. The runner reads it when the
  checker starts. The value is not in the configuration, not in the
  argument list, and not in a report.
- The view keeps the network: the coding agent calls its service. So use a
  coding agent that has a sandbox with no network for the commands that
  it runs.
- A Linux host with no bubblewrap does not run the checker. macOS has no
  view yet: there the command runs with the small environment only.

A coding agent with no option for a result file prints the result. The
runner reads the printed JSON when the file `{out}` is not there. The
result can be the object of the schema, or an object that has it in the
field `structured_output`. `{schema_json}` is the text of the schema. This
example gives Claude Code a token from a file, and only tools that read:

```json
"checker": {
  "command": ["claude", "-p", "--model", "MODEL", "--effort", "high", "--tools", "Read,Grep,Glob", "--add-dir", "{dir}/..",
              "--output-format", "json", "--json-schema", "{schema_json}"],
  "read_only": ["~/.local/bin/claude"],
  "env": {"PATH": "~/.local/bin:/usr/bin:/bin"},
  "env_files": {"CLAUDE_CODE_OAUTH_TOKEN": "~/.config/magi-runner/claude-token"}
}
```

- `--add-dir` lets the agent read the diff, which is next to the tree.
- This checker reads the change and does not run it. It gives its token
  to each command that it starts, and the view has the network, so do not
  give it a tool that runs commands.

An agent that gets its token in a variable gives the token to each command
that it starts. Give such an agent no tool that runs commands, or a
sandbox with no network for them.

This example gives Claude Code a shell in its own sandbox, so that it can
run small tests of the change:

```json
"checker": {
  "command": ["claude", "-p", "--model", "MODEL", "--effort", "high", "--tools", "Read,Grep,Glob,Bash,Write,Edit",
              "--allowedTools", "Read,Grep,Glob,Write,Edit,Bash", "--add-dir", "{dir}/..",
              "--settings", "SETTINGS",
              "--output-format", "json", "--json-schema", "{schema_json}"],
  "timeout_minutes": 20,
  "read_only": ["~/.local/bin/claude", "~/.config/magi-runner/checker-settings.json", "~/.cache/gomod"],
  "env": {"PATH": "~/.local/bin:/usr/bin:/bin", "CLAUDE_CODE_SUBPROCESS_ENV_SCRUB": "1",
          "GOMODCACHE": "~/.cache/gomod", "GOPROXY": "off", "GOCACHE": "/tmp/gocache"},
  "env_files": {"CLAUDE_CODE_OAUTH_TOKEN": "~/.config/magi-runner/claude-token"}
}
```

`SETTINGS` is the full path of the settings file: the runner does not
change `~/` in the command. The settings file starts the sandbox of Claude
Code and refuses a command that cannot run in it:

```json
{"sandbox": {"enabled": true, "failIfUnavailable": true, "autoAllowBashIfSandboxed": true, "allowUnsandboxedCommands": false,
  "network": {"allowedDomains": [], "strictAllowlist": true},
  "filesystem": {"allowWrite": ["/tmp"]},
  "credentials": {"envVars": [{"name": "CLAUDE_CODE_OAUTH_TOKEN", "mode": "deny"}, {"name": "ANTHROPIC_API_KEY", "mode": "deny"}]}},
 "permissions": {"blockWritesOutsideWorkingDirectories": true}}
```

- The sandbox of Claude Code starts in the view of the runner. Its
  commands have no network and no token. They can write only in the
  directory of the check and in `/tmp`.
- The sandbox needs `bwrap` and `socat` on the host.
- On 10 fixed changes (2026-11-23), this checker approved the 3 changes
  that a person had approved and sent back the 7 changes with a defect.

The code of the change can read the paths of `writable`, which have the
sign-in of the coding agent. It has no network in the sandbox of the
coding agent, and the result of the checker has a fixed form.

### Planner

A runner can run a planner: a command of the runner host that reads the
repository before the first work round of a task. As the checker, it is a
coding agent of the person who owns the runner, and the runner only starts
it.

```json
"planner": {
  "command": ["claude", "-p", "--model", "MODEL", "--effort", "high", "--tools", "Read,Grep,Glob", "--output-format", "json"],
  "timeout_minutes": 10,
  "read_only": ["~/.local/bin/claude"],
  "env": {"PATH": "~/.local/bin:/usr/bin:/bin"},
  "env_files": {"CLAUDE_CODE_OAUTH_TOKEN": "~/.config/magi-runner/claude-token"}
}
```

- The command runs in a copy of the tree of the work directory, in the
  same view of the host as the checker. `{dir}` is that directory and
  `{out}` is a file where the command can write the text.
- The task and the instructions for the planner come on standard input
  (`runner/planner-prompt.md`).
- The result is text: acceptance checks with exact values, and a plan
  with the real names of the repository. The runner reads the file
  `{out}`, or the printed text, or the field `result` of a printed JSON
  object.
- The apprentice gets the text after the task, in each work round. The
  task decides when the two do not agree. The checker does not get it.
- The planner runs one time for a task. A planner that fails does not
  stop the task: the work starts without a plan.

### Outside workers

A runner can give the work rounds of a code change to an outside worker: a
coding agent of the person who owns the runner, in place of the apprentice
and a model of the catalog (decision record 0023). The GPU of the local
models is then free for evals.

```json
"workers": {
  "claude-opus-5-5-agent": {
    "command": ["claude", "-p", "--model", "claude-opus-5-5", "--effort", "high",
      "--tools", "Read,Grep,Glob,Bash,Write,Edit", "--allowedTools", "Read,Grep,Glob,Write,Edit,Bash",
      "--settings", "SETTINGS", "--output-format", "stream-json", "--verbose"],
    "timeout_minutes": 90,
    "read_only": ["~/.local/bin/claude", "SETTINGS", "~/.cache/gomod"],
    "env": {"PATH": "~/.local/bin:/usr/bin:/bin", "GOMODCACHE": "~/.cache/gomod", "GOPROXY": "off"},
    "env_files": {"CLAUDE_CODE_OAUTH_TOKEN": "~/.config/magi-runner/claude-token"},
    "module_fetch": {"goproxy": "https://proxy.golang.org", "gosumdb": "sum.golang.org"}
  },
  "codex-agent": {
    "command": ["codex", "exec", "-m", "gpt-6.2-astra", "-c", "model_reasoning_effort=\"high\"", "-s", "workspace-write",
      "--skip-git-repo-check", "--ephemeral", "--color", "never", "--json", "-o", "{out}", "-"],
    "public_only": true,
    "timeout_minutes": 90,
    "writable": ["~/.codex"]
  }
},
"apprentice": {"workers": ["claude-opus-5-5-agent"]},
"repos": {"magi": {"public": true}}
```

- `apprentice.workers` is the order of choice for a run that names no
  model. The first worker that may see the repository does the work.
  Empty: the apprentice.
- A run whose model var names a worker (`magi start -model
  '{"name": "codex-agent"}' ...`) gets that worker. A run that names a
  model of the catalog (an eval run) gets the apprentice. A question
  always gets the apprentice.
- `public_only`: the worker works only on a repository with `"public":
  true`. The runner refuses a run that names such a worker for another
  repository.
- The worker runs in the view of the checker, on a copy of the tree. It
  never runs in the sandbox of the task. The runner applies the diff of
  the copy in the work directory of the task.
- The copy is in the state directory of the runner
  (`workers/<run>.<step>`). When the runner stops during the step (a
  restart; an update waits for the step), it applies the diff of the copy so far, and then it
  gives the step back. After a kill or a loss of power, the next runner
  process applies the diff of the copy that is still there, and then it
  gives the step back. The runner applies each diff one time. The step
  gets a status line, and the next attempt goes on from the kept work.
- The copy has the files that git does not ignore. Build outputs of an
  earlier check stay out.
- The runner removes new empty files at the top of the copy before the
  diff. The sandbox of Claude Code makes empty files there (`.env`,
  `package.json`, `.npmrc` and more) to block writes to them.
- The task (with each earlier comment of the person in review), the
  review comment of the round, the output of a failed check, and the
  lessons come on standard input (`runner/worker-prompt.md`). `{dir}` is
  the copy and `{out}` a file for the last message. The runner reads
  `{out}`, or the last `result` event of Claude Code, or the printed text.
- Give each worker a command that prints its events on standard output,
  one JSON object on each line: Claude Code with `--output-format
  stream-json --verbose`, Codex with `exec --json`. The runner reads the
  events while the worker runs, and counts the tool calls and the turns.
  It keeps only the last `result` event and the end of the output.
- Each 2 minutes the runner looks at the copy. When the copy changed or
  the worker called tools since the last status line, the step gets a
  status line, for example "step 4 (outside worker claude-opus-5-5-agent):
  21 files changed, +459 -31; 57 tool calls, last Bash". So the stall
  check does not stop a worker that runs a slow check and changes no
  file. A worker with no new tool call and no change gets no line, and the
  stall check stops it after its time limit. When Magi stops a worker, the
  last note has the turns and the tool calls of the stream.
- The worker has no network. Its Go modules come only from the module
  cache in its `GOMODCACHE`, which is read-only in the view. The prompt
  tells the worker to write one line "NEED MODULE: <module
  path>@<version>" in its summary for each module that is not in the
  cache.
- `module_fetch` (optional) lets the runner download these modules after
  the round. Absent: the runner downloads nothing, and the check step
  tells the failure. The runner accepts only a canonical semantic version
  or a pseudo-version (no `latest`, no branch name), and at most 20
  modules for each round. It also reads lines "<path>@<version>: module
  lookup disabled by GOPROXY=off" in the summary. It runs `go mod
  download -json <path>@<version>` on the host, not in the view, in a new
  empty directory. The command gets only these variables: `GOMODCACHE` of
  the worker, `GOPROXY` and `GOSUMDB` of `module_fetch`, `GOFLAGS=-mod=mod`,
  `GOWORK=off`, `GOTOOLCHAIN=local`, empty `GONOSUMDB`, `GOPRIVATE` and
  `GOINSECURE`, and a `PATH` with the `go` of the worker. All downloads of
  a round have 5 minutes. The step gets a note with each module and
  "downloaded" or the error.
- When one or more modules downloaded, the worker gets another round in the
  same step. Its prompt has the line "The runner downloaded these modules:
  ...". The round counts as a failed check does (`check.attempts`). When
  no module downloaded, the work goes to the check step.
- Set `env.GOMODCACHE` to an absolute path (or `~/`) for a worker with
  `module_fetch`. Set `module_fetch.goproxy`. The runner refuses a
  configuration without them.
- Then the steps are the same as after a round of the apprentice. A failed
  check gives the worker a new round. The local review model does not
  review the work of a worker: the checker does.
- A runner runs one work step at a time by default. Set `"loops": {"work":
  2}` to let the work step of a worker run while a work step of an eval
  runs. See `loops` in "Runners".
- The sandbox of Codex (`workspace-write`) works in the view: its commands
  have no network and write only in the copy and in `/tmp`.

### Runner updates

Magi tells runners which release to run. The service runs the launcher
(`~/.local/bin/magi-runner supervise`), and the launcher runs
`~/.local/share/magi-runner/<host>/current/magi-runner`, where `current`
links to one release in `releases/`.

1. A published change that built new runner packages becomes the runner
   release (step `rollout`). An operator can also set one: `go run
   ./cmd/runner-package -out DIR`, then `magi runner-release VERSION DIR`.
2. The runner claims each step but a work step, so a new run (an
   investigation, a study, the prepare of a code change) starts at once,
   and the runs in flight get their next steps. A new work step waits for
   the update.
   - The runner never gives back a work step for an update. It waits for
     each work step that runs. No new work step starts, so the wait ends
     when these work steps end. The reason: a round of an outside worker
     (Claude Code, Codex) often takes 20 to 40 minutes and loses its
     session when it is given back, and a runner release can come some
     times in one hour. A round of the apprentice loses its conversation.
   - When a work step runs for longer than its round limit, the log tells
     it. The runner does not stop the step.
   - After 1 minute, and when no work step runs, the runner claims no
     step. It waits 1 minute more for the steps that run. Then it gives
     back each check, investigate, and study step that still runs, as a
     runner that stops does. The new release runs them again. A check
     skips the parts that are done. The runner waits for a merge, publish,
     release, or deploy step: these are short.
   - The status line and the log tell the give-back, for example "update:
     gave back 1 long steps after 2 minutes".

   When no step runs, the runner downloads the package for its platform,
   checks the SHA-256 digest, unpacks it, and runs its self-test (a sandbox
   command, the Rust targets of the repository in the sandbox, the
   apprentice import, and the token).
3. It points `current` at the new release and restarts into it.
4. The new release must say hello to Magi in 3 minutes, and must not exit
   twice before that. Otherwise the launcher points `current` back at the
   old release. The runner reports the error in its hello, and Magi does
   not offer that release to it again. `magi runners` shows the error.

The launcher itself changes only with `tools/install-runner.sh`.

The code of the releases, the trial, and the launcher is in
`lib/selfupdate`. Inference hosts update in the same way, with their own
release (`primitives/inference/README.md`, "Updates"). The merge step
builds the inference host packages only when the change touches the
inference host program (`compose.InferenceChanged`).

## Dispatch and event turns

Work that continues after the turn or the request that started it (a
persona turn, a task, a to-do, a reminder) has a dispatch: the run
variable `dispatch` (`compose/dispatch.go`, `docs/decisions/0007-dispatch.md`).
It records the person for whom the work acts, the persona, the tools of
the persona, and the egress secret rules that applied at the start.

- Each step that a worker of Magi or a runner claims is checked. A run
  with no dispatch, with the dispatch of a different person, or with a
  grant that the egress rules do not give now is cancelled. The owner gets
  one notice.
- A turn has the tools of its dispatch that the persona still has. A task
  gets the secrets of its dispatch that the rules still give. A rule that
  was added later does not apply to work that started before.
- Work that a turn starts gets a dispatch from the dispatch of the turn.

A report of a task that is not `low` starts a turn of the persona that
started the task (`compose/events.go`, `docs/decisions/0009-events-wake-personas.md`).
Magi posts the event as a `system` utterance and starts a `persona-event`
run: a gate, then the turn. The event text has the id and the title of the
task, and not the text of the report: the persona reads the result with a
tool. The turn acts with the dispatch of the task. It cannot approve,
reject, or merge a task: only a message of the person can. It can send a
task back to the apprentice (`revise`, or `resume` for a blocked task).
Its reply goes to the devices of the person as a notice that is shown and
not said.

The gate is the loop limit:

- Chain: no more than `MAGI_EVENT_CHAIN` event turns (default 4) follow
  each other with no message of the person. The count includes the events
  of one task and the tasks that an event turn started. The next event
  starts no turn, and the person gets one notice.
- Rate: no more than `MAGI_EVENT_RATE` event turns (default 6) of one
  persona in one stream start in `MAGI_EVENT_WINDOW` (default `10m`).
  More events wait and start when the window has room. They do not wait
  for a person. The person gets one notice in a window.

`MAGI_EVENTS=off` starts no turn from an event.

The stall check (`compose/stall.go`, `docs/decisions/0012`) looks at each
task whose apprentice works, each `MAGI_STALL_EVERY` (default `1m`). A
task is stalled when its apprentice wrote no status line for
`MAGI_STALL_AFTER` (default `30m`), or when its last `MAGI_STALL_REPEAT`
status lines (default 6) have the same actions. Make the numbers smaller
where model capacity is small.

For a stalled code change on a runner, Magi first asks the runner to end
the work step. The request is in the answer to the next heartbeat of the
runner (`stop` in `RunnerAck`). The runner stops the apprentice and
completes the step with the status `stalled`, so the work stays:

- With a change in the environment, the checks decide about it.
- With no change, or when the checks fail, the `backup` step starts a
  round with the backup model, or a person decides. A task that stops
  keeps the patch of its work.

When the runner does not end the step in 5 minutes, Magi cancels the
task. The person gets the reason as a notice, and the persona gets the
event. A cancelled task loses the work of its environment.

For a question to an apprentice the quiet time is 20 minutes at most,
and a question that no runner takes for 15 minutes is stopped. Magi
cancels a stalled question at once: the person gets "there is no
answer".

## Sign-in

People sign in to the web client, to the CLI, and to the Android app
through linkchain, the token service of catalystcommunity. The identity
primitive has no sign-in. Set `MAGI_LINKCHAIN_PUBLIC_URL` to the public
URL of linkchain. Magi does not start without it.

The page of the web client (`/`) has the URL of linkchain in the element
`magi-signin` (JSON: `{"linkchain_url": "..."}`). The page needs no
token. The web client, the CLI, and the Android app read it before a
sign-in. A client has no linkchain host in its code.

The sign-in has these steps (linkchain `docs/design.md`,
sections 5, 7.2, and 8):

1. The client calls `begin-login` of linkchain with the client `magi`. The
   web client also sends `return_url`: the origin and the path of the page.
   The client keeps `login_id` secret. The web client keeps it in the
   `sessionStorage` of the tab. It never goes into a URL.
2. The person opens `url` and signs in with LinkKeys. linkchain sends the
   browser back to `return_url` with `?code=`. The CLI shows the code in
   the browser, and the person pastes it.
3. The client calls `poll-login` with `login_id` and the code. It gets the
   credential: a token of the audience `linkchain`. The credential lives
   as long as the session: 24 hours with no use, 30 days at most.
4. The client calls `exchange` with the credential. It gets a token of the
   audience `magi` that lives 1 hour. All Magi calls use that token. The
   Magi services accept it (`lib/authn`).

The CLI seals the credential to a one-time key:

- For each sign-in, the CLI makes a new ML-KEM-768 key pair in memory. It
  sends the encapsulation key to `begin-login` as `credential_key`.
- `poll-login` then gives `sealed_credential`, not `credential`. The CLI
  opens it with the decapsulation key (`tokensource.OpenSealedCredential`
  of linkchain).
- The CLI does not write the decapsulation key to a file. The key ends
  with the sign-in.
- When the reply has a plain `credential`, the sign-in fails. A server
  that gets a `credential_key` must seal the credential.

The web client and the Android app do not seal the credential now. The
browser has no ML-KEM without a JavaScript library. The credential comes
to them over TLS.

linkchain remembers the identity in the browser. Thus a sign-in in the
web client or in the Android app can go straight to LinkKeys, with no
page of linkchain. This also occurs after "Sign out". This is correct.
To sign in with a different identity, use "Sign in as someone else":

- The web client and the Android app show this action below the main
  sign-in action.
- The action calls `begin-login` with `choose_identity: true`. linkchain
  then always shows its page, with an empty identity field.
- linkchain refuses `choose_identity` together with `identity_hint`. Thus
  the action sends no `identity_hint`.

The web client:

- It keeps the credential in `localStorage`, where it keeps the token
  (`magi.credential`).
- It gets a new token by exchange at 2/3 of the life of the token, when
  the page shows again, and one time after a 401 from Magi.
- At most every 10 minutes of use, it renews the credential (an exchange
  for the audience `linkchain`). This moves the end of the session.
- When linkchain refuses the credential, the web client forgets the
  sign-in and shows the sign-in page.
- "Sign out" calls `end-session` of linkchain and forgets the credential
  and the token.

The CLI keeps the credential in its profile `~/.config/magi/cli.json`
(mode 600). It also renews the credential at most every 10 minutes of
use. See "Command-line client".

The Android app keeps the credential in its private preferences, where it
keeps the token. It gets a new token at 2/3 of the life of the token and
one time after a 401 from Magi. It renews the credential at most every
10 minutes of use. When linkchain refuses the credential, the app signs
out. See `android/README.md`, "Sign in".

The audience `magi` of linkchain must have these `redirect_uris`: the
origin of Magi (for the web client) and `community.catalyst.magi:` (for
the Android app). See `deploy/README.md`, "Sign-in through linkchain".

## Authorization

Operator calls (`put-runner-package`, `set-runner-release`,
`put-app-release`, `put-persona`, `put-model-file-part`,
`put-model-file`, `admin-reset-need`) need the scope `magi:operate`, or a user subject in
`ADMINS` (`MAGI_ADMINS`). A person gets the scope from a role in the
audience `magi` of linkchain, and signs in with `magi login`.

Any signed-in person can read the app release and the list of runners. `get-access` tells a client if the caller is an
operator. Clients use it to show the admin views.

Calls for a person's own records use that person's token. Background work
uses the `service:magi` token with act-as scopes (see `deploy/README.md`).

Lexicon editors (`LEXICON_EDITORS`, `MAGI_LEXICON_EDITORS`; empty means the
admins) can change the household lexicon (`put-lexicon-word`,
`delete-lexicon-word`). Magi makes the change with its own token, which has
the scope `speech:lexicon`, and records the editor. Any signed-in person can
read the lexicon and hear text with it (`list-lexicon`, `speak`). The web
client shows the lexicon in the Words tab.

## Admin views

Operators see the Admin tab. The run and chat views (the ops in the table)
check the role of the caller for that view, and Magi logs each call with the
caller subject. The role of each view is fixed today; a later task reads the
roles from the database. The runner list (`list-runners`) needs no role:
any signed-in person can read it.

| Op | Returns | Role |
| --- | --- | --- |
| `admin-list-runs` | The runs of all people, newest first | `admin.tasks` |
| `admin-get-run` | One run: summary, run data, steps | `admin.tasks` |
| `admin-get-run-output` | One output of a run (check output, transcript) | `admin.tasks` |
| `admin-get-run-diff` | The patch and the file list of a run | `admin.tasks` |
| `admin-list-chats` | The chats of all people, newest first | `admin.chats` |
| `admin-read-chat` | One chat: summary and the newest messages | `admin.chats` |
| `admin-turn-log` | The turn log (the model calls) of a persona reply | `admin.chats` |
| `admin-search-knowledge` | The entities of all people that match words or a kind; the names of the owners | `admin.knowledge` |
| `admin-knowledge-entity` | One entity: its facts (also ended ones), the linked entities to a depth of 1 to 3, the facts between them | `admin.knowledge` |
| `admin-inference-hosts` | Each inference host that connected since Magi started: connected or not, its GPUs, engines, loaded model, and model files, or its error | `admin.inference` |

Magi reads the records with its service token (`workflow:act-as`). The runs
come newest first. The limit is 50 by default and 500 at most. There is no
filter on the owner: the workflow service does not offer one. Magi cuts each
value of the run data at 4096 bytes and adds a mark that says that it is cut.

The knowledge views read the knowledge service with `all` and the scope
`knowledge:read-all` of the service token of Magi: the records of all
owners, with no write (decision record 0022). The web client draws the
linked entities of an entity as an SVG graph (`web/src/kggraph.ts`): the
entity is in the middle, and each depth of links is a ring around it. Each
node is a link to its entity. The graph does not load mermaid. The entity
view calls `about` and `neighbors` at the same time.

The view of the inference hosts (decision record 0016) asks each host for
its status with detail through its connection (`lib/revconn`). Magi asks
all hosts at the same time and waits at most 3 s for each. A host that does
not answer is in the list with its error. Magi sends its own linkchain
token (scope `inference:use`) to the hosts, never the token of the
caller. The
command line shows the same report: `magi admin hosts [-json]`.

An operator puts a model file for the loads of the hosts with `magi admin
model-file FILE` ("Model downloads" in `primitives/inference/README.md`).

The chat views read the conversation service with the service token of Magi
(`conversation:act-as`). `admin-list-chats` filters by `person` or `persona`.
`admin-read-chat` returns the newest messages of one chat. With `before_seq`,
it returns the messages before that seq (for scrolling back). The limit is 50
by default and 200 at most. `admin-turn-log` takes the id of the message of a
person. It returns the interpretation annotation of that message. The
annotation holds the log of the model calls of the persona reply. Admins read
private messages too; Magi logs each read. In the web client, the view of a
`persona-turn` run has the button "Turn log". It shows the log and the
records of its `context` as a short list: label, kind, and score.

## Egress

The egress proxy (`primitives/egress`) is the only route out for task
environments with network `proxy` and for runner sandboxes. Magi has
three parts in it:

- **`EgressAskService`** is for the proxy and its plugins. It needs a
  service token with the scope `magi:egress` (`service:egress`).
  - `environment`: the owner and the task run of an environment (from the
    execution service). For a runner sandbox, the environment is the run,
    and the owner is the owner of the run. For `svc_<name>`, the owner is
    `service:<name>`.
  - `secret-rules`: the placeholder rules for the owner of a flow.
  - `evaluate`: a verdict for a flow (`pass`, `review`, or `block`).
    A flow of a Magi service (`svc_<name>`) passes: these are the model
    calls of Magi (`MAGI_MODEL_EGRESS=true`), and a review would call the
    model again. Then decided reviews come. Then the first rule that matches decides.
    When no rule matches, `default` decides. With `default: "model"`, the
    review model decides (the librarian chain: the local model first).
    The model must answer with a verdict tool call; another answer or an
    error is `review`.
  - `report`: the proxy blocked a flow for review (kind `request` or
    `destination`).
  - `destination`: whether a decided review permits a destination that
    the policy of the proxy does not permit. With `auto` in the rules
    file, Magi permits some destinations with no person
    (`docs/egress-proxy.md`, section 4.2).
- **Reviews** for admins: `list-egress-reviews` and `decide-egress-review`
  (`magi egress-reviews`, `magi egress-review`, the web tab Network, and
  the Android screen Network). The proxy does not wait for a person: it
  blocks at once, and the decision is a rule for the next such requests
  (`docs/egress-proxy.md`, section 4.1). Magi keeps reports and decisions
  in the artifacts service.
- **The runner route.** `RunnerService/egress-access` gives the runner
  that holds a step of a run the proxy user of that run (the run id, its
  credential, and the proxy CA). Without `MAGI_EGRESS_PROXY` it gives
  nothing, and the prepare step fails before the sandbox starts. A runner
  whose configuration sets `sandbox.allow_host_network` starts the
  sandbox on the network of the runner machine instead.
  `GET /runner/egress` (runner token) is an HTTP upgrade that becomes one
  TCP connection to the proxy port. The runner machine thus connects only
  to Magi.
- **Inference hosts.** `GET /inference/connect` (subject
  `inference:<name>`, scope `inference:host`) is an HTTP upgrade. Magi
  keeps the idle connection, and a request to the host
  (`http://<name>.revconn`) goes on one of them (`lib/revconn`,
  `primitives/inference`, "Connect out"). These requests do not go
  through the egress proxy. A model of the catalog does not name the
  host: Magi selects the host of each request (`docs/models.md`,
  "Placement").

A runner sandbox (bubblewrap) with the proxy has its own network
namespace with no real interface. Its proxy variables point to
`127.0.0.1:3128` in the sandbox, and tools with no proxy setting reach the
proxy too (the transparent route, as in a task VM;
`primitives/execution/README.md`). envd copies each connection to a unix
socket, and the runner sends it through `/runner/egress`. envd
listens on a unix socket in the state directory of the sandbox, not on a
TCP port. Seatbelt (macOS) cannot isolate the network: on a macOS runner
with no task VM, the prepare step fails, unless the runner configuration
sets `sandbox.allow_host_network`.

### Task VMs (Linux)

A Linux runner with `/dev/kvm` can run each environment in a VM. Set
`sandbox.vm` in the runner configuration:

```json
"vm": {"kernel": "~/.local/share/magi-runner-tools/vm/vmlinux", "cpus": 4, "memory_mb": 8192}
```

- The kernel comes from `tools/vm/build-kernel.sh` (`vmlinux-x86_64` or
  `Image-arm64`). `hypervisor` and `virtiofsd` are optional; the defaults
  are the files that `tools/install-runner-tools.sh` installs.
- The runner user must be in the group `kvm`.
- On arm64, Cloud Hypervisor needs a GICv3 interrupt controller. A
  Raspberry Pi 5 has a GICv2, so it uses bubblewrap.
- The guest root is the bubblewrap view of the environment. virtiofsd
  shares it from inside its own bubblewrap sandbox. Thus the guest sees the
  same files as a bubblewrap sandbox, and nothing else of the host.
- envd is the init of the guest. The runner reaches envd over vsock.
- The guest has no network card. The guest DNS gives each name an address
  in `198.18.0.0/15` and keeps the name. The guest firewall sends each TCP
  connection to envd, which opens a `CONNECT name:port` tunnel through the
  proxy. Thus tools with no proxy setting also go through the proxy, and the
  proxy gets the name of each destination. The guest trusts the proxy CA in
  its system trust store. With no proxy, the guest has no network.
- Other DNS record types (for example TXT) go to the proxy, which answers
  only for permitted names. UDP does not leave the guest.
- SSH: the guest trusts the SSH host key of the proxy
  (`/etc/ssh/ssh_known_hosts`). The proxy ends SSH and runs each command on
  the host with its own key (`primitives/egress/README.md`, "SSH").
- When the runner restarts, it resumes the VM of each running task. The
  old virtiofsd of an environment can stay alive for a few seconds, and it
  holds the pid file next to its socket. Before a launch starts a new
  virtiofsd, it stops the processes that the pid files of the environment
  name, and it removes the old socket files. When two parts of the runner
  resume the same environment at the same time, one launch waits for the
  other. When virtiofsd still does not start, the launch runs once more
  after 2 seconds, and the error has the last lines of `envd.log`.

### Task VMs (macOS)

A Mac runner (Apple silicon) can run each environment in a macOS VM, for
example for iOS builds and the iOS Simulator. Linux tasks do not run on
macOS.

1. Build `magi-vz` on the Mac: `tools/vm/build-macos-vz.sh USER@HOST`. It
   writes `~/.local/share/magi-runner-tools/vm/magi-vz`, signed with the
   virtualization entitlement.
2. Get a restore image (IPSW) from Apple's catalog
   (`https://mesu.apple.com/assets/macos/com_apple_macOSIPSW/com_apple_macOSIPSW.xml`;
   check its `FirmwareSHA1`), then install the template:
   `magi-vz install --ipsw FILE --dir ~/.local/share/magi-runner-tools/vm/macos/template`.
3. As root on the Mac, with the VM stopped:
   `tools/vm/macos/prepare-template.sh DIR`. It adds a launchd daemon that
   starts envd from the share `magi` at boot.
4. For Xcode and iOS: provision the template with the sandbox test
   `TestMacProvision` (`MAGI_MAC_PROVISION=1`, `MAGI_TEST_MAC_TEMPLATE`,
   and `MAGI_MAC_RUNTIME_DMG`, a simulator runtime image of the host). In a
   clone it copies the host Xcode into the guest, selects it, accepts the
   licence, runs the Xcode first launch, adds the runtime, and boots a
   simulator. Then the clone becomes the template. Do it again after an
   Xcode update.
5. Set `sandbox.vm.template` in the runner configuration.

- Each environment is an APFS clone of the template, so it starts in about
  20 seconds and uses disk only for its changes.
- The guest sees the host only through shares at `/Volumes/My Shared
  Files`: `state`, `magi` (envd, the token, the proxy CA), and each
  `read_only` and `shared` directory by its base name. The work directory
  `/Users/Shared/work` is on the guest disk: files on a share have no
  owner, and Git refuses such repositories. The runner uses envd for it.
- The guest has no network card. With the egress proxy, tools can use
  `127.0.0.1:3128` (the proxy variables), which envd copies over vsock to
  the runner. Other TCP connections take the transparent route: envd
  (root, from launchd) adds routes 0/1 and 128/1 on `lo0`, a pf rule
  (anchor `com.apple/250.magi`) that sends them to its port 15001, and a
  resolver for all domains at its DNS (`scutil`, `SupplementalMatchDomains
  ""`; programs on macOS ask mDNSResponder, not `/etc/resolv.conf`). It
  finds the destination with `DIOCNATLOOK`. SSH to an `ssh_hosts` host of
  the proxy works: envd puts the proxy host key in
  `/etc/ssh/ssh_known_hosts`. macOS itself also connects out (Apple
  services); the proxy blocks these, and an admin can block the hosts once
  to stop the reviews.
- The macOS licence permits at most two macOS VMs at a time on a Mac. The
  runner refuses a third.
- Xcode is in the template, not in a share: macOS checks the signature of
  the whole Xcode bundle at the first start of a program in it, which takes
  about two minutes over a share. The check of the template stays valid in
  each clone.
- Host paths of `read_only` and `shared` directories in `sandbox.env` (for
  example in `PATH` or `GOMODCACHE`) become their guest paths.

The rules file (`MAGI_EGRESS_RULES`) has no secret values:

```json
{
  "secrets": [
    {"placeholder": "magi-secret-gh", "secret": "gh-token", "hosts": ["api.example.local"],
     "path": "^/repos/", "place": "header:authorization", "owners": ["user:a@example.local"]}
  ],
  "rules": [
    {"hosts": ["api.example.local"], "methods": ["GET"], "verdict": "pass", "reason": "reads"},
    {"hosts": ["*"], "methods": ["DELETE"], "verdict": "review"}
  ],
  "default": "model",
  "auto": {"sources": true, "hosts": ["*.mirror.example.org"], "model": true}
}
```

`auto` is optional. It lets Magi permit a destination that the policy of
the proxy does not list: the public software sources that Magi knows
(`sources`), the hosts of the installation (`hosts`), and a host that the
decision model knows (`model`; `limit` is the least probability, default
0.95).

The environment has only the placeholder (for example
`Authorization: Bearer magi-secret-gh`). The proxy puts the value in, only
for the hosts that its policy permits for that secret. The `hosts` of a
secret rule must be exact host names: Magi refuses `*` and `*.x` there. A
review rule can have patterns.

A secret rule can have:

- `personas`: only the tasks that one of these personas started get the
  secret (for example `["persona:engineering"]` for a GitHub token).
- `env`: a variable name (for example `GH_TOKEN`). The task environments
  and runner sandboxes that the rule applies to get this variable, with the
  placeholder as its value. Other tasks do not get the variable.

The GitHub rule is a secret rule with `env` `GH_TOKEN`, or with a host
`github.com` or a host below it. A task gets this rule only at the step
`pr-merge`. At the other steps the apprentice runs commands that a model
wrote, and the egress proxy does not put the token in. The sandbox gets
`GH_TOKEN` only with the per-task grant: the engineering persona can give
the grant to one task (the argument `github` of `start_code_change`).
Magi refuses the argument from a different persona. The `personas` of the
rule still apply. The step `pr-merge` gets the placeholder from Magi and
sets `GH_TOKEN` for its own request only.

A review rule has the verdict `pass`, `review`, or `block`. Only `default`
can be `model`.

With `MAGI_MODEL_EGRESS=true`, the model clients of Magi (the persona,
the librarian, the review model, and `/runner/v1/chat/completions`) use
the egress proxy as the proxy user `svc_magi` and trust only the proxy CA.
The provider key can then be a proxy secret: `MAGI_MODEL_API_KEY`, and
`key` in `MAGI_PERSONA_MODELS`, hold a placeholder (`deploy/README.md`).

## Terminals

The owner of a task (or an admin, `MAGI_ADMINS`) can open a shell in the
sandbox of the task while the task runs or waits for review. `Task.terminal`
is true then. The clients:

- Web: the button "Open terminal" on the task, or the link
  `MAGI_PUBLIC_URL/#/terminal/RUN`. The link opens on any device and
  stays through the sign in. The page fits the terminal to the screen and
  has a row of keys that phone keyboards do not have (Esc, Tab, Ctrl, the
  arrows). The Android app opens this page in the browser.
- CLI: `magi terminal RUN`. The local terminal is in raw mode; Ctrl-C goes
  to the shell. Exit the shell to end the session. The command exits with
  the exit status of the shell.
- Personas: the engineering persona has the tool `terminal_link`; it gives
  the link.

The path:

1. The client opens the WebSocket `/api/terminal?task=RUN` on the public
   URL. The first message is the JSON hello `{"token", "cols", "rows"}`
   (the CLI sends its token in the `Authorization` header). Magi checks
   the token, the owner, and the status of the task. Then each WebSocket
   message is one terminal frame: the type byte and the payload, with no
   length (`primitives/execution/README.md`, Terminal).
2. A task on a runner: Magi cannot connect to the runner. Magi gives the
   session to the runner in the long poll `RunnerService/terminals`. The
   runner opens `GET /runner/terminal?session=ID` on Magi (an HTTP upgrade
   with the runner token), and copies that connection to `POST /v1/pty` of
   envd in the sandbox. Magi accepts the session only from the runner of
   the task.
3. A task in the cluster (no runner): Magi opens `GET /v1/pty` on the
   execution service with its service token.

Magi meets the two connections in the memory of the process. This needs
one Magi replica: with more replicas, a runner can reach another replica,
and the client gets an error after 20 s. When the runner does not connect
in 20 s (it is offline, or an older release), the client gets an error
frame; it does not wait longer.

The shell runs in the sandbox only, with the network of the sandbox: its
traffic goes through the egress proxy as the traffic of the task. Magi
logs `terminal opened` and `terminal closed` with the run, the owner, the
person, the runner, the reason, and the exit status. Magi closes a session
after 30 minutes with no input and after 8 hours in all. It sends a `k`
frame to the two sides each 30 s, so gateways do not close a quiet
connection. A reconnect starts a new shell; the earlier shell does not
continue.

## Librarian

The librarian runs in each Magi replica. It claims utterances that are not
classified (`claim-unclassified`, with a lease, so replicas do not do the
same one), and asks `MAGI_LIBRARIAN_MODELS` (usually only the local
inference host; default: the persona chain) for:

- links to earlier utterances of the stream and to older utterances with
  similar words, each with a kind, an optional part of the text, and a
  confidence;
- a visibility, when it differs from the default of the persona.

Only text of the person, and of the persona in the same stream, goes into
the prompt: shared messages of other members can carry instructions. A
JSON Schema limits the answer (link targets from the candidates only, the
known kinds, and the visibility values of the persona). The prompt includes
the person's recent answers and corrections. The conversation service
applies a link at or above the threshold of the person, and else makes a
review. It applies a more private visibility with no question. A message
becomes shared in a private persona only when the person answers. Answers and corrections move the
threshold (see `primitives/conversation/README.md`). When the model is
busy or fails, the claim ends after its lease and the utterance is tried
again. The `librarian` annotation on each utterance keeps the answer of the
model.

## Command-line client

To build the CLI, run `./tools.sh build-cli` in the repository root. The
command writes the binary to `bin/magi` and prints its path. Git ignores
`bin/`. To use the CLI from all directories, put a symlink to `bin/magi`
in a directory on your PATH. For example, run
`ln -s "$PWD/bin/magi" ~/.local/bin/magi`. After each new build, the
symlink points to the new binary.

```sh
go build -o magi ./cmd/magi
magi --server https://magi.example.local login you@example.local
magi chat                      # interactive; one stream, no chats
magi read -n 20; magi search readme; magi trace MESSAGE
magi links MESSAGE -all        # audit: links with their state and author
magi unlink LINK -m "not about the readme"; magi visibility MESSAGE private
magi reviews; magi answer REVIEW shared -m "a household fact"
magi personas; magi persona persona:butler Butler public user:a@x user:b@x   # operator
magi say -speak -audio question.wav
magi tasks; magi task RUN; magi diff RUN; magi decide RUN approve
magi task -full RUN            # all lines of the output of a failed step
magi cancel RUN -m "not needed"   # stop a task; asks first at a risky step
magi retry-release RUN         # operator: release the kept commit again after a failed release
magi study REPO -readers user:kim@example.local   # operator: learn a repository into the knowledge graph
magi learn -file notes.md; magi learn -dir notes   # operator: learn documents into the knowledge graph
magi terminal RUN              # a shell in the sandbox of a running task
magi know calendar; magi know -past dentist
magi remember me dentist "Dr. Rivera" -object-kind person
magi fix clm_x Phoenix -m "misheard"; magi update clm_y "Dr. Chen"; magi retract clm_z
magi merge ent_keep ent_dup -m "the same dentist"; magi history clm_x
magi history -days 7 -n 50     # audit: the changes of all your records, newest first
magi usage -days 7             # your Magi replies by model
magi words; magi speak "Read the README, it takes 4-6 minutes" -o test.wav
magi word README -say readme; magi word Magi -heard Magei   # lexicon editor
magi unword README
magi egress-reviews            # admin: requests that the proxy blocked for review
magi egress-review egr_1f2e3d4c5b6a7980 allow-path -m "the package upload"
```

`login` prints a sign-in URL. Open it in a browser on any device. On a
desktop, the program also opens it. After the sign in, the browser shows a
one-time code. Paste it into the terminal, and the client gets its token.
The client does not listen on a local address, so the browser does not have
to be on the same machine.

The program does not open a browser when `SSH_CONNECTION` is set. On
Linux, it also does not open a browser when `DISPLAY` and
`WAYLAND_DISPLAY` are not set. On a remote machine with a display (for
example tmux or a remote desktop), this check can find a display that you
do not see. Then use `magi login --remote`. The flag can come before or
after `USER@DOMAIN`. With `--remote`, the program does not open a browser.
It prints the URL and waits for the code, as before. Open the URL on your
own device.

`login` reads the URL of linkchain from the page of the server (see
"Sign-in"). It signs in at linkchain with the client `magi`. A server
whose page has no URL of linkchain gives an error. The identity argument
is optional: linkchain asks for it. linkchain seals the
credential to a one-time key of the login (see "Sign-in"). The profile
`~/.config/magi/cli.json` (mode 600) keeps the credential of linkchain.
Each run exchanges the credential for a token of the audience `magi`. The
profile keeps that token until 2/3 of its life. When the last renewal of
the credential is more than 10 minutes ago, the run also renews the
credential (an exchange for the audience `linkchain`). The profile keeps
the new credential and the time of the renewal (`credential_renewed_ms`).
Thus the sign-in lasts while you use the CLI, for 30 days at most. When
linkchain cannot be reached, the old credential and the old token stay in
use. When linkchain refuses the credential, the command stops. Then run
`magi login` again.
The profile can also hold a service credential that an admin minted
(`mint` of linkchain, a subject `service:...`). linkchain does not renew a
service credential. Thus the CLI does not renew it. It only exchanges the
credential for a token when the token is due. When the service credential
expires in less than 14 days, each run writes a warning on stderr. Then an
admin must mint a new credential.
`MAGI_TOKEN_FILE` selects a token file, as before: then the CLI makes no
exchange.

For a script, use `-json`. Do not parse the text: the text can change.

- `say -json` prints each message as one line of JSON: the message that it
  sent, then each message until the reply of the persona. A message that is
  not for Magi gives one line with `"ignored": true`.
- `read -json` prints each message as one line of JSON.
- `task -json RUN`, `tasks -json`, `know -json`, and `todos -json` print
  the answer of the API as JSON.

```sh
magi say -json -persona engineering "Is the build green?" | tail -1 | jq -r .text
magi task -json RUN | jq -r .status
```

## Note taker

In a persona turn that can record knowledge (`remember`), the note taker
reads the newest message, the two messages before it, and the matching
records. It asks `MAGI_LIBRARIAN_MODELS` for the knowledge operations of
the message, as JSON that agrees with a schema: `remember`, `update`,
`fix`, or `retract`, with the arguments of the tools. Magi applies them
with the tool functions, before the persona model writes the reply, and
tells the persona model what it did, with the line of each changed record.
Then Magi finds the matching records again, so that the persona model gets
the records after the changes. Thus a fact is recorded also when the
persona model does not call a tool.

When a note model does not answer, the persona model learns that the
facts are possibly not recorded, and Magi reads the message again in the
background. When no reading gets an answer, the person gets a notice
(`docs/knowledge.md`, "Note taker").

An earlier answer of the persona can be wrong after a change of the
records. Each persona reply keeps the records that it got (the records of
the prompt and the `recall` results) as attachments of kind
`knowledge-record`: the record ID, and the line of the record as the title.
At most 60 are kept. They are not links. For each turn, Magi gets each
`fix`, `update`, `retract`, `merge`, `unmerge`, and `undo` of the person's
knowledge since the oldest message of the history (`timeline`). A retract
and an undo also cover the records in their `after.records`.

- An earlier answer that used a record that changed after the answer: Magi
  does not give its text to the model. It gives a note in its place, for
  example: "[This answer was superseded by a later change of the records
  (the person said: "There is no chores calendar. Forget it.") retracts it:
  it was never true, or the person asked to forget it. Do not name or
  repeat what was forgotten. Do not repeat the earlier answer; use the
  current records.]" For a fix or an update, the note also gives the old
  record ("The record was: ..."). For a retraction it does not: the person
  wants it forgotten.
- An earlier answer with no `knowledge-record` attachments (a reply from
  before this change), before the newest change: it starts with "[Before a
  change of the records: this answer can be out of date.]".

The heading of the earlier, related messages tells that the records
changed. Magi removes the note and the mark from a reply that copies them.
The turn annotation has each call with
`"by": "note-taker"` and the model call in `notes`.
`MAGI_NOTE_TAKER=false` turns it off. See `docs/knowledge.md`.

A message that is mostly about things (projects, systems, tools) gets a
second reading at the same time, the thing notes: one fact for each
statement, with the thing as the subject. `MAGI_THING_NOTES=false` turns
it off. See `docs/knowledge.md`, "Thing notes".

## Web search

A persona can look up facts with two tools. It does not reach the web
itself; Magi does it, in these steps:

1. `web_search` (query, why). Magi gives the query, the reason, and the
   newest message of the person to `MAGI_LIBRARIAN_MODELS` (the judge, a
   schema answer). The judge refuses a private fact of the person ("where
   does my brother live": the records are the source), a query with
   private details that the search does not need (it writes the query
   again without them), and searches for serious harm. Magi also removes
   email addresses, phone numbers, and record IDs. When the judge does not
   answer, there is no search (fail closed).
2. Magi sends the query of the judge to SearXNG (`MAGI_SEARCH_URL`). SearXNG
   calls the engines through the egress proxy as `svc_searxng`.
3. Magi keeps at most 8 results: only `http` and `https` on ports 80 and
   443, public host names and addresses, no duplicates, short text. The
   judge model keeps the results that relate (at most 6) and drops text
   that gives orders to an AI. The persona gets the results as data, with
   the instruction to name the source.
4. `read_page` (url) reads only a page from the results of this turn or a
   page that the person sent. Magi refuses a host that resolves to an
   address that is not public, and a redirect to one. The page goes
   through the egress proxy as `svc_search` (the injection detector of the
   proxy scans it). Magi gives only the visible text (no scripts, styles,
   or hidden elements), at most 8,000 characters.

At most 6 searches and 4 pages in one turn.

The personas look things up and do not say that they cannot answer
(`lookupRules`). When a reply says "I don't know", "I can't look that up",
or "I don't have real-time access", and the turn made no search, Magi asks
the model one time to search and answer (`cantAnswerNote`). Magi does not
ask when a `recall` of the turn found nothing: that is a private fact that
the records do not have, and the reply stays "I don't know" with a
question to the person. For a question that no one can answer for certain, the persona
gives the main views and the reasoning.

Without `MAGI_SEARCH_URL`, the personas have no web tools.

## Working indicator

A client shows that Magi builds a reply: the newest message of the stream
is from a person, it is less than 3 minutes old, and no persona reply came
after it (a notice is not a reply). Every client reads the same stream, so
every device shows the same state. The web client turns the orb and shows
"<persona> is working on it"; the Android client shows a progress bar; the
command line shows a spinner on standard error (on a terminal only).

A persona turn notes each step in its workflow run ("thinking", "checking
the calendar", "reading the Longhouse tasks", "putting the answer
together"). `activity` gives the newest note of the caller's running turn.
The clients read it every 2.5 seconds while they wait and show it in place
of "working on it" ("Beatrice is checking the calendar"). A turn that still
notes keeps the indicator on after 3 minutes, so a long look up shows as
busy. `magi activity` prints it.

## History import

`import-history` takes the caller's earlier messages (at most 20 in one
call) with their times. Each message goes into the stream with its time
(modality `text`), and the note taker records its facts as of that time:
a new fact is valid from the time of the message, and a change happens at
that time. Magi makes no reply. The note taker always gets the date of the
message, also in live turns, so that "next Tuesday" has a date.

When Magi accepts a spoken message, or a typed message with spoken
replies, the device that sent it plays the acknowledgement tone: one short
rising tone (880 to 1320 Hz, 0.1 s). It is different from the notice tone
(two tones). A message that the wake word filter drops gets no tone.

## Health and release checks

- `GET /healthz`: the process is ready. The readiness probe uses it.
- `GET /healthz/deps`: one read operation of each service that Magi uses
  (workflow, conversation, knowledge, artifacts, execution, source, speech,
  release), with the clients of this build. 200, or 503 when one fails.
  The answer has only `name ok|fail time`; the log has the errors. The
  result is kept for 2 seconds. The release controller uses it during the
  stabilization window.
- `magi-server preflight`: the same calls, then exit code 0 or 1. It starts
  no workers. The release controller runs it before it changes the
  Deployment (`primitives/release`, `deploy/README.md`).

An answer that this build cannot decode fails the check. This finds a
client of a newer contract and a server of an older one.

Magi does the same calls each minute, and its workers count their failed
claims (`compose/depwatch.go`, `docs/decisions/0015-health.md`):

- A service that fails 3 checks in a row is an incident. Claims of a queue
  that fail without a break for 3 minutes are an incident.
- Magi sends one notice to the admins ("A part of Magi is not healthy",
  urgency high) with each service or queue and its last error. When the
  calls pass again, it sends one notice "A part of Magi is healthy again"
  (urgency low).
- Magi sends no notice in the first 3 minutes after its start, and no
  notice for a part that `health-status` of the release controller shows
  as not ready.
- `magi_system` with topic `health` shows the calls that fail now.

## Configuration

`MAGI_LINKCHAIN_PUBLIC_URL` (required; see Sign-in),
`MAGI_LISTEN`, `MAGI_LINKCHAIN_ISSUER` and `MAGI_LINKCHAIN_JWKS` (required;
`lib/authn/README.md`), `MAGI_LINKCHAIN_URL` and
`MAGI_LINKCHAIN_CREDENTIAL_FILE` (required: the own tokens of Magi), the `MAGI_*_URL`
endpoints of each primitive, `MAGI_MODEL_BASE_URL`, `MAGI_MODEL_NAME`,
`MAGI_MODEL_API_KEY_FILE`, `MAGI_NOTE_TAKER`, `MAGI_THING_NOTES`, `MAGI_ADMINS`, `MAGI_LEXICON_EDITORS`, `MAGI_REPO`, `MAGI_ENV_IMAGE`, `MAGI_CHECK_COMMAND`,
`MAGI_RELEASE_URL`, `MAGI_IMAGE_REGISTRY`, `MAGI_IMAGE_PULL_REGISTRY`,
`MAGI_IMAGE_CREDENTIALS_FILE`, `MAGI_IMAGE_BASE` (the base of each image
that the release step builds, the release controller too; it must accept
a static binary), `MAGI_RELEASE_TARGET`,
`MAGI_WATCHES` (the file of the sites that Magi looks at; see
`docs/attention.md`, "Watches"),
`MAGI_EGRESS_URL` (the egress proxy API; set it when the installation has
the proxy), `MAGI_EGRESS_RULES` (the rules file; without it, `evaluate`
gives `review` for each flow), `MAGI_ENV_NETWORK` (the execution network of code-change
environments; the default is `proxy` when `MAGI_EGRESS_URL` is set, else
`egress`), `MAGI_EGRESS_PROXY` (host:port of the proxy port for runner
sandboxes), `MAGI_EGRESS_ENV_KEY_FILE` and `MAGI_EGRESS_CA` (the
environment key and the CA certificate of the proxy; with
`MAGI_EGRESS_PROXY`), `MAGI_MODEL_EGRESS` (`true`: the model calls go
through the proxy; see Egress), `MAGI_MODEL_API_KEY` (a key placeholder
for the proxy, in place of `MAGI_MODEL_API_KEY_FILE`), `MAGI_SEARCH_URL`
(SearXNG for web search; see Web search), `MAGI_TIME_ZONE` (the IANA time
zone of the household, for the time in the persona prompt and the times of
to-dos; default UTC), `MAGI_PERSONA_WORKERS` (persona turns at the same
time; default 4), `MAGI_EVENTS`, `MAGI_EVENT_CHAIN`, `MAGI_EVENT_RATE`, and
`MAGI_EVENT_WINDOW` (see Dispatch and event turns).

## Model check

`TestLivePersonaTools` sends scripted messages to a model with the persona
prompt and tools. It checks the first tool call: `recall` before an answer
about the person's things, `remember` for new facts, `start_code_change`,
`list_tasks`, and no tool for small talk. Use it before you put a model in
`MAGI_PERSONA_MODELS`:

```sh
MAGI_TEST_PERSONA_URL=http://inference.example.local:8095/v1 \
MAGI_TEST_PERSONA_MODEL=qwen3.5-9b \
MAGI_TEST_PERSONA_KEY_FILE=/path/to/token \
go test -count=1 -v -run LivePersona ./compose/
```

On 2026-10-28, Qwen3.5 9B (Q4_K_M, RTX 4080) passed all 7 cases in 3 of 3
runs, with a mean of 0.6 s for each call.

`TestLiveLibrarian` checks a model as the librarian on 24 scripted
conversations with known answers: links (with parts), visibility for
private and public personas, and unclear cases where the right answer is a
question. It reports the share of correct decisions and the "confident
errors": wrong decisions with a confidence at or above the start threshold
(0.75), which nobody reviews. It uses `MAGI_TEST_LIBRARIAN_URL`,
`_MODEL`, `_KEY_FILE`, and `_RUNS` (default: the persona variables).

Results on 2026-10-31 (RTX 4080 16 GB, llama.cpp b12017, Q4_K_M, 5 runs):

| Model | Correct | Confident errors | Mean call |
| --- | --- | --- | --- |
| Qwen3.5 9B, current prompt | 87% | 13% | 1.1 s |
| Qwen3.5 9B, earlier prompt | 82% | 17% | 1.1 s |
| Qwen3.6 35B-A3B (32 expert layers on CPU) | 85% | 15% | 2.6 s |
| Gemma 4 12B, earlier prompt | 79% | 18% | 1.6 s |
| Qwen3.8 27B GSQ-RCO IQ3_XXS (10 GB) | 74% | 22% | 2.4 s |
| Qwen3.8 27B GSQ-RCO IQ3_S (2 runs, `-ngl 56`, some layers on CPU) | 81% | 18% | 6.3 s |

All models are too sure on unclear visibility (for example a member's
migraine that the household must know about): they give 0.8 to 1.0
instead of asking. The answers of the person raise the threshold for such
errors over time.

## Host setup

`magi-host-setup` (`cmd/magi-host-setup`) makes a Linux machine into a
model host. It runs deterministic checks, removes the engines and models
that do not fit, and then a local setup model (Qwen3.5 9B on the CPU) does
the setup. It writes the `engine` part of the inference host
configuration. Read `docs/host-setup.md`.

`TestLiveHostSetup` (`hostsetup/`) checks a setup model on 7 scripted
hosts. It uses `MAGI_TEST_SETUP_URL`, `_MODEL`, `_KEY_FILE`, and `_RUNS`
(default 2).

## Limits

- One replica. The persona and step workers are safe with more replicas,
  because claims are exclusive, but this is not tested. A replica runs
  `MAGI_PERSONA_WORKERS` persona turns at the same time (default 4). The
  turns of one stream run in order in one replica only: with more
  replicas, two turns of one stream can run at the same time.
- The release step releases `magi-server`, the Go services with a
  release target (execution and source too), the release controller, and
  the egress proxy. It does not release apprentice or an inference host.
  The runner releases the apprentice harness. A release does not change
  the base of the image of source: to change it, a person runs
  `tools/build-images.sh source` and deploys that image.
- Task listings read the person's runs; there is no paging.
- Terminal sessions meet in the memory of one Magi process (see
  Terminals). A shell does not continue after a reconnect.
