# inference

The inference primitive runs model engines on a machine that also does
other work, such as a desktop. It starts the first engine when a request
comes. An engine that a request started stops after an idle time. Magi
loads engines next to it when the GPU memory permits ("More than one
engine"). Magi keeps the models of its roles loaded with the holds of
loads (`docs/models.md`). An engine with a hold does not stop for the idle
time.
When the machine is busy with other work, it refuses new work, so that
callers use a different provider.

The host is a plain process. It runs in the same way on a host and in a VM.
It does not need Kubernetes.

Contract: `contracts/inference.csil`, service `InferenceService`.

## API

| Request | Result |
| --- | --- |
| `POST /v1/chat/completions` | OpenAI Chat Completions, forwarded to the engine |
| `GET /v1/models` | The model names of the host, with their descriptions ("Models") |
| `InferenceService/status` | State, reason, model, requests in flight, version, update error; with `detail`, the report for a placement |
| `InferenceService/decide` | Probabilities for typed questions about a state ("Decide") |
| `InferenceService/warm` | Starts the engine if the machine is not busy. It does not wait. |
| `InferenceService/load` | Starts the engine of a model next to the engines that run, and gets its model file when it is not on the disk ("More than one engine", "Model downloads"). It does not wait. |
| `InferenceService/release` | Ends the hold of the load of a model now ("More than one engine"). |
| `GET /healthz` | Health of the host process |

Every request, except `/healthz`, needs a Magi token with the scope
`inference:use`. The host does not send the token to the engine.

A refused chat request has status 503, a `Retry-After` header, and a JSON
error with one of these types:

| Type | Meaning |
| --- | --- |
| `warming` | The engine is starting. Use another provider now, or try again soon. |
| `host_busy` | The machine is busy. The message tells why. |
| `engine_error` | The engine did not start or did not answer. |
| `not_loaded` | The model is a model of an engine that the host does not run now, or the first engine has no room. Load it, or use a different model. |

States of the host: `off`, `starting`, `ready`, `busy`. States of an
engine: `off`, `starting`, `ready`, `stopping`.

## Report for a placement

Each `status` has `engines`: one entry for each engine of the host, with
its base model, its model names, its state, its port, its requests in
flight, its last use, and its GPU memory. `used_mib` is the GPU memory
that the host measured after the engine was ready. `used_measure` tells
how the host measured it ("Measure of the GPU memory"). `measured_ms`
tells when. After a stop, the host keeps `used_mib` until the next start
of the engine takes its own measure: then `measured_ms` is before
`started_ms`. Magi limits the change of a learned need from a `gpu_used`
measure (`docs/models.md`). `need_mib` is the GPU memory that the host
counts for a start ("More than one engine"). While a
load holds an engine, `hold_until_ms` tells when the engine stops.
`reason` tells why an engine stopped or did not start, for example
`no_room: ...`. Each `status` also has `downloads` ("Model downloads").
A host program from before more engines at once sends no `engines` and no
`downloads`. Magi still reads its status: the admin report shows its
model as its one engine, its version, and its update error.

`status` with `detail` adds the facts that Magi needs to place models
(`docs/decisions/0016-placement.md`): each GPU of the machine with its
total and used memory, and the model names that a request can use: those
of the first engine, of each engine that a load holds, and of the agents.
NVIDIA GPUs come from `nvidia-smi`. On Linux, AMD and Intel GPUs come from
`/sys/class/drm`. A value that the host cannot read is absent. The busy
rules and the free memory for an engine use the first NVIDIA GPU only.
The limit of the need of an engine is the total memory of all GPUs,
because an engine can use more than one GPU.

The status with detail also has `model_files` ("Model files").

### Measure of the GPU memory

The host measures the GPU memory of an engine after the engine was
ready. Magi learns the need of a model from it
(`docs/models.md`, "Placement controller").

- `process`: the GPU report has the memory of the engine process
  (`nvidia-smi` on Linux). The host uses that value of each sample.
- `gpu_used`: the GPU report has no memory of each process (`nvidia-smi`
  on Windows gives `[N/A]`; an AMD GPU on Linux has no such value). The
  measure is the used memory of all GPUs in the first sample after the
  engine was ready, less that of the last sample before the start. The
  sum of all GPUs holds an engine that uses more than one GPU.
- The host takes the `gpu_used` measure one time for each start, and
  keeps it while the engine runs. GPU memory that other work takes later
  (a game, a VR app) does not go into the measure.
- When a start waits for an engine that stops, the host takes a new
  sample after the stopped engine ended and before the start. That
  sample is the base of the measure.
- The host does not measure with `gpu_used` when the GPU memory of an
  other engine changes in that time: an other engine starts, becomes
  ready, stops, or ends. It also does not measure when the last sample
  before the start began before such a change. Then the engine keeps the
  measure from before, or `need_mib` of its configuration.
- The `gpu_used` measure also holds the GPU memory that other work of the
  machine took between the last sample before the start and the first
  sample after ready. Magi does not raise a learned need from a
  `gpu_used` measure by more than a limit in one step, and an admin can
  reset a wrong learned need (`docs/models.md`).

An admin reads the reports of all hosts in Magi: `magi admin hosts`, or
Admin, then Inference hosts, in the web app (`admin-inference-hosts`).
The report shows the loaded models of each host, each engine with its
state and GPU memory, and each download with its progress.

## Model files

The host reports the model files on its disk, so that Magi knows which
host can load which model without a download.

- The model directories are the directories of the files that the
  engines name in `command`, and the directories in `model_dirs`.
- A model file is a `.gguf` file in a model directory, or a directory in a
  model directory with `.safetensors` files.
- For each model file, the host reports the model directory (`dir`), the
  path relative to it (`path`), the size in bytes, the format, the
  sha256, and the base model of each engine that names the file
  (`engines`).
- The formats are `gguf`, `adapter-gguf`, and `safetensors`. A GGUF file
  is an adapter when its header has `general.type` `adapter`, or when an
  engine names it after `--lora` or `--lora-scaled`.
- The size and the sha256 of a `safetensors` directory are those of all
  the files in it. The sha256 is the sha256 of the lines
  `<sha256>  <name>` of its files, sorted by name (the output of
  `sha256sum *`).

The host computes the sha256 in the background, one file at a time. A
file of 20 GB takes minutes. Until its hash is there, the state of the
file is `hashing`. A status never waits for a hash. A file that the host
cannot read has the state `error` and the error.

The host keeps each hash in `model-files.json` in `state_dir`, with the
size and the modification time of the file. After a start, the host uses
the hashes of the files that did not change. It hashes a changed file
again, also a file that changes while the host hashes it. Without
`state_dir`, the cache is in the directory of `connect.token_file`. With
neither, the host keeps the hashes in memory only. The host looks at its
model directories again each minute.

## More than one engine

A host can have more than one engine. Give the host each engine: `engine`
is the first engine, and `engines` is a list of more engines with the same
fields. Each engine needs its own port.

```json
"engine": {"command": ["llama-server", "-m", "usual.gguf", "--port", "18091", "..."], "port": 18091, "model": "usual",
  "need_mib": 7000},
"engines": [
  {"command": ["llama-server", "-m", "careful.gguf", "--port", "18092", "..."], "port": 18092, "model": "careful",
   "need_mib": 9000}
],
"gpu_margin_mib": 1024
```

- A request with no model name, or with a name of the first engine,
  starts the first engine. A request never starts a different engine.
- `InferenceService/load` with `model` starts the engine of that model
  next to the engines that run. `load` does not wait: the engine has the
  state `starting` until it is ready.
- The host starts an engine next to engines that run only when the free
  GPU memory, less `gpu_margin_mib` (default 1024), is at least the need
  of the engine. The need is the GPU memory that the host measured the
  last time that the engine was ready. Before the first measurement, the
  need is `need_mib` of the engine. An engine with neither runs alone.
- An engine with no engine next to it starts when its need is not more
  than the total memory of the GPUs. This applies also after `load` stops
  the other engines. The host does not subtract the margin, and it does
  not check the free memory. The desktop and the other programs of the
  owner use some memory, and the busy rules cover them ("Busy rules").
  Example: the one engine of a host after an idle stop or a busy stop.
- An engine can take all free GPU memory: with mmap, Windows (WDDM) moves
  what does not fit to shared memory. Then its measure is near the size of
  the GPU. Without the rule above, such an engine cannot start again after
  its first measure.
- An engine whose need is more than the total memory of the GPUs never
  starts. `load` fails with `no_room:`, and the message tells the need and
  the total memory. An engine with no known need starts alone.
- The free GPU memory is that of the last sample, less the need of the
  engines that were not ready when the sample began. The memory of an
  engine that stopped after the sample is free.
- On Windows, `nvidia-smi` gives no GPU memory for each process (WDDM).
  Then the host measures the use of an engine by the used GPU memory
  ("Measure of the GPU memory"), and the used GPU memory of the sample
  holds the engines that were ready.
- When the memory is not enough, `load` stops engines until there is room:
  the least recently used engine first. It does not stop an engine with a
  request in flight. The first engine has no protection: an idle first
  engine stops as the other engines do, also when a load holds it. A new engine starts after the
  stopped engines ended, because a process holds its GPU memory until
  then.
- When there is still no room, `load` fails with status 503 and a message
  that starts with `no_room:`. The message tells the need, the free
  memory, and the engines that cannot stop. The engine has the same
  message as its `reason` in the status.
- A request for a model goes to the engine of that model. Requests for
  different engines run at the same time.
- The host keeps an engine that a load started for `hold_seconds` after
  its last request (the default is 900, the maximum is 14400). This
  applies to each engine, also to the first engine. A new load of the
  engine gives it a new hold. Then the engine stops, and its memory is
  free for the other engines again. The first engine starts with the next
  request.
- `release` ends the hold of the load of a model now. The host stops the
  engine at once when no request is in flight. When a request is in
  flight, the request finishes first, and then the engine stops. The
  reason of the engine is `released`. A load that needs the memory can
  also stop the engine. An engine that waits for its model file does not
  start after the download. A new load gives the engine a new hold. An
  engine with no hold does not change. Magi releases a repair engine when
  its role goes back to its home host (`docs/models.md`). Else the hold
  keeps the memory, and the first engine can have no room.
- `idle_stop` applies only to an engine with no hold: an engine that a
  request started with no load. An engine with a hold does not stop for
  `idle_stop`.
- A request for a model of an engine that does not run and that no load
  holds gets status 503 with the type `not_loaded`. With more than one
  engine, a model name that no engine has gets the same answer. A host
  with one engine sends each model name to that engine.
- Each model name (base models and adapter names) must be in one engine
  only, and each engine needs `model` and its own `port`. The host does
  not start with a configuration that breaks this rule.
- The rules of the owner come first. A busy machine starts no engine, and
  `load` on a busy machine fails with status 503 and a message that starts
  with `host_busy:`. When the machine becomes busy, the host refuses new
  requests and stops each engine as soon as no request uses it ("Busy
  rules").

Magi loads a model for a code change that names it (`docs/models.md`,
"Backup model").

## Model downloads

`load` can name the model file of the engine in `file`: an artifact of
the installation with its `sha256` and its `size` in bytes. When the file
is not on the disk, the host gets it from Magi before it starts the
engine.

- The file of an engine is `file` of the engine in the configuration.
  Without it, the file is the file after `-m` or `--model` in `command`.
- When the file is on the disk with the size of the load, the host uses
  it. When the size, or a sha256 that the host knows, is different, `load`
  fails with status 400. The host does not replace a file of its owner.
- The host gets the file with its host token
  (`InferenceReleaseService/get-model-file`), in parts of 8 MiB. Magi
  gives only an artifact with the label `kind` `model-file`. The host
  needs `connect` for this.
- A model file must be in the artifacts first. One artifact keeps at most
  64 MiB (`primitives/artifacts`), and a model file is larger. Put the
  file in parts with `magi admin model-file FILE` (scope `magi:operate`).
  The command puts each 8 MiB of the file as one part
  (`put-model-file-part`). Then it puts the list of the parts with the
  sha256 of the file (`put-model-file`). The command prints the `file` of
  a load: `artifact`, `sha256`, and `size`.
- Magi reads the bytes of a file in parts from the part that has them.
  An answer of `get-model-file` ends at the end of a part, and the host
  asks again from there. A host cannot read a part alone: a part has no
  `kind` `model-file`.
- The host writes the parts to a temporary file in the directory of the
  file (`.<name>.part-*`). Then it checks the size and the sha256, and
  renames the file into place. Only then does it start the engine.
- A wrong sha256 deletes the file. The engine stays `off`, and its
  `reason` has the error.
- The host refuses a download (status 503, `no_disk:`) when the free disk
  of the directory, less the downloads that run, would fall under
  `min_free_disk_mib` (default 10240).
- The status has each download that runs in `downloads`: the path, the
  bytes `done` of the `total`, and the engines that wait for it. The
  engine has the state `starting`.
- Two loads of the same file share one download. A load of a different
  file to the same path while a download runs fails with status 400.
- A load with a file checks the room first: when the engine can never
  fit, `load` fails with `no_room:` before the download. The engine starts
  when the download ends, with the room rules above. Its hold counts from
  the end of the download.
- When the host stops (also for an update), it stops the downloads and
  deletes their temporary files.

## Models

One engine can serve more than one model name: the base model, and the
base model with an adapter (llama-server per-request LoRA). Start the
engine with `--lora FILE --lora-init-without-apply`, and give each adapter
a name in `engine.models`:

```json
"engine": {
  "command": ["llama-server", "-m", "gemma-4-12b.gguf", "--lora", "notetaker-lora-v3.gguf",
    "--lora-init-without-apply", "..."],
  "port": 18091,
  "model": "gemma-4-12b",
  "description": "Gemma 4 12B. General chat, tools, and JSON schemas.",
  "models": {
    "gemma-4-12b-notetaker": {"lora": [{"id": 0, "scale": 1}],
      "description": "Tuned for the note taker (evals/notetaker, lora-v3). Other tasks: not measured."}
  }
}
```

A request for `gemma-4-12b-notetaker` goes to the engine as `gemma-4-12b`
with the `lora` field, and the answer names `gemma-4-12b-notetaker`. A
request for the base model has no adapter. A request with its own `lora`
field gets status 400: use a model name.

## Agents

A host can answer a model name with a command-line coding agent of the
person who owns the host, not with an engine: Claude Code (`claude -p`) or
Codex (`codex exec`), with the sign-in that this person made on the host
(`docs/decisions/0024-agent-models.md`). An agent uses no GPU and needs
no load. It answers also while the machine is busy and while a different
engine runs. Give each agent in `agents`:

```json
"agents": [
  {"model": "claude-opus-5-5-cli", "kind": "claude",
   "command": ["/path/to/claude", "-p", "--model", "claude-opus-5-5", "--effort", "medium",
     "--tools", "", "--output-format", "json", "--json-schema", "{schema_json}",
     "--system-prompt-file", "{system_file}", "--no-session-persistence",
     "--disable-slash-commands", "--strict-mcp-config"],
   "env_files": {"CLAUDE_CODE_OAUTH_TOKEN": "~/.config/magi-inference/claude-token"},
   "max_concurrent": 2, "timeout": "5m",
   "description": "Claude Opus 5.5 through Claude Code. No GPU."},
  {"model": "codex-cli", "kind": "codex",
   "command": ["/path/to/codex", "exec", "-m", "gpt-6.2-astra", "-c", "model_reasoning_effort=\"medium\"",
     "-s", "read-only", "--skip-git-repo-check", "--ephemeral", "--ignore-user-config",
     "--color", "never", "--output-schema", "{schema}", "-o", "{out}", "-"],
   "env": {"CODEX_HOME": "~/.codex"},
   "description": "GPT-6.2 through Codex. No GPU."}
]
```

- For each request the host starts the command one time, in an empty
  directory. The text of the conversation and of the tools goes to it on
  standard input. `{schema}` is a file with the JSON Schema of the answer,
  `{schema_json}` the same schema as text, `{out}` the file of the answer,
  and `{system_file}` a file with the system messages of the request.
  With `{system_file}` in the command, the system messages are not in the
  text.
- `kind` tells where the answer is: `claude` reads `structured_output` of
  the JSON on standard output, `codex` reads the file `{out}`.
- The command gets only `PATH`, `HOME` (an empty directory), `TMPDIR`,
  `env`, and `env_files`. A value of `env_files` is the content of the
  file. `~/` is the home directory of the host. The variables of the host
  do not go to the agent.
- The answer is the content and the tool calls of the assistant. A tool
  call that the request does not give is an error (status 502). A request
  with `response_format` of type `json_schema` gets the JSON of that
  schema as its content. A request with `stream` gets the whole answer in
  one chunk. Sampling fields have no effect.
- `max_concurrent` (default 2) limits the requests at a time. A request
  over the limit gets status 503 with the type `host_busy`, and Magi uses
  the next model. `timeout` (default `5m`) limits one request.
- An agent name must not be a model name of an engine. `status` with
  detail lists the agents in `models`. `load` of an agent changes nothing.

## Decide

`InferenceService/decide` answers typed questions about one state with
probabilities. The engine writes no text: the host reads the probability
of the first token of the answer for each label of the choices
(`evals/decide/README.md`).

| Type | Labels | Answer |
| --- | --- | --- |
| `noul` | `A` (yes), `B` (no) | `yes` or `no` |
| `choice` | `A` to `Z` (2 to 26 choices) | the choice |
| `score` | `0` to `max` (max at most 9) | the number, and `expected` (the mean) |

`temperature` is the calibration of a question for the model. Magi gives
it from the model catalog. The questions go one after the other, so that
the engine reuses the prompt of the state. For this, Gemma 4 needs
`--swa-full` (with `-c 12288 -np 4` on a 16 GB GPU). A model with
recurrent layers (Qwen 3.5) cannot reuse a part of a prompt; each question
reads the full state.

With `"decide": "head"` in `engine`, the engine is a decision model: a
model with a scoring head in place of its language head (a GGUF file of
the training library, served by llama-server on `/v1/systemone`). The host
sends the state and all questions in one call, and the engine gives the
probability of "yes" for each one. Such a model answers only `noul`
questions, only the questions that it was trained on, and it has no chat.
The `question` text of the request is the instruction of the training, so
it must be the same text. The temperature of a question is not used.

The host counts decide as its own work, as a chat request. Do not send
requests straight to the engine: the host then sees a busy GPU and stops
the engine.

## Busy rules

The host takes a sample every 5 seconds. The machine is busy when one of
these is true:

- A process with a listed name runs. The default list has compilers and
  linkers (`cc1`, `cc1plus`, `rustc`, `compile`, `ld`, `ld.lld`, `mold`,
  `javac`) and game processes (`gamescope`, `reaper`, `wineserver`).
- The CPU load is more than `cpu_load` (0.6). On Linux with cgroup v2,
  this is the average CPU use of all CPUs (0 to 1), less the CPU use of
  the ignored units (see below). The average is an exponential moving
  average of the use between two samples. Its time constant is 60 seconds,
  the same as that of the 1-minute load average of the kernel. Thus a short
  peak of use does not make the machine busy. The average starts at the
  first difference between two samples. The first sample gives 0. On
  Linux without cgroup v2, this is the 1-minute load average per CPU. On
  Windows, it is the CPU use (0 to 1) since the last sample.
- The GPU use is more than `gpu_util` percent (40) while no engine
  answers a request.
- No engine runs, and the free GPU memory is less than `need_mib` of
  `rules` (7000). This is not `need_mib` of an engine.
- Without `nvidia-smi` the host does not know the free GPU memory. Then
  each engine runs alone ("More than one engine").

The busy rules protect the work of the owner of the machine. The work of
Magi on the same machine is not the work of the owner. An example is a
Magi runner: its check steps compile code. On Linux, `ignore_units` gives
the names or glob patterns of the systemd units of this work. The default
is `["magi-runner@*.service"]`. An empty list turns this off:

- The process rule does not count a process in the cgroup of an ignored
  unit, or in a cgroup below it. The host reads the cgroup of each
  process in `/proc/<pid>/cgroup`. A process of the owner with a listed
  name still makes the machine busy.
- With cgroup v2, the CPU rule subtracts the CPU use of the ignored units.
  The host reads `usage_usec` in `cpu.stat` of the root cgroup and of the
  cgroup of each ignored unit, and the uptime in `/proc/uptime`. It uses
  the difference between two samples, and then the average of these
  differences. The load average has the work of
  all cgroups together, and the host cannot split it. Thus with cgroup v2
  the CPU rule uses the CPU use and not the load average.
- Without cgroup v2 (no `usage_usec` in `/sys/fs/cgroup/cpu.stat`), the
  CPU rule does not change: it counts the work of the ignored units.
- The GPU rules do not change.

On Windows and macOS, `ignore_units` does nothing, and the busy rules do
not change.

On Windows, the process names are the image names in lower case, without
`.exe`. The default list is `cl`, `link`, `rustc`, `compile`, `javac`,
`msbuild`, `vrserver`, and `vrcompositor` (SteamVR). Most games show as GPU
use.

When the machine becomes busy, the host refuses each new request to an
engine with `host_busy`, also when the engine runs. The status has the
state `busy` and the reason at once. The requests in flight finish. The
host stops each engine as soon as no request uses it. This gives the GPU
back. The machine must then be quiet
for `quiet_for` (60 s) before the host starts an engine again.

GPU values come from `nvidia-smi`. Without it, the GPU rules do not apply.

## Configuration

One JSON file, given with `-config` or `MAGI_INFERENCE_CONFIG`:

```json
{
  "listen": "0.0.0.0:8095",
  "auth_keys": ["/path/to/issuer-public.json"],
  "engine": {
    "command": ["/path/to/llama-server", "-m", "/path/to/model.gguf", "--jinja",
      "--reasoning-budget", "0", "-ngl", "99", "--host", "127.0.0.1", "--port", "18091"],
    "port": 18091,
    "model": "model-name"
  },
  "idle_stop": "15m",
  "start_wait": "10s",
  "engine_log": "/path/to/engine.log",
  "model_dirs": ["/path/to/models"],
  "state_dir": "/path/to/state",
  "rules": {"cpu_load": 0.6, "gpu_util": 40, "need_mib": 7000, "quiet_for": "60s",
            "processes": ["cc1plus", "rustc", "gamescope"]},
  "ignore_units": ["magi-runner@*.service"]
}
```

- `engine.command` must serve the OpenAI API and `GET /health` on
  `127.0.0.1:<port>`. The host starts it in its own process group and
  stops the group.
- `start_wait` is how long a request waits for a cold engine. With `0s`
  (the default), the host refuses at once with `warming`. Set it to a little
  more than the start time of the engine, also when the caller has another
  provider. A 9B model on one GPU starts in about 2 s, and a hosted
  provider can take 8 to 10 s to answer. Thus a short wait gives a faster
  reply than the fallback.
- `idle_stop` (default `15m`) is the time without requests after which
  an engine with no hold stops. An engine that a load holds stops when
  its hold ends ("More than one engine").
- `rules` replaces all default rules when it is given.
- `ignore_units` (default `["magi-runner@*.service"]`) are the systemd
  units of the work of Magi on the machine. On Linux, the busy rules do
  not count their processes and their CPU use ("Busy rules"). A bad glob
  pattern stops the start of the host with an error.
- `need_mib` of an engine, `gpu_margin_mib`: the GPU memory of each engine
  ("More than one engine").
- `file` of an engine, `min_free_disk_mib`: the model file of a download
  and the free disk that it must leave ("Model downloads").
- `model_dirs` are more directories with model files ("Model files").
- `state_dir` is a directory that the host can write. The cache of the
  model file hashes is there ("Model files"), and the releases of the
  host are in `state_dir/host` ("Updates"). Without `state_dir`, the host
  uses the directory of `connect.token_file`, or of
  `connect.credential_file` ("Connect out").

## Run as a user service

Install the supervised form with `tools/install-inference.sh --service`
("Updates"). The script installs `deploy/inference/magi-inference.service`
as a systemd user service on Linux, and
`deploy/inference/magi-inference.plist` as a launchd agent on macOS. The
service runs `~/.local/bin/magi-inference supervise -config
~/.config/magi-inference/config.json`.

Open the listen port in the firewall only for the networks of the callers.

## Connect out

A user machine connects only out. With `connect`, the host opens
connections to Magi and serves the same API on them (`lib/revconn`). Then
the machine needs no open port.

```json
"connect": {
  "url": "https://magi.example.com/inference/connect",
  "token_file": "/path/to/host-token",
  "idle": 2
}
```

- The token has the subject `inference:<name>` and the scope
  `inference:host`:
  `identity mint -subject inference:<name> -scopes inference:host -ttl 720h -out <file>`.
  The host reads the file for each connection.
- The host renews the token before it expires (`primitives/identity`,
  "Machine tokens") and replaces the file. The account of the host must
  be able to write the directory of the file. `"no_renew": true` turns
  this off.
- The host can get its tokens from linkchain in place of `token_file`
  (`lib/authn/README.md`, "Own tokens"):

  ```json
  "connect": {
    "url": "https://magi.example.com/inference/connect",
    "linkchain_url": "https://linkchain.example.com",
    "credential_file": "/path/to/credential"
  }
  ```

  - `linkchain_url` is the public URL of linkchain. The host is outside
    the cluster, and it connects out to linkchain.
  - `credential_file` has the machine credential of `inference:<name>`
    from the operation `mint` of linkchain. Map a role of the subject to
    the scope `inference:host` in the audience `magi` of linkchain.
  - The host renews the credential at 2/3 of its life and writes the new
    credential to the file (mode 600). The account of the host must be
    able to write the directory of the file.
  - The host sends a token of the audience `magi` to Magi. linkchain
    renews the token before it expires.
  - Set `linkchain_url` and `credential_file` together. With them, the
    host does not read `token_file`. One of the two values alone is an
    error, and the host does not start.
  - To move a host that has a magi1 token to linkchain, do these steps:
    1. Copy the token file of the host to the credential file. Give the
       copy mode 600: `install -m 600 host-token credential`.
    2. Add `linkchain_url` and `credential_file` to `connect`. Keep
       `token_file` as it is.
    3. Restart the host. At the first start, the host sends the magi1
       token to linkchain (the legacy renewal) and writes the linkchain
       credential to the credential file. linkchain must know
       `inference:<name>` from the import of Magi.
    4. To roll back, remove `linkchain_url` and `credential_file`. The
       host then uses `token_file` again.
    5. Remove `token_file` from `connect` only when the move is done.
- The host keeps `idle` (2) idle connections. Each connection carries one
  request. Magi closes an idle connection after 4 minutes, and the host
  opens a new one. When Magi is not available, the host tries again after
  1 s, then up to each 30 s.
- With `connect` and no `listen`, the host does not listen.
- Magi still sends its `inference:use` token with each request, and the
  host checks it as before.
- In Magi, the root of the host is `http://<name>.revconn`. The static
  chain of the environment names it (`PERSONA_LOCAL_URL` in
  `deploy/render.py`); the models of the catalog do not, because Magi
  selects the host of each request (`docs/models.md`, "Placement"). When
  the host has no connection in the last minute, Magi does not use it.

## Windows

The host runs as a Windows service. Windows starts it when the machine
starts, also when no person logs in, and starts it again after a failure.
The service runs the supervisor ("Updates"):
`C:\magi\bin\magi-inference.exe supervise`. The supervisor runs the
current release from `C:\magi\state\host\releases\<version>\`. An
update writes a new release directory. It never replaces a program file
that runs. On Windows, `current` is a file with the version, because a
link needs a privilege.

- Package: on a development machine, run
  `cd magi && go run ./cmd/runner-package -program inference -platforms windows/amd64 -src .. -out DIR`.
  The package `magi-inference-windows-amd64.tar.gz` has
  `magi-inference.exe`. Windows 10 and later have `tar.exe`.
- The engine: a llama.cpp release for Windows with CUDA
  (`llama-<build>-bin-win-cuda-<version>-x64.zip` and the `cudart-*` zip in
  one folder).
- `nvidia-smi` comes with the NVIDIA driver. It gives the used memory of
  each GPU, but not the memory of each process (`[N/A]`): the host
  measures an engine by the used memory of the GPUs ("Measure of the GPU
  memory").
- The free disk of a download comes from `GetDiskFreeSpaceExW`: the bytes
  that the service account can write.
- The host stops the engine with `taskkill /T /F`. The supervisor stops
  the host: it closes the standard input of the host, because Windows has
  no stop signal for a program with no console. After 30 seconds it ends
  the host and the engine with `taskkill /T /F`.
- `-log <file>` writes the log to a file. A service has no standard output.
  The supervisor and the host write to the same file.

First write the configuration in `C:\magi\config\config.json`. Set
`"state_dir": "C:\\magi\\state"` and `"token_file":
"C:\\magi\\state\\host-token"` in `connect`. Then install, in
PowerShell as Administrator, with the package in `C:\magi\pkg.tar.gz` and
its version in `$v` (the first 12 characters of the commit):

```powershell
New-Item -ItemType Directory C:\magi\bin, C:\magi\config, C:\magi\logs, C:\magi\state -Force
tar.exe -xzf C:\magi\pkg.tar.gz -C C:\magi\bin magi-inference.exe
sc.exe create magi-inference binPath= "C:\magi\bin\magi-inference.exe supervise -config C:\magi\config\config.json -log C:\magi\logs\host.log" start= auto obj= "NT SERVICE\magi-inference"
sc.exe failure magi-inference reset= 86400 actions= restart/5000/restart/30000/restart/60000
icacls C:\magi /grant "NT SERVICE\magi-inference:(OI)(CI)RX"
icacls C:\magi\logs /grant "NT SERVICE\magi-inference:(OI)(CI)M"
# The token and the releases: only the service and Administrators, and the
# service can replace them.
icacls C:\magi\state /inheritance:r /grant:r "NT SERVICE\magi-inference:(OI)(CI)M" "Administrators:(OI)(CI)F" "SYSTEM:(OI)(CI)F"
C:\magi\bin\magi-inference.exe install -config C:\magi\config\config.json -version $v C:\magi\pkg.tar.gz
icacls C:\magi\state /grant "NT SERVICE\magi-inference:(OI)(CI)M" /T
sc.exe start magi-inference
```

Put the token in `C:\magi\state\host-token` before the start.

`NT SERVICE\magi-inference` is a virtual account: it has no password and
only the rights of the folders above. It can change its releases in
`C:\magi\state\host`. That is necessary for an update, but it also lets
the host change its own program. `start= auto` starts the service when
Windows starts, before a person logs in. Until the network is up, the host
tries again to connect (see "Connect out"). With `delayed-auto`, the
service started 2 minutes and 17 seconds after Windows (measured).

## Updates

An inference host updates itself to the inference host release of Magi,
in the same way as a runner (`magi/README.md`, "Runner updates";
`lib/selfupdate`). The host needs `connect` (Magi gives the releases) and a
supervisor (`magi-inference supervise`).

The releases are in `<state>/host`, where `<state>` is `state_dir`, else
the directory of `connect.token_file`:

| File | Content |
| --- | --- |
| `releases/<version>/` | The program of one release (`magi-inference`, `magi-inference.exe` on Windows) and `VERSION` |
| `current` | The release that the supervisor runs: a link to `releases/<version>`, or on Windows a file with the version |
| `trial` | The update that is not healthy yet |
| `update-error` | Why the last update failed |

1. A merged change that touches the inference host program
   (`primitives/inference`, `contracts/inference.csil`, a module of `lib/`
   that the host uses, or the client of `primitives/identity`) builds the
   packages for `linux/amd64`, `linux/arm64`, `darwin/arm64`, and
   `windows/amd64` in the merge step. After the change is published, the
   step `rollout` makes them the inference host release.
2. The host says hello to Magi (`InferenceReleaseService/hello`) when it
   connects, and each 5 minutes. Magi answers with the release, when the
   host runs a different one.
3. The host downloads the package of its platform with its host token,
   checks the SHA-256 digest, unpacks it in `releases/<version>`, and runs
   `magi-inference selftest -config FILE` of the new release. The self-test
   reads and checks the configuration and the issuer keys (`auth_keys`).
4. The host waits until no request is in flight. Then it refuses new
   requests with the type `warming`, and Magi uses a different provider.
   When requests are in flight all the time for 10 minutes, the host
   refuses new requests at once and waits for the requests in flight.
5. The host writes the trial, points `current` at the new release, stops
   its engine, and ends. The supervisor starts the new release.
6. The new release starts its engine again. It does not adopt the engine
   of the old release, because it cannot know that the process on the
   port is an engine that it can stop. A model loads in seconds to a
   minute. The next request or load starts it.
7. The new release must say hello to Magi in 3 minutes, and must not exit
   two times before that. Otherwise the supervisor points `current` back
   at the old release and writes the error. The old release sends the
   error in its hello, and Magi does not offer that release to the host
   again. A failed digest, unpack, or self-test also gives an error; a
   failed download does not, and the next hello tries again.

The status of the host has `version` and `update_error`. The admin report
shows them for each host, and the release that the hosts must run
(`magi admin hosts`, or Admin, then Inference hosts in the web app). A host
with no version runs a program from before the updates.

The supervisor itself changes only when a person installs it again
(`tools/install-inference.sh`, or the Windows steps above). A host that
runs without the supervisor reports its version, and it writes a warning
to its log when a new release is there. It does not update.

### Move a host to the supervised form

Do these steps one time on each host that runs the program that a person
installed by hand.

Linux or macOS, from a checkout of the repository:

1. Make sure that the configuration has `connect`, and `state_dir` or
   `connect.token_file`.
2. Stop the old service: `systemctl --user stop magi-inference` on Linux.
   On macOS, unload the launchd job that runs the host now
   (`launchctl bootout` with its label).
3. Run `tools/install-inference.sh --service` on the host, or
   `tools/install-inference.sh --ssh USER@HOST --service` from a different
   machine. Use `--config FILE` when the configuration is not in
   `~/.config/magi-inference/config.json`. The script replaces
   `~/.local/bin/magi-inference` with the launcher, installs the first
   release, and starts the service with `supervise`.
4. Run `magi admin hosts`. The host shows its version.

Windows, in PowerShell as Administrator:

1. Make the package for `windows/amd64` and copy it to the host ("Windows").
2. Stop the service: `sc.exe stop magi-inference`.
3. Replace `C:\magi\bin\magi-inference.exe` with the program of the
   package, and install the first release with
   `C:\magi\bin\magi-inference.exe install ...` ("Windows").
4. Give the service the supervisor:
   `sc.exe config magi-inference binPath= "C:\magi\bin\magi-inference.exe supervise -config C:\magi\config\config.json -log C:\magi\logs\host.log"`.
5. Give the service the right to change its releases:
   `icacls C:\magi\state /grant "NT SERVICE\magi-inference:(OI)(CI)M" /T`.
6. Start the service: `sc.exe start magi-inference`. Then run
   `magi admin hosts`.

## Use from Magi

Put each model in the model catalog (`primitives/models`) one time, with
no host: `inference`, the model name of the engine in `endpoint.model`,
and `key_ref` `inference` (`docs/models.md`, "Models of the inference
hosts"). Magi selects the models of each task from the catalog, and the
host of each request from the status reports of the hosts. Give a model
the host in `inference.host` only when it can run on that host only, for
example an agent.

Without a catalog default for a task, Magi uses `MAGI_PERSONA_MODELS` and
`MAGI_LIBRARIAN_MODELS`: lists of endpoints in order of preference (see
`deploy/render.py`, `PERSONA_LOCAL_URL`). Magi tries the host one time and
then uses the next endpoint.

## Tests

`go test ./...` uses the test binary as a fake engine, a fake sampler, and
a fake `nvidia-smi`.
The tests of downloads use a fake release service of Magi on the real
HTTP transport.
The tests of `update` use a fake release service of Magi on the real HTTP
transport, and shell scripts as releases (not on Windows).
