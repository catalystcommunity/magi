# 0028 Events: Magi consumes an organization event stream

Status: accepted

## Decision

The owner decided this on 2026-12-14.

The events are not the events of Magi. Other systems publish them to NATS
JetStream: for example bridges for mail, for text messages, and for home
devices. Magi is one consumer. Magi does not put events into the stream.

### The stream

- The whole organization uses one NATS account. Subject permissions keep
  the topics apart.
- A subject has the form `ev.<owner>.<source>.<type>`. The owner is an
  owner slug. It is never a display name.
- The subject is the proof of the source. A bridge can publish only under
  its own prefix. A consumer never trusts a source field in the message.
- A message body is CloudEvents 1.0 JSON.
- The stream keeps the messages for 30 days.

### Authentication and permissions

Linkchain gives the authentication and the permissions. Linkchain is a
separate organization service. Its center is LinkKeys identities. It has
its own repository: `catalystcommunity/linkchain`. Its NATS auth-callout
adapter gives each client the NATS permissions of the roles of that
client.

The identity primitive of Magi moves into linkchain later. A separate
record will tell that decision when that work starts.

### How Magi consumes

A subscription is a durable consumer and a rule. The rule has these
steps:

1. **Match by code.** A subject filter and conditions on fields select
   the events.
2. **Model judgment.** This step is optional. The text of an event from
   mail or from a message is text of others. It marks the turn
   (`docs/prompt-injection.md`). Thus the gate holds writes until the
   person confirms them. A record from this text is untrusted (the
   knowledge trust of record 0026, decision 4).
3. **Action.** The action is one of these:
   - a persona turn (record 0009, with its chain limit and rate limits);
   - a workflow;
   - a script job (record 0027);
   - a notice;
   - a task of the task queue.

Magi acknowledges the message only after the record of the action is
durable. The event ID is the key that prevents a second copy (record
0009).

Example: an event "garage opened" starts a turn. The turn finds where the
person is and turns on the lights. The tools for location and for lights
need a bridge for home devices. These tools come later.

## Reason

Many systems of the organization make events, not only Magi. One stream
with subject permissions lets each system publish once and each consumer
read only its topics. Code selects the events, so a model sees only the
events that a rule matches. An acknowledgement after the durable record
makes sure that a restart loses no event and starts no second action.

## Done when

- A test event from a test bridge matches a rule and starts one persona
  turn.
- A second copy of the same event starts no second turn.
