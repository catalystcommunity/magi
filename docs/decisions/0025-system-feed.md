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
  (`magi/compose/depwatch.go`), the notices of an app update
  (`magi/compose/fleet.go`), and the services that a release leaves out
  (`leftOutEvent` in `magi/compose/release.go`).
- A service that a release leaves out is not a loss: its old version
  runs. But a person must deploy it, and a step that people forget is a
  defect. The owner decided on 2026-12-13 that this notice has the urgency
  `normal`, not a page. While a notice about a service is open, a later
  release sends no second notice about it.
- `persona:engineering` is only the persona that the person uses to
  manage coding and other systems. The watches of sites
  (`magi/compose/watch.go`) are about systems of the person. Their
  notices stay with `persona:engineering`.

The urgency follows the risk: what is lost when nobody acts now?

- `page`: the loss needs immediate attention. Example for later: a part
  that watches a security feed stops, and security is lacking until a
  person repairs it. Magi has no such part yet, but the mechanism exists.
- `high`: a capability is lost and Magi cannot repair it, but the system
  runs, and the person can act later. The loss lasts. Examples:
  speech-to-text is lost; a decision role has no model and no repair; a
  part stays unhealthy after the rules and the health model.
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

A short loss does not need the person. These rules apply to the
placement incidents and to the `unhealthy` incidents of the health watch:

- A loss with the class `page` sends its notice at once. It needs
  immediate attention.
- A loss with the class `high` sends its notice only when the loss lasted
  `repairWait` (5 minutes) in `magi/compose/loss.go`. This rule applies
  when Magi runs a repair, and when no repair is possible.
- A loss that ends before `repairWait` is one entry of the feed with
  urgency `low`. The entry tells the loss and its end. When Magi ran a
  repair, the entry also tells the repair ("Magi repaired a part of
  itself"). Else its title is "A part of Magi was lost for a short time".
  No notice of the end follows.
- Placement: the loss starts when the controller opens the incident. A
  repair is a load of the controller.
- Health: the loss starts at the time of the `unhealthy` incident. When
  the health model restarts the part or starts a rollback, the wait ends
  `repairWait` after that action. A `recovered` incident of the part ends
  the loss.

## Reason

Before this record, Magi posted these notices in the conversation of
`persona:engineering`. That persona is for the work of the person, not
for the health of Magi. Each notice of Magi about itself made noise in
that conversation, and the persona read it as part of the conversation.

On 2026-12-12 in dev, the host `lab-nas` left. Each admin got a `high`
notice at once, but the repair load on a different host started in the
same round, and the role was ready 22 seconds later. A notice about a
loss that Magi repairs is noise. Thus the loss notice waited for the
repair.

Later on 2026-12-12 in dev, an operator stopped `lab-nas` for 8 minutes.
Each admin got two `high` notices for the role `decide`. Both times the
only other host was busy with a compile of its owner. Thus no repair was
possible at the start of the incident, and the notice went at once. Then
the host was free, the controller repaired the role, and each loss ended
1 to 2 minutes later. A loss that ends by itself in two minutes does not
need the person: the person can act later on a `high` loss. Thus a
`high` notice waits until the loss lasted 5 minutes, with a repair or
with none.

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
- A `high` loss sends its notice only when it lasted `repairWait`. A
  shorter loss is one `low` entry. A `page` goes at once. Done:
  `placeNotices` in `magi/compose/placectl.go` and `healthIncidents` in
  `magi/compose/health.go`.
- The web app shows the feed as its own entry next to the personas,
  read-only, the newest first, with the urgency of each notice. Done:
  `SystemFeed` in `magi/web/src/conversation.tsx`.
- The Android app shows the feed as its own entry next to the personas.
  Done: `Feed` in `android/app/src/main/java/community/catalyst/magi/Feed.kt`
  and `showFeed` in `MainActivity.kt`.
