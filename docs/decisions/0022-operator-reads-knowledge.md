# 0022 An operator can read the knowledge of all people

Status: accepted

## Decision

An operator of the installation can read the knowledge graph of all
people in the Admin views: the entities, the facts, and the links between
them, with the owners of each record.

- Magi reads with the scope `knowledge:read-all` of its service token and
  the field `all` of `search`, `about`, and `neighbors`. The scope permits
  no write. Magi does not get `knowledge:admin` for this view.
- Magi checks that the caller is an operator (role `admin.knowledge`)
  before each call, and it logs each call with the caller subject.
- The views only read. An operator changes a record of a different person
  only as that person does: through the person and the persona.

## Reason

On 2026-12-04 the person who operates the installation asked to explore
the knowledge graph of the entire system from the Admin view. A graph of
one person shows only that person's records. To find what the note taker
recorded, where a fact is missing, and which records are copies, the
operator must see the records of all people.

The knowledge of a person is private to that person and the groups of
the person. The operator is a person who has the database already; this
view puts no record outside the installation. The log of each call shows
who read what.

## Limits

- Any operator reads all records. There are no roles for each view yet
  (`admin.knowledge` is a name for the log).
- The view shows at most 100 entities for a search and 100 linked
  entities of an entity.

## Done when

An operator opens Admin, Knowledge graph, finds an entity of a different
person, and sees its facts, its owners, and the graph of its links. A
person who is not an operator gets "denied".
