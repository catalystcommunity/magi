# inference

The inference primitive runs a model engine on a machine that also does
other work, such as a desktop. It starts the engine when a request comes,
and stops it after an idle time. With `keep_warm`, it starts the engine
before the first request and keeps it loaded. When the machine is busy with other work,
it refuses new work, so that callers use a different provider.

The host is a plain process. It runs in the same way on a host and in a VM.
It does not need Kubernetes.

Contract: `contracts/inference.csil`, service `InferenceService`.

## API

| Request | Result |
| --- | --- |
| `POST /v1/chat/completions` | OpenAI Chat Completions, forwarded to the engine |
| `GET /v1/models` | The model names of the host, with their descriptions ("Models") |
| `InferenceService/status` | State, reason, model, requests in flight; with `detail`, the report for a placement |
| `InferenceService/decide` | Probabilities for typed questions about a state ("Decide") |
| `InferenceService/warm` | Starts the engine if the machine is not busy. It does not wait. |
| `InferenceService/load` | Makes the engine of a model the engine of the host ("More than one engine"). It does not wait. |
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
| `not_loaded` | The model is a model of an engine that the host does not run now. Load it, or use a different model. |

States: `off`, `starting`, `ready`, `busy`.

## Report for a placement

`status` with `detail` adds the facts that Magi needs to place models
(`docs/decisions/0016-placement.md`): each GPU of the machine with its
total and used memory, the GPU memory of the engine, and the model names
that the engine serves. NVIDIA GPUs come from `nvidia-smi`. On Linux, AMD
and Intel GPUs come from `/sys/class/drm`. A value that the host cannot
read is absent. The busy rules use the first NVIDIA GPU only.

A host with more than one engine also reports `loadable`: the base model
of each engine. While an engine that is not the first one is loaded,
`hold_until_ms` tells when the host goes back to its first engine.

The status with detail also has `model_files` ("Model files").

An admin reads the reports of all hosts in Magi: `magi admin hosts`, or
Admin, then Inference hosts, in the web app (`admin-inference-hosts`).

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

A GPU that holds one large model can serve a second model, but not at the
same time. Give the host each engine: `engine` is the first engine, and
`engines` is a list of more engines with the same fields.

```json
"engine": {"command": ["llama-server", "-m", "usual.gguf", "--port", "18091", "..."], "port": 18091, "model": "usual"},
"engines": [
  {"command": ["llama-server", "-m", "careful.gguf", "--port", "18092", "..."], "port": 18092, "model": "careful"}
]
```

- The host runs one engine at a time. It runs the first engine until a
  load.
- `InferenceService/load` with `model` makes the engine of that model the
  engine of the host. Requests in flight get their answers from the old
  engine. Then the old engine stops, and the new engine starts after the
  old process ended, because the old process holds the GPU memory until
  then. `load` does not wait: `status` has the state `starting` until the
  new engine is ready.
- The host keeps a loaded engine for `hold_seconds` after its last request
  (the default is 900, the maximum is 14400). Then it goes back to its
  first engine. Thus a caller that stops does not leave the host on the
  wrong model. With `keep_warm`, the first engine starts at once; else it
  starts with the next request.
- A load of a model of the first engine ends the hold at once.
- A chat request does not change the engine. A request for a model of an
  engine that is not loaded gets status 503 with the type `not_loaded`.
  With more than one engine, a model name that no engine has gets the same
  answer. A host with one engine sends each model name to that engine.
- Each model name (base models and adapter names) must be in one engine
  only, and each engine needs `model`. The host does not start with a
  configuration that breaks this rule.
- The busy rules apply to each engine: a busy machine starts no engine, and
  a load on a busy machine leaves the state `busy`.

Magi loads a model for a code change that names it (`docs/models.md`,
"Backup model").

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
- The CPU load is more than `cpu_load` (0.6). On Linux, this is the
  1-minute load average per CPU. On Windows, it is the CPU use (0 to 1)
  since the last sample.
- The GPU use is more than `gpu_util` percent (40) while the engine does
  not answer a request.
- The engine does not run, and the free GPU memory is less than `need_mib`
  (7000).

On Windows, the process names are the image names in lower case, without
`.exe`. The default list is `cl`, `link`, `rustc`, `compile`, `javac`,
`msbuild`, `vrserver`, and `vrcompositor` (SteamVR). Most games show as GPU
use.

When the machine becomes busy, the host stops the engine as soon as no
request uses it. This gives the GPU back. The machine must then be quiet
for `quiet_for` (60 s) before the host starts the engine again.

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
  "keep_warm": true,
  "start_wait": "10s",
  "engine_log": "/path/to/engine.log",
  "model_dirs": ["/path/to/models"],
  "state_dir": "/path/to/state",
  "rules": {"cpu_load": 0.6, "gpu_util": 40, "need_mib": 7000, "quiet_for": "60s",
            "processes": ["cc1plus", "rustc", "gamescope"]}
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
- `keep_warm`: the host starts the engine when the host starts, and each
  time the machine becomes quiet. It does not stop the engine for idle time
  (it ignores `idle_stop`). The busy rules still apply: when the machine is
  busy, the host stops the engine and gives the GPU back. Use this on the
  host of the model that Magi uses most, so that a reply does not wait for
  the model to load. If the engine fails, the host waits 1 minute before
  it starts the engine again.
- `rules` replaces all default rules when it is given.
- `model_dirs` are more directories with model files ("Model files").
- `state_dir` is a directory that the host can write. The cache of the
  model file hashes is there ("Model files").

## Run as a user service

```ini
# ~/.config/systemd/user/magi-inference.service
[Unit]
Description=Magi inference host
After=network-online.target

[Service]
ExecStart=%h/.local/bin/magi-inference -config %h/.config/magi-inference/config.json
Restart=on-failure
Nice=5

[Install]
WantedBy=default.target
```

Then `systemctl --user enable --now magi-inference`. Open the listen port
in the firewall only for the networks of the callers.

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
  `identity mint -subject inference:<name> -scopes inference:host -ttl 8760h -out <file>`.
  The host reads the file for each connection.
- The host renews the token before it expires (`primitives/identity`,
  "Machine tokens") and replaces the file. The account of the host must
  be able to write the directory of the file. `"no_renew": true` turns
  this off.
- The host keeps `idle` (2) idle connections. Each connection carries one
  request. Magi closes an idle connection after 4 minutes, and the host
  opens a new one. When Magi is not available, the host tries again after
  1 s, then up to each 30 s.
- With `connect` and no `listen`, the host does not listen.
- Magi still sends its `inference:use` token with each request, and the
  host checks it as before.
- In Magi, the endpoint of the host is `http://<name>.revconn/v1`
  (`PERSONA_LOCAL_URL` in `deploy/render.py`). When the host has no
  connection in the last minute, Magi uses the next endpoint at once.

## Windows

The host runs as a Windows service. Windows starts it when the machine
starts, also when no person logs in, and starts it again after a failure.

- Build: `GOOS=windows GOARCH=amd64 go build -o magi-inference.exe ./cmd/magi-inference`.
- The engine: a llama.cpp release for Windows with CUDA
  (`llama-<build>-bin-win-cuda-<version>-x64.zip` and the `cudart-*` zip in
  one folder).
- `nvidia-smi` comes with the NVIDIA driver.
- The host stops the engine with `taskkill /T /F`.
- `-log <file>` writes the log to a file. A service has no standard output.

Install, in PowerShell as Administrator:

```powershell
sc.exe create magi-inference binPath= "C:\magi\bin\magi-inference.exe -config C:\magi\config\config.json -log C:\magi\logs\host.log" start= auto obj= "NT SERVICE\magi-inference"
sc.exe failure magi-inference reset= 86400 actions= restart/5000/restart/30000/restart/60000
icacls C:\magi /grant "NT SERVICE\magi-inference:(OI)(CI)RX"
icacls C:\magi\logs /grant "NT SERVICE\magi-inference:(OI)(CI)M"
# The token: only the service and Administrators, and the service can replace it.
New-Item -ItemType Directory C:\magi\state
icacls C:\magi\state /inheritance:r /grant:r "NT SERVICE\magi-inference:(OI)(CI)M" "Administrators:(OI)(CI)F" "SYSTEM:(OI)(CI)F"
sc.exe start magi-inference
```

Put the token in `C:\magi\state\host-token` (`connect.token_file`).

`NT SERVICE\magi-inference` is a virtual account: it has no password and
only the rights of the folders above. `start= auto` starts the service
when Windows starts, before a person logs in. Until the network is up, the
host tries again to connect (see "Connect out"). With `delayed-auto`, the
service started 2 minutes and 17 seconds after Windows (measured).

## Use from Magi

Put each model name of the host in the model catalog
(`primitives/models`), with the endpoint `http://<name>.revconn/v1` for a
host that connects out, and `key_ref` `inference`. Magi selects the models
of each task from the catalog (`docs/models.md`).

Without a catalog default for a task, Magi uses `MAGI_PERSONA_MODELS` and
`MAGI_LIBRARIAN_MODELS`: lists of endpoints in order of preference (see
`deploy/render.py`, `PERSONA_LOCAL_URL`). Magi tries the host one time and
then uses the next endpoint.

## Tests

`go test ./...` uses the test binary as a fake engine and a fake sampler.
