-- Credentials that people gave Magi for systems without act-as grants.
-- value_enc is AES-256-GCM (nonce || ciphertext); the additional data is
-- "<owner>\n<system>". The columns are those of identity_credentials of
-- the identity primitive, so a copied row decrypts with no change.
CREATE TABLE IF NOT EXISTS credentials (
  owner      text   NOT NULL,
  system     text   NOT NULL,
  label      text   NOT NULL DEFAULT '',
  value_enc  bytea  NOT NULL,
  revision   bigint NOT NULL,
  expires_ms bigint NOT NULL DEFAULT 0,
  updated_ms bigint NOT NULL,
  PRIMARY KEY (owner, system)
);

-- The one-time migrations that ran (store.go, migrations).
CREATE TABLE IF NOT EXISTS credentials_migrations (
  name       text   PRIMARY KEY,
  applied_ms bigint NOT NULL
);
