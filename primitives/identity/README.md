# identity

The identity primitive signs people in with LinkKeys and issues Magi bearer
tokens (`lib/authn`). It is a LinkKeys regular relying party (RP). It does
not authorize records. Each primitive authorizes its own records.

## API

Contract: `contracts/identity.csil`, service `IdentityService`.

| Operation | Token | Result |
| --- | --- | --- |
| `begin-login` | none | `login_id` (secret), `url`, `expires_ms` (10 minutes). Optional `return_url`: a page on the Magi origin, or a reverse-DNS app scheme (`org.example.app:/path`, RFC 8252). Loopback addresses are refused: the browser is often on another machine. After the sign in, the browser goes there with the query parameter `code`. Without `return_url`, the page shows the code. |
| `poll-login` | none | Waits up to `wait_ms` (default 25 s, maximum 30 s). Status `pending`, `needs_code`, `complete`, `failed`, or `expired`. `needs_code`: the browser part is complete; poll again with `code`. The token comes once, on the first poll with the correct code. A wrong code fails the login. |
| `who-am-i` | any | Subject, kind, scopes, and expiry of the caller |
| `refresh` | user or machine | New token for the same subject. User: the login session must be active. The refresh is a use of the session: its end moves to the idle time after the refresh (`MAGI_SESSION_IDLE`, 24 hours by default). Machine (`inference:<name>`, `runner:<name>`): same scopes, 30 days; see "Machine tokens". |
| `issue-service-token` | `identity:admin` | Token for `service:<name>`, `runner:<name>`, or `inference:<name>` with the given scopes. The lifetime caps of `mint` apply (see "Bootstrap commands") |
| `application` | any | Magi's LinkKeys application identity (`MAGI_APP_KEYS`) |
| `begin-grant` | user, or `identity:act-as` with `owner` | Starts an act-as grant: the owner lets Magi act as them at an audience application. Give the `signed_scope_set` that the audience signed for Magi. Result: the consent `url` at the owner's home domain (15 minutes) |
| `list-grants` | owner, or `identity:present` | The grants of the owner: audience, scopes, expiry, state (`active`, `expired`, `revoked`) |
| `present-grant` | `identity:present` | Checks the grant at the home domain (through the RP), then signs a CBOR `ActAsCredential` for the `request_digest` of the audience. A revoked grant fails with 403 |
| `forget-grant` | owner, or `identity:act-as` | Deletes Magi's copy of a grant. The person revokes it at the home domain on their account page |
| `put-credential` | owner, or `identity:act-as` | Stores an encrypted credential (for example a Longhouse CLI session). `expected_revision` makes a compare-and-set: 0 = must not exist |
| `get-credential` | `identity:present` | The value and its revision |
| `list-credentials`, `forget-credential` | owner, or `identity:present`/`identity:act-as` | No values in the list |
| `list-roles` | `identity:roles`, or own subject | The role assignments: by `subject`, or by `role`. Give exactly one of the two. A caller without the scope can list only its own subject |
| `set-subject-roles` | `identity:roles` | Replaces the roles of one subject (the editor by user). Result: the new assignments of the subject |
| `set-role-subjects` | `identity:roles` | Replaces the subjects of one role (the editor by role). Result: the new assignments of the role |
| `list-users` | `identity:roles` | The subjects that signed in, newest sign-in first, so an editor can pick a person. `limit` default 100, at most 1000. `name` is the display name of the newest session of the subject that has one |

The primitive does not know the meaning of a role. Magi defines which role
names exist and what they permit. A role name is 1 to 64 characters of
`a-z 0-9 . _ -`. A set operation replaces the whole list in one
transaction: rows that stay keep `granted_by` and `granted_ms`, and new
rows name the caller as `granted_by`. Duplicates in the request count
once. Table `identity_roles` holds the assignments.

A login session ends when no token of it was issued or refreshed for the idle time (`MAGI_SESSION_IDLE`, 24 hours by default). Each issue and each refresh moves the end of the session. A user token lasts until that end, or shorter when the request asks for less. User tokens have no scopes. The subject is
`user:<user_id>@<domain>`, in lowercase. `<user_id>` is the LinkKeys user
ID from the verified assertion. It does not change. The token also has a
`name` for display: the LinkKeys display name or the optional `handle`
claim. The name is not an identifier, and Magi does not check its claim
signature. The login name that the person types is only a hint to fill the
IDP form; Magi does not trust it.

HTTP routes on the same server:

| Route | Use |
| --- | --- |
| `GET /login/start?t=...` | Shows the identity, the program name, and a Continue button |
| `POST /login/start` | Same origin only. Sets the browser binding cookie and redirects to the IDP |
| `GET /login/callback` | LinkKeys returns here. Redirects to `return_url` with the code, or shows the code, or an error |
| `GET /login/grant/callback` | The home domain returns here after an act-as approval. Magi gets the grant through its RP, checks that it names the owner and the audience, and stores it |
| `GET /healthz` | Health check |

## Login flow and bindings

1. The client calls `begin-login`. Magi calls `Rp/sign-request` and keeps
   the pending login in PostgreSQL. The client keeps `login_id` and gives
   `url` to the person.
2. The person opens `url` and clicks Continue. A web client on the Magi
   origin can post the start form from its own page instead, so the person
   goes directly to LinkKeys.
3. `POST /login/start` sets a random cookie (`HttpOnly`, `Secure`,
   `SameSite=Lax`, path `/login/callback`) and keeps only its SHA-256 hash.
   The start link works one time.
4. LinkKeys sends the browser to `/login/callback?lk_state=...`. Magi takes
   the pending login one time, by `lk_state`. The cookie must match. Then
   Magi calls `Rp/decrypt-token`, `Rp/verify-assertion`, and
   `Rp/userinfo-fetch`. It checks the domain, the audience, the nonce, the
   times, and that every claim is about the same user and was authorized.
   Then it checks the domain policy again. It makes a one-time code and
   keeps only its hash. If the client gave `return_url`, the browser goes
   there with the code in the same tab. If not, the page shows the code.
5. `poll-login` with the code returns the token one time.

Why: the poller and the browser have different secrets. `login_id` does not
go to the browser. `lk_state` and the cookie do not go to the poller. A
callback from a different browser fails (login CSRF). A replayed callback
finds no login. The Continue click (or the same-origin post) makes sure
that a link alone cannot complete a sign-in when the IDP already has a
session. The database keeps
only hashes of `login_id`, the start token, `lk_state`, and the cookie.

## Configuration

Flags have environment defaults.

| Variable | Default | Use |
| --- | --- | --- |
| `MAGI_LISTEN` | `:8080` | Listen address |
| `MAGI_ISSUER_KEY` | required | Issuer private key file |
| `MAGI_AUTH_KEYS` | empty | More issuer key files to accept. The issuer key is always accepted |
| `MAGI_PUBLIC_URL` | required | Public base URL, for example `https://magi.example.local`. It must be a subdomain of the RP domain |
| `MAGI_ALLOWED_DOMAINS` | required | Identity domains that can sign in, comma-separated |
| `MAGI_LINKKEYS_RUNTIME` | required | Private RP file (below) |
| `MAGI_DATABASE_URL` | required | PostgreSQL URL |
| `MAGI_SESSION_IDLE` | `24h` | A login session ends after this time with no token issue or refresh. User tokens last this long |
| `MAGI_APP_KEYS` | empty | Magi's LinkKeys application key file. Turns on act-as grants. The application account is on the RP domain; renewal of the key attestations runs at start and every 6 hours |
| `MAGI_CREDENTIAL_KEY` | empty | 32-byte base64 key file that encrypts credentials (AES-256-GCM). Turns on credentials |

The runtime file is private. Do not put it in an image or in the repository:

```json
{"rp_domain": "example.local", "tcp_address": "rp.example.local:4987",
 "fingerprints": ["<64 hex>"], "api_key": "<RP API key>"}
```

`tcp_address` is the CSIL-RPC TCP endpoint of the RP server. Port 4987 is
the default. `fingerprints` are the SHA-256 pins of the RP TLS key: 64 hex
characters each, the hash of the raw Ed25519 public key. Upper case is
accepted. The service refuses a pin that is not hex. A certificate outside
its validity period fails, also when its key is pinned.

### Rotation of the RP TLS key

The service reads the runtime file only at start. Do these steps in this
sequence, so that no sign in fails:

1. Make the new TLS key and certificate of the RP server. Do not use them
   yet.
2. Get the pin of the new key:
   `openssl x509 -in new.pem -pubkey -noout | openssl pkey -pubin -outform DER | tail -c 32 | sha256sum`.
3. Add the new pin to `fingerprints`. Keep the old pin.
4. Restart the identity service. It now accepts the old key and the new key.
5. Change the RP server to the new key and certificate.
6. Complete one sign in.
7. Remove the old pin from `fingerprints`.
8. Restart the identity service again.

## Bootstrap commands

```sh
identity keygen --issuer magi --out key.json --public key.pub.json
identity mint --key key.json --subject service:magi --scopes a,b --ttl 720h --out token.txt
identity mint --key key.json --subject runner:NAME --scopes magi:runner --ttl 720h --out runner.token
identity app-keys generate --file app-keys.json --domain DOMAIN --user-id ACCOUNT_UUID --app-id magi --instance-id NAME
identity app-keys enroll --file app-keys.json --linkkeys-runtime runtime.json [--tcp-addr HOST:4987]
identity app-keys renew --file app-keys.json --linkkeys-runtime runtime.json
identity credential-key --out credential-key.txt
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
replace a file.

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

- `server/`: service, HTTP routes.
- `store/`: PostgreSQL store with an embedded schema.
- `linkkeys/`: Go port of the begin and complete steps of the LinkKeys
  TypeScript regular-RP SDK. It has its own pinned CSIL-RPC TLS transport.
  `rp.csil` is the needed part of the LinkKeys contract. `subset.py`
  makes it from the upstream file, with no change to the rules. The act-as
  grants and the application keys (`server/grants.go`) use the LinkKeys Go
  SDK.
- `internal/fakelk/`: fake LinkKeys domain and RP server for tests.

## A new LinkKeys version

The LinkKeys servers and Magi must have the same contract. A server with
a newer contract refuses the calls of Magi ("Invalid payload"), and no
person can sign in. LinkKeys 0.16.11 changed its types: a time is a CSIL
`timestamp`, a closed value set is a number, and a reply of the Rp
service names its arm (the result or an `RpError`). For each LinkKeys
version that changes the contract:

1. Set `VERSION` in `linkkeys/subset.py`, and run
   `python3 -I linkkeys/subset.py PATH/linkkeys.csil > linkkeys/rp.csil`
   with the contract of that version (`git show vX:csil/linkkeys.csil`).
2. Run `linkkeys/gen.sh`.
3. Set the LinkKeys Go SDK in `go.mod` to the commit of that version
   (`go get github.com/catalystcommunity/linkkeys/sdks/regular-rp/go@COMMIT`).
4. Correct the code that the compiler names, and run the tests.
5. Deploy, and complete one sign in. The log of the service must have
   "login complete" and "application key attestations renewed".

A time in a payload that LinkKeys signs is whole seconds. A time with a
fraction of a second was never signed, so the code gives an error for it
and does not round it.

## Tests

```sh
go test ./...
MAGI_TEST_DATABASE_URL='postgres://magi:magi-test@127.0.0.1:55432/postgres?sslmode=disable' go test -race ./...
```

The server tests use the real HTTP transport, the generated client, a
real pinned TLS connection to a fake RP, and a disposable database.

Live tests (real RP; they need `MAGI_TEST_LINKKEYS=1` and
`MAGI_LINKKEYS_RUNTIME`):

- `go test -run TestLiveRP ./linkkeys/` calls `Rp/sign-request` and
  `Rp/resolve-domain-keys`.
- `go test -run TestLiveLogin -v ./server/` also needs
  `MAGI_TEST_DATABASE_URL`. It serves on `127.0.0.1:18471`, writes the
  start URL to `MAGI_LIVE_START_FILE`, and waits 9 minutes for a login.
  LinkKeys accepts only an https callback on the RP domain, so the browser
  must send requests for `https://magi.<rp domain>` to the local address.
  With Playwright, use a context route that calls
  `route.fetch({url: 'http://127.0.0.1:18471' + path})` and
  `route.fulfill`. Then open the start URL, click Continue, and sign in.

## Known limits

- Subjects from before 2026-10-28 used the handle. Records owned by those
  subjects are not moved to the new subjects.
- `refresh` uses the newest active session of the subject. There is no
  sign-out or session revocation operation yet.
- The rate limit of `begin-login` is per process (burst 10, then 1 each
  second).
- The code stops the device-flow phishing risk. If a person signs in with a
  link that another person started, the code goes to the browser of the
  person who signed in, not to the poller. The web client and the Android
  app get the code from their `return_url`. The command-line client asks the
  person to paste it, so the browser can be on any machine.
- Each login makes five new TLS connections to the RP server.
