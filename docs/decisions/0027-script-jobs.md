# 0027 Script jobs: Magi runs scripts with no model

Status: accepted

## Decision

The owner decided this on 2026-12-14.

Magi runs a task that runs a script or a tarball in a task VM. The task
has no harness and no model. An example is a redeploy script of a
project. A model never decides the result.

### Storage

A job bundle is one of these:

- an artifact: a content-addressed tarball;
- a path in a repository at a commit.

A job definition names:

- the bundle;
- the entry command and its arguments;
- the image;
- the timeout;
- the egress destinations that the job can reach;
- the secret bindings;
- the success checks;
- who can run the job;
- the triggers: manual, schedule, or event.

A new bundle is a new version. A person approves a version before it
runs with secrets.

### Secrets

The VM gets only placeholders. The egress proxy changes a placeholder to
the real secret for a bound destination only (`docs/egress-proxy.md`).

- Kubernetes access goes through a kubeconfig with a service-account
  token of a scoped RBAC role. Thus the token is a placeholder. Do not
  use client certificates.
- A job that writes a Kubernetes secret uses `stringData`. Thus the proxy
  can change the placeholder in the body.

Magi does not support revealed secrets: a real secret value inside the
VM. Reason: the scripts of the owner do not need them. One script did
need them: a redeploy of a CI system that decrypts its own secrets
locally and gives a private SSH key to a deploy job. A redeploy from the
release pipeline of that system will replace that script.

Magi does not support SSH now: a script that deploys with `ssh` or
`scp`. A later option is an ssh-agent on the runner that signs for the
job over vsock. With it, the key never goes into the VM.

### Result

Code decides pass or fail, in this order:

1. The exit code of the entry command.
2. The success checks of the definition. A check is an HTTP probe that
   must return a given status, or a command whose output must match a
   given pattern.

The full log is an artifact. A model can write a summary of the log. The
model does not decide the result.

## Reason

Many jobs of the owner are scripts with a known correct result, for
example a redeploy. Code decides everything that has a correct answer,
so a model must not run or judge these jobs. The placeholders keep each
secret out of the VM, as for other tasks.

## Done when

- A job definition runs a script with a placeholder secret through the
  proxy and a success check.
- A failed success check fails the task.
