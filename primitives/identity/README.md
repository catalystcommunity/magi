# identity

The identity primitive issues Magi bearer tokens (`lib/authn`), holds the
LinkKeys act-as grants of Magi, and keeps the role assignments. It does
not authorize records. Each primitive authorizes its own records.

People do not sign in here. They sign in to Magi through linkchain
(`magi/README.md`, "Sign-in"). linkchain verifies the magi1 tokens of this
service until 2027-01-16 (the legacy renewal, `lib/authn/README.md`). So
the issuer key, `mint`, and the machine tokens stay here.

For the act-as grants, Magi is a LinkKeys application and a regular
relying party (RP). The grants use the LinkKeys regular-RP Go SDK.
The credentials of people (for example a Longhouse session) are in the
primitive `credentials` (`primitives/credentials/README.md`).

## API

Contract: `contracts/identity.csil`, service `IdentityService`.

| Operation | Token | Result |
| --- | --- | --- |
| `who-am-i` | any | Subject, kind, scopes, and expiry of the caller |
| `refresh` | user or machine | New token for the same subject. User: a login session of the old sign-in must be active. No new sessions start here. The refresh is a use of the session: its end moves to the idle time after the refresh (`MAGI_SESSION_IDLE`, 24 hours by default). Machine (`inference:<name>`, `runner:<name>`): same scopes, 30 days; see "Machine tokens". |
| `issue-service-token` | `identity:admin` | Token for `service:<name>`, `runner:<name>`, or `inference:<name>` with the given scopes. The lifetime caps of `mint` apply (see "Bootstrap commands") |
| `application` | any | Magi's LinkKeys application identity (`MAGI_APP_KEYS`) |
| `begin-grant` | user, or `identity:act-as` with `owner` | Starts an act-as grant: the owner lets Magi act as them at an audience application. Give the `signed_scope_set` that the audience signed for Magi. Result: the consent `url` at the owner's home domain (15 minutes) |
| `list-grants` | owner, or `identity:present` | The grants of the owner: audience, scopes, expiry, state (`active`, `expired`, `revoked`) |
| `present-grant` | `identity:present` | Checks the grant at the home domain (through the RP), then signs a CBOR `ActAsCredential` for the `request_digest` of the audience. A revoked grant fails with 403 |
| `forget-grant` | owner, or `identity:act-as` | Deletes Magi's copy of a grant. The person revokes it at the home domain on their account page |
| `list-roles` | `identity:roles`, or own subject | The role assignments: by `subject`, or by `role`. Give exactly one of the two. A caller without the scope can list only its own subject |
| `set-subject-roles` | `identity:roles` | Replaces the roles of one subject (the editor by user). Result: the new assignments of the subject |
| `set-role-subjects` | `identity:roles` | Replaces the subjects of one role (the editor by role). Result: the new assignments of the role |
| `list-users` | `identity:roles` | The subjects that signed in with the old sign-in, newest sign-in first, so an editor can pick a person. `limit` default 100, at most 1000. `name` is the display name of the newest session of the subject that has one |

The primitive does not know the meaning of a role. Magi defines which role
names exist and what they permit. A role name is 1 to 64 characters of
`a-z 0-9 . _ -`. A set operation replaces the whole list in one
transaction: rows that stay keep `granted_by` and `granted_ms`, and new
rows name the caller as `granted_by`. Duplicates in the request count
once. Table `identity_roles` holds the assignments.

A login session of the old sign-in ends when no token of it was refreshed
for the idle time (`MAGI_SESSION_IDLE`, 24 hours by default). Each refresh
moves the end of the session. A user token lasts until that end, or
shorter when the request asks for less. User tokens have no scopes. The
subject is `user:<user_id>@<domain>`, in lowercase.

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
| `MAGI_ISSUER_KEY` | required | Issuer private key file |
| `MAGI_AUTH_KEYS` | empty | More issuer key files to accept. The issuer key is always accepted |
| `MAGI_PUBLIC_URL` | required | Public base URL, for example `https://magi.example.local`. The grant callback is on it |
| `MAGI_DATABASE_URL` | required | PostgreSQL URL |
| `MAGI_SESSION_IDLE` | `24h` | A login session of the old sign-in ends after this time with no refresh |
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

```sh
identity keygen --issuer magi --out key.json --public key.pub.json
identity mint --key key.json --subject service:magi --scopes a,b --ttl 720h --out token.txt
identity mint --key key.json --subject runner:NAME --scopes magi:runner --ttl 720h --out runner.token
identity app-keys generate --file app-keys.json --domain DOMAIN --user-id ACCOUNT_UUID --app-id magi --instance-id NAME
identity app-keys enroll --file app-keys.json --linkkeys-runtime runtime.json [--tcp-addr HOST:4987]
identity app-keys renew --file app-keys.json --linkkeys-runtime runtime.json
identity app-keys pq-migrate --file app-keys.json --linkkeys-runtime runtime.json [--tcp-addr HOST:4987]
```

`mint` refuses a `--ttl` that is 0 or more than the cap of the token.
`issue-service-token` has the same caps (`server.MintCap`). The shortest
cap that applies is the cap:

| Token | Cap |
| --- | --- |
| A strong scope: a scope that ends in `:admin` or `:operate`, or a scope with `*` | 7 days (`168h`) |
| A machine subject: `runner:<name>` or `inference:<name>` | 30 days (`720h`) |
| Other tokens | 365 days (`8760h`) |

A service subject (`service:<name>`) has no cap of 7 days: its token
lives at most 365 days with any scopes.

The error names the cap and its reason. There is no revocation list. A
short lifetime and `stop-machine` limit the use of a leaked token. A
machine renews its own token before the end (see "Machine tokens"). For
other tokens, mint a new token before the end.

`mint` refuses the scope `*` and each scope `x:*`, unless you give
`--allow-wildcard`. A token with `x:*` has every scope of `x`, so
`magi:*` is as strong as `*` for Magi. `--allow-wildcard` does not change
the cap.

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

## Machine tokens

An inference host (`inference:<name>`) and a runner (`runner:<name>`)
renew their own tokens. Package `renew` keeps the token file valid: when
2/3 of the life of the token has passed, it calls `refresh` with the
current token and replaces the file (a new file, then a rename). A minted
machine token lasts at most 30 days (`--ttl 720h`). A token that lasts
more than 31 days renews at once.

- The new token has the same subject and the same scopes. Renewal cannot
  add scopes.
- An expired token cannot renew. Then mint a new token.
- Table `identity_machines` records each machine and its last renewal.
- To stop a machine, run `identity stop-machine --subject inference:<name>`
  (with `MAGI_DATABASE_URL`, for example in the identity pod). No token of
  that machine issued before that time renews. Its current token stays
  valid until it expires: at most 30 days. A token that you mint after the
  stop renews again.

Why: a long token that leaks is valid for a long time, and a token that
nobody renews stops a host without a clear error. A short token that
renews has neither problem.

Both commands make files with mode 600 and do not overwrite files. Give
`key.pub.json` to other services in `MAGI_AUTH_KEYS`.

## Code

- `server/`: service, the grant callback route, and the reader of the RP
  runtime file (`runtime.go`). The act-as grants and the application keys
  (`server/grants.go`) use the LinkKeys regular-RP Go SDK and its
  transport.
- `store/`: PostgreSQL store with an embedded schema.
- `internal/testenv/`: a disposable database and test tokens.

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
- `refresh` uses the newest active session of the subject. There is no
  sign-out or session revocation operation.
- The rate limit of `begin-grant` is per process (burst 10, then 1 each
  second).
