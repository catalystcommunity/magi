# Knowledge

This document tells how Magi keeps what it knows, how it finds it, and how
a person changes it. The knowledge primitive (`primitives/knowledge`,
`contracts/knowledge.csil`) keeps the records. The `magi` service uses them
in the persona tools and in investigations. A study fills them from a
repository (see "Studies"), and the operation `learn-document` from a
document (see "Documents").

## Rules

1. Magi points to the records of other systems. It does not copy a whole
   system. It keeps entities, links, dated claims, and short searchable text,
   each with a reference (`external`) to the record in its source system.
   The source system is the authority. An answer reads the source again when
   the source is available.
2. One entity has one identity in all systems. Magi merges two entities on
   an exact identifier (an email address, a LinkKeys subject, an external
   locator) without a question. Magi suggests a merge on a near match (the
   same name, a similar label). Magi never merges on a name only. A merge is
   a recorded change, and Magi can undo it.
3. The schema is open. Kinds of entities and names of relations are text.
   Only the record types and the ownership fields are fixed.
4. A change says what it is: a fix, an update, or a retraction (see
   "Changes"). A reader never follows a chain of corrections.
5. Only an owner changes a record. A person who can read a record and is not
   an owner can dispute it or make an own claim.

## Record types

| Type | Memory | Holds |
| --- | --- | --- |
| Entity | | A thing with an identity: a person, a place, a system, a device, a document, an event, a project, a model. Label, aliases, summary, properties, and an optional external reference. |
| Claim | semantic | One statement about an entity: a relation to another entity or to a value. It has the time when it was true (`valid_from_ms`, `valid_to_ms`), a confidence, and evidence. |
| Episode | episodic | A thing that occurred: a conversation, an investigation, a task, an observation, an import. It has a time, the participants, references to the records of the event (utterances, workflow runs, artifacts), and a result. |
| Procedure | procedural | How to do a thing: a goal, the inputs, the steps (text or a workflow definition), and a revision. Episodes that used a procedure record the result, so Magi knows which procedures work. |
| Evidence | | A link from a record to the record that supports it, contradicts it, or mentions it. |

Other links:

- A claim can have `derived_from`: the claims that a calculation used. When
  one of those claims changes, the derived claim is marked stale.
- An episode can name the procedure that it used.
- The conversation graph keeps what people said. An episode refers to
  utterances. It does not copy them. A `corrects` link in the conversation
  graph is a record of what a person said. The knowledge store keeps only the
  result.

Each owner has one entity of kind `person` for the self, with the alias
`me`. A personal fact is a claim on that entity, for example
`me —dentist→ Dr. Rivera`.

### Models

A trained model (for example an interruption classifier) is an entity of
kind `model`. Its properties give the version, the base model, and the
evaluation result. Its owners and readers give its scope: one person, a
household, or all people. Claims and evidence link a model to the episodes
that trained it. The persona uses the most specific model that the person
can read. This is a convention only. No part of the knowledge primitive is
specific to models.

## Changes

Each change has one of three operations.

| Operation | Use it when | Effect | Readers see |
| --- | --- | --- | --- |
| `fix` | The record was wrong when Magi wrote it: a word that speech to text heard wrong, a wrong value from a model, a typing error. | Changes the record in place. Writes the old value to the history. | The new value only. |
| `update` | The record was true, and now it is not. Example: "We changed dentists." | Ends the old claim (`valid_to_ms`) and adds a new claim. Only claims have updates. | The current claim. The old claim is in a question about the past. |
| `retract` | The record was never true, or the person wants Magi to forget it. | Removes the record from all queries. With `erase`, the history keeps no copy of the content. Claims derived from it become stale. | Nothing. |

A fix of the object of a claim also retracts the old object, when only that
claim used it. Example: "Dana lives in Tucson" becomes "Dana lives in
Phoenix", and "Tucson" was made only for the wrong claim. Else the error
stays in the store as a thing with no facts. A retraction of a claim also
retracts its object, when only that claim used it.

Evidence has the same operations. When the last supporting evidence of a
claim is retracted, and no person wrote the claim, the claim is marked
unsupported. The persona does not tell an unsupported claim as a fact. It
asks.

How the persona selects the operation:

- When the person says which operation, the persona does that operation.
  "That is wrong", "I said Tuesday": `fix`. "We moved it", "now": `update`.
  "That never occurred", "forget it": `retract`.
- When the words do not make it clear, the persona asks one question: "Did
  it change, or was it wrong?"
- When Magi finds an error itself (for example a source system has a
  different value), it does a `fix` only for a value that it wrote from that
  source. Otherwise it asks the owner.

The history (`history`) keeps each change: the operation, the person, the
time, the reason, the old value, and the utterance of the request. A normal
query does not read the history. The history answers "why did you think
that?".

Each row of the history also has these fields:

- `via`: the service that acted for the person (`act_for`).
- `origin`: a JSON object from the request that tells where the write came
  from. Magi gives the persona, the tool, the utterance, the run, and the
  caller (`by`, for example `note-taker`). The limit is 2048 bytes.
- `undoes`: the change that this change reverts. An undo gives the
  change. An unmerge gives its merge.

A put that changes an existing record writes an `edit` row with the old
and the new values of the changed fields: `put-entity`, `record-episode`
with an `id`, `link-evidence`, and `put-group`. The same put again changes
no field and writes no row. The `before` of a retraction keeps the status
of each record that it retracted, because an entity takes current and ended
claims with it. An erase keeps no statuses. The `before` of an update keeps
the old `valid_to_ms`. The `after` of a fix, an update, or a retraction
keeps `stale`: the derived claims that the change marked as stale.

### Audit and undo

The history is the audit log (`history` with no `id`). The operation
`undo` reverts one change of it. The record gets the state that it had
before the change, and the history gets a row with the operation `undo`
and `undoes` set to the change.

| Change | The undo |
| --- | --- |
| `fix` | Writes the old values back. An old object that the fix removed comes back. |
| `update` | Makes the old claim current with its old end, and retracts the claim that replaced it. |
| `retract` | Gives each retracted record its status from before the retraction. |
| `create` | Retracts the record. |
| `merge` | Does an unmerge (the row has the operation `unmerge`). |
| `promote` | Makes the record untrusted again (see "Trust"). |

An undo cannot revert a `reown` (see "Access").

An undo also clears the `stale` marks that the change set. A mark from
another change stays.

The knowledge service refuses an undo, and tells why, in these cases:

- The change is undone already. An unmerge also undoes its merge.
- The change is an undo, an edit, a dispute, or a change of a group.
- A record of the change has a later change that is not undone. Undo the
  later changes first, newest first.
- The change is a `create` of an entity, and a claim or a merged entity
  needs the entity.
- The change is the `create` of a claim that an update made. Undo the
  update.
- The record was erased. An erase keeps nothing to restore.
- The change is the `promote` of an entity, and a trusted claim needs the
  entity. Undo the promote of the claim first.

The undo locks the row of the record before it looks for later changes.
A `change` of the same record also locks the row first. Thus a fix and an
undo at the same time occur one after the other, and the fix is not lost.

Who can undo: the current owners of the record decide, not the owners in
the row of the change.

- A person can undo the changes of their own records (a user token with
  no `act_for`, or `act_for` the person).
- A service needs the scope `knowledge:undo` itself, or `knowledge:admin`.
  A wildcard of another scope does not give it. `knowledge:act-as` alone
  is not sufficient: a service writes for a person, but the person
  decides an undo.

The Magi service has `knowledge:undo`. It undoes a change only when the
person decides it:

- `change-knowledge` with the operation `undo` and the change id as `id`
  needs the token of a person. Magi refuses a service token.
- The command `magi undo CHANGE [-m REASON]` sends this request.
- The persona tool `change_knowledge` has the operation `undo` (owner
  decision O5, `docs/decisions/0026-hardening-decisions.md`). The tool
  gate holds each undo in each turn: it never runs in the turn. It waits
  as a held call (`magi/compose/heldcall.go`). The person sees "Undo the
  change CHANGE: " and the change in short words, and confirms or rejects
  it in the web app or the Android app. A confirmed undo runs one time,
  for the person.

## Trust

Owner decision O4 (`docs/decisions/0026-hardening-decisions.md`,
decision 4) lets text of others into the knowledge graph as untrusted
records. Text of others is text of a web page, of mail, or of other
people. Each entity, claim, episode, and procedure has the column
`trust`: `own` (trusted) or `untrusted`. Evidence has no trust of its
own. The records from before the column are `own`.

A write is untrusted when its `origin` has `"trust": "untrusted"`. The
knowledge service applies these rules:

- An untrusted write makes only untrusted records. It cannot change a
  trusted record, make the self of a person, promote, or dispute.
- A trusted write finds only trusted records. A `put-entity` of "Dana"
  does not attach to an untrusted "Dana": it makes a trusted "Dana"
  beside it. Thus a page cannot put a name first and catch the facts
  of the person (squatting).
- A trusted claim needs a trusted subject and a trusted object.
- A person who states the same fact as an untrusted claim gets a new
  trusted claim. The untrusted claim does not change.
- A `fix` or an `update` keeps the trust of the record. A change never
  makes a record more trusted.
- A `put-entity` or an `assert-claim` that finds the same record and
  changes nothing gives `unchanged`. The persona tool `remember` and the
  API `remember` then say "Already recorded" (`recorded` is false).

The prompt context of a persona turn and the lookups of a persona
(`query_knowledge`) use only trusted records. `recall` shows the
untrusted records too, each as one quoted line that starts with
"untrusted record". A `recall` with an untrusted record marks the turn,
as a web page does (`docs/prompt-injection.md`, section 9).

Only `promote` makes a record trusted. The person promotes each record
alone: a claim needs a trusted subject and object first. The history
gets a row with the operation `promote`. An undo of it makes the record
untrusted again.

Who can promote:

- A person can promote their own records (a user token with no
  `act_for`, or `act_for` the person).
- A service needs the exact scope `knowledge:promote`. A wildcard,
  `knowledge:admin`, and `knowledge:act-as` do not give it.
- The Magi service has `knowledge:promote`. `change-knowledge` with the
  operation `promote` needs the token of a person. Magi refuses a
  service token.
- The persona tool `change_knowledge` has the operation `promote`. The
  tool gate holds each promote in each turn, as an undo. The held call
  quotes the exact text of the record. The person confirms or rejects
  it in the web app or the Android app.
- The web app (Knowledge) and the Android app (Admin, Knowledge) show an
  untrusted record with the label "untrusted". The owner gets the button
  Promote. The app shows the exact text before the promote.

A write that the person confirmed as a held call is trusted: the person
saw its content. Its origin names the held call (`confirmed held_...`).
No path of Magi writes an untrusted record today. A service that writes
text of others for a person sets `"trust": "untrusted"` in the origin.

## Access

- Each record has `owners` and `readers`. An item is a subject (`user:...`)
  or a group (`group:...`). A group has members. The `magi` service keeps
  one group for the audience of each persona that is shared with a
  household.
- An owner reads, changes, and disputes the record. A reader reads it and
  disputes it.
- A person can make records owned by the self and by groups that the person
  is a member of. A service with `knowledge:act-as` can set other owners.
- A dispute goes to the owners as a notice. An owner accepts it (with a
  change) or rejects it. For a record that a service owns, the notice goes
  to the admins. See "Disputes".
- A person who does not agree with a claim can make an own claim. When two
  claims that a person can read do not agree, the persona tells both and
  tells who owns each one.
- A record from another system also obeys the access rules of that system.
  The adapter gives the readers when it writes the record, and `fetch`
  checks them again.
- `reown` gives an episode and the records of that episode alone new
  owners. A record of the episode alone has the owners of the episode,
  and its evidence of kind `episode` points only to that episode. A
  record that an other episode also supports keeps its owners. Example: a
  thing of a study that an import also names. The evidence, the history
  rows, and the disputes of each moved record get the new owners too. The
  caller must own the episode. The new owners obey the rule above. Each
  moved record gets a history row with the operation `reown`. An undo
  cannot revert it.

### Disputes

The owner decided this on 2026-12-30:

- Each person who can read a record can flag it as wrong. This is a
  dispute (`dispute`). A dispute does not change the record.
- Only an owner retracts the record for all. A reader cannot retract it,
  and a reader cannot close the dispute (`resolve-dispute`).
- Each other reader sees the open dispute, and can treat the record as
  suspect.
- The admins of the installation handle the disputes of a record that a
  service owns, for example a record of a study (owner `service:magi`).
  An admin can fix or retract such a record for all its readers, and can
  close its dispute (record 0029).

The knowledge service applies these rules:

- `about` gives the open disputes of the entity and of its claims. Each
  person who can read the record gets them, also the disputes of other
  readers.
- `open-disputes` gives the open disputes of a list of records, at most
  256 ids. It gives only the disputes of the records that the caller can
  read, and that are not retracted. The oldest dispute comes first.
- An untrusted write cannot dispute (see "Trust"). Each reader sees the
  reason of a dispute, and a dispute has no trust of its own.

The persona tool `dispute_knowledge` makes a dispute for the person
(`act_for` the person). It has these arguments:

| Argument | Use |
| --- | --- |
| `record` | The id of the fact or thing, from `recall` |
| `reason` | Why the person says that the record is wrong, in the words of the person |
| `proposed` | Optional. What the person says is true instead |

The persona tells the person two things: the owners of the record get a
notice, and only an owner can retract the record. A dispute changes no
record, so the tool gate does not hold it in each turn, as it holds an
undo. The gate holds it in a turn that read text of others (rule
`heldRule`): such text must not flag the records of the person, and the
dispute sends a notice to the owners.

#### The notice of a dispute

Magi sends the notice after each dispute that it makes
(`disputeNotices` in `magi/compose/knowledge.go`). These people get it:

- Each owner that is a person.
- The members of each owner that is a group. A member that is a group
  gives its members too.
- The admins of the installation (the config list `MAGI_ADMINS`), for an
  owner that is a service.
- The person who disputed the record never gets it.

The notice is in the conversation of the main persona, with the urgency
`low`. It is not a page. It tells these things:

- The record: its id and its line, as in the context ("subject relation
  value", the label of a thing, or the title of an episode).
- The reason, in quotes. The reason is text of another person. Magi cuts
  it to 200 characters.
- The name of the person who disputed the record.
- What the owner can do: retract or fix the record, or reject the
  dispute. The notice gives the id of the dispute (`dsp_`).

Each notice has the key `knowledge-dispute:<dispute>/<person>`. A second
send, for example after a restart of the turn, sends no second notice.

The post of the notice has a ref of the kind `dispute` to the dispute.
The reason in the notice is text of another person. Thus a turn that
sees the notice is marked `disputes of other people`, and the tool gate
holds its writes (docs/prompt-injection.md). The owner confirms a held
call in the Magi app.

The owner tells the persona what to do:

- To retract or fix the record, the persona uses `change_knowledge`.
- To close the dispute, the persona uses the tool `resolve_dispute`. It
  calls `resolve-dispute` for the person. The tool gate holds it as it
  holds `change_knowledge` (rule `heldRule`).

| Argument | Use |
| --- | --- |
| `id` | The id of the dispute (`dsp_`), from the notice |
| `outcome` | `accept`: the person fixed or retracted the record. `reject`: the person says that the record is right |
| `resolution` | Optional. The words of the person |

An admin changes a record of `service:magi` through the persona too. Magi
then acts as its own service, which owns the record. Magi needs no new
scope for this. The origin of the change has the field `admin` with the
subject of the admin. The admin can change only the records that
`service:magi` owns. A record of another service stays with that service.

Magi reads a group with `get` and the id of the group (`group:...`). The
owners and the members of a group can read it. A caller with
`knowledge:act-as` or `knowledge:admin` can read each group, because it
can act for each member.

## Queries

The persona and programs use typed operations, not a query language:

| Operation | Gives |
| --- | --- |
| `search` | Records that match text, filtered by record type, kind, relation, and time. Full-text search with any of the words, and similar-text search on labels and aliases. |
| `about` | One entity: its claims in the two directions, its recent episodes, the procedures about it, and open disputes. |
| `open-disputes` | The open disputes of a list of records that the caller can read (see "Disputes"). |
| `incoming` | The current claims whose object is an entity, when a text names the entity: one claim for each subject. Only trusted claims and subjects that the caller can read. With `pointed`, a name that weighs less than an other name of the text is not dropped. |
| `named` | The things that a text names: the current, trusted entities of kind `thing` that the caller can read, with the label as whole words of the text. One entity for each label. With `pointed`, a name that weighs less than an other name of the text is not dropped. |
| `neighbors` | The entities that are at most `depth` claims from an entity (a recursive query in PostgreSQL). |
| `timeline` | Episodes, claims, and changes in a period. |
| `history` | The changes of one record, oldest first. Owners only. With no `id`: the changes of all records that the caller owns, newest first (an audit log). `since_ms` and `limit` cut the list: `limit` 0 gives 100, and the maximum is 1000. A cut list keeps the newest changes. |

`search` ranks an entity by the sum of five parts (`entityScore` in
`primitives/knowledge/store/query.go`):

- The full-text rank of all the text of the entity. This part is small:
  0 to 0.1.
- The label part: 2 times the similarity of the label to a part of the
  question. A label that is a whole name in the question ("Corndogs") adds
  2. A short label that shares one word adds almost 2 ("CLI", or "GitHub"
  for "git").
- The description part: 1.5 for each word of the question that is in the
  summary or in a current `is-a` value of the entity.
- The name part. A label of 4 or more letters names the thing when the
  label is whole words of the question ("Corndogs", "Dr. Chen"). Then it
  adds 3, and 1.5 for each word of the question. No description part and
  label part of an other entity can add that much.
- The link part: min(ln(L), 2). L is the count of the current claims that
  link the entity to a different entity. Only the claims that the caller
  can read count. Ended claims, retracted claims, and values do not count.
  An entity with no links or one link gets 0. A one-off mention usually has
  one link (`written-in` a language), so it gets 0. Six links add 1.79.
  That is more than one more word of the description (1.5). Thus the thing
  of the person is before a one-off mention that has one more word of the
  question ("calendar service from a friend's side project" for "the
  calendar project"). A question about "the calendar project" means the
  thing of the person. The part is at most 2. Thus two more words of the
  description (3) and the name part are more than the link part.
- The link part does not use ln(1 + L). With ln(1 + L), one link of a
  mention adds 0.69. Then six links lead by only 1.26. That is less than
  one more word of the description (1.5), and the mentions are first.

Thus a thing that two words of the question describe ("git forge") is
before a thing with a short label that shares one word. A thing that the
question names is first, also when many other words of the question
describe an other thing. A label of fewer than 4 letters ("CLI") is often
a common word. It does not get the name part.

These rules change the parts (2026-12-28):

- The weight of a word. Each word of the question has the weight
  ln(1 + N / df) / ln(1 + N). N is the count of the entities that the
  caller can read. df is the count of those entities that have the word.
  A word of one entity weighs 1. A word of many entities weighs less.
  Only the entities of the caller count, so that a weight tells nothing
  about the records of other people.
- A label of one word that is a word of the question gets the label part
  and the name part times the weight of the word. A common word ("list",
  "Solid", "Catalyst") is the label of many one-off things. A rare word
  ("Contour", "5433") keeps almost all of the parts. A label of more words
  ("Dr. Chen", "tools.sh") keeps all of the parts.
- The document part. A document (kind `document`) matches by its label,
  its summary, and its facts. A fact of a document is a claim whose
  evidence points to an import episode that names the document (see
  "Documents"). k is the count of the words of the question in this text,
  and s the sum of their weights, each times its length part g. The part
  is 1.5 s. With 2 or more words, it also adds (3 + 1.5 n) min(1, s / 2),
  with n the count of the words of the question. That is the name part
  times min(1, s / 2). Thus a document with several words of the question
  is before a thing whose label is one common word of it. A procedure gets
  the same part for its name, goal, and steps. Its name and goal have the
  place of the label and the summary.
- The length part g of a word (BM25, with k1 = 1.2 and b = 0.75):
  g = f (k1 + 1) / (f + k1 (1 - b + b L / M)). L is the length of the
  text of the document: the lexemes of its label and summary, and of each
  fact. M is the mean length of the current documents that the caller can
  read. f is 3 when the label or the summary has the word, and 1 when only
  the facts have it. A word counts one time in each document, also when
  many facts have it. A document of the mean length gets g = 1 for a word
  of a fact, and g = 1.57 for a word of its label or summary. A document of
  5 times the mean length gets g = 0.38 for a word of a fact.

A retrieval eval on a seeded graph (2026-12-28: 18 repository studies,
108 imported notes, 4451 entities) found the reason. For three of 12
sparse questions, the context had only things that matched one common
word ("solid()", "list", and "Solid" for "solid input loses focus each
keystroke in a list"). The document that answered each question was not
in the context, because its words were only in its facts.

A second eval on the seeded graph (2026-12-28, 4806 entities) found the
reason for the length part. A long document has most common words of any
question (go, fails, pod, after, list). Without the length part, long
documents got the full document part for many questions. For "go get
fails unknown revision lib/authn v0.0.0", four long documents were first.
The short document that answered the question was not in the context.
With the length part, a rare word in the label or the summary of a short
document (Contour, Helm, lib/authn) is more than many common words in the
facts of a long document.
Search also finds an entity when only its `is-a` claims match. It uses
only the claims that the caller can read.

A word with a slash ("CI/CD", "TCP/IP") also matches its parts ("CI").
The english parser of PostgreSQL reads "CI/CD" as one token, and a search
for "CI" does not find it. Thus the search text of entities and claims,
and the description part, also have each word with a slash, with spaces
for the slashes. The original word stays, so a URL or a path matches as
before. At each start, the store computes the search text again only for
the rows with a slash, and it writes only a changed text. A retrieval eval
found the reason. The question "Which CI should I expect a new repo to
use?" did not find the CI/CD system of the person, and one-off mentions
with "CI runner" filled the results.

A retrieval eval on a graph of software projects found the reason for the
description part. Before it, a question that described a thing ("the git
forge") gave four things with short labels and not the thing.

An eval with 411 things found the reason for the link part. Seven one-off
mentions had the summary "calendar service from a friend's side project"
and one link each. They matched one more word of the question ("project")
than the calendar of the person, and they filled the items. The calendar of
the person has more than 10 links. The link part puts such a thing first.

Claims are current by default. `at_ms` gives the claims that were true at a
time. `include_ended` also gives ended claims.

A persona has two tools for these operations. `recall` finds records by
the words of a question. `query_knowledge` lists records by type and
filter, for a question that words do not answer ("Which doctors do I
have?", "What happened in March?"):

| Argument | Use |
| --- | --- |
| `what` | `things`, `facts`, `events`, or `procedures` |
| `kind` | The kind of the things or of the events |
| `about` | One thing: its id, its name, or `me`. The tool makes no new record for a name that it does not find |
| `relation` | The relation of the facts |
| `since`, `until` | A period. Facts: recorded, started, or ended in it. Events: started in it |
| `include_past` | Also facts that are no longer true |
| `limit` | Default 20, at most 50 |

Each read acts for the person, as `recall` does: the person gets the
records that they own or can read (`queryKnowledge` in
`magi/compose/lookup.go`).

### What a turn got

Before the model runs, a persona turn puts the records that match the
newest message into the prompt ("Records that Magi keeps that may
relate"; `knowledgeContext` in `magi/compose/knowledge.go`). The search
uses the text of the message. The prompt gets at most four entities and 30
lines. No untrusted record goes into the prompt.

A document in the prompt has its source, its summary, and its facts that
match the message (`about` with `text`, at most 20). Each fact has its
subject: the fact is on a thing of the document. The model can thus tell
where an answer comes from. When the prompt has a document, the lines of
the items must fit the 30 lines: the item with the most facts gives up its
last fact, the later item of two first. Thus the cut at 30 lines does not
remove the document after an entity with 20 facts.

A message can name a thing: the label of the thing, of 4 or more letters,
is whole words of the message ("pysocha search?" names Pysocha). A label
of one word does not name the thing when the message also names a thing
whose name weighs more. A name of more words weighs 1. A name of one word
weighs as its word in the search. "search" is a common word, so
"pysocha search?" does not name Search. When the message names the
thing, `about` with `text` gives `matched`: the ids of at most 20 current facts of
the thing that match the other words of the message. The facts with the
highest sum of the word weights of the search come first. The weights
count only the entities that the person can read. These facts come before
the other facts of the thing, and the thing comes before the other items.
Thus a generic thing whose label is one word of the message ("Search")
does not take the lines of these facts.

A message can ask for the things that relate to a thing that it names
("which apps use zest", "which services depend on corndogs"). Then the
prompt also gets the incoming block (`asksIncoming` in
`magi/compose/knowledge.go`). The message asks for these things in one of
two forms:

- A question word (which, what, who) comes before the name, and a
  relation word comes after the question word and before the name: use,
  depend, built, handle, run, or rely.
- The message has no other content words than the name and relation
  words ("depends on corndogs", "zest users"). After the name, only a
  noun counts (users, dependents). "what does zest use?" asks for what
  Zest uses, so it gets no incoming block.

A message that names the thing and asks for something else ("how does
zest publish?") gets no incoming block.

The operation `incoming` gives the claims of the block
(`IncomingFacts` in `primitives/knowledge/store/query.go`). It uses the
name rule of `matched`. It gives only the current claims that are not
ended. The person must be an owner or a reader of the claim and of its
subject. The claim and its subject must be trusted. It gives one claim
for each subject. The claims whose relation has the stem of a word of the
message come first, then the older claims. "use", "uses", and "used"
match `uses`, `ui-built-with`, and `web-ui-built-with`: a thing that is
built with a thing uses it. "depend" matches `depends-on`.

The context chooses the thing by its position: the name that the relation
word points at. Thus the context sets `pointed` in `incoming` and in
`named`. With `pointed`, a label of one word names the thing also when the
message names a thing whose name weighs more. The label must still be
whole words of the message, of 4 or more letters. All checks of access,
trust, and status stay. For example, in "which apps use zest for the
frontend", "frontend" can weigh more than "zest", because "zest" is a
common word. Without `pointed`, the name rule drops Zest, and the block is
empty. `about` with `text` always uses the full name rule.

The block has at most 12 lines, one line for each subject: "Firepit uses
Zest". The block comes after the lines of the thing. A claim of the block
does not show again under the thing or under a later item. The block
counts against the 30 lines: the thing gives up its last facts until its
lines and the block fit. A message that does not ask for these things gets
the context as before. A document never gets the block.

The search can give items that do not include the thing. For example,
"which apps use zest for the frontend" can give four documents and no
Zest. Then the context finds the thing with the operation `named`
(`Named` in `primitives/knowledge/store/query.go`). `named` gives the
things whose label is whole words of the message and that the name rule
of `matched` accepts. It gives one thing for each label, the label with
the most words first. When more than one thing has the label, it gives
the thing whose label is in the message as it is written (in lower case).
Then it gives the thing with the most current claims that point to it.
Then it gives the thing with the lowest id. The context uses the first
thing that the message asks about (`asksIncoming`) and that has claims
of the block. The thing comes after the items, with the block and no
facts of its own. A claim of the block does not show again under an item.
The block must fit in the 30 lines: the item with the most facts gives up
its last fact, the later item of two first, until the block fits. The
cut at 30 lines does not remove a line of the block. The context does not
call `named` when the message has no relation word.

Each claim line of the context shows its open disputes (see "Disputes").
This applies to the facts of a thing, to the facts that `matched` gives,
to the facts of a document, and to the lines of the incoming block. The
context makes one call of `open-disputes` for the claims of all its
lines. The note is on the line of the claim, for example `(disputed by
someone else: "she painted it blue")`. The note has these parts:

- `disputed by the person` or `disputed by someone else`.
- The reason of the oldest open dispute, in quotes. Magi cuts the reason
  at 80 characters. Thus the note stays on one line, and the context keeps
  its 30 lines.
- The count of the other open disputes, when there are more.

The persona tells the person that a disputed record can be wrong before
it relies on the record.

The reason of a dispute of another person is text of that person. When
the context shows such a reason, Magi marks the turn with the mark
`disputes of other people`. The gate then holds `start_code_change`,
`remember`, and the other held tools in that turn
(`docs/prompt-injection.md`). The turn log has `"others_disputes": true`
in the field `context`. A dispute of the person does not mark the turn.

The turn log keeps these records in the field `context` (`magi/README.md`,
"How a message flows"). Use it to measure retrieval: compare the records with the
question. Each entry has these fields:

- `query`: the text that the search used.
- `records`: the entities, episodes, and procedures in the prompt, in the
  order of the prompt. Each record has `id`, `type`, `kind`, and `label`.
  `score` is the best score of the search hits that gave the record. An
  entity that only a step from the self gave has no score. A record that
  the cut at 30 lines left out is not in the list.
- `chars`: the length of the context in characters.

After the note taker changes the records, the turn searches again. Then
`context` has a second entry. The last entry is the one in the prompt. An
entry with no records means that the search found nothing. An empty list
means that the turn did not search: the persona has no `recall` tool. A
log from before this field has no `context`.

The field has no text of a fact, because a fact can be a claim of another
person. The labels are those that the person can read. To see the list,
open the Admin tab, open a `persona-turn` run, and click "Turn log".

The October tests (`~/agent-learning/magi-retrieval-comparison.md`) found
that explicit links find a correction that text search does not find, and
that a model that writes the search did not help. Thus links are made when
data comes in, and the search is simple. Embedding search is the next step
when a test set shows that it is necessary.

### Search speed

A person and the personas search all the time, so a search must feel
instant. On the development installation (2026-12-08: 4,318 entities, 6,164
claims) a search with text took 170 to 540 ms ("magi" 538 ms). The cause:
the store computed the score for each entity that matched, with the
description (`to_tsvector` of the summary and the `is-a` values) and the
count of links computed for each row. The match also had
`OR word_similarity(...) OR EXISTS (...)`, so PostgreSQL read all entities
and did not use the indexes. `EXPLAIN (ANALYZE, BUFFERS)` on a database
with 10 times the data showed a sequential scan of 45,000 entities and
two subplans for each of 5,000 matches.

Now the search has two steps:

1. Candidates from indexes: the full-text match of the entity and of its
   current `is-a` claims, the labels that are whole words of the text, and
   the labels that are similar to the whole text (`%` of `pg_trgm`). A
   first rank from two stored columns keeps the best 300 of the full-text
   candidates. The label candidates stay: a named thing is never cut.
2. The full score of above (five parts, unchanged) for the candidates
   only.

The stored columns of an entity are `describe` (the tsvector of the summary
and of the current `is-a` values) and `links` (the count of current links).
Triggers change them in the transaction of each change of the entity or of
a claim. The score uses `describe` when the caller can read all the `is-a`
claims of the entity. Else it computes the description of the claims that
the caller can read, as before. It counts at most 8 links: the link part
is at most 2, and ln(8) is more than 2.

`about` runs its queries at the same time. `neighbors` reads one depth at a
time and stops at the limit: before, it read the whole neighborhood of an
entity with thousands of links. The admin view of an entity calls `about`
and `neighbors` at the same time.

The benchmark of the knowledge primitive (README, "Speed") seeds 10 times
the data of the development installation. The p95 of a search with text
went from 200 to 530 ms to 10 to 25 ms (all) and from 140 to 330 ms to 2 to
25 ms (a normal principal). A long question with many common words takes
about 50 ms. The p95 of `about` went from 108 ms to 14 ms, and of
`neighbors` (depth 3, limit 100) from 85 ms to 5 ms.

The candidates change the matches in two cases (README, "Limits"). A label
that is similar to a word of a long question, and has no word of it, is
not always found. When more than 300 entities match, an entity whose label
is similar to the text, but not whole words of it, can be cut.

## Note taker

A persona model can say "I recorded it" and not call a tool. A small local
model does this often. A second request to the model does not repair it:
the model then apologizes in later replies. Thus Magi records facts in a
separate step, the note taker:

1. Magi finds the records that match the newest message: at most four
   entities with their facts. When the message speaks of the person ("I",
   "my") and the person's own entity matches, that entity is first, then
   the things that its matching facts name ("my dentist": Dr. Rivera).
   A fact shows once, and again under the thing that it points to, so
   that a thing lists all that is in it.
2. The note taker model gets the records, the two messages before, and the
   newest message. It gives a list of operations: `remember`, `update`,
   `fix`, or `retract`, as JSON that agrees with a schema.
3. Magi applies each operation with the functions of the tools. The access
   rules and the conflict rule of `remember` apply.
4. The persona model gets a list of what Magi did, and writes the reply.

A model of the note taker can be away: a model host gives its GPU to the
work of its machine for a minute, and the task has no second endpoint that
answers. Then Magi does these steps:

1. The persona model gets a line that says that Magi did not read the
   message, and that the facts are possibly not recorded. The persona
   tells the person. It does not say "I have the details".
2. Magi reads the message again in the background, after 90 seconds, after
   5 more minutes, and after 15 more minutes. A reading that gets an answer
   stops the sequence. An operation that an earlier reading applied is not
   applied again.
3. When no reading gets an answer, the person gets a low notice that names
   the message and asks the person to send it again.

The readings in the background stop when Magi restarts. Give the note
tasks a second endpoint in the model catalog (`docs/models.md`), so that
this case is rare.

### Note gate

The note taker uses the large model, and most messages have no fact
(questions, requests, small talk). The note gate asks a decision model
(task `decide`, a small GPU) the question `record` of
`evals/decide/eval_notes.py`: "Does the message tell something new that
the notes must keep?" The gate and the note taker start at the same time.
When the probability of yes is less than `MAGI_NOTE_GATE` (default 0.15),
Magi stops the note taker, and the turn has no note operations. With no
answer in 5 seconds, or with an error, the note taker continues. 0 turns
the gate off. The turn log has the answer (`gate`: yes, model, ms, skip).

On data5 test with 0.15: Gemma 4 E4B with the decision LoRA
(`gemma-4-e4b-decide`) stops the note taker for 26.1% of the messages
(26.9% have no fact) and misses 0.4% of the messages that have a fact
(3 of 729). Plain E4B stops 18.6% and misses 4.1%. data5 has more facts
than real conversations, so the gate stops more in real use. A missed fact is usually not clear in the
message; the persona tools can still record it. The question and the
state must stay the same as in the eval, because the calibration of the
catalog is for them (`notegate_test.go` checks this).

The note taker gives no operation when the words do not make clear if a
fact changed or was wrong. Then the persona asks. `update`, `fix`, and
`retract` need an id from the records. The persona tools stay: the
persona can record and change facts, also in later turns.

For a question about the past ("before", "used to", "previously"), the
records include the facts that ended.

The note taker can give the wrong operation or the wrong fact. Magi
corrects two errors before it applies an item:

- The operation: words of a mistake ("correction", "I misspoke", "that's
  wrong", "oops") make a `fix`. Words of a change ("now", "switched",
  "moved", "this year"), with no words of a mistake, make an `update`.
- The fact: when the message names the old value ("in the garage, not the
  basement"), the fact must have it. When the fact of the id does not have
  it, and one other fact of the records has it, Magi changes that fact.

A `retract` item also names the thing to forget. Magi does not apply it
when the record of the id does not have each word of that name. Example:
"There is no chores calendar" must not retract the family calendar.

### Thing notes

The note taker is made for the facts of a person. A message about things
(projects, systems, tools, organizations: what a thing is, what it uses,
where it runs) has 5 to 15 facts, and no fact is about the person. For
such a message the note taker gave one fact of the person with a sentence
as the object, or a relation in the wrong direction. A question like
"What uses Corndogs?" then finds no fact.

The thing notes (`magi/compose/thingnotes.go`) are a second reading of the
same message, at the same time:

- One item for each fact. The subject is the thing, not the person.
  "Reactorcide and TallyOwl use Corndogs" gives two facts with the relation
  `uses`.
- The prompt has a list of relations (`is-a`, `uses`, `written-in`,
  `deployed-at`, `test-deployment-at`, `version`, and more). The model can
  make a new one in the same style.
- The value of `is-a` is also the summary of a thing that has none.
- Code decides if the other side of a fact is a thing or a text. A model
  puts a name in the value as often as in the object, and a fact with a
  text links nothing: "What uses Corndogs?" needs the facts that point to
  the thing Corndogs. A name of 5 words or fewer is a thing. The other
  side of `is-a`, `version`, `port`, `started-on`, and `formerly-named` is
  a text, and so is a number or a date. A text that starts with an
  article or "about" ("about 31 days after consent") is a text. A
  duration in words ("two weeks") is a text. A fragment ("static Mutex")
  and a sentence are texts too.
- Some labels are no names. The checks drop a subject or an object of one
  or two characters ("D", "UI"), except a capital and a lower-case letter
  ("Go"). They drop a label that ends with `_` or `-` ("CATALYSTCAL_").
  A subject that is a text drops too.
- In an import (a document, a study), a label can be the start of a
  longer label of the same import ("Catalyst" and "catalystcal"). The
  longer label can be in another section. When the text of the import
  never has the short label as a word of its own, the short label becomes
  the longer label. The import reads all its sections before this step.
- Code symbols, file paths, commands, packages, and product names stay
  things. The knowledge seeding of 2026-12-28 made 83 entities from one
  document of 158 lines. Values and fragments took the 4 places of
  entities in the prompt of a persona turn.
- Each thing has the kind `thing`. A model gives one name the kind
  `project` in one message and `system` in the next, and the store keeps
  a second thing for a second kind.
- A thing has one `version` and one `port`: a new statement replaces the
  old value. A thing has more than one `uses` and `deployed-at`.

Magi starts the reading only for a message of 12 words or more with two
or more words that look like names. It uses the items only when 3 or more
stay after the checks: complete, about a thing that the message names, in
the words of the person, with a name or a short value as the object. Then
the items replace the new facts of the note taker, except a short fact of
the person. An event of the note taker stays. Its changes (`update`,
`fix`, `end`, `retract`) stay only when the message has words of a change
or a correction ("switched", "moved", "no longer", "correction"). For a
message that only tells facts, the note taker gave an update of a fact
with a near name: the host of one system became the host of a different
system that the message named. A message with fewer items keeps the items
of the note taker with no change.

The checks also drop an item that says what is not the case ("uses not
Reactorcide"). The tool `remember` refuses an object of more than 8 words
and a value of more than 30 words, for each model that calls it: a
sentence as the object makes a thing that no other fact finds.

The model is the default of the task `thing-notes` in the catalog
(`docs/models.md`). `MAGI_THING_NOTES=false` turns the reading off.

Measured on 2026-11-30 with 21 messages about software projects and 126
expected facts (the subject and a word of the object or value must agree):

| Reading | Model | Facts | Seconds for each message |
| --- | --- | --- | --- |
| Thing notes | gemma-4-12b, no adapter | 121 of 126 | 3.4 |
| Thing notes | qwen3.6-35b-a3b, no thinking | 114 of 126 | 2.7 |
| Thing notes | qwen3.6-35b-a3b, thinking | 117 of 126 | 17.1 |

The better result is from the prompt, not from a larger model.

The same 21 messages as a conversation with the engineering persona in a
development installation, each time with a new person, and then the facts
of the graph against the 126 expected facts:

| | Facts in the graph | Fact lines | Lines of more than 22 words |
| --- | --- | --- | --- |
| Before the thing notes | 54 of 126 | 42 | 13 |
| With the thing notes | 116 of 126 | 196 | 0 |

Of the 400
messages of the note taker test set (`evals/notetaker`), 49 start the
reading and none has 3 or more items, so that set gets the same items as
before.

## Fact shape

Small models give facts in shapes that the graph cannot use. Before
`remember` records a fact (from the persona or from the note taker), Magi
changes the fact to the shape of the graph:

| Model gives | Magi records |
| --- | --- |
| `me vet "Dr. Okafor at Birch Lane Animal Clinic"` | `me vet Dr. Okafor` and `Dr. Okafor works-at Birch Lane Animal Clinic` |
| subject `my work calendar` | subject `work calendar` |
| object `March 3` | value `March 3` (a date or a number is a value) |
| object `household Nextcloud` when `Nextcloud` exists | object `Nextcloud` (the same entity) |
| `me job Brightline Logistics` (an object) | `me works-at Brightline Logistics` |
| `family calendar located-in` value `household Nextcloud` | object `household Nextcloud` (a relation of a thing points to a thing; a date stays a value) |

Two names are the same entity when they have the same proper name and
differ only in the lower-case words before it. "family calendar" has no
proper name, thus it does not join other calendars.

A fix or an update of the object of a fact has the same shape: "Dr. Chen at
Oak Hill Dental" becomes Dr. Chen, and Dr. Chen works-at Oak Hill Dental.

When a note taker item has both an object and a value, Magi keeps one:
for a relation of a thing (`located-in`, `hosted-in`, `books-through`), the
object becomes the subject and the value the object. For `works-at`, the
value is a second fact (`me job operations manager`). For other
relations, the value goes. When the subject and the object are the
same, the value is the object.

When the note taker gives the same fact about the person and about another
subject in one message ("Dana's birthday is March 3"), Magi keeps only the
other subject. Words such as "both" or "we" keep both.

## Review lessons

A review lesson is what a code review taught: a rule that the next change
must obey. The lessons live in the repository, in
`magi/compose/baseknowledge/review-lessons.md`. The repository is the source
of truth. Each lesson has an id (`rl-` and four digits), a title, an area, a
source (the run id of the review and its date), and one to four sentences.

When `magi-server` starts, it copies the lessons into the knowledge graph of
that installation (`ImportBaseKnowledge`): one entity of kind `lesson` for
each lesson, with the title as the label, the text as the summary, the id,
the area, and the source as properties, and an external reference to the
file. The `magi` service owns the entities. A lesson that changed in the
file gets a `fix`; a lesson that the file no longer has gets a `retract`.
Production gets the same lessons from the same release. The knowledge graph
is a copy that Magi can search; it is not the authority.

### Proposed lessons

A lesson can also start as a proposal in the knowledge graph. The graph
then keeps the corpus: the proposals, the approved lessons, and the
rejected lessons. A proposal is an entity of kind `lesson` with the
external system `magi-lesson-proposal` and the property `status`
(`proposed`, `approved`, or `rejected`). Its id is `lp-` and 8 hex digits
of the title, so a second proposal with the same title gives the first one.
A proposal with no decision takes the area, the source, and the text of
the second proposal. A decided proposal stays as it is.

The area of a proposal can be `topic`: a lesson about one subject (a
migration, a permission check, a queue). A code change gets a topic lesson
only when its title and instructions share two or more subject words with
the title of the lesson. Magi compares the first 5 letters of each word of
5 or more letters, and ignores words that most tasks have (`check`,
`tests`, `error`). A topic lesson gets 2 points and 1 point for each shared
word, up to 3. The area can give more subject words after a colon:
`topic: retry idempotency duplicate`. Magi compares these words also.

- An operator call makes a proposal: `magi lesson propose -title T -area A
  -source S -text TEXT` (`propose-lesson`).
- `magi lessons -status proposed` lists the proposals (`list-lessons`).
- Only an administrator decides: `magi lesson approve ID...` or `magi
  lesson reject ID...` (`decide-lesson`), with one or more ids. The flags `-title`, `-area`, and `-text`
  change the proposal before the decision. The operate scope of a service
  is not sufficient, because a lesson changes each later code change.
- A code change gets a proposal only when its status is `approved`. A
  lesson of the file is always approved.
- A rejected proposal stays in the graph, so the same lesson does not come
  back as a new proposal.

The proposals are data of one installation. To keep an approved lesson for
each installation, add it to the file.

### Lessons of the file

A reviewer adds a lesson at the end of the file: the next free id, a title,
the area, the source, and the lesson in short sentences. A test parses the
embedded file, so a bad header or a duplicate id fails `tools/check.sh`.

When a task starts a code change, Magi reads the lessons from the graph and
scores each one. A lesson of area "all code" gets 3 points. A lesson of an
area path that the title or the instructions name gets 5 points, but only
for the repository of Magi. A word of 5 or more letters that the lesson
title and the task share gives 1 point, up to 3 points. Magi keeps the
lessons with more than 0 points: the highest score first, then by id, at
most 12. Magi puts the lessons in the var `lessons` of the run, and the
apprentice shows them in its first message, before the task instructions.
If the knowledge service fails, the code change starts without lessons.

## Investigations

One kind of investigation exists: a question about a repository, which
an apprentice answers in an environment (`magi/README.md`, "Investigation
workflow"). The rest of this section is the plan for the general kind.

A question that needs data from many systems, calculations, or answers of
other people is an investigation. Examples: the failures of a disk array in
the last week, the quantity of food for a party, a hiring plan from sales
data. An investigation is a workflow that Magi writes for the question:

1. Plan: find the entities, the systems that have the data, and a procedure
   for the goal. Write a workflow definition.
2. Gather: read the source systems through adapters (API or command).
3. Compute: do the calculations in an execution environment. A model does
   not do arithmetic.
4. Ask: send a question to a person, and wait for the answer or a time
   limit. This needs a human step that names the person who must answer.
5. Report: give the answer with its evidence, the alternatives, the
   assumptions, and the next questions.
6. Learn: record an episode. Record the results as claims with
   `derived_from`. When the person approves, keep the plan as a procedure.

## Studies

A study prepares the graph from a repository, as a wiki-style memory
does. Without it, the graph fills only from conversations and the persona
tools, and a new installation knows nothing about the projects of its
people. The workflow `study` (`magi/README.md`, "Study workflow") runs an
apprentice that reads the repository and writes a project brief. The
learn step of Magi (`magi/compose/study.go`) turns the brief into records.

The brief has these sections: What it is, Parts, Stack, Build and test,
Deploy, Uses, Design, and Files. Each section except "What it is" is a
list of short statements. The study prompt is in the repository, not
from the caller. The apprentice writes the brief to the file `BRIEF.md`
in the clone, because the runner keeps only the end of a long final
message. Each section has a `##` heading. The learn step also reads a
brief with no `##` heading of a section: a bold line (`**Parts**`) or a
list item `Parts: text` then starts a section.

The learn step writes these records:

- One entity of kind `thing` for the project. The label is the name of
  the repository. The summary is the text of "What it is". The external
  reference has the system `repository`, and the locator is the upstream
  address and the commit (`UPSTREAM@COMMIT`). The property `commit` has
  the commit of the newest study.
- Claims. The thing notes (see "Thing notes") read the brief, one section
  at a time. The project is the subject of a statement about the project:
  "it" and "the project" become the name of the project. A fact must have
  the project as its subject or its object. The 12-word limit and the
  name count of the conversation path do not apply. The other checks of
  the thing notes apply.
- Procedures: `NAME: build and test` and `NAME: deploy`, when the brief
  has these sections. The steps are the statements of the section, as
  text. The procedure is about the project entity. The steps fit the
  limit of the store (see "Long procedures").
- One episode of kind `import`. It has the time, the repository, the
  upstream, the commit, the workflow run, the page of the brief, and the
  count of the records.
- Evidence from each new record to the episode.

Before the model reads a section, Magi drops each statement that has one
of these:

- an IP address;
- a URL with a host other than the host of the upstream;
- a host name of a private network (for example `.local`, `.internal`,
  `.lan`), except the host of the upstream;
- an e-mail address;
- a word that looks like a secret: the form of a known token, a private
  key, an assignment to a secret name (`API_KEY=...`), or a long word of
  random letters and digits.

The step note tells the section and the reason of each dropped statement.
It does not tell the text.

A second study of the same repository updates the records of the first:

- A fact that the new brief gives again stays the same record. Magi does
  not add it again.
- A relation with one value (`is-a`, `version`, `port`, and the other
  relations with one value of the thing notes) gets an `update` when the
  value changed.
- A fact of an earlier study that the new brief does not give ends: its
  `valid_to_ms` is the time of the study. It stays as a past fact. The
  knowledge primitive has no operation `end`. Thus the end is a `fix` of
  `valid_to_ms`, as the `end` of the note taker.
- A procedure gets a new revision only when its steps changed.
- The summary and the property `commit` of the project change to those of
  the new brief.

A study changes or ends only the facts that an earlier study of the same
repository made. The evidence of each record points to the episode of its
study, with the title "Study of REPO". The oldest evidence of a fact tells
the study that made it. The project can be the object of a fact of a
study of another repository, for example "other-project uses
this-project". A study of this project does not change that fact, also
when its brief does not give it.

The `magi` service (`service:magi`) owns the records. Thus a study changes
only the records of studies, never a record that a person made. The
readers are the subjects and groups that the starter gives. The default
reader is the starter. A person can read the project knowledge only as a
reader. Two studies can name the same thing (for example a database), and
a later study finds the project of an earlier study. Then `put-entity`
adds the readers of the new study to the readers of the entity. It never
removes a reader. The prompt context of a persona turn (`knowledgeContext`) then
gives the records that match a question of that person.

The records are trusted (`own`). An operator starts each study, for a
repository of a runner of the installation, and the checks above remove
secrets and private addresses. A fact is short: the thing notes keep a
name of at most 5 words and a value of at most 14 words.

When the apprentice fails or stops before the brief is done, the learn
step keeps no records: a part of a brief would end the facts of the
sections that it does not have. A brief with no section other than "What
it is" is a failure too (`no-sections`): the learn step keeps no records
and tells the person. A section calls the model one more time after a
bad answer, as a section of a document does (see "Documents"). When a
model call of the thing notes fails again, the step fails before it ends
a fact, and the workflow runs the step again.

## Documents

People also keep notes outside a repository: how-to notes, lessons
learned, and setup notes of tools. The operation `learn-document` (scope
`magi:operate`, or a subject in `MAGI_ADMINS`) prepares the graph from
such a document, the same way as a study. The import is a workflow run
of Magi (`document-import`, `magi/compose/document.go`). Its one step
`import` is in Magi, on the queue `magi.document`. It has no environment
and no apprentice. The CLI command is `magi learn` (`magi/README.md`).

Each section of a document is one model call. The gateway route of the
API ends a request after 120 seconds. Thus the call does not wait for the
import:

1. `learn-document` checks the request and keeps the text as an artifact
   of the caller. It starts the run and answers at once with the import:
   its id and the status `running`.
2. The step reads the document. It runs with the context of the worker,
   not with the context of the call. The run survives a restart of the
   magi pod: when Magi stops, it gives the step back, and the step runs
   again when Magi starts.
3. `get-document-import` (the same scope) tells the state of an import of
   the caller: `running`, `done`, `failed`, or `cancelled`. A done import
   has the counts of the records (see below). A failed import has the
   reason. The import of an other subject is not found (code 404).

`magi task ID` also shows the run, and `magi cancel ID` stops it.

The request has the title, the text, the source, and the readers. The
source is a short locator of the document, for example a file name. It
identifies the document for a later import. The text has at most 200 KB
(204800 bytes). Magi refuses a longer text with code 400.

The step reads the document as follows:

1. It splits the document into sections at its Markdown headings. The
   text before the first heading is a section too.
2. Each list item is one statement. Each sentence of a paragraph is one
   statement. Each line of a code block is one command.
3. It drops each statement that the checks of a study refuse (see
   "Studies"). A document has no upstream. Thus the step drops each
   statement with a URL. A heading that the checks refuse is dropped too,
   and the statements of its section stay. Magi refuses a title that the
   checks refuse. The result tells the count of the dropped statements.
4. The thing notes read each section, as they read a section of a
   brief. The text names the document and the section. At most 3 model
   calls run at one time. The attribute `parallel` of the first model of
   the thing notes in the catalog can make this number smaller, for
   example `"parallel": "1"` for an engine with one slot. The step writes
   the facts of the sections in the order of the document.

The step writes these records:

- One entity of kind `document`. The label is the title. The summary is
  the first paragraph, or the first three statements when the document
  has no paragraph. The summary has at most 1000 characters. The external
  reference has the system `document`, and the locator is the source.
  When an other entity of the magi service has the title as its label or
  alias, the label is `TITLE (SOURCE)`. Without this, `put-entity` makes
  a second document with the same title the same entity, and changes a
  thing with the same name into a document.
- Claims. A fact must name a thing of the document as its subject or its
  object: the document has the name as whole words. "It" and "the
  project" name no thing. A fact is not limited to one project.
- Procedures. A section is a procedure when its heading starts with "How
  to", "Run", "Deploy", "Build", "Install", "Set up", "Fix", or "Release",
  or when more than half of its items are commands. The name is
  `LABEL: HEADING`. The steps are the statements of the section, as text.
  The procedure is about the document entity and the things of the facts
  of its section. The steps fit the limit of the store (see "Long
  procedures").
- One episode of kind `import` with the title `Import of SOURCE`. Its
  entities are the document and the things of the facts of the import.
  The search uses it: the facts with evidence to this episode are the
  facts of the document (see "Queries").
- Evidence from each new record to the episode.

The result of a done import has the id of the document entity and of
the episode, and these counts: the new or changed entities, the new facts, the changed
facts, the ended facts, the new procedures and procedure revisions, the
dropped statements, and the dropped procedures. A fact that an other import or a study made
before counts as new when no import of the same source gave it.

A second import of the same source updates the records of the first. The
study and the document use the same code for this (`importer` in
`magi/compose/study.go`):

- The step finds the episodes of the earlier imports of the source on the
  document entity. It reads the facts of the things of these episodes.
- A fact whose oldest evidence points to an episode `Import of SOURCE`
  is a fact of an earlier import. When the new text does not give it, it
  ends, as a fact of a study.
- A relation with one value gets an `update` when the value changed.
- A procedure with the same name gets a new revision when its steps
  changed.
- The facts of other imports, of studies, and of people never change.
- The summary of the document changes to that of the new text. A new
  title of the same source changes the label.

The magi service (`service:magi`) owns the records. The import of the
answer of an investigation is different: the person who asked owns its
records (see "Answers of investigations"). The readers are the
subjects and groups of the request. The default reader is the caller. A
thing that a study or an other import made gets the readers of this
import too, as for a study. The records are trusted (`own`): an operator
sends the document, and the document is a note of the people of the
installation, not text from a web page, from mail, or from other people.

An import that fails part way says so:

- The import fails, and `get-document-import` tells the reason. A failed
  import does not run again.
- The episode of the import tells that it is incomplete. Its summary is
  `The import of the document "TITLE" (SOURCE) for CALLER is incomplete:
  REASON. ...`, with the counts of the records until then. Its outcome is
  `incomplete, N records`. Its entities are the things of the facts until
  then.
- No fact of an earlier import ends. The step ends facts only after it
  read all sections. When a model call of the thing notes fails, the
  import fails before it ends a fact.
- A section calls the model one more time after an answer that is not
  JSON. A cut answer is such an answer. A section also calls again after
  a model error that a second call can pass: status 429 or 5xx, a broken
  connection, or a timeout. A second failure fails the import. The
  conversation note taker does not call again.
- An import has at most 30 minutes. After that time it stops, and the
  reason is `the import took more than 30m0s, the limit of one import`.

To repair a failed import, send the document again with the same source.
The new import finds the facts of the incomplete episode, as the facts
of an earlier import, and replaces them.

### Long procedures

The knowledge store keeps at most 4096 bytes of the steps of a procedure
(`maxText` of `primitives/knowledge/server`). On 2026-12-28 the import of
a note of 239 lines failed with `rpc 400: steps is too long`. Thus a study
and a document import fit the steps before `put-procedure`
(`fitSteps` in `magi/compose/study.go`):

1. Each statement of the section is one step. The step keeps all of its
   statement: Magi never cuts a command.
2. Magi keeps the steps in order while they fit.
3. The last step tells how many steps are not there. It also tells where
   all the steps are: the section and the document, or the section and
   the page of the brief.

When the store refuses a procedure all the same, the import continues.
The import keeps its facts and counts the procedure as dropped. The
summary of the episode and the line of `magi learn` tell the count of the
dropped procedures.

### Answers of investigations

The graph learns the answer of an investigation. Before, only the persona
got the answer. On 2026-12-28 the next ask of the same question got the
same thin records: the answer from the records had a term share of 0.32,
and the answer of the investigation had 0.83.

When the apprentice finishes with an answer, the step `answer` starts a
document import (`magi/compose/investigation.go`, `learnAnswer`):

- The title is the title of the investigation.
- The text is the answer of the apprentice.
- The source is `investigation RUN, repository REPO`. When the run has no
  repository, the source is `investigation RUN`.
- The person who asked is the owner of the import and the first reader.
  The person also owns the records of the import: the episode, the
  document, its facts, its procedures, and the things that the answer
  makes. Thus the person can fix or retract a wrong answer. An other
  reader can only dispute it (see "Disputes"). The import acts for the
  person (`act_for`).
- When the answer names a thing that the `magi` service owns (a thing of
  a study or of an other document), the answer uses that thing. Magi
  does not make a copy for the person. The thing keeps its owner, and it gets the
  readers of the answer. The facts of the answer about the thing are of
  the person. The records of a study and of an other document stay of the
  `magi` service.
- When the title of the answer is the name of a thing of the `magi`
  service or of the person, the label of the document also has the
  source.
- The readers of the newest study of the same repository are also
  readers. The study must be a run of `study` with the status
  `succeeded` and the result `learned`. A failed study, a cancelled
  study, and a study that kept no records give no readers. Magi removes
  the copies and checks the readers again (`importReaders`).
- When the run has no repository or no such study exists, the person who
  asked is the only reader. When Magi cannot list the studies, the person
  who asked is the only reader, and Magi logs a warning. The import
  starts in each of these cases.
- The episode of the import refers to the investigation run (a reference
  of kind `workflow-run`).
- The key of the run is `answer:RUN`. An answer step that runs again
  starts no second import.

The records are trusted (`own`), as the records of a study: the
apprentice read the repository. A failed answer, an empty answer, and a
partial answer (a limit or a guard stopped the apprentice) start no
import. A failure of the import does not change what the person gets.
Magi logs a start that fails. An import that fails after its start is a
failed run of `document-import`, as each other import.

Until 2026-12-30, the `magi` service owned the records of an answer. Thus
no person could fix or retract a wrong answer. Magi corrects these records
at each start (`FixAnswerOwners` in `magi/compose/investigation.go`):

1. Magi searches the import episodes of the `magi` service for the word
   `investigation`. The title of the import of an answer has this word.
   Magi keeps each episode with a reference of kind `workflow-run`.
2. When the run is an investigation, Magi gives the records of the
   episode to the owner of the run (`reown`).
3. When the run is gone, the records stay as they are. When the run is
   not an investigation, the records stay as they are.

A moved import is of the person, so the next start does not find it
again. When Magi cannot do the step, it logs a warning and tries again
after 30 seconds.

The owner decided the readers of the study on 2026-12-29. The readers of
the study records already read what the apprentice found in the
repository. Thus the answer adds no new exposure. The next person who asks
the same question gets the answer from the records. On 2026-12-28 the
second ask had a score of 0.67 with no investigation for the owner, but
the other readers got only the thin records.

## Read-only runners

An investigation reads data on a server (for example the disk array of a
storage server) through a runner on that server. The runner connects out to
Magi. A runner for reading obeys these rules:

- The runner has a command list. Each item is a program and the arguments
  or subcommands that it permits, for example `mdadm --detail`,
  `smartctl -a /dev/sd?`, `journalctl -k --since`. The runner refuses a
  command that is not in the list. It runs the program directly, not
  through a shell.
- The runner keeps the list in its own configuration on the server. Magi
  cannot change it. To add a command, Magi sends a request. A person (not
  the agent that asked) reviews it and changes the list on the server.
- The runner runs as a user with no write access to the system, with
  `NoNewPrivileges`, a read-only file system view, and no network except
  the connection to Magi. A command that needs root (for example
  `smartctl`) uses a fixed `sudo` rule for that command line only.
- The runner records each command, its arguments, its exit status, and the
  hash of its output in the episode.

This design is a plan. It is not implemented yet.

## Tests

`evals/knowledge/` has frozen evaluation sets and a runner. A set says
facts to a persona in conversation, asks questions, does changes, and
checks the replies. Each run uses a new subject. See
`evals/knowledge/README.md`.
