# credentials

The credentials primitive keeps the secrets that people give Magi for
systems without act-as grants. An example is the refresh token of a
Longhouse command-line session. The service encrypts each value with
AES-256-GCM. These secrets stay in Magi: the identity primitive moves to a
separate organization service later.

## API

Contract: `contracts/credentials.csil`. Service: `CredentialsService`.

| Operation | Token | Result |
| --- | --- | --- |
| `put-credential` | owner, or `credentials:act-as` | Stores an encrypted credential. `expected_revision` makes a compare-and-set: 0 means that the credential must not exist. A wrong revision returns 409 |
| `get-credential` | `credentials:read` | The value and its revision. An owner cannot read a value back |
| `list-credentials` | owner, or `credentials:read`/`credentials:act-as` | The credentials of the owner, with no values |
| `forget-credential` | owner, or `credentials:act-as` | Deletes the credential |

A put replaces the whole credential. It is not a partial update: a
`label` or `expires_ms` that the request does not give becomes empty or 0.
The callers give all fields at each put (`magi/compose/connect.go`).

`credentials:admin` permits put, list, and forget for each owner. A service
must give `owner`. `system` is 1 to 64 characters of `a-z 0-9 . _ -`, and
starts with a letter or a digit. A value is 1 to 8192 characters.

## Storage

Table `credentials` has one row for each owner and system. `value_enc` is
the nonce and the ciphertext. The additional data is `<owner>\n<system>`,
so a value that is copied to another row does not decrypt.

The schema and the migrations run at start in one transaction under an
advisory lock. Replicas that start at the same time wait for each other.

Migration `copy-identity-credentials`: when the table
`identity_credentials` of the identity primitive is in the same database,
the service copies its rows. The ciphertext does not change: the key and
the additional data are the same. Table `credentials_migrations` records
the copy, so the copy runs one time. Thus a credential that the owner
forgot does not come back. When `identity_credentials` is not there, the
migration does nothing.

## Configuration

| Flag | Variable | Default |
| --- | --- | --- |
| `-listen` | `MAGI_LISTEN` | `:8080` |
| | `MAGI_LINKCHAIN_ISSUER`, `MAGI_LINKCHAIN_JWKS` | none (required). The issuer of the linkchain tokens and its JWKS (`lib/authn/README.md`) |
| `-database-url` | `MAGI_DATABASE_URL` | none (required) |
| `-credential-key` | `MAGI_CREDENTIAL_KEY` | empty. A file with a 32-byte key in base64. Without it, each operation returns 503 |

Make a key:

```sh
credentials keygen --out credential-key.txt
```

Use the same key as the identity primitive used before. Then the copied
rows decrypt.

## Run

```sh
MAGI_LINKCHAIN_ISSUER=https://linkchain.example.local \
MAGI_LINKCHAIN_JWKS=https://linkchain.example.local/jwks/magi.json \
MAGI_DATABASE_URL=postgres://magi@db.example.local/identity \
MAGI_CREDENTIAL_KEY=/etc/magi/credentials/credential-key.txt \
go run ./cmd/credentials
```

`/healthz` checks the database.

## Test

```sh
tools/test-db.sh -- sh -c 'cd primitives/credentials && GOWORK=off go test -count=1 ./...'
```

The integration tests make a new database and drop it at the end. They skip
when `MAGI_TEST_DATABASE_URL` is not set.

## Known limits

- The service does not rotate the key. A new key makes the stored values
  unreadable.
- A list returns at most 500 credentials.
- The table `identity_credentials` stays in the database. A later change
  of the identity primitive drops it.
