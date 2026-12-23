-- Sign-in moved to linkchain. The pending browser logins of the old
-- sign-in are of no use.
DROP TABLE IF EXISTS identity_logins;

-- Login sessions of the old sign-in. A user token can be refreshed until
-- expires_ms. New sessions are not made: people sign in with linkchain.
CREATE TABLE IF NOT EXISTS identity_sessions (
  session_id       text   PRIMARY KEY,
  subject          text   NOT NULL,
  user_id          text   NOT NULL,
  domain           text   NOT NULL,
  authenticated_ms bigint NOT NULL,
  expires_ms       bigint NOT NULL,
  revoked_ms       bigint
);
CREATE INDEX IF NOT EXISTS identity_sessions_subject ON identity_sessions (subject, expires_ms DESC);
ALTER TABLE identity_sessions ADD COLUMN IF NOT EXISTS name text NOT NULL DEFAULT '';

-- Machine subjects (inference:<name>, runner:<name>) that renew their own
-- tokens. A token issued before not_before_ms cannot renew: set it to the
-- current time to stop a machine at the expiry of its current token.
CREATE TABLE IF NOT EXISTS identity_machines (
  subject       text   PRIMARY KEY,
  first_ms      bigint NOT NULL,
  renewed_ms    bigint NOT NULL,
  not_before_ms bigint NOT NULL DEFAULT 0
);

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
