# Models for tasks

Magi selects the model of each call from the model catalog, a primitive
with an API (`primitives/models`). A task has a default selection. A
persona, a workflow step, or one request can give its own selection: a
model by name, or a class of models by tags and attributes. A person can
choose the model of a persona for their own turns ("Model choice for a
persona").

## Catalog

Each model has:

| Field | Example |
| --- | --- |
| `name` | `gemma-4-12b-notetaker` |
| `description` | "Tuned for the note taker. Other tasks: not measured." |
| `endpoint` | `base_url` (a provider; a model of the inference hosts has none), `model`, `key_ref`, `timeout_s`, `attempts`, `reasoning_effort` ("Thinking level") |
| `inference` | a model of the inference hosts: `host` (a pin), `need_mib`, `file`, `adapters` ("Models of the inference hosts") |
| `tags` | `local`, `hosted`, `agent`, `small`, `chat`, `tools`, `schema`, `vision`, `decide`, `notetaker`, `choice-only` |
| `attributes` | `base: gemma-4-12b`, `context: 32768`, `parallel: 1` (the most calls at one time of the thing notes of a document, `docs/knowledge.md`, "Documents") |
| `cost` | micro-dollars for each million input and output tokens; 0 is free. `as_of_ms` and `source`: when and where the operator read the price. `max_run_usd`: the cost limit of one task in dollars ("Cost limit of a run") |
| `scores` | eval results, for example `notetaker/data5-test: 0.93` |
| `calibration` | the temperature of each decision question (`record: 1.57`) |
| `enabled` | a disabled model is never selected |

The tag `choice-only` is for paid or special models. Only a model choice
for a persona ("Model choice for a persona") or a selector that names the
model uses such a model. A selection by tags, cost, or rank never gives
it, also as the fallback of a named selector.

The name tells the purpose. It has no host. An adapter has the name
`<base>-<purpose>`. Any call can use it, but its description and scores
tell what it is for.

## Models of the inference hosts

A model that an inference host runs has one entry in the catalog, with no
host in its name and no `base_url` (decision record 0016). Magi selects
the host of each request ("Placement"). The entry has `inference`:

| Field | Meaning |
| --- | --- |
| `endpoint.model` | The model name of the engine on the hosts, for example `gemma-4-12b` |
| `endpoint.key_ref` | `inference`: the token of Magi for the hosts |
| `inference.need_mib` | The GPU memory that the engine needs. Magi learns it from the hosts ("Placement controller"). An operator can set it by hand: then Magi does not change it. Without it, a request uses the memory that a host reports for the engine |
| `inference.need_measured` | Magi sets it: the highest recent measure of the GPU memory of the engine (`mib`), and when (`at_ms`). Do not put it in a catalog file: a model with `need_mib` and no `need_measured` has a need that an operator set |
| `inference.file` | Optional. The model file: `artifact`, `sha256`, and `size` from `magi admin model-file`. A host that does not have the file gets it with the load |
| `inference.adapters` | The model names of the adapters of the engine. Give each adapter that a task selects its own entry, with the attribute `base` |
| `inference.host` | Optional. The one host that can run the model (a pin), for example an agent with the sign-in of that machine |

For example:

```json
{"models": [
  {"name": "gemma-4-12b", "endpoint": {"model": "gemma-4-12b", "key_ref": "inference"},
   "inference": {"need_mib": 9000, "adapters": ["gemma-4-12b-notetaker"],
                 "file": {"artifact": "sha256:…", "sha256": "…", "size": 7516192768}},
   "tags": ["local", "chat", "tools", "schema"], "attributes": {"context": "32768"}},
  {"name": "gemma-4-12b-notetaker", "endpoint": {"model": "gemma-4-12b-notetaker", "key_ref": "inference"},
   "inference": {}, "tags": ["local", "schema", "notetaker"], "attributes": {"base": "gemma-4-12b"}},
  {"name": "claude-opus-5-5-cli", "endpoint": {"model": "claude-opus-5-5", "key_ref": "inference", "timeout_s": 900, "attempts": 1},
   "inference": {"host": "<host name>"}, "tags": ["agent", "tools", "schema"]}
],
 "remove": ["gemma-4-12b-<host name>"]}
```

`put_model` refuses a `base_url` of an inference host
(`http://<host>.revconn/v1`), and a model with both `base_url` and
`inference`.

### Change a catalog of the earlier form

A catalog of the earlier form has one entry for each model on each host,
with the host in the name and in `base_url`
(`gemma-4-12b-<host>`). `tools/models.py convert` makes the new form:

```sh
tools/models.py convert ~/.config/magi/models.json > models-new.json
tools/models.py --url URL --token-file F apply models-new.json
```

- The command takes the host from `base_url`. It removes the host from
  the end of the name: the full host name, or its last parts. For example,
  the entry `gemma-4-12b-lab` on the host `rig0-lab` becomes `gemma-4-12b`.
- The command writes a warning for a name with no part of its host. Such
  an entry keeps its name, and it does not become one model with the
  entries of the same model on other hosts.
- The entries of one model on its hosts become one model with no host.
  The model has the tags and the scores of all its entries, and the other
  fields of the first entry by name.
- The attributes `host` and `gpu` go away. The attribute `gpu_mib` becomes
  `inference.need_mib`.
- A model with the tag `agent` keeps its host as `inference.host`. Give
  `--pin NAME` for each other model that must stay on its host.
- An adapter (the attribute `base`) goes into `inference.adapters` of its
  base model.
- The tasks name the new names. `remove` has the old names: `apply` puts
  the models and the tasks first, then it removes the old entries.
- The command writes to stderr what it cannot convert, for example a
  selector with the attribute `host`. Read these lines, and change the
  file before you apply it.

## Tasks

A task is a name for one kind of model call. Magi uses these tasks:

| Task | Call |
| --- | --- |
| `persona-turn` | A persona reply (tools) |
| `persona.<id>` | The replies of one persona, for example `persona.engineering` (Archimedes, persona id `persona:engineering`); then `persona-turn` |
| `note-taker` | The note taker in a persona turn; then `librarian` |
| `thing-notes` | The thing notes of a persona turn: facts about projects, systems, and tools (`docs/knowledge.md`, "Thing notes"); then `librarian`. Use a model with no note taker adapter |
| `librarian` | The librarian (classification of utterances) |
| `search-judge` | The check and filter of web searches; then `librarian` |
| `interrupt` | Which sentence a new message answers; then `librarian` |
| `egress-review` | A review of an egress flow that no rule decides |
| `decide` | A decision (`MagiService/decision`) |
| `step.code-change.work` | The apprentice of a code change (the model proxy of Magi) |
| `step.code-change.backup` | The backup model of a code change ("Backup model") |

A task default can have `importance`, the order of the roles in the
placement of the models ("Placement controller").

Magi uses the default of the first task in the list that has one. With no
default, a call uses the static chain of the environment
(`MAGI_PERSONA_MODELS`, `MAGI_LIBRARIAN_MODELS`). The static chain is also
the fallback when the catalog does not answer.

The operator sets a default with `put_task`. For example:

- `note-taker`: `{"all": ["notetaker"], "rank_by": "notetaker/data5-test"}`
- `persona.engineering`: `{"name": "glm-5.3", "all": ["tools"]}`: GLM
  first, then the other models with tools.
- `decide`: `{"all": ["decide"], "any": ["small"]}`: a decision model on
  a small GPU.
- `librarian`: `{"none": ["hosted"]}`: no hosted model for background work.

A workflow step uses the task `step.<definition>.<step>`. The code change
uses `step.code-change.work`. The model proxy of Magi
(`/runner/v1/chat/completions`) selects the models of that task for each
model call of the apprentice. With no default for the task, the proxy uses
the fixed model of the environment (`MAGI_MODEL_*`).

An operator can choose the model of one code change. `MagiService/start`
takes the field `model`. It is a JSON object for the apprentice:

- `{"name": "glm-5.3-coder"}`: a model of the catalog, by name.
- `max_tokens`, `max_steps`, `max_seconds`, `context_tokens`,
  `temperature`: optional limits of the run. They replace the limits of
  the catalog ("Limits of a run").
- `max_cost_usd`: optional. The most dollars of the model calls of all
  rounds of the task, a number above 0. It replaces `cost.max_run_usd` of
  the catalog ("Cost limit of a run"). `MagiService/start` refuses a different
  value.
- `review_model`: the catalog model of the reviews of the run. Without it,
  the reviews use the review model of the runner. Name the model of the
  run here when a host must load it: a different review model on the
  same host makes the host change its engine for each review.

The CLI has a flag for it: `magi start -model '{"name": "glm-5.3-coder"}'
INSTRUCTIONS`. For a paid model with a cost limit: `magi start -model
'{"name": "gemini-4-neon", "max_cost_usd": 2}' INSTRUCTIONS`. The apprentice sends the name to the proxy in the model
field of the request. The proxy then selects only that model. A person who
is not an operator gets `rpc.Denied`.

## Limits of a run

The limits of a code change come from the catalog model that does the
work. Two attributes of a model set them:

| Attribute | Limit |
| --- | --- |
| `context` | The tokens of the context window of the engine (`-c` of llama-server). The apprentice compacts its conversation at 91.5 % of it. |
| `work_seconds` | The time limit of one work round. Without it, the round has 3600 seconds. |

The apprentice asks Magi before a run: `GET /runner/v1/models/<name>`,
where the name is `coder` or the model that the run names. Magi answers
with the attributes of the first model of the chain of that name. A model
with no such attribute gives no such limit, and the apprentice keeps the
setting of the runner. Give each local model its `context`: a compaction
limit above the window of the engine makes each long call fail one time
before the apprentice recovers.

The guards of the apprentice end a run that goes wrong
(`primitives/apprentice/README.md`, "Run guards"). The rule for steps with
no change counts a change of the work tree, not the name of a tool. Some
models change files only with `bash` (`sed -i`, a heredoc). When the rule
counted only `edit_file` and `write_file`, Qwen4 stopped with
`no_progress` on the long cases of the coding eval after 213 and 322
steps, while it changed files with `bash`. The rule now takes a
fingerprint of the work tree at its limits, and a base fingerprint before
the first `bash` call after an edit. A run stops with `no_progress` only
when the fingerprint did not change.

## Cost limit of a run

A task on a paid model has a cost limit in dollars. A paid model has a
cost in the catalog: `cost.input_per_mtok` or `cost.output_per_mtok` is
more than 0. The limit is one of these values, in this sequence:

1. `max_cost_usd` of the model choice of the task (`MagiService/start`).
2. `cost.max_run_usd` of the catalog model.

A model with no cost has no cost limit. A paid model with no
`max_run_usd` has no cost limit when the task names none.

The limit is for the task, not for one work round. It is the most dollars
of all model calls of all rounds of the task. A task can have more rounds:
a revise, a round after a failed check, and a round that runs again after
its worker was lost (a runner update after the maximum wait, a restart).
The model review of the check step, and the spec step, the review, and the
tester of a work round count when their model has a cost. The planner, the
checker, and an outside worker of the runner host use the sign-in of the
person who owns the host: Magi does not count them.

The spend of a task comes from the progress notes of its steps. The
apprentice reports the dollars of its round after each model call with a
cost, and the runner sends the newest value with each progress note of the
step (`cost_usd` of `RunnerService/progress`). The workflow service keeps
the value in the note (`cost_usd` of `Progress`). The newest value of each
step attempt counts. Thus a round whose worker is lost keeps its spend in
the task.

When a runner claims a work round, Magi does these steps
(`magi/compose/runner.go`, `roundCost`):

1. It adds the spend of all step attempts of the task.
2. When something of the limit is left, Magi gives the rest to the round:
   `max_cost_usd` of the `model` var of the assignment. The other fields of
   the var stay.
3. When nothing is left, the round does not start. The step gets the note
   "The work round does not start: cost limit: N of M dollars spent." The
   step ends with the outcome `done`, the status `cost_limit`, and the
   summary "Stopped: cost limit: N of M dollars spent." The checks then
   decide about the work that is there, as after the step limit. A change
   that passes the checks goes to the review. Else the task goes to the
   backup step (`apprentice.guard_stop`), which tells the person. No step
   tries the round again by itself.

Magi gives the cost of the model to the apprentice in the answer to
`GET /runner/v1/models/<name>`: the field `cost` has `input_per_mtok`,
`output_per_mtok`, `cached_input_per_mtok`, and `max_run_usd`. A free model
has no `cost` field. The apprentice then does these steps:

1. It counts the cost of each model call from the usage that the endpoint
   returns. The prompt tokens from the cache of the provider cost
   `cached_input_per_mtok`. Without that price, they cost
   `input_per_mtok`. The completion tokens cost `output_per_mtok`.
2. Before each model call, it estimates the cost of the call: the tokens of
   the context, at the input price.
3. When the estimate takes the cost of the round above the limit of the
   round, the apprentice does not make the call. The round ends with the
   status `cost_limit` and the summary "Stopped: cost limit: N of M
   dollars." The work of the round stays, and the checks decide about the
   change, as after the step limit.

At 80 % of the limit of the round, the apprentice tells the model to
finish. The note of the work step in the task record shows the cost of the
round, for example "(cost $1.994)" (`primitives/apprentice/README.md`,
"Cost limit"). The task record (`MagiService/get-task`) also has
`cost_usd` for each step and the total `cost_usd` of the task. A round
whose worker was lost gets the note "lost, cost $0.500".

The apprentice worker that claims from the workflow service directly (the
queue `apprentice`, with no runner) reports its spend in the same way. Magi
does not see its claims, so that worker gets the whole limit of the
catalog or of the task for each round.

## Placement

A request names a role or a model, never a host. For a model of the
inference hosts, Magi selects the host of each request
(`magi/compose/placement.go`):

1. Magi uses the last status report of each host. It asks each connected
   host for its report each 15 seconds, so a request has no extra round
   trip to a host.
2. A host that has the model loaded and ready takes the request. Of two
   such hosts, the host with fewer requests in flight takes it. The
   requests that Magi sent after the last report count too.
3. When no host has the model, Magi loads it on a host whose
   configuration has an engine for it and that has room. A host where a
   load runs comes first, then the host with the most free GPU memory.
   With `inference.file`, the load names the file. Magi waits until the
   engine is ready, at most the timeout of the model (`timeout_s`, else
   10 minutes) and 5 minutes. The host keeps the model for 20 minutes
   after its last request, which is longer than the checks of a code
   change.
4. When no host can take the model, the route goes on to its next model,
   as when a model fails.
5. A host that is busy with the work of its owner gets no load. It gets
   no request for a model of its engines (a GPU model). It still gets the
   requests for its agents.
6. A model with `inference.host` goes only to that host.
7. After a restart, the hosts connect again some seconds later. In the
   first 90 seconds after the start of Magi (`StartWait` of the model
   router), a call of the model router that finds no connected host
   waits for the first host. Then it selects again. A host that is busy
   or that has no room is connected: the call does not wait for it.

"Room" is free GPU memory for `need_mib`. Only the first model of a code
change can make a host stop its idle engines: the model that the run
names, or the model that the task prefers. An idle engine is ready and
has no request in flight. The place of an engine in the configuration of
the host gives it no protection. The host stops idle engines the least
recently used first. Thus such a load can stop idle engines only when
each role of each idle engine has an importance below 60. The decision,
persona and note-taker roles keep their models. The work of a code change
(importance 20) gives its model up. The placement controller then places
that role again by its own rules. A later model of a route, a persona
turn, and a decision load only where the memory is free: a fallback must
not take the GPU from the models that the host runs. A host with no known memory for the engine loads it only
when it runs no other engine.

When no other engine runs on the host, also after the stops, "room" is
the total memory of the GPUs, with no margin. The free memory does not
apply then: the desktop and the other programs of the owner use some
memory, and the busy rules of the host cover them. An engine can take all
free GPU memory (with mmap, Windows moves the rest to shared memory), so
its measure is near the size of the GPU. Thus such a model can load again
after its first measure. A need above the total memory of the GPUs never
loads. The host applies the same rules (`primitives/inference/README.md`,
"More than one engine").

A host refuses a model that it stopped after the last report
(`not_loaded`). Then Magi reads the host again, and places the request one
more time. An agent needs no GPU, and its host answers also while its
owner uses the machine.

A decision goes only to a host with a GPU: a decision on a CPU takes
seconds.

`magi admin models` and the page "Inference hosts" show the placement of
each role ("Placement controller"), and each model with its need and the
hosts that have it loaded or that can load it.

## Placement controller

The placement controller of Magi decides which host runs which model
(decision record 0016, `magi/compose/placectl.go`). Code decides, not a
model. The controller runs each minute, and when a host connects, leaves,
or reports a change.

The controller places roles. A role is a task of the catalog ("Tasks").
Its route is the models that `select` gives for the task, in order. The
controller does these steps for each role, the most important role first:

1. When a model of the route is loaded on a host, the role keeps it: the
   first such model in the route. A role does not move to a different
   host while its model serves. The exception is a role that goes back
   to its home host after a repair ("A host that leaves"). A model that
   starts does not serve: the
   role keeps its ready model until the earlier model is ready.
2. Else the controller loads the first model of the route that a host can
   load. A host can load a model when its configuration has an engine for
   it and it has room. Of two hosts, the host that loads nothing now comes
   first, then the host that must stop no engine, then the host with more
   free GPU memory.
3. A model with a base URL (a provider) needs no host. A role whose route
   gets to a provider before a model that a host can load uses the
   provider.
4. When a later model of the route serves the role, the controller loads
   an earlier model of the route on a host that can load it with no stop
   of an engine. The host must have free GPU memory for `need_mib`, or an
   empty GPU for a model with no `need_mib` yet, as for a first
   placement. The controller loads only the earliest such model. It does
   this step after the loads of the roles with no model.

A role goes back to an earlier model by these rules (decision record
0016):

- The role stays on its current model until the earlier model is ready.
  Then the placement moves to the earlier model.
- The controller does not stop the later model. The controller does not
  renew the hold of the later model. The host stops it when its hold
  ends.
- When the load of the earlier model fails, the controller does not load
  that model on that host for this step for 15 minutes. The same applies
  when the engine does not start, and when the host leaves or becomes
  busy during the load. Magi logs the reason. Thus a role does not go
  back and forth.

These rules apply to each load:

- A host gets one load at a time. While an engine of the host starts, or
  while a load of a request runs on it, the role waits ("waiting"). The
  memory of that load is not room for a less important role.
- "Room" is free GPU memory for `need_mib`. On a host where no other
  engine runs and no load runs, also after the stops, "room" is the total
  memory of the GPUs, with no margin ("Placement"). A `need_mib` above the
  total memory of the GPUs never loads. The reason of the role tells the
  need and the total memory. A host stops idle engines for
  a load, the least recently used first. Thus the controller makes a host
  stop engines only for a more important role: each idle engine of the
  host must serve only less important roles, or no role. The first engine
  of a host gets no protection. The host program has no setting that
  keeps its first engine loaded: the holds of the controller keep the
  models of the roles. A hold keeps each engine of a host, also the first
  engine. An engine with a hold does not stop for `idle_stop` of the
  host. `idle_stop` stops only an engine that a request started with no
  load.
- The controller does not stop an engine that served a request in the
  last 20 minutes (the hold of a request load). Else, in the short gaps
  between the model calls of a code change, the controller stops the
  model of the code change for a role, and the two take the GPU from each
  other. The role then waits, or it goes on to the next model of its
  route, as when a host has no room.
- A model with no `need_mib` yet gets its first placement only on an
  empty GPU (1 GiB used or less). The GPU must have room for the model
  file and 2 GiB. Engines on the other GPUs of the host do not stop it.
  The file size comes from `inference.file`, else from the model files of
  the host. The model takes all free memory of the host in that round:
  the next rounds see what it uses.
- A host that is busy with the work of its owner gets no load, and the
  models of its engines serve no role. Its agents still serve their
  roles: an agent uses no GPU, and the host answers it also while the
  owner uses the machine. Thus a game or a compile on the machine of the
  owner does not move a role from its agent.
- A load of the controller has a hold of 1 hour. When less than 30
  minutes of the hold of a ready engine of a role are left, the
  controller loads it again. Thus a role with no requests keeps its
  model. The host stops the engines that serve no role when their hold
  ends.

The importance of a role is `importance` of its task. Without it, these
defaults apply:

| Task | Importance |
| --- | --- |
| `decide`, `decide.<question>` (for example `decide.host`) | 100 |
| `persona-turn`, `persona.<id>` | 80 |
| `note-taker` | 60 |
| `step.code-change.backup` | 0 |
| Each other task (background work) | 20 |

A role with the importance 0 gets no placement: a request loads its model,
as in "Placement". The backup model of a code change runs for one round
after a failure, so it does not hold a GPU before.

A decision must be fast. The models of a decision role are only the
models of the inference hosts that are not agents, and only on a host
with a GPU.

### The memory that a model needs

A host measures the GPU memory of each engine after the engine is ready.
A GPU report with no memory of each process (`nvidia-smi` on Windows, an
AMD GPU) gives a measure too: the change of the used memory of the GPUs
(`primitives/inference/README.md`, "Measure of the GPU memory"). Magi sends the measure to the catalog (`measure`). The catalog keeps the
highest measure of the last 7 days in `inference.need_measured`, and it
sets `need_mib` to it plus 512 MiB. Magi sends only a measure that
changes the catalog: a higher measure at once, the same measure after one
day, and a lower measure after 7 days. When the catalog refuses a measure
(its clock is behind), Magi sends it again after one day. A model with a
need that an operator set by hand keeps it. The service token of Magi
needs the scope `models:measure`.

A host tells how it measured an engine (`used_measure`,
`primitives/inference/README.md`):

- `process`: the GPU report has the memory of the engine process.
  Magi sends this measure as above.
- `gpu_used`: the GPU report has no memory for each process (Windows).
  The host takes the change of the used GPU memory at the start of the
  engine, one time. Other work can still be in that change. Magi sends a
  `gpu_used` measure only when the need that it makes (the measure plus
  512 MiB) is at most 25% above the `need_mib` of the catalog. For
  example, with a `need_mib` of 8000 MiB, the highest measure that Magi
  sends is 9488 MiB (a need of 10000 MiB). Magi logs a larger measure one
  time, and does not send it. With no need in the catalog, there is no
  limit.

A wrong measure stays in the catalog for 7 days. To remove a learned need
at once, use `magi admin reset-need MODEL` (scope `magi:operate`) or
`tools/models.py reset-need MODEL` (scope `models:measure` or
`models:admin`). A reset does these things:

- The catalog removes `need_mib` and `need_measured` of the model.
- Magi finds the reset in its next round, also a reset through
  `tools/models.py`. Magi then does not send the `gpu_used` measure of an
  engine that was ready before the reset: that measure can be the wrong
  one. Magi waits for an engine that starts after the reset. Magi keeps
  these engines in its memory: a restart of Magi forgets them.
- After a stop, the host keeps the last measure of the engine until the
  next start takes its own measure. Magi does not send a `gpu_used`
  measure that the host took before the start of the engine
  (`measured_ms` before `started_ms`).
- A `process` measure sets the need again at once.
- The next measure sets the need, also a lower one.

A need that an operator set by hand cannot be reset: put the model to
change it.

### A host that leaves

A host leaves when its connection ends, or when Magi has no report of it
for 2 minutes. A shorter break moves nothing.

- When a role of the host then has no loaded model, that is an incident
  (decision record 0015) with the subject `inference/<host>`. The
  controller places the models of the role on the other hosts at once.
  The incident records each load as its repair. It ends when each of its
  roles has a loaded model.
- A decision role with no GPU model that a host can load is an incident
  with the subject `role/<task>`. The controller does not record it in
  the first 3 minutes after the start of Magi: the hosts connect in that
  time.
- A decision role can have no GPU model because its host left. Then the
  controller does not open an incident `role/<task>` while the incident
  of the host is open. It adds the reason to the incident of the host,
  for example "Roles with no loaded model: decide (gemma-4-e4b-decide:
  no host has an engine for it)." Thus one event gives one notice to
  each admin.
- When the incident of the host ends and the role still has no GPU
  model, the controller opens the incident `role/<task>` in the next
  round. Magi sends a notice for it.
- The urgency of the notice of an incident is the highest loss class of
  the host and the roles of the incident (`lossClasses` in
  `magi/compose/loss.go`). Today each role is "high".
- An incident with the class "page" sends its notice at once.
- An incident with the class "high" sends its notice only when it is
  open for 5 minutes (`repairWait` in `magi/compose/loss.go`). This rule
  applies while the repair of the controller runs, when a load of the
  repair fails, and when no repair is possible. For example, a different
  host can be busy at the start of the incident.
- The notice goes to the system feed of each admin ("A part of Magi is
  not healthy"), with the repair (decision record 0025).
- When the incident ends before its notice, Magi sends one entry to the
  system feed of each admin, with urgency low. The entry tells the
  incident, its start and end, and the repair. Its title is "Magi
  repaired a part of itself" after a repair. Its title is "A part of
  Magi was lost for a short time" when no load of the controller ran. No
  notice of the end follows.
- After that notice, Magi sends one more notice when the incident ends
  ("A part of Magi is healthy again", urgency low).
- The lookup of the system state (`magi_system`, topics `health` and
  `overview`) shows each open incident with its repair. Only an admin
  reads the error of a load that failed.
- When the host comes back, a role goes back to an earlier model of its
  route only by step 4 of the controller: a load with no stop. The host
  stops its engines that serve no role when their hold ends.

A role that a repair moved goes back to its home host. The home host is
the host that served the role before that host left. A repair model can
hold GPU memory that the models of its host need. For example, on
2026-12-10 the repair model of `decide` stayed on a host after its home
host returned. The first model of that host then had no room, and each
call of the librarian failed with `no_room`. These rules apply (decision
record 0016):

- A repair load does not change the home host. A later repair load keeps
  the first home host.
- When the home host is connected again and is not busy, the controller
  loads the model of the role there. The rules of step 4 apply: no stop
  of an engine, and room as for a first placement.
- The role stays on the repair host until the model is ready on the home
  host. Then the role moves home. The controller does not renew the hold
  of the repair model.
- When the role is home, the controller releases the repair model on the
  repair host (`InferenceService/release`). The host stops that engine
  when no request is in flight. A request in flight finishes first. Then
  the first engine of the repair host has room again. On 2026-12-11 a
  hold that the controller did not renew still lasted up to 1 hour, and
  the first engine of the repair host could not start.
- When a different role uses the same model on the repair host, the
  controller does not release it. The hold stays for that role.
- The log tells each release ("placement: release", with the role, the
  model, the repair host, and the reason).
- When the load at home fails, the controller does not load that model
  on the home host for 15 minutes. The same applies when the engine does
  not start, and when the home host leaves or becomes busy during the
  load.
- When the model is still ready on the home host, the role moves home at
  once, with no load.
- "Last moves" records the move home with the reason "back to its host
  `<host>` after the repair".
- A role that moved for a different reason keeps its host. Examples are a
  busy host and a move to an earlier model of the route.

### A role on a later model of its route

A role can go to a later model of its route. For example, on 2026-12-09
the host of the first model of `decide` left. Another host had a later
model of the route loaded, and the role used that model with no load.
These rules apply:

- "Last moves" records each move to a later model of the route, also a
  move with no load. Magi sends no load for such a move. The reason tells
  the earlier model, why no host has it loaded, and the later model. An
  example is "gemma-4-e4b-decide is not loaded on a host (host lab-nas
  left: the connection ended): the role uses gemma-4-12b, a later model
  of its route".
- This is not an incident: the role has a loaded model.
- A role with an importance of 60 or more can run on a later model for
  more than 5 minutes. Then Magi sends one notice to the system feed of
  each admin ("A role uses a later model of its route", urgency low). The notice tells the
  role, the model that it uses, its first model, and why it does not use
  the first model.
- When the role is ready on its first model again, Magi sends one more
  notice ("A role uses its first model again", urgency low).
- A role that is back on its first model in 5 minutes or less gets no
  notice.
- Each period gets one notice and one notice of its end. When a notice
  does not go to an admin, Magi sends it again in the next round. Its key
  prevents a second notice to the admins that got it.

### Admin view

`magi admin models` (and `-json`) and the page "Inference hosts" show:

- each role with its importance, its state, its model and host, and the
  reason. The states are `ready`, `loading`, `waiting`, `provider`,
  `on_demand`, and `none`;
- the last 20 loads and moves with their reason, and the error of a load
  that the host refused;
- the incidents of the placement, with their repair;
- the need of each model, and if the hosts measured it or an operator set
  it.

## Backup model

A code change can have a backup model: a model that is slower and more
careful than the model of `step.code-change.work`. Set it with the default
of the task `step.code-change.backup` in the catalog file, and apply the
file (`tools/models.py apply`):

```json
{"task": "step.code-change.backup", "selector": {"name": "qwen3.8-27b-gsq"}}
```

When the usual model cannot finish a change, the `backup` step of the
workflow starts one work round with the backup model (`magi/README.md`,
"Code-change workflow"):

- The checks failed three times, or a guard stopped the apprentice: a
  loop, no progress, a stall, or a stop of the supervisor.
- The work of the first model stays in the environment, with the output
  of its last failed check. The backup model starts from there.
- The run then names the backup model for its work and its reviews, and
  the checks get three new attempts.
- Each run gets one backup round. After it, the task stops or waits for a
  person, as with no backup model.
- A run with a model that an operator named gets no backup round. An eval
  run that measures a model names it, so it gets none. An eval run with
  `--routes` names no model: it can get the backup round.
- A gone endpoint or gone money is no cause for a backup round: the chain
  of the work task has the next endpoint.

Give the backup model the attributes `context` and `work_seconds`, and no
tag that puts it in the chain of a different task. When a host must load
it, the load can take the GPU from the usual model for the time of the
round and 20 minutes after it.

## Sampling of a model

The catalog entry of a model can give the sampling of its model card in
its attributes. Magi sends it in each request to that model: the calls of
the personas, and the calls of the apprentice through the model proxy of
the runners (the proxy puts the values of the card in place of the
sampling of the apprentice):

| Attribute | Request field |
| --- | --- |
| `sampling.temperature` | `temperature` (default 0.3 when the entry has none) |
| `sampling.top_p` | `top_p` |
| `sampling.top_k` | `top_k` |
| `sampling.min_p` | `min_p` |
| `sampling.presence_penalty` | `presence_penalty` |
| `reasoning.keep` | `true`: the reasoning of earlier assistant messages of the turn goes back to the model (`reasoning_content`) |

A value that is not a number makes Magi skip the model, with a warning in
the log. Set the values of the model card: a thinking model that runs at
a different temperature, or with its reasoning dropped, scores lower than
it can. The turn eval takes the same attributes in
`MAGI_TURN_EVAL_ATTRS` (`key=value`, with commas).

## Thinking level

The endpoint of a catalog model can give a thinking level in
`endpoint.reasoning_effort`: `low`, `medium`, or `high`. Magi sends it as
`reasoning_effort` in each request to that model: the calls of the
personas, and the calls of the apprentice through the model proxy of the
runners (the proxy puts it in place of the value of the apprentice).
Without it, Magi sends no `reasoning_effort`, and the provider uses its
default. `put_model` refuses a different value.

## Gemini

A catalog model can use the Gemini API through its OpenAI-compatible
endpoint, with the base URL
`https://generativelanguage.googleapis.com/v1beta/openai/`. Tools work.
`reasoning_effort` sets the thinking level of Gemini ("Thinking level").

Each tool call in an answer of Gemini has the field `extra_content` (the
thought signature). Gemini refuses the next request with 400 ("Function
call is missing a thought_signature in functionCall parts") when a tool
call comes back without it. Magi and the apprentice keep the fields of an
assistant message and of its tool calls that they do not know, and send
them back unchanged. A compaction of the apprentice keeps them too.
Measured on 2026-12-13.

The key has its own `key_ref`, `gemini`. Give it to Magi in
`MAGI_MODEL_KEY_GEMINI` (the key), or in `MAGI_MODEL_KEY_GEMINI_FILE` (a
file with the key). The same form gives each other named key:
`MAGI_MODEL_KEY_<REF>` for the `key_ref` `<ref>` in lower case. With the
egress proxy, Magi holds only the placeholder `magi-secret-gemini`
(`deploy/README.md`, "Egress proxy", and the value `GEMINI_KEY` of
`deploy/render.py`). Runners hold no Gemini key: the apprentice calls the
catalog models through the model proxy of Magi.

Two example entries. Both are disabled: enable a model only after an
eval. Gemini 4 Neon needs the paid tier of the Gemini API. Read the price
of Gemini 4 Hydrogen on the pricing page, and put it in `cost` before you
apply the entry:

```json
{"models": [
  {"name": "gemini-4-neon", "description": "Gemini 4 Neon through the Gemini API. Needs the paid tier.",
   "endpoint": {"base_url": "https://generativelanguage.googleapis.com/v1beta/openai/", "model": "gemini-4-neon",
                "key_ref": "gemini", "reasoning_effort": "medium"},
   "tags": ["hosted", "tools", "agent", "choice-only"], "attributes": {},
   "cost": {"input_per_mtok": 3000000, "output_per_mtok": 15000000, "max_run_usd": 2,
            "as_of_ms": 1797120000000, "source": "https://ai.google.dev/gemini-api/docs/pricing"},
   "enabled": false},
  {"name": "gemini-4-hydrogen", "description": "Gemini 4 Hydrogen through the Gemini API.",
   "endpoint": {"base_url": "https://generativelanguage.googleapis.com/v1beta/openai/", "model": "gemini-4-hydrogen",
                "key_ref": "gemini", "reasoning_effort": "low"},
   "tags": ["hosted", "tools", "choice-only"], "attributes": {},
   "cost": {"input_per_mtok": …, "output_per_mtok": …, "max_run_usd": 2, "as_of_ms": …,
            "source": "https://ai.google.dev/gemini-api/docs/pricing"},
   "enabled": false}
]}
```

The cost of Neon is 3 dollars for each million input tokens and 15 dollars
for each million output tokens (as of 2026-12-13). The owner pays for the
Gemini account: each task on a Gemini model stops at 2 dollars
(`max_run_usd`), unless the task names its own limit ("Cost limit of a
run"). The default selections
do not change: the defaults of the persona turns have `"none":
["hosted"]`, so the persona turns stay local. Both entries have the tag
`choice-only`, so that the paid account gets no call that nobody chose. A
model choice for a persona, or a selector of a task or of one request that
names the model, selects a Gemini model.

## One request

`MagiService/say` and `MagiService/decision` take `model`, a selector for
the model calls of that request. It refines the default of the task:

- `{"name": "glm-5.3", "only_name": true}`: only this model.
- `{"all": ["local", "vision"]}`: a local model that can read images.

For a person who is not an operator, a named model must also agree with
the default of the task (`strict`), and the cost limits of the default
stay. Thus a person can narrow the selection, but cannot spend more than
the operator permits. The note taker and the other background calls of a
turn use their own tasks, not the selection of the request.

## Model choice for a persona

Decision of the owner (2026-12-13): persona turns prefer the local
models. A person can choose a model, its provider, and a thinking level
for the turns of a persona. The choice applies only to the turns of that
person. Other people of the same persona keep their selection. An admin
can set a choice for all users of a persona.

A choice has these fields:

| Field | Meaning |
| --- | --- |
| `model` | A model of the catalog, by name. The endpoint of the model names its provider |
| `thinking` | `low`, `medium`, or `high`. Magi sends it as `reasoning_effort` in each call to the model, in place of `endpoint.reasoning_effort` ("Thinking level"). Without it, Magi sends the `endpoint.reasoning_effort` of the model. When the endpoint has none, Magi sends no `reasoning_effort`, and the provider uses its default |

A persona turn uses this order:

1. The choice of the person.
2. The choice of an admin for all users of the persona.
3. The default selection of the task (`persona.<id>`, then
   `persona-turn`), with the local models first.

These rules apply:

- A choice can name only an enabled model of the catalog.
  `set-persona-model` refuses a different name.
- A choice can name a model with the tag `choice-only`, for example a
  paid Gemini model. Only a choice or a selector that names it uses such
  a model: the default selection of the task never gives it ("Catalog").
- A chosen model that is not available gives the turn to the next item of
  the order. A model is not available when the operator disabled or
  removed it, or when its call failed after the attempts of its endpoint.
  The turn does not try a failed model again in its later rounds.
- When the chosen model did not write the reply, the reply ends with one
  note. The note tells the chosen model, why it did not answer, and the
  model that answered. The person gets this note once. The next replies
  get no note while the same model does not answer. `generated_by` of each
  reply names the model that wrote it.
- When the chosen model answers again, or the person chooses a different
  model, the next failure gets a note again. Magi keeps this state in its
  memory: after a restart, the person gets the note one more time.
- The note does not show the error of the provider. It tells only the
  reason: the model is not in the catalog, it is disabled, or its call
  failed. The log of Magi has the error.
- A request that names its own model (`MagiService/say`, `model`) keeps
  that model. The choice does not apply to it.
- The choice applies only to the model of the reply. The note taker and
  the other background calls of a turn keep their own tasks.
- The conversation service keeps the choices, as it keeps the attention
  settings. It does not read the catalog. Magi checks the model.

The API is in `MagiService`:

| Operation | What it does |
| --- | --- |
| `get-persona-model` | Gives the choice of the caller, the choice for all users, and the models that a choice can name, with their provider |
| `set-persona-model` | Sets the choice of the caller. With `all`, it sets the choice for all users (an admin) |
| `clear-persona-model` | Removes the choice of the caller. With `all`, it removes the choice for all users (an admin) |

An admin is a subject in `MAGI_ADMINS`, or a caller with the scope
`magi:operate`. A different caller gets `rpc.Denied` for `all`.

The command line:

```sh
magi persona-model butler                          # the choice and the models
magi persona-model butler glm-5.3 -thinking high   # for you
magi persona-model butler qwen3.6-35b-a3b -all     # an admin: for all users
magi persona-model butler -clear                   # remove your choice
```

In the web app, the button "Menu" in the head of a conversation opens the
menu of the persona. "Model for me" has the enabled models and the
thinking level. An admin also gets "Model for everyone". To remove a
choice, select "No choice" and click "Save".

## Selection

1. The named model, when it is enabled (with `strict`, when it also
   matches the other fields).
2. Then the models that match and do not have the tag `choice-only`: with
   `rank_by`, the higher score first; then the lower cost; then the name.
3. Magi tries the models in this order. A model of the inference hosts
   goes to the host that the placement selects ("Placement"). When no
   host can take it, or a host refuses, Magi tries the next model.

Magi caches a selection for 30 seconds. Its log has the task, the models,
and the reason of each (`model selection`). Each answer has the model that
gave it (`Served`, in the turn log).

## Agents for text conversations

An inference host can answer a model name with a command-line coding
agent: Claude Code or Codex, with the sign-in of the person who owns the
host (`primitives/inference/README.md`, "Agents";
`docs/decisions/0024-agent-models.md`). Give such a model the tag
`agent`, not `hosted`: it costs no money for each token, so a selector
with `"none": ["hosted"]` can choose it. Give it its host in
`inference.host`: the sign-in is on that machine only. Its name has no
host (`claude-opus-5-5-cli`, `codex-cli`).

- `persona-turn` and `persona.engineering` prefer the local models
  (decision of the owner, 2026-12-13). A person who wants the Claude agent
  for a persona chooses it for their own turns ("Model choice for a
  persona"). An admin can choose it for all users of a persona. It is not
  a global switch. With the choice, the conversations of that person
  continue while the evals use the GPUs.
- The background tasks of a turn keep the local model first. `thing-notes`
  names the local model, and the agent with the tag `schema` comes after
  it. `note-taker` ranks the tuned adapter first.
- The Codex agent has only the tags `agent` and `codex`, so no task
  selects it. A persona conversation has private data, and the person
  permits Codex only for public repositories.
- Speech to text, text to speech, and the decision models stay local.
  Give no agent the tag `decide`.
- An agent answers in seconds to a minute. Give its catalog entry
  `timeout_s` above the `timeout` of the agent on the host, and
  `attempts` 1: a failed agent goes to the next model, not to the same
  agent again.

## Decisions on small GPUs

A decision model reads a prompt once and gives probabilities of a few
labels; it writes no text (`evals/decide/README.md`). A small model on a
small GPU can do this work, so the large GPUs stay free for the large
models. Give such a model the tags `decide` and `small`, and give the task
`decide` a default that prefers them. A decision role gets its model
first in the placement, and only on a GPU ("Placement controller").

The question about a new host uses the task `decide.host`
(`docs/egress-proxy.md`). Give it a default with the scoring head first
and the decision models of the task `decide` after it. Magi uses the task
`decide` only when `decide.host` has no model. Thus the adapter serves the
role when the host of the scoring head leaves (decision record 0016, "Live
test").

The note gate (`docs/knowledge.md`, "Note gate") uses the task `decide`
to stop the note taker for messages with no fact.

## Prices

Prices of providers change. Give each price that is not 0 the date when
you read it (`cost.as_of_ms`) and the source (`cost.source`). `select`
adds "cost date unknown" to the reason of a model with no date, and "cost
stale (date)" when the price is older than 90 days. Read the price again,
then put the model again. `tools/models.py list` shows the price and its
date.

## Persona defaults

| Task | Selector | Why |
| --- | --- | --- |
| `persona-turn` | `{"all": ["tools"], "none": ["hosted", "agent"]}` | The local models with tools (decision of the owner, 2026-12-13). A person can choose the Claude agent for their own turns ("Model choice for a persona") |
| `persona.engineering` | `{"name": "qwen3.6-35b-a3b", "all": ["tools"], "none": ["hosted", "agent"]}` | Archimedes does engineering work, which needs the large local model; then the other local models |

## Scores from evals

An eval writes its results to the catalog with `score` (scores and
calibrations). The selection uses them through `rank_by`. A new model or
adapter gets a score only after an eval.

## Candidates measured on 2026-11-20

These numbers are from one machine with an RTX 4080 (16 GB, about 12 GB
free). The public benchmark numbers of the candidates are not our
results: SWE-bench depends on the harness around the model.

| Model | File | On a 16 GB card | Result |
| --- | --- | --- | --- |
| Gemma 4 26B A4B | UD-Q4_K_M, 16.9 GB | Runs with the experts of 16 layers on the processor: 33 tokens/s, 1028 prompt tokens/s | Turn eval `core-v2`: 42 of 46, against 57 of 57 (`core-v1`) and 12 of 12 (event cases) for gemma-4-12b. Slower and not better for persona turns |
| Devstral Small 2 24B | Q4_K_M, 14.3 GB | Does not fit. With 28 layers on the card: 4 tokens/s | Not usable on 16 GB. Not measured for quality |
| Qwen3.6-27B | Q4_K_M, 16.8 GB | Does not fit (a dense model) | Not measured |

A dense model of 24B to 27B needs a card with 24 GB.

On an RTX 3090 (24 GB), each model fits with 64k context and a KV cache of
8 bits:

| Model | Memory | Tokens/s | Prompt tokens/s | Turn eval `core-v2`, 3 runs | Coding eval, 3 cases |
| --- | --- | --- | --- | --- | --- |
| Qwen3.6-35B-A3B with MTP (in use) | | about 200 | | | 7 defects, 105 minutes |
| Qwen3.6-27B | 18.5 GB | 41 | 1417 | 68 of 69 | 7 defects, 212 minutes |
| Gemma 4 26B A4B | 18.2 GB | 107 | 4137 | 62 of 69 | No change reached the review |
| Devstral Small 2 24B | 19.0 GB | 47 | 1718 | 33 of 69 with its own chat template | 2 of 3 cases: 11 defects, one reject |

Decision (2026-11-21): Qwen3.6-35B-A3B stays the coding model and the review model.
Qwen3.6-27B has the same quality at 2 times the time, so it is the
second choice. Gemma 4 26B A4B and Devstral Small 2 are not usable for code
changes in this harness. For persona turns, gemma-4-12b stays: 69 of 69
on the same set. The details are in `evals/coding/README.md` and
`evals/turn/README.md`.

## Candidates measured on 2026-11-26

Two dense 27B models with a low bit count, against the model in use, on
the same RTX 3090: llama.cpp b12020, MTP with 3 draft tokens, a KV cache
of 8 bits, and 64k context for the tests.

| | Ternary Bonsai 2.5 27B (`Q2_0-mtp`) | Qwen3.8 27B GSQ (`IQ3_XXS-mtp`) | Qwen3.6-35B-A3B (`Q4_K_M`, in use) |
| --- | --- | --- | --- |
| File | 7.9 GB | 10.4 GB | |
| GPU memory at 32k / 64k / 128k / 262k context | 9.8 / 11.2 / 14.0 / 19.6 GB | 12.2 / 13.6 / 16.4 / 22.0 GB | 64k: 22.8 GB, 128k: 23.9 GB |
| Prompt tokens/s | 1320 | 1215 | 3265 |
| Tokens/s | 79 to 92 | 66 to 77 | about 200 |
| Turn eval `core-v3`, 3 runs (90) | 89 | 90 | 88 |
| Turn eval, median seconds for each case | 7.7 | 8.5 | 2.3 |
| Coding eval pr2, pr3, pr7, 2 rounds: tasks that pass | 6 of 6 | 6 of 6 | 5 of 6 |
| Tasks that pass at the first check | 6 | 6 | 3 |
| Probes | 66 of 66 | 66 of 66 | 54 of 66 |
| Minutes for each task | 61 to 73 | 57 to 77 | 29 to 69 |
| Rounds with a complete self-review | 3 of 6 | 6 of 6 | 5 of 6 |

With a KV cache of 16 bits, 262k context does not fit for the 27B models.
The other Bonsai files (`PTQ1_0`, `PQ2_0`) need the llama.cpp of their
maker and were not measured.

Findings:

- Both 27B models make each change pass, with each probe. The model in
  use lost one task to the loop guard (five times the same `edit_file`
  with the same old and new text), and it missed 2 probes in the round
  where each task passed.
- `verdict.py` gives "no change" for both: 3.00 and 3.00 against 2.00 and
  2.82. The two rounds of the model in use differ by more than the gain.
- The 27B models are 2.5 to 3 times slower for each token, and they think
  more before each call: 14 to 30 seconds for a model call against 2 to 9.
- The time limit of the work round (3600 seconds) is the limit for the
  slow models, not the context. Bonsai lost its self-review to the time
  limit in 3 of 6 rounds. At 60000 tokens, each model compacted 0 to 2
  times, so a larger window does not change these three tasks.
- Bonsai is 2.4 GB smaller than the GSQ model. The GSQ model needs fewer
  model calls for a task (27 to 57 against 46 to 81).

Decision: Qwen3.6-35B-A3B stays the coding model and the model of the
engineering persona: a persona turn in 2 seconds against 8 seconds. The
Qwen3.8 27B GSQ model is the backup model of a code change, with a work
round of 7200 seconds. The next section has the measurement of a larger
context window on the long cases, and it changes the context and the work
round of the backup model.

The model files of the candidates that are not in use were removed from
the hosts on 2026-11-30: Gemma 4 26B A4B, Devstral Small 2 24B,
Qwen3.6-27B, and Ternary Bonsai 2.5 27B. The tables of this section and
of the section before it are the record of their results. Their catalog
entries are disabled.

## Context window on the long cases (2026-11-27 to 2026-11-29)

The three long cases of the coding eval (`evals/coding/README.md`, "Long
cases"), two rounds for each setup, on the same RTX 3090. Each cell has
the result of round one and of round two: the probes that pass, or the
status of the apprentice when the task stopped. A task that stopped has
the score 0.

| Setup | `long1` (18 probes) | `long2` (21 probes) | `long3` (29 probes) | Minutes for each task |
| --- | --- | --- | --- | --- |
| Qwen3.6-35B-A3B, 64k | 18, 16 | `loop`, `stalled` | `stalled`, `loop` | 38 to 81 |
| Qwen3.6-35B-A3B, 128k | 18, 18 | 21, 21 | `loop`, `loop` | 68 to 178 |
| Qwen3.8 27B GSQ, 64k | 18, 18 | `no_progress`, `no_progress` | `no_progress`, 29 | 29 to 127 |
| Qwen3.8 27B GSQ, 128k | 18, 18 | 21, 21 | 29, 28 | 89 to 332 |

`verdict.py`, 64k as the baseline and 128k as the candidate:

| Model | Scores at 64k | Scores at 128k | Verdict |
| --- | --- | --- | --- |
| Qwen3.6-35B-A3B | 1.00 and 0.89 | 2.00 and 2.00 | pass, +1.06 |
| Qwen3.8 27B GSQ | 1.00 and 2.00 | 3.00 and 2.97 | pass, +1.48 |

Findings:

- A change of the size of `long1` (15 files) passes at 64k with both
  models.
- `long2` fails at 64k in 4 of 4 runs and passes at 128k in 4 of 4 runs.
  The change is in two modules (`primitives/inference/host` and
  `magi/compose`).
- Qwen3.6-35B-A3B does not finish `long3` at 64k or at 128k: the loop
  guard or the stall guard stops it in 4 of 4 runs. The GSQ model at
  128k finishes each long case in both rounds.
- At 128k, the GSQ model needs 1.5 to 5.5 hours for a long case. The
  35B model at 128k uses 23.9 GB of the 24 GB. For `long1`, it needs 72
  minutes at 128k and 62 minutes at 64k.
- The compaction of that time caused a part of the failures at 64k. It
  kept 30000 to 44000 tokens, so a model read two or three files and the
  next compaction came. The GSQ model had 6 and 7 compactions before it
  stopped with no change to a file. These rounds ran before the change
  of the compaction (`primitives/apprentice/README.md`, "Context
  management"), so the numbers at 64k are a lower limit for 64k now.

Decision: the backup model of a code change is the Qwen3.8 27B GSQ model
with a context of 128k and a work round of 14400 seconds.

### 64k again, with the new compaction (2026-11-29 to 2026-11-30)

Two more rounds at 64k, after the change of the compaction. A task that
stops now keeps the patch of its work, so the probes grade it: such a
cell has the probes that pass and the status.

| Setup | `long1` (18 probes) | `long2` (21 probes) | `long3` (29 probes) | Minutes for each task |
| --- | --- | --- | --- | --- |
| Qwen3.6-35B-A3B, 64k | 17, 18 | 21, 1 (`loop`) | 18 (`stalled`), cancelled | 31 to 81 |
| Qwen3.8 27B GSQ, 64k | 18, 18 | 21, 21 | 29, 3 (`loop`) | 53 to 252 |

| | Tasks that pass at 64k before | Tasks that pass at 64k after | `verdict.py` |
| --- | --- | --- | --- |
| Qwen3.6-35B-A3B, long cases | 2 of 6 | 3 of 6 | no change: 1.00 and 0.89 against 2.57 and 1.05 |
| Qwen3.8 27B GSQ, long cases | 3 of 6 | 5 of 6 | pass: 1.00 and 2.00 against 3.00 and 2.10 |
| Qwen3.6-35B-A3B, short cases `pr2`, `pr3`, `pr7` | 5 of 6, 54 of 66 probes | 6 of 6, 66 of 66 probes | no change: 2.00 and 2.82 against 3.00 and 3.00 |

Findings:

- Each compaction now ends at about 29900 tokens. Before, it ended at
  17000 to 56000 tokens.
- `long2` at 64k passes in 3 of 4 runs. Before, it passed in 0 of 4.
- The scores of the long cases have a part from the kept patch: before, a
  task that stopped had the score 0. The count of the tasks that pass does
  not have this part.
- The short cases did not become worse.
- Qwen3.6-35B-A3B does not finish `long3` in 6 of 6 runs, at 64k and at
  128k. A larger window does not help it there. That task is work for the
  backup model.
- The stall check of the server cancelled one run: the model ran one
  test command more than 30 times with different results. A cancelled
  task loses its work and gets no backup round. The apprentice now ends
  such a run itself, one status line earlier
  (`primitives/apprentice/README.md`, "Run guards"). The stall check now
  asks the runner to end the step first, so the work stays also when the
  apprentice does not end the run (`magi/README.md`, the stall check).

Decision: the usual model stays at 64k. The backup model takes the tasks
that it does not finish, and at 128k the usual model fills the 24 GB of
the GPU. The runs do not show that 128k is better for it than 64k with
the new compaction: `long2` passes in 1 of 2 runs against 2 of 2, and
that is too few runs. The backup model stays at 128k: it finished each
long case there, and at 64k it stopped in 1 of 6 runs.

### The usual model, then the backup model (2026-11-30)

One run of `long3` with `--routes`: the task names no model, so the routes
of the catalog select the models, as for a task of a person.

| Round | Model | Result |
| --- | --- | --- |
| Work 1 | Qwen3.6-35B-A3B, 64k | `step_limit` after 150 model calls; the check failed |
| Work 2 | Qwen3.6-35B-A3B, 64k | `loop` after 53 model calls; the check failed |
| Work 3 | Qwen3.6-35B-A3B, 64k | `loop` after 121 model calls; the check ended with `guard-stop` |
| Backup | Qwen3.8 27B GSQ, 128k | `finished` after 106 model calls; the check passed at its first attempt |

The task passed 28 of 29 probes and took 208 minutes. The backup model
started from the work of the usual model and from the output of the last
failed check. The checker and the model review passed its change.

This is one run. It shows that the hand-over works on a task that the
usual model does not finish. It does not show how frequently the backup
model finishes such a task.
