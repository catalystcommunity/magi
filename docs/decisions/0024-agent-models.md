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
  costs no money for each token. The background tasks of a turn keep the
  local model first and get the agent as a fallback.
- The persona turns prefer the local models. The Claude agent for a
  persona turn is a choice of a person, not a global switch (decision of
  the owner, 2026-12-13): "for Persona turns local should be preferred
  but I can set persona's to use a specific model and provider and
  thinking level if I want to override that, and that should apply only
  for myself, not other users of the same persona, unless an admin sets
  it." A person chooses a catalog model and a thinking level for the
  turns of a persona for themselves. An admin can choose for all users of
  a persona. A turn uses the choice of the person, then the choice of the
  admin, then the default selection with the local models first
  (`docs/models.md`, "Model choice for a persona").
- The Codex agent gets no route. A persona conversation has private data
  of the household, and the person permits Codex only for public
  repositories. An operator can name it for one request. When it is
  enabled in the catalog, a person can choose it for their own turns of a
  persona, and an admin for all users: that choice sends those
  conversations to Codex.
- Speech to text, text to speech, and the decision models stay local. No
  agent does the same work. These models are small and can run on the
  processor when no GPU is free.

## Reason

The owner decided that the local models come first for persona turns,
and that a person changes the model only for their own turns. Thus one
person who wants the agent does not change the turns of the other people
of the same persona.

The GPUs of the household run model evals for a day at a time. While an
eval runs, the persona turns either wait for the GPU or take it from the
eval. With an agent, the conversations continue and the eval measures
the local model with no other load. An unchanged binary of the agent with
the sign-in of the person does the work, so Magi brokers no credential.

## Done when

- `primitives/inference` serves agents, with tests through the HTTP
  transport and a fake agent command. Done.
- A person can choose the Claude agent, or a different catalog model, for
  the turns of a persona. Only the turns of that person use it, and a
  chosen model that does not answer gives the turn to the next selection
  (`TestPersonaModelTurn` in `magi/compose`). Done.
- The dev installation answers the turns of a person who chose the Claude
  agent with the agent while the evals use the GPU. Not done.
