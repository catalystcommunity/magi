# 0025 Magi tells about its own health in a system feed

Status: accepted

## Decision

The person decided this on 2026-12-12.

Magi itself tells about the health of Magi. The notices go to the system
feed, not to the conversation of a persona.

- The system feed is one stream for each person, with the reserved
  subject `system:magi` in the place of the persona. The author of each
  entry is the Magi system (author kind `system`, author `magi`).
- The feed is not the conversation of a persona. No persona answers in
  it, and the person does not write in it. The conversation service
  accepts only posts of the system in it. `say` of Magi refuses it.
- The notices of the feed go to the devices with their urgency and the
  attention settings of the person (record 0017).
- These notices go to the feed: the incidents of the release watch
  (`magi/compose/health.go`), the incidents of the placement
  (`magi/compose/placectl.go`), the outages of the call watch
  (`magi/compose/depwatch.go`), and the notices of an app update
  (`magi/compose/fleet.go`).
- `persona:engineering` is only the persona that the person uses to
  manage coding and other systems. The watches of sites
  (`magi/compose/watch.go`) are about systems of the person. Their
  notices stay with `persona:engineering`.

The urgency follows the risk: what is lost when nobody acts now?

- `page`: the loss needs immediate attention. Example for later: a part
  that watches a security feed stops, and security is lacking until a
  person repairs it. Magi has no such part yet, but the mechanism exists.
- `high`: a capability is lost and Magi cannot repair it, but the system
  runs, and the person can act later. Examples: speech-to-text is lost; a
  decision role has no model and no repair; a part stays unhealthy after
  the rules and the health model.
- `low`: a thing that happened and needs no action. Examples: a repair
  that worked, a restart, a failover, a recovery, a role back on its
  host, a later model of a route, an app update. It is an entry of the
  feed. It is never `normal` or `high`.

Each thing that can raise a health notice has a declared loss class
(`page` or `high`) in one place: `lossClasses` in
`magi/compose/loss.go`. The longest key that matches the subject wins.
Today each part and each role of Magi is `high`. Code uses the class for:

- an `unhealthy` incident: the rules and the health model did not repair
  the part;
- a placement incident: a role has no model and no repair;
- an outage of the call watch.

A loss that Magi repairs is not yet a loss that needs the person. Thus a
loss notice waits for a repair that Magi runs, for no more than
`repairWait` (5 minutes) in `magi/compose/loss.go`:

- Placement: while the controller runs a load, or a load waits for its
  host, for each role of an open incident, the first notice of the
  incident waits. When the repair ends in time, the feed gets one entry
  with urgency `low` that tells the incident and the repair, and no
  notice of the end. When a load of the repair fails, when no repair is
  possible, or when the wait ends, the notice has the loss class.
- Health: when the health model restarts a part or starts a rollback,
  the `unhealthy` incident gets an entry with urgency `low` that tells
  the action. The loss notice goes only when no `recovered` incident of
  the part comes in `repairWait` after the action. When the model selects
  `person`, the loss notice goes at once.

## Reason

Before this record, Magi posted these notices in the conversation of
`persona:engineering`. That persona is for the work of the person, not
for the health of Magi. Each notice of Magi about itself made noise in
that conversation, and the persona read it as part of the conversation.

On 2026-12-12 in dev, the host `lab-nas` left. Each admin got a `high`
notice at once, but the repair load on a different host started in the
same round, and the role was ready 22 seconds later. A notice about a
loss that Magi repairs is noise. Thus the loss notice waits for the
repair.

One urgency for each kind of notice did not tell what is at risk. A
restart that worked was `normal` and interrupted the person for no
reason. The loss tells the urgency: a loss that needs a person now is a
page, a loss that can wait is high, and a thing that happened is a low
entry.

## Done when

- The conversation service has the system feed: the reserved subject,
  the refusal of other posts, and `list-notices` with `persona`. Done:
  `primitives/conversation/server`.
- The callers above post in the feed, with the urgency of the loss.
  Done: `magi/compose/loss.go`.
- A loss notice waits for a repair that Magi runs, at most `repairWait`.
  Done: `placeNotices` in `magi/compose/placectl.go` and
  `healthIncidents` in `magi/compose/health.go`.
- The web app shows the feed as its own entry next to the personas,
  read-only, the newest first, with the urgency of each notice. Done:
  `SystemFeed` in `magi/web/src/conversation.tsx`.
- The Android app shows the feed as its own entry next to the personas.
  Open.
