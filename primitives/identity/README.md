# identity

The identity primitive holds the LinkKeys act-as grants of Magi, and
keeps the role assignments. It does not authorize records. Each
primitive authorizes its own records.

People do not sign in here. They sign in to Magi through linkchain
(`magi/README.md`, "Sign-in"). The identity primitive issues no tokens:
linkchain issues all tokens of Magi (`lib/authn/README.md`). The magi1
tokens, the issuer key, `refresh`, `issue-service-token`, `identity
mint`, `identity keygen`, and the machine tokens are removed
(`lib/authn/README.md`, "Removal of the magi1 tokens").

For the act-as grants, Magi is a LinkKeys application and a regular
relying party (RP). The grants use the LinkKeys regular-RP Go SDK.
The credentials of people (for example a Longhouse session) are in the
primitive `credentials` (`primitives/credentials/README.md`).

## API

Contract: `contracts/identity.csil`, service `IdentityService`.

| Operation | Token | Result |
| --- | --- | --- |
| `who-am-i` | any | Subject, kind, scopes, and expiry of the caller |
| `application` | any | Magi's LinkKeys application identity (`MAGI_APP_KEYS`) |
| `begin-grant` | user, or `identity:act-as` with `owner` | Starts an act-as grant: the owner lets Magi act as them at an audience application. Give the `signed_scope_set` that the audience signed for Magi. Result: the consent `url` at the owner's home domain (15 minutes) |
| `list-grants` | owner, or `identity:present` | The grants of the owner: audience, scopes, expiry, state (`active`, `expired`, `revoked`) |
| `present-grant` | `identity:present` | Checks the grant at the home domain (through the RP), then signs a CBOR `ActAsCredential` for the `request_digest` of the audience. A revoked grant fails with 403 |
| `forget-grant` | owner, or `identity:act-as` | Deletes Magi's copy of a grant. The person revokes it at the home domain on their account page |
| `list-roles` | `identity:roles`, or own subject | The role assignments: by `subject`, or by `role`. Give exactly one of the two. A caller without the scope can list only its own subject |
| `set-subject-roles` | `identity:roles` | Replaces the roles of one subject (the editor by user). Result: the new assignments of the subject |
| `set-role-subjects` | `identity:roles` | Replaces the subjects of one role (the editor by role). Result: the new assignments of the role |
| `list-users` | `identity:roles` | The subjects that signed in with the old sign-in, newest sign-in first, so an editor can pick a person. `limit` default 100, at most 1000. `name` is the display name of the newest session of the subject that has one. The list comes from the table `identity_known_users` (see "Removal of the old sign-in") |

The primitive does not know the meaning of a role. Magi defines which role
names exist and what they permit. A role name is 1 to 64 characters of
`a-z 0-9 . _ -`. A set operation replaces the whole list in one
transaction: rows that stay keep `granted_by` and `granted_ms`, and new
rows name the caller as `granted_by`. Duplicates in the request count
once. Table `identity_roles` holds the assignments.

### Removal of the old sign-in

A migration of `store/schema.sql` removes the state of the old sign-in
and of the magi1 machine tokens: it drops the tables `identity_sessions`
and `identity_machines`. Before the drop, it copies each subject of the
sessions, its newest sign-in, and its newest display name to the table
`identity_known_users`. Thus `list-users` still names the people that
signed in before. The copy runs only while `identity_sessions` is there,
so it runs one time. Nothing adds a subject to `identity_known_users`
after that.

To end the session of a person or to stop a machine, use `end-session`
and `stop-subject` of linkchain.

HTTP routes on the same server:

| Route | Use |
| --- | --- |
| `GET /login/grant/callback` | The home domain returns here after an act-as approval. Magi gets the grant through its RP, checks that it names the owner and the audience, and stores it |
| `GET /healthz` | Health check |

## Configuration

Flags have environment defaults.

| Variable | Default | Use |
| --- | --- | --- |
| `MAGI_LISTEN` | `:8080` | Listen address |
| `MAGI_LINKCHAIN_ISSUER`, `MAGI_LINKCHAIN_JWKS` | required | The issuer of the linkchain tokens and its JWKS (`lib/authn/README.md`) |
| `MAGI_PUBLIC_URL` | required | Public base URL, for example `https://magi.example.local`. The grant callback is on it |
| `MAGI_DATABASE_URL` | required | PostgreSQL URL |
| `MAGI_APP_KEYS` | empty | Magi's LinkKeys application key file. Turns on act-as grants. The application account is on the RP domain; renewal of the key attestations runs at start and every 6 hours |
| `MAGI_LINKKEYS_RUNTIME` | required with `MAGI_APP_KEYS` | Private RP file (below) |

The runtime file is private. Do not put it in an image or in the repository:

```json
{"rp_domain": "example.local", "tcp_address": "rp.example.local:4987",
 "fingerprints": ["<64 hex>"], "api_key": "<RP API key>"}
```

- `tcp_address` is the CSIL-RPC TCP endpoint of the RP server. Port 4987
  is the default.
- `fingerprints` are the `fp=` values of the `_linkkeys` DNS record of
  `rp_domain`: 64 hex characters each. Upper case is accepted. The
  service refuses a value that is not hex.
- The connection uses TLS 1.3 with a throwaway certificate of the server.
  Thus Magi does not pin the TLS key. The first frame binds the
  connection: the RP server signs the TLS exporter with a domain key of
  `rp_domain` (ML-DSA). Magi accepts the server only when the fingerprint
  of that key is in `fingerprints`.
- `api_key` is the API key of the application account of Magi on the RP
  domain.

### Rotation of a domain key of the RP domain

The service reads the runtime file only at start. When the RP domain adds
a key to its `_linkkeys` DNS record, do these steps in this sequence, so
that no grant call fails:

1. Get the new `fp=` value from the DNS record.
2. Add the new value to `fingerprints`. Keep the old value.
3. Restart the identity service.
4. After the RP domain removes the old key from its DNS record, remove the
   old value from `fingerprints`.
5. Restart the identity service again.

## Bootstrap commands

The command `identity` has the subcommands `serve` (the default) and
`app-keys`. Mint the tokens and the credentials of services and machines
in linkchain (`deploy/README.md`, "Linkchain credentials").

```sh
identity app-keys generate --file app-keys.json --domain DOMAIN --user-id ACCOUNT_UUID --app-id magi --instance-id NAME
identity app-keys enroll --file app-keys.json --linkkeys-runtime runtime.json [--tcp-addr HOST:4987]
identity app-keys renew --file app-keys.json --linkkeys-runtime runtime.json
identity app-keys pq-migrate --file app-keys.json --linkkeys-runtime runtime.json [--tcp-addr HOST:4987]
```

`app-keys enroll` uses the API key of the runtime file. That key must belong
to the application account (the account of the RP). `generate` refuses to
replace a file. `generate` makes three ML-DSA-65 signing keys.

### The application key file

Each key in the file has `key_id`, `seed` (32 bytes, base64), `algorithm`,
and `key_usage`. The values are the LinkKeys labels:

| `key_usage` | `algorithm` |
| --- | --- |
| `sign` | `ml_dsa_65`, or `ed25519` until 2027-01-21 |
| `agree` | `x_wing` |

A key with no `algorithm` and no `key_usage` is an Ed25519 signing key.
Thus a file from before the post-quantum keys loads. The service signs
grant requests and presentations with an ML-DSA-65 key. It uses an
Ed25519 key only when the file has no ML-DSA-65 key, and only before
2027-01-21.

### Move to post-quantum keys

LinkKeys refuses Ed25519 keys after 2027-01-21. Before that date, run
`app-keys pq-migrate` on each file that has Ed25519 keys:

1. Stop the identity service, or make sure that it does not renew the
   attestations during the migration.
2. Run `identity app-keys pq-migrate --file app-keys.json --linkkeys-runtime runtime.json`.
   The command makes one ML-DSA-65 key for each Ed25519 key (key id
   `<old key id>-pq`). It writes the file with the old keys and the new
   keys. Then it adds each new key at the home domain. Two of the current
   Ed25519 keys sign each addition.
3. In the second step, the command revokes the Ed25519 keys. Two new keys
   sign each revocation. Then it writes the file with only the new keys.
4. Put the new file in the secret `magi-grants` (key `app-keys.json`).
5. Start the identity service.

The command writes the file with mode 600, through a new file and a
rename. If the command stops, the file keeps the new seeds. Run the
command again with the same file: it continues and does not make other
keys. A file with no Ed25519 key does not change. After 2027-01-21 the
command gives an error: then generate new keys and enroll them.

The `app-keys` commands make files with mode 600 and do not overwrite
files.

## Code

- `server/`: service, the grant callback route, and the reader of the RP
  runtime file (`runtime.go`). The act-as grants and the application keys
  (`server/grants.go`) use the LinkKeys regular-RP Go SDK and its
  transport.
- `store/`: PostgreSQL store with an embedded schema.
- `internal/testenv/`: a disposable database, and test tokens of a fake
  linkchain issuer (`lib/authn/authntest`).

## A new LinkKeys version

The LinkKeys servers and Magi must have the same protocol. A server with
a newer protocol refuses the calls of Magi, and no act-as grant works.
For each LinkKeys version that changes the protocol:

1. Set the LinkKeys Go SDK in `go.mod` to the commit of that version
   (`go get github.com/catalystcommunity/linkkeys/sdks/regular-rp/go@COMMIT`).
2. Correct the code that the compiler names, and run the tests.
3. Deploy. The log of the service must have "application key
   attestations renewed".

A time in a payload that LinkKeys signs is whole seconds. A time with a
fraction of a second was never signed, so the code gives an error for it
and does not round it.

## Tests

```sh
go test ./...
MAGI_TEST_DATABASE_URL='postgres://magi:magi-test@127.0.0.1:55432/postgres?sslmode=disable' go test -race ./...
```

The server tests use the real HTTP transport, the generated client, and a
disposable database.

## Known limits

- Subjects from before 2026-10-28 used the handle. Records owned by those
  subjects are not moved to the new subjects.
- The rate limit of `begin-grant` is per process (burst 10, then 1 each
  second).
