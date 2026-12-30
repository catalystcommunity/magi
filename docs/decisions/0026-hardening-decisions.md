# 0026 Security decisions for the hardening work

Status: accepted

## Decision

The owner decided this on 2026-12-13, after the review of GitHub PR 21.
Each decision below has the rule, the reason, and the state.

### 1. Token revocation

Magi has no revocation list. Short lifetimes and `stop-machine` stop a
token. A minted token for a machine (subjects `inference:*` and
`runner:*`) lives at most 30 days. This is the same as `MachineTokenTTL`.

Reason: A list must be checked by each service and kept current. A
machine renews its own token, so a short lifetime costs nothing.

State: the mint limits are done in commit 5705805. The 30-day limit for
machine subjects is done in commit 36e6bf4. The magi1 tokens, `identity
mint`, and `stop-machine` are removed (`lib/authn/README.md`, "Removal of
the magi1 tokens"). Linkchain issues the tokens now, and its lifetimes
and `stop-subject` apply. The rule stays: Magi has no revocation list.

### 2. Strong scopes

A minted token with a strong scope lives at most 7 days. A scope is
strong when it ends in `:admin` or `:operate`, or when it contains `*`.
Other minted tokens live at most 365 days, as now. A token for a service
(subject `service:*`) is exempt from the 7-day limit and lives at most
365 days. A service cannot renew its own token now, and a weekly mint by
hand is a risk of its own.

Reason: A stolen token with a strong scope can do the most damage. A
short lifetime limits the time that a thief can use it.

Magi does not tie service identity to Kubernetes (no workload identity
with ServiceAccount tokens): Magi must run without Kubernetes. A
stronger way for services can come later.

State: the mint limits and the flag for a wildcard scope are done in
commit 5705805. The 7-day limit and the exemption for `service:*` are
done in commit 36e6bf4. `identity mint` is removed with the magi1 tokens.
Linkchain mints the tokens and the credentials now, with its own limits.

### 3. Error text

The text of an unknown error is "internal error", as now. Fix each call
site that puts raw upstream text in a 5xx answer, for example in
`primitives/execution/server`. `lib/rpc` does not mask each 5xx.

Reason: Raw upstream text can show internal names and values. Placement
and health need their reasons, such as `no_disk:` and `no_source:`, so
a mask of each 5xx breaks them.

State: done in commit 5705805 (no reason in `/healthz`) and commit
c936a60 (the call sites).

### 4. Knowledge trust

Untrusted text can go into the knowledge graph as an untrusted record.
Untrusted text is text from web pages, from mail, and from other
people. Prompts do not show an untrusted record until the person
promotes it. The person promotes each record alone. Existing records
are trusted (`own`). This decision replaces review lesson rl-0011.

Reason: The person wants to keep useful facts from these sources. A
record that no prompt shows cannot give instructions to a persona.

State: done in this commit. Each knowledge record has the trust `own`
or `untrusted`; the records from before are `own`. A write with
`"trust": "untrusted"` in its origin makes only untrusted records. The
prompt context leaves them out, and `recall` shows them quoted. Only the
person promotes a record: `change-knowledge` with the operation
`promote` and a user token, or a held call of a persona that the person
confirms. An undo of a promote makes the record untrusted again
(`docs/knowledge.md`, "Trust"). rl-0011 in
`magi/compose/baseknowledge/review-lessons.md` and step 5 of
`docs/prompt-injection.md` tell the new rule.

### 5. Undo

A persona can propose an undo of an earlier action. The person confirms
the undo as in decision 7.

Reason: An undo is an action too. The same confirmation keeps the
control with the person.

State: done in this commit for knowledge changes. The persona tool
`change_knowledge` has the operation `undo`. The tool gate holds each
undo as a held call, also in a turn that read no text of others. The
person confirms it with the button in the app (`docs/knowledge.md`,
"Audit and undo").

### 6. Held tools

After a turn reads untrusted text, these tools wait for the person:

- `remember`, `change_knowledge`, `start_code_change`, and
  `start_task_queue`;
- each tool that sends text to other people or other systems:
  `send_notice`, events with guests, and Longhouse tasks.

Reason: Untrusted text can contain instructions. These tools keep text
or send it out, so a person must see each call first.

State: done in commit cc5fce4.

Changed (owner decision of 2026-12-30): the gate never holds
`investigate`. This rule applies in each turn, also in a turn that text
of others marked. O6 does not apply to `investigate`. This decision
replaces the exception of 2026-12-29. That exception let `investigate`
run only in a turn whose only marks came from an investigation answer.

Reason: `investigate` only reads a repository. Its task environment has
no secrets, for example no GitHub token
(`magi/compose/investigation.go`). All network traffic of that
environment goes through the egress proxy, with its policy and its
reviews (`docs/egress-proxy.md`). The proxy is the control. A
confirmation of the person adds no protection.

State: done in `toolRules` (`magi/compose/toolgate.go`). The rule of
`investigate` has `held: holdNever`.

### 7. Confirmation

The person confirms a held call with a button in the web app or in the
Android app. The button sends a signed request with the id of the held
call. Text in the conversation cannot confirm a call. In a voice turn,
the persona tells the person to confirm in the app.

Reason: Untrusted text can write "yes" into the conversation. Only a
signed request from the app of the person proves the intent of the
person.

State: done in commit cc5fce4 (the person confirms a held call in the web
app or the Android app).

### 8. Limits for each person

Magi has no limits for each person now. The loop limit of events and
the limit of investigations stay. Add quotas later, when the queue
model knows what is important for each use.

Reason: Today Magi serves a local group. The people of the group solve
conflicts of use between themselves.

State: no change is necessary now.

### 9. Sandbox network

A task sandbox with no proxy route fails closed. A runner can opt in to
the host network with `sandbox.allow_host_network`.

Reason: A sandbox with no proxy route can connect to each host, and the
egress rules (record 0014) do not apply to it.

State: the sandbox fails closed: done in commit 8202877. The exact
egress hosts: done in commit bea22a0.

### 10. Publishing

A runner does release builds and the publish step only if its token has
the scope `magi:publish`. The steps `pr-check` and `pr-merge` need no
other scope.

Reason: A publish step puts software on the hosts of the installation.
Only the runners that the owner selects can do it.

State: done in commit 36e97b9.

### 11. A change to its own check

When a change edits a file of its own check command, code tells the
reviewer. Code also writes this in the body of the pull request.

Reason: A change can make its own check weaker and then pass it. The
reviewer must know that the check itself changed.

State: done in commit 912b354.

### 12. Links in pull request text

Links in the text of a pull request stay readable and show their full
address. Images, HTML, and mentions go away.

Reason: A person must see where a link goes before the person opens it.
Images, HTML, and mentions can hide content or notify people.

State: the clean text of pull requests: done in commit 0a55a93.

### 13. Database backups

Magi does not add database backups now. Velero snapshots exist.
CloudNativePG can back up to an S3-compatible store with point-in-time
restore when it is necessary.

Reason: The snapshots are sufficient for the present data. The
CloudNativePG backup is ready to turn on when the data needs it.

State: no change is necessary now.

## Reason

The review of GitHub PR 21 found risks in tokens, error text, untrusted
text, the sandbox, publishing, and pull request text. The owner decided
each risk here, so that each part of the hardening work has one rule.

Commit 5705805 on main does a part of this work: the mint limits, the
flag for a wildcard scope, the hex pins of the LinkKeys fingerprints,
and no reason in `/healthz`.

## Done when

Each decision above with the state "to do" has the state "done in
commit X".
