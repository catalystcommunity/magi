# 0029 The admins handle the disputes of the records of a service

Status: done

## Decision

The owner decided this on 2026-12-30.

A person can dispute a record that the person can read
(`docs/knowledge.md`, "Disputes"). The owners of the record get a notice.
Some records have a service as their owner, for example the records of a
study (`studyOwner` in `magi/compose/study.go`) and the lessons of the
repository. Their owner is `service:magi`. A service cannot read a notice.

- The notice of a dispute of such a record goes to the admins of the
  installation. The admins are the config list `MAGI_ADMINS`
  (`Config.Admins`).
- An admin can fix or retract such a record for all its readers. An admin
  can close its dispute (accept or reject).
- The admin does this through the persona, with `change_knowledge` and
  `resolve_dispute`. Magi then acts as `service:magi`, which owns the
  record (`knowledgeActor` in `magi/compose/knowledge.go`).
- Magi gets no new scope. It does not use `knowledge:admin`. The admin can
  change only the records that `service:magi` owns, and only when the
  admin is not an owner. The origin of the change has the field `admin`
  with the subject of the admin.
- The person who disputed the record does not get the notice, also when
  that person is an admin.
- The notice has the urgency `low`. It is not a page.

## Reason

No person owns the records of a study. Without this rule, a dispute of
such a record goes to nobody, and nobody can retract a wrong record. The
admins run the installation and its studies, so they handle these
records. Magi already owns these records, so the admin path needs no new
power: `knowledge:admin` would let Magi change the records of all people.

## Done when

- A dispute of a record of `service:magi` sends one notice to each admin
  other than the person who disputed it.
- An admin retracts or fixes a record of a study through the persona, and
  each reader sees the change.
- A reader who is not an admin cannot change the record.
- `TestDisputeOfStudyRecord` in `magi/compose/graph_test.go` checks these
  things.
