-- Sign-in moved to linkchain. The pending browser logins of the old
-- sign-in are of no use.
DROP TABLE IF EXISTS identity_logins;

-- The old sign-in and the magi1 tokens are removed (lib/authn/README.md).
-- This migration drops their state: the login sessions (identity_sessions)
-- and the renewal state of the machines (identity_machines). list-users
-- still names the people of the old sessions, so the migration first
-- copies each subject, its newest sign-in, and the name of its newest
-- session that has one, to identity_known_users. The copy runs only while
-- identity_sessions is there, so it runs once.
CREATE TABLE IF NOT EXISTS identity_known_users (
  subject      text   PRIMARY KEY,
  last_seen_ms bigint NOT NULL,
  name         text   NOT NULL DEFAULT ''
);
-- A database of a version before the name column gets it, so the copy
-- reads the same columns in each database.
ALTER TABLE IF EXISTS identity_sessions ADD COLUMN IF NOT EXISTS name text NOT NULL DEFAULT '';
DO $$
BEGIN
  IF to_regclass('identity_sessions') IS NOT NULL THEN
    INSERT INTO identity_known_users (subject, last_seen_ms, name)
      SELECT subject, max(authenticated_ms),
        coalesce((array_agg(name ORDER BY authenticated_ms DESC) FILTER (WHERE name <> ''))[1], '')
      FROM identity_sessions GROUP BY subject
      ON CONFLICT (subject) DO NOTHING;
  END IF;
END $$;
DROP TABLE IF EXISTS identity_sessions;
DROP TABLE IF EXISTS identity_machines;

-- Act-as grant requests that wait for the browser callback. The nonce is
-- stored only as a SHA-256 hex digest.
CREATE TABLE IF NOT EXISTS identity_grant_requests (
  nonce_hash  text   PRIMARY KEY,
  owner       text   NOT NULL,
  domain      text   NOT NULL,
  user_id     text   NOT NULL,
  audience    text   NOT NULL,
  return_url  text   NOT NULL DEFAULT '',
  created_ms  bigint NOT NULL,
  expires_ms  bigint NOT NULL,
  grant_id    text   NOT NULL DEFAULT ''
);

-- Act-as grants that Magi holds. audience is "<user_id>@<domain>/<app_id>".
-- grant_bytes is the newest signed grant (CBOR SignedActAsGrant). A grant
-- is not a secret: only Magi's application keys can present it.
CREATE TABLE IF NOT EXISTS identity_grants (
  grant_id           text   PRIMARY KEY,
  owner              text   NOT NULL,
  domain             text   NOT NULL,
  audience           text   NOT NULL,
  scopes             text[] NOT NULL,
  grant_bytes        bytea  NOT NULL,
  expires_ms         bigint NOT NULL,
  renewable_until_ms bigint NOT NULL,
  created_ms         bigint NOT NULL,
  updated_ms         bigint NOT NULL,
  state              text   NOT NULL DEFAULT 'active'
);
CREATE INDEX IF NOT EXISTS identity_grants_owner ON identity_grants (owner, audience, created_ms DESC);

-- identity_credentials (the credentials of people) moved to the primitive
-- credentials. Its copy migration reads this table, so it stays in an
-- existing database. A later change drops it.

-- Role assignments. The primitive does not know the meaning of a role:
-- Magi defines which role names exist and what they permit.
CREATE TABLE IF NOT EXISTS identity_roles (
  subject    text   NOT NULL,
  role       text   NOT NULL,
  granted_by text   NOT NULL,
  granted_ms bigint NOT NULL,
  PRIMARY KEY (subject, role)
);
CREATE INDEX IF NOT EXISTS identity_roles_role ON identity_roles (role);
