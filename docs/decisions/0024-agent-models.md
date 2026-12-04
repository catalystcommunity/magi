# 0024 A coding agent can answer text conversations

Status: accepted

## Decision

An inference host can answer a model name with a command-line coding
agent of the person who owns the host (Claude Code, Codex), not with a
local engine. Then the persona turns continue when no local model is
free. Together with the outside worker of a code change (record 0023),
the text work of Magi needs no local model.

- The host configuration has `agents`. Each agent is a model name, a
  command, and the kind of its answer (`claude` or `codex`). For each
  request the host starts the command one time, in an empty directory,
  with only the variables of the agent. The sign-in comes from a file
  (`env_files`) or from the directory of the agent (`CODEX_HOME`). The
  host does not keep it or send it to Magi.
- The host gives the conversation and the tools to the agent as one text,
  and reads the answer as JSON that agrees with a schema: the content and
  the tool calls. A tool call that the request does not give is an error.
  A request with a JSON Schema gets an answer of that schema.
- An agent uses no GPU and needs no load. It answers also while the
  machine is busy and while a different engine runs. A limit of requests
  at a time protects the subscription of the person: a request over the
  limit gets `host_busy`, and Magi uses the next model of the chain.
- In the catalog, an agent model has the tag `agent`, not `hosted`: it
  costs no money for each token. The persona turns (`persona-turn`,
  `persona.engineering`) name the Claude agent first, then the local
  models. The background tasks of a turn keep the local model first and
  get the agent as a fallback.
- The Codex agent gets no route. A persona conversation has private data
  of the household, and the person permits Codex only for public
  repositories. An operator can name it for one request.
- Speech to text, text to speech, and the decision models stay local. No
  agent does the same work. These models are small and can run on the
  processor when no GPU is free.

## Reason

The GPUs of the household run model evals for a day at a time. While an
eval runs, the persona turns either wait for the GPU or take it from the
eval. With an agent, the conversations continue and the eval measures
the local model with no other load. An unchanged binary of the agent with
the sign-in of the person does the work, so Magi brokers no credential.

## Done when

- `primitives/inference` serves agents, with tests through the HTTP
  transport and a fake agent command. Done.
- The dev installation answers a persona turn and a turn of Archimedes
  with the Claude agent while the evals use the GPU. Not done.
- The turn verdict (record 0006) of the persona turn with the Claude agent
  against the local model passes. Not done.
