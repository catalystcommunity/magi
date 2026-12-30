# knowledge

The knowledge primitive keeps what Magi knows. `docs/knowledge.md` gives the
design: the record types, the three kinds of change, access, and queries.

| Record | Holds |
| --- | --- |
| Entity | A thing with an identity: label, aliases, summary, properties, and an optional reference to a record in another system (`external`). |
| Claim | One statement: subject (an entity), relation, and an object (an entity) or a value. It has the time when it was true, a confidence, and evidence. |
| Episode | A thing that occurred, with references to its records (utterances, workflow runs, artifacts). |
| Procedure | How to do a thing. Each put makes the next revision. |
| Evidence | A link from a record to the record that supports, contradicts, or mentions it. |
| Change | One row of the history of a record. |
| Dispute | A reader who does not agree with a record. |
| Group | A set of subjects that can own and read records together. |

The knowledge store does not keep evidence bytes. The artifacts primitive
keeps them.

## API

Contract: `contracts/knowledge.csil`, service `KnowledgeService`.

| Operation | Behavior |
| --- | --- |
| `put-entity` | Returns the entity with the same owners and external reference, or with the same owners, kind, and label or alias (case is ignored). It adds the new aliases and the absent fields. Otherwise it makes an entity. An entity of kind `thing` takes the new kind. |
| `self` | Returns the entity of the caller (kind `person`, alias `me`). It makes the entity when there is none. |
| `assert-claim` | Returns the current claim with the same owners, subject, relation, and object or value, and adds the evidence. Otherwise it makes a claim. |
| `change` | `fix`, `update`, or `retract` of a record (see "Changes"). |
| `merge`, `unmerge` | Moves the claims, episodes, procedures, and evidence of one entity to another. The label becomes an alias. `unmerge` reverts it. |
| `undo` | Reverts one `create`, `fix`, `update`, `retract`, or `merge`: the record gets its state from before the change (`docs/knowledge.md`, "Audit and undo"). |
| `record-episode` | Makes an episode. With `id`, changes it and adds to its lists. With `key`, a second request with the same key makes nothing and gives the first episode. |
| `reown` | Gives an episode and the records of that episode alone new owners, with their evidence, history rows, and disputes. A record that an other episode also supports keeps its owners. Only an owner of the episode can do it. An undo cannot revert it. |
| `put-procedure` | Adds the next revision of a procedure. |
| `link-evidence` | Adds or changes evidence of a record. |
| `dispute`, `resolve-dispute`, `list-disputes` | A reader disputes a record. An owner accepts or rejects it. |
| `open-disputes` | The open disputes of a list of records (at most 256 ids) that the caller can read. Each reader sees the disputes of the other readers. |
| `put-group` | Makes a group, or changes a group that the caller owns. |
| `search` | Records that have any of the words of the text, and entities whose label is similar to a part of the text. A document also matches by its facts. Without text, the records that changed last. |
| `about` | One entity, its claims in the two directions, the entities that they name, its episodes and procedures, the evidence, and the open disputes. With `text`, a document also gives at most 20 of its facts that match the text (`facts`), the best match first, and their entities. With a `text` that names an other entity (its label, of 4 or more letters, is whole words of the text), `matched` has the ids of at most 20 of its current claims that match the other words of the text, the best match first. |
| `named` | The things that a text names: the current, trusted entities of kind `thing` that the caller can read, whose label (of 4 or more letters) is whole words of the text, and that the name rule of `matched` accepts. One entity for each label, the label with the most words first. Of the entities with one label: the label as it is written in the text, then the most current claims that point to it, then the lowest id. |
| `neighbors` | The entities at most `depth` (maximum 3) claims from an entity. |
| `timeline` | Episodes, claims, and changes in a period. |
| `history` | The changes of one record, oldest first. Owners only. With no `id`: the changes of all records that the caller owns, newest first (an audit log). `since_ms` and `limit` cut the list: `limit` 0 gives 100, and the maximum is 1000. A cut list keeps the newest changes. |
| `get` | One record of any type. A change id (`chg_`) gives the change, when the caller owns it. |

### Changes

| Operation | Records | Effect |
| --- | --- | --- |
| `fix` | all | Changes the fields in `set` in place. The history keeps the old values. When a fix changes the object of a claim, the old object entity is retracted too if nothing else uses it (same owners, no external reference, no summary, no other claim, episode, procedure, or merged entity). The change names it in `after.removed`. |
| `update` | claims | Ends the claim (`valid_to_ms`, status `ended`, `replaced_by`) and makes the claim that replaces it. |
| `retract` | all | Removes the record from all queries. An entity takes its claims with it. With `erase`, the rows are deleted and the history keeps no content. |

A `put-entity`, a `record-episode` with `id`, a `link-evidence`, or a
`put-group` that changes an existing record writes an `edit` row. The row
has the old and the new values of the changed fields. A put that changes
no field writes no row. Each row of the history has `via` (the caller that
used `act_for`), `origin` (a JSON object of at most 2048 bytes from the
request), and `undoes` (the change that an undo reverts, or the merge that
an unmerge reverts).

A change of a claim marks the claims that have it in `derived_from` as
`stale`. A claim with no supporting evidence and no `authored_by` has
`supported: false`.

Claims are current by default. `at_ms` gives the claims that were true at
that time. `include_ended` also gives the ended claims.

## Access

- Each record has `owners` and `readers`: subjects (`user:...`,
  `service:...`) and groups (`group:...`). A group has members.
- Owners read and change a record. Readers read it and can dispute it.
- A caller can set owners only to itself and to the groups that it is a
  member of. A caller with `knowledge:act-as` acts for the subject in
  `act_for` and can set all owners.
- `knowledge:admin` permits all operations.
- `undo`: a person undoes the changes of their own records. Another caller
  needs `knowledge:admin` or the exact scope `knowledge:undo` (a wildcard
  of another scope does not give it). The current owners of the record
  decide.
- `knowledge:read-all` permits `all` on `search`, `about`, and `neighbors`:
  the records of all owners. It permits no write. The admin views of an
  operator use it (decision record 0022). `all` without the scope gives
  "denied".
- A record that the caller cannot read gives "not found".
- A claim needs a subject and an object that the caller can read. Its owners
  are the caller by default, also when the entity has other owners. This is
  "an own claim" (`docs/knowledge.md`, "Access").

## Configuration

| Flag | Variable | Default |
| --- | --- | --- |
| `-listen` | `MAGI_LISTEN` | `:8080` |
| | `MAGI_LINKCHAIN_ISSUER`, `MAGI_LINKCHAIN_JWKS` | none (required). The issuer of the linkchain tokens and its JWKS (`lib/authn/README.md`). |
| `-database-url` | `MAGI_DATABASE_URL` | none (required). PostgreSQL URL. |

The process applies its schema at startup. It needs the `pg_trgm` extension
(a trusted extension: the owner of the database can make it).

A database of the first schema (tables `nodes`, `edges`, `evidence`) is
changed at startup: the tables become `legacy_nodes`, `legacy_edges`, and
`legacy_evidence`, and their rows are copied once into entities, claims,
and evidence with the same IDs.

## Run

```sh
MAGI_LINKCHAIN_ISSUER=https://linkchain.example.local \
MAGI_LINKCHAIN_JWKS=https://linkchain.example.local/jwks/magi.json \
MAGI_DATABASE_URL=postgres://knowledge@db.example.local/knowledge \
go run ./cmd/knowledge
```

## Test

```sh
go vet ./... && go test ./...
MAGI_TEST_DATABASE_URL='postgres://magi:magi-test@127.0.0.1:55432/postgres?sslmode=disable' go test ./...
```

The integration tests make a new database for each test and drop it after.
They use the real HTTP transport and the generated client. They skip when
`MAGI_TEST_DATABASE_URL` is not set.

## Speed

`search` computes the full score of an entity (`entityScore`) only for a
few hundred candidates. The candidates come from indexes:

- The entities whose search text matches, and the entities with a current
  `is-a` claim that matches. A first rank from stored columns selects the
  best 300 of them (two times the limit when the limit is more than 150).
- The entities whose label is whole words of the text. Thus a named thing
  is always a candidate.
- The entities whose label is similar to the whole text (the `%` operator
  of `pg_trgm`).
- The documents with a fact that matches. A fact of a document is a claim
  whose evidence points to an import episode that names the document. The
  index `evidence_ref` finds the evidence of an episode.

Each search counts the entities that the caller can read (N, at most
10,000) and, for each word of the text, the entities that have the word
(df, at most 1,000). The weight of a word is ln(1 + N / df) / ln(1 + N)
(`docs/knowledge.md`, "Queries").

Each entity has two stored columns for the search. `describe` is the
tsvector of the summary and of the values of the current `is-a` claims.
`links` is the count of the current links. Triggers change them in the
transaction of each change. The first start after an upgrade computes
them for the existing rows.

The queries of the record types run at the same time. `about` runs its
queries at the same time. `neighbors` reads one depth at a time and stops
at the limit.

The benchmark seeds 10 times the data of the development installation of
2026-12-08: 45,000 entities and 60,000 claims (18,000 `is-a` claims, 6,000
values, and 36,000 links with a long-tail degree: "Magi" has 4,700 links).
There are 12 users and 2 groups, and 20% of the records have readers. It
measures the time of the store call, 30 times for each query. "all" is a
call with `all`. "user" is a normal principal: the owner of 40% of the
records and a member of the two groups. Search has limit 20. About and
neighbors (depth 3, limit 100) use "Magi" and two other things.

| Call | Access | p95 before (ms) | p50 after (ms) | p95 after (ms) |
| --- | --- | --- | --- | --- |
| search: one word | all | 352.9 | 14.7 | 18.3 |
| search: two words | all | 531.6 | 11.8 | 24.9 |
| search: name | all | 279.7 | 2.2 | 10.0 |
| search: installation ("magi") | all | 483.2 | 14.2 | 15.8 |
| search: question | all | 1359.9 | 49.5 | 52.4 |
| search: no match | all | 197.3 | 1.7 | 1.9 |
| about | all | 107.5 | 0.4 | 14.1 |
| neighbors depth 3 | all | 84.8 | 1.6 | 2.3 |
| search: one word | user | 215.6 | 15.3 | 17.7 |
| search: two words | user | 311.2 | 14.1 | 24.9 |
| search: name | user | 156.0 | 6.1 | 13.2 |
| search: installation ("magi") | user | 324.6 | 16.6 | 18.2 |
| search: question | user | 1100.6 | 32.5 | 45.1 |
| search: no match | user | 140.7 | 0.7 | 1.9 |
| about | user | 49.5 | 0.4 | 10.1 |
| neighbors depth 3 | user | 59.7 | 1.7 | 5.4 |

Run the benchmark (PostgreSQL 18 on the development machine, 16 cores):

```sh
tools/test-db.sh -- sh -c 'cd primitives/knowledge && GOWORK=off go test -count=1 -tags knowledgebench -run TestSearchBenchmark -v ./store'
```

`TestSearchSpeed` is a normal database test with the same data and fewer
rounds. It fails when a p95 is more than 200 ms.

The weights of the words and the document part (2026-12-28) made a
search slower. The counts are of one run on the same machine, before and
after the change, p50 / p95 in ms:

| Call | Access | Before | After |
| --- | --- | --- | --- |
| search: one word | all | 15.2 / 18.7 | 20.5 / 24.0 |
| search: two words | all | 11.9 / 25.7 | 17.4 / 32.3 |
| search: name | all | 2.2 / 9.9 | 5.7 / 16.8 |
| search: question | all | 50.6 / 53.3 | 55.7 / 65.5 |
| search: one word | user | 16.1 / 18.2 | 23.3 / 27.5 |
| search: name | user | 6.0 / 14.0 | 11.4 / 23.3 |
| search: question | user | 33.8 / 43.7 | 47.8 / 59.3 |

A count of all entities for N added 6 to 8 ms. Thus N counts at most
10,000 entities.

The length part of the document part (2026-12-28) computes the mean
length of the documents of the caller. The benchmark data has no
documents, so its counts do not change. In a store with 108 documents of
30 facts each, a question that matches all documents took 115 ms in place
of 102 ms. The mean length takes most of this time.

## Limits

- The search is full-text (English) and similar-label search. There is no
  embedding search yet.
- The similar-label candidates compare a label with the whole text. For a
  text of one to three words, they find the labels that the search found
  before. For a longer question, a label that is similar to a word of the
  question ("Riveria" for "Rivera") is not always found when the label has
  no word of the question.
- When more than 300 entities match, the first rank does not use the label
  parts. Thus an entity whose label is similar to the text, but not whole
  words of it, can be cut. A name is never cut.
- A question with many common words is slower. A question that matches
  10,000 entities takes about 50 ms.
- A weight of a word counts at most 1,000 entities with the word and
  10,000 entities in all. Past these counts, a weight does not change.
- `magi` does not yet keep a group for the audience of each shared persona.
- An investigation does not yet record episodes or procedures (see
  `docs/knowledge.md`, "Investigations").
