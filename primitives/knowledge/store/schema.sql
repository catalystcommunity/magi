-- The knowledge store (docs/knowledge.md). owners and readers are sorted
-- lists of subjects and groups. status is "current", "ended" (claims),
-- "merged" (entities), or "retracted". search_text is kept by the store.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE IF NOT EXISTS entities (
  id          text PRIMARY KEY,
  kind        text NOT NULL,
  label       text NOT NULL,
  aliases     text[] NOT NULL DEFAULT '{}',
  summary     text NOT NULL DEFAULT '',
  properties  jsonb NOT NULL DEFAULT '{}',
  ext_system  text,
  ext_locator text,
  ext_context text,
  owners      text[] NOT NULL,
  readers     text[] NOT NULL DEFAULT '{}',
  confidence  double precision NOT NULL,
  status      text NOT NULL DEFAULT 'current',
  merged_into text,
  created_ms  bigint NOT NULL,
  updated_ms  bigint NOT NULL,
  search_text text NOT NULL DEFAULT '',
  search      tsvector GENERATED ALWAYS AS (to_tsvector('english', search_text)) STORED
);
CREATE INDEX IF NOT EXISTS entities_owners ON entities USING gin (owners);
CREATE INDEX IF NOT EXISTS entities_readers ON entities USING gin (readers);
CREATE INDEX IF NOT EXISTS entities_search ON entities USING gin (search);
CREATE INDEX IF NOT EXISTS entities_label_trgm ON entities USING gin (lower(label) gin_trgm_ops);
CREATE INDEX IF NOT EXISTS entities_external ON entities (ext_system, ext_locator) WHERE ext_system IS NOT NULL;

CREATE TABLE IF NOT EXISTS claims (
  id            text PRIMARY KEY,
  subject       text NOT NULL REFERENCES entities(id),
  relation      text NOT NULL,
  object        text REFERENCES entities(id),
  value         text,
  valid_from_ms bigint,
  valid_to_ms   bigint,
  status        text NOT NULL DEFAULT 'current',
  replaced_by   text,
  confidence    double precision NOT NULL,
  authored_by   text,
  derived_from  text[] NOT NULL DEFAULT '{}',
  stale         boolean NOT NULL DEFAULT false,
  owners        text[] NOT NULL,
  readers       text[] NOT NULL DEFAULT '{}',
  created_ms    bigint NOT NULL,
  updated_ms    bigint NOT NULL,
  search_text   text NOT NULL DEFAULT '',
  search        tsvector GENERATED ALWAYS AS (to_tsvector('english', search_text)) STORED,
  CHECK ((object IS NULL) <> (value IS NULL))
);
CREATE INDEX IF NOT EXISTS claims_subject ON claims (subject);
CREATE INDEX IF NOT EXISTS claims_object ON claims (object);
CREATE INDEX IF NOT EXISTS claims_owners ON claims USING gin (owners);
CREATE INDEX IF NOT EXISTS claims_search ON claims USING gin (search);
CREATE INDEX IF NOT EXISTS claims_derived ON claims USING gin (derived_from);

CREATE TABLE IF NOT EXISTS episodes (
  id           text PRIMARY KEY,
  kind         text NOT NULL,
  title        text NOT NULL,
  summary      text NOT NULL DEFAULT '',
  started_ms   bigint NOT NULL,
  ended_ms     bigint,
  participants text[] NOT NULL DEFAULT '{}',
  entities     text[] NOT NULL DEFAULT '{}',
  refs         jsonb NOT NULL DEFAULT '[]',
  procedure    text,
  outcome      text,
  owners       text[] NOT NULL,
  readers      text[] NOT NULL DEFAULT '{}',
  status       text NOT NULL DEFAULT 'current',
  created_ms   bigint NOT NULL,
  updated_ms   bigint NOT NULL,
  search_text  text NOT NULL DEFAULT '',
  search       tsvector GENERATED ALWAYS AS (to_tsvector('english', search_text)) STORED
);
CREATE INDEX IF NOT EXISTS episodes_owners ON episodes USING gin (owners);
CREATE INDEX IF NOT EXISTS episodes_entities ON episodes USING gin (entities);
CREATE INDEX IF NOT EXISTS episodes_started ON episodes (started_ms);
CREATE INDEX IF NOT EXISTS episodes_search ON episodes USING gin (search);
-- key: a second record-episode with the same key gives the first episode.
ALTER TABLE episodes ADD COLUMN IF NOT EXISTS key text;
CREATE UNIQUE INDEX IF NOT EXISTS episodes_key ON episodes (key) WHERE key IS NOT NULL;

CREATE TABLE IF NOT EXISTS procedures (
  id          text PRIMARY KEY,
  name        text NOT NULL,
  goal        text NOT NULL,
  inputs      jsonb NOT NULL DEFAULT '{}',
  steps       text NOT NULL,
  definition  text,
  revision    bigint NOT NULL,
  status      text NOT NULL,
  entities    text[] NOT NULL DEFAULT '{}',
  owners      text[] NOT NULL,
  readers     text[] NOT NULL DEFAULT '{}',
  retracted   boolean NOT NULL DEFAULT false,
  created_ms  bigint NOT NULL,
  updated_ms  bigint NOT NULL,
  search_text text NOT NULL DEFAULT '',
  search      tsvector GENERATED ALWAYS AS (to_tsvector('english', search_text)) STORED
);
CREATE INDEX IF NOT EXISTS procedures_name ON procedures (name, revision);
CREATE INDEX IF NOT EXISTS procedures_owners ON procedures USING gin (owners);
CREATE INDEX IF NOT EXISTS procedures_search ON procedures USING gin (search);

CREATE TABLE IF NOT EXISTS evidence (
  id         text PRIMARY KEY,
  subject    text NOT NULL,
  ref_kind   text NOT NULL,
  ref        text NOT NULL,
  ref_title  text,
  stance     text NOT NULL,
  note       text,
  owners     text[] NOT NULL,
  retracted  boolean NOT NULL DEFAULT false,
  created_ms bigint NOT NULL,
  UNIQUE (subject, ref_kind, ref)
);
CREATE INDEX IF NOT EXISTS evidence_subject ON evidence (subject);
-- The search reads the facts of a document by the episode of its import
-- (documentFact in query.go).
CREATE INDEX IF NOT EXISTS evidence_ref ON evidence (ref);

CREATE TABLE IF NOT EXISTS changes (
  id        text PRIMARY KEY,
  record    text NOT NULL,
  operation text NOT NULL,
  actor     text NOT NULL,
  reason    text,
  before    text,
  after     text,
  utterance text,
  owners    text[] NOT NULL,
  at_ms     bigint NOT NULL
);
CREATE INDEX IF NOT EXISTS changes_record ON changes (record, at_ms);
CREATE INDEX IF NOT EXISTS changes_at ON changes (at_ms);
-- via: the caller that acted for the actor (act_for). origin: the JSON
-- object of the write request (persona, tool, utterance, run). undoes: the
-- change that this change reverts. seq: the order of the changes, also of
-- two changes in the same millisecond. A row of the schema before seq gets
-- a number when the column is added.
ALTER TABLE changes ADD COLUMN IF NOT EXISTS via text;
ALTER TABLE changes ADD COLUMN IF NOT EXISTS origin jsonb;
ALTER TABLE changes ADD COLUMN IF NOT EXISTS undoes text;
ALTER TABLE changes ADD COLUMN IF NOT EXISTS seq bigint GENERATED ALWAYS AS IDENTITY;
-- History and timeline filter the changes by owners.
CREATE INDEX IF NOT EXISTS changes_owners ON changes USING gin (owners);

CREATE TABLE IF NOT EXISTS disputes (
  id         text PRIMARY KEY,
  record     text NOT NULL,
  by_subject text NOT NULL,
  reason     text NOT NULL,
  proposed   text,
  state      text NOT NULL,
  resolution text,
  owners     text[] NOT NULL,
  created_ms bigint NOT NULL,
  updated_ms bigint NOT NULL
);
CREATE INDEX IF NOT EXISTS disputes_owners ON disputes USING gin (owners);

CREATE TABLE IF NOT EXISTS groups (
  id         text PRIMARY KEY,
  label      text NOT NULL,
  members    text[] NOT NULL,
  owners     text[] NOT NULL,
  updated_ms bigint NOT NULL
);
CREATE INDEX IF NOT EXISTS groups_members ON groups USING gin (members);

-- The search keeps two columns of each entity, so that it does not compute
-- them for each row that matches (see entityScore in query.go):
--   describe: the tsvector of the summary and of the values of the current
--     is-a claims, with the parts of the words with a slash.
--   links: the count of the current claims that link the entity to a
--     different entity, of all owners.
-- The triggers keep them in the transaction of each change, also for a
-- merge, an unmerge, and an erase. A row of the schema before these
-- columns has NULL in them, and migrate (store.go) computes them one time.
ALTER TABLE entities ADD COLUMN IF NOT EXISTS links integer;
ALTER TABLE entities ALTER COLUMN links SET DEFAULT 0;
ALTER TABLE entities ADD COLUMN IF NOT EXISTS describe tsvector;
-- The label as words (nameLabel in query.go): the search finds the
-- entities whose label is whole words of the text.
CREATE INDEX IF NOT EXISTS entities_name ON entities ((trim(regexp_replace(lower(label), '[^[:alnum:]]+', ' ', 'g'))));
-- The current is-a claims: the search finds an entity by them.
CREATE INDEX IF NOT EXISTS claims_isa_search ON claims USING gin (search) WHERE relation = 'is-a' AND status = 'current';
CREATE INDEX IF NOT EXISTS claims_isa ON claims (subject) WHERE relation = 'is-a' AND status = 'current';

-- trust: "own" or "untrusted" (docs/knowledge.md, "Trust"). An untrusted
-- record is text of a web page, of mail, or of other people that no person
-- confirmed. Only a promote makes it "own". The rows from before the column
-- get "own": decision record 0026, decision 4.
ALTER TABLE entities ADD COLUMN IF NOT EXISTS trust text NOT NULL DEFAULT 'own' CHECK (trust IN ('own', 'untrusted'));
ALTER TABLE claims ADD COLUMN IF NOT EXISTS trust text NOT NULL DEFAULT 'own' CHECK (trust IN ('own', 'untrusted'));
ALTER TABLE episodes ADD COLUMN IF NOT EXISTS trust text NOT NULL DEFAULT 'own' CHECK (trust IN ('own', 'untrusted'));
ALTER TABLE procedures ADD COLUMN IF NOT EXISTS trust text NOT NULL DEFAULT 'own' CHECK (trust IN ('own', 'untrusted'));

-- knowledge_slash_parts is t, followed by each word of t that has a slash,
-- with spaces for the slashes (withSlashParts in records.go).
CREATE OR REPLACE FUNCTION knowledge_slash_parts(t text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT concat_ws(' ', t, (SELECT string_agg(replace(m[1], '/', ' '), ' ') FROM regexp_matches(t, '\S*/\S*', 'g') m))
$$;

-- knowledge_describe is the describe column of entity $1 with summary $2.
CREATE OR REPLACE FUNCTION knowledge_describe(text, text) RETURNS tsvector LANGUAGE sql STABLE AS $$
  SELECT to_tsvector('english', knowledge_slash_parts(concat_ws(' ', $2,
    (SELECT string_agg(c.value, ' ' ORDER BY c.created_ms, c.id) FROM claims c WHERE c.subject = $1 AND c.relation = 'is-a' AND c.status = 'current'))))
$$;

CREATE OR REPLACE FUNCTION knowledge_entity_describe() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.describe := knowledge_describe(NEW.id, NEW.summary);
  RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER entities_describe BEFORE INSERT OR UPDATE OF summary ON entities
  FOR EACH ROW EXECUTE FUNCTION knowledge_entity_describe();

-- knowledge_claim_search changes links and describe of the entities of a
-- claim that is made, changed, or deleted.
CREATE OR REPLACE FUNCTION knowledge_claim_search() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  was boolean := TG_OP <> 'INSERT' AND OLD.status = 'current' AND OLD.object IS NOT NULL AND OLD.object <> OLD.subject;
  now_link boolean := TG_OP <> 'DELETE' AND NEW.status = 'current' AND NEW.object IS NOT NULL AND NEW.object <> NEW.subject;
  same boolean := TG_OP = 'UPDATE' AND NEW.subject = OLD.subject AND NEW.object IS NOT DISTINCT FROM OLD.object;
BEGIN
  IF was AND NOT (now_link AND same) THEN
    UPDATE entities SET links = links - 1 WHERE id IN (OLD.subject, OLD.object);
  END IF;
  IF now_link AND NOT (was AND same) THEN
    UPDATE entities SET links = links + 1 WHERE id IN (NEW.subject, NEW.object);
  END IF;
  IF TG_OP <> 'INSERT' AND OLD.relation = 'is-a' THEN
    UPDATE entities SET describe = knowledge_describe(id, summary) WHERE id = OLD.subject;
  END IF;
  IF TG_OP <> 'DELETE' AND NEW.relation = 'is-a' AND (TG_OP = 'INSERT' OR OLD.relation <> 'is-a' OR NEW.subject <> OLD.subject) THEN
    UPDATE entities SET describe = knowledge_describe(id, summary) WHERE id = NEW.subject;
  END IF;
  RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER claims_search AFTER INSERT OR DELETE OR UPDATE OF subject, object, relation, value, status ON claims
  FOR EACH ROW EXECUTE FUNCTION knowledge_claim_search();
