# lib/authn

This package issues and verifies the bearer tokens of Magi. Authentication
only tells who the caller is. Each service decides what the caller can do.

## Tokens

A `Verifier` accepts two types of token:

- A magi1 token: `magi1.<payload>.<signature>`. The issuer keys of Magi
  sign it with Ed25519.
- A linkchain token: a JWT with the header `alg` ML-DSA-44 and `typ`
  `at+jwt`, for the audience `magi`.

The JWT header selects the verifier. A token goes to one verifier only. A
linkchain token that fails its verification is not tried as a magi1 token.

The principal of a linkchain token has these values:

- The subject as linkchain gives it. The part before the colon is the
  subject kind of linkchain. The `Kind` of the principal comes from it:

  | Subject | `Kind` |
  | --- | --- |
  | `user:...` | `user` |
  | `service:...` | `service` |
  | `runner:...` | `service` |
  | `inference:...` | `service` |
  | `bridge:...` | `service` |

  A runner and an inference host get the same `Kind` as with a magi1
  token.
- The scopes from the `scope` claim.
- The expiry of the token.
- The session (`sid`) and the display name (`name`), when the token has
  them.

Scope checks, `MAGI_ADMINS` and the owner checks are the same for the two
types of token.

## Linkchain configuration

`LoadVerifier` reads two environment variables:

| Variable | Value |
| --- | --- |
| `MAGI_LINKCHAIN_ISSUER` | The issuer of the linkchain tokens. |
| `MAGI_LINKCHAIN_JWKS` | The URL of the JWKS of that issuer. |

- Keep the two variables empty to accept only magi1 tokens.
- Set the two variables together. When only one is set, `LoadVerifier`
  fails and the service does not start.

`deploy/render.py` sets the two variables from the values
`LINKCHAIN_ISSUER` and `LINKCHAIN_JWKS`.

## Linkchain verification

Magi has no JWT verifier of its own. `NewLinkchain(issuer, jwksURL)` gives
the verifier of `github.com/catalystcommunity/linkchain/verify`:
`verify.New(issuer, "magi", "ML-DSA-44", jwksURL)`. That module does all
the checks of the token: the header, the ML-DSA-44 signature with a key
of the JWKS, the issuer, the audience `magi` and the expiry. It also
reads the JWKS again when the keys rotate. Refer to the documentation of
that module for the rules.

- `verify.New` reads the JWKS at the start. When the JWKS is not
  available, `LoadVerifier` fails and the service does not start.
- The JWKS URL must be `https`. Only a test can use `http` with a
  loopback host.

`lib/authn` adds one check: the subject must have one of the five kinds
of the table above and a name after the colon. A token with a different
subject is invalid.

## Rust services

The Rust services (`primitives/release`, `primitives/egress`) verify the
two types of token with the crate `lib/authn-rs`. That crate has the same
rules and the same configuration. Change the two together.

## Revocation and sessions

Revocation and the session checks of the identity primitive do not apply
to linkchain tokens. Linkchain tokens have a short life, and linkchain
controls their sessions.

## Own tokens

The package `lib/authn/tokens` gives a Go program of Magi its own bearer
token. The program asks the `Source` for the token at each call. Thus a
renewed token is used without a restart. A `Source` has one of two forms:

- A magi1 token file (`File`). The `Source` reads the file at each call.
  A machine (`runner:<name>`, `inference:<name>`) renews the token in the
  file through the identity primitive (`lib/authn/renew`).
- A linkchain credential (`Linkchain`). The `Source` gets tokens of the
  audience `magi` from linkchain through
  `github.com/catalystcommunity/linkchain/tokensource` (linkchain
  `docs/design.md` sections 5.4 and 7.4). `tokensource` keeps a token and
  gets a new one at 2/3 of its life. A machine credential renews at 2/3 of
  its life, and `tokensource` writes the new credential to its file (mode
  600, atomic). A service credential does not renew: an admin writes a new
  file, and the program starts again.

`Keep` of a machine renews its credential also when the machine makes no
calls.

The configuration of each program:

| Program | Linkchain form | Token file form |
| --- | --- | --- |
| `magi` | `MAGI_LINKCHAIN_URL`, `MAGI_LINKCHAIN_CREDENTIAL_FILE` | `MAGI_SERVICE_TOKEN_FILE` |
| `magi-world` | `-linkchain-url`, `-credential-file` (default: the two variables of `magi`) | `-token-file` |
| `magi-runner` | `linkchain_url`, `credential_file` | `token_file` |
| `magi-inference` | `connect.linkchain_url`, `connect.credential_file` | `connect.token_file` |
| `magi-egress` (Rust) | `MAGI_LINKCHAIN_URL`, `MAGI_LINKCHAIN_CREDENTIAL_FILE` (or `--linkchain-url`, `--credential-file`) | `MAGI_EGRESS_TOKEN_FILE` |
| `magi_apprentice` (Python) | `MAGI_LINKCHAIN_URL`, `MAGI_LINKCHAIN_CREDENTIAL_FILE` | `MAGI_TOKEN_FILE` |

- Set the two values of the linkchain form together. When only one is
  set, the program does not start, and the message names the two values.
- With the two values, the linkchain form wins over the token file.
- Without them, the program uses the token file as before.
- The URL is the public URL of linkchain. It must be `https`. Only a test
  can use `http` with a loopback host.

The package `lib/authn/tokens/tokenstest` is a fake linkchain for tests.
It answers `TokenService/exchange` with the generated codec of the
linkchain contract. It also answers the legacy renewal of a magi1 token.

### Egress proxy and apprentice

The egress proxy (Rust, `primitives/egress/src/linkchain.rs`) and the
apprentice (Python, `primitives/apprentice/magi_apprentice/linkchain.py`)
have the same linkchain form as the Go programs. They do not use
`tokensource`. They do the same steps with the CBOR transport of their
calls to Magi:

- They exchange the credential for a token of the audience `magi`
  (`TokenService/exchange`, with no bearer token).
- They keep the token, and get a new one at 2/3 of its life.
- At 2/3 of the life of the credential, they renew it, and write the new
  credential to its file (mode 600, atomic).
- They try a refused renewal again after one hour, and another failure
  after one minute.

There is one difference: they do not do the legacy renewal of a magi1
token. A magi1 token in the credential file stops the start. Thus a magi1
token never goes to linkchain. Only the token of the audience `magi` goes
to Magi, never the credential.

Their tests use a fake linkchain of their own language. The fake speaks
the CBOR of the linkchain contract, as `tokenstest` does. A fixture of
the Go codec of linkchain checks the bytes. When the contract or the
rules of `tokensource` change, change the two programs too.

`deploy/render.py` gives them a credential with the values
`EGRESS_LINKCHAIN_SECRET` and `APPRENTICE_LINKCHAIN_SECRET`
(`deploy/README.md`). They keep their token files in this stage.

### Move a machine to linkchain

A machine (`runner:<name>`, `inference:<name>`) with a magi1 token file
moves to linkchain with `linkchain_url` and `credential_file`:

1. Copy the magi1 token file to the credential file. Give the copy mode
   600.
2. Set `linkchain_url` and `credential_file`. Keep `token_file` as it is
   until the move is done. A rollback is then the old configuration.
3. Start the program. `tokensource` always renews a magi1 token in the
   credential file at the first call (the legacy renewal of linkchain).
   It writes the new linkchain credential to the file (mode 600, atomic).
   After that, the normal rules apply to the new credential.

- linkchain must know the machine from its import of Magi.
- While the legacy renewal fails, the program gets no token. The message
  tells the error of the renewal. `tokensource` tries again after one
  hour (refused) or one minute (other failure). It never sends the magi1
  token to Magi.
- A version of `tokensource` before commit `617cced` renews the magi1
  token only at 2/3 of its life. Until then, the machine has no token.

## Users of magi1 tokens

This is the list for the next stages of the removal of magi1 tokens.
Stage 1 (this stage) gives the egress proxy and the apprentice a linkchain
form. No user in the list is removed yet. Remove a user only when all
installations use its replacement.

### Issuers

| User | What it does now | Replacement |
| --- | --- | --- |
| identity, `Refresh` (`primitives/identity/server/server.go`) | Gives a new magi1 token for a user token of the old sign-in, and renews the magi1 token of a machine (`renewMachine`) | People sign in through linkchain, and linkchain renews the tokens of a session. A machine renews its linkchain credential (`tokensource`, the `Keep` of `lib/authn/tokens`). Remove `refresh` from `contracts/identity.csil` |
| identity, `IssueServiceToken` | Mints a magi1 service or machine token for an admin | The operation `mint` of the `AdminService` of linkchain. Remove `issue-service-token` |
| The command `identity mint` (`primitives/identity/cmd/identity`) | Mints a magi1 token offline with the private issuer key | `mint` of linkchain. The commands in `deploy/README.md` and the READMEs of the runner and the inference host change to linkchain |
| The issuer key `MAGI_ISSUER_KEY` (Secret `magi-issuer`) | The private key of the two operations and of `identity mint` | Not necessary after the two operations go. Delete the Secret |
| `magi/runner/local.go` (`startExec`) | Makes its own Ed25519 issuer `magi-runner-local`. It gives the apprentice a magi1 token for the execution API of the runner on loopback (`apprentice-token-<hex>`, `MAGI_TOKEN_FILE` of the apprentice, `magi/runner/steps.go`) | A random bearer secret that the loopback server compares, or a linkchain token of the runner. The token never leaves the machine, so it does not need a signature |
| `lib/authn/renew` | Renews the magi1 token file of a machine through `Refresh` | The linkchain form of `lib/authn/tokens`. Remove the package with `File.Refresh` |

### Verifiers

| User | What it does now | Replacement |
| --- | --- | --- |
| The magi1 part of `Verifier` in `lib/authn` (each Go service) | Verifies magi1 tokens with the issuer keys of `MAGI_AUTH_KEYS` | Only the linkchain verifier (`MAGI_LINKCHAIN_ISSUER`, `MAGI_LINKCHAIN_JWKS`) |
| The magi1 part of `lib/authn-rs` (`primitives/egress`, `primitives/release`) | The same rules in Rust | The same change in Rust, in the same change as `lib/authn` |
| The Secret `magi-auth-public` (`MAGI_AUTH_KEYS`, mounted by each service of `deploy/render.py`) | The public issuer key | The JWKS of linkchain. Remove the mount and the variable from `render.py` |
| The `auth_keys` of the inference host (`primitives/inference`) | Verifies the magi1 token of the persona (Secret `magi-inference-token`) | Linkchain tokens for an audience of the inference host |
| The revocation and session checks of identity (`identity_sessions`, `identity_machines` in `primitives/identity/store`) | Sessions of the old sign-in, and the renewal state and the stop (`identity stop-machine`) of each machine | Linkchain sessions (`end-session`) and `stop-subject` of linkchain. Remove the tables with a migration after the last magi1 token expires |
| `magi/runner/approval.go` (`tokenHas`) | Reads the `scopes` claim of a magi1 runner token for `magi:publish` | Only the `scope` claim of a linkchain token. Remove the magi1 branch |

### Token files and Secrets

| User | What it does now | Replacement |
| --- | --- | --- |
| `MAGI_SERVICE_TOKEN_FILE` of magi (Secret `magi-token-magi`) | The token of background work when the linkchain values are not set | `magi-linkchain-magi` (already in use with `LINKCHAIN_URL`). Remove the Secret and the variable |
| `MAGI_EGRESS_TOKEN_FILE` of the egress proxy (Secret `magi-token-egress`) | The token for Magi without the linkchain values | `magi-linkchain-egress` (`EGRESS_LINKCHAIN_SECRET`, this stage) |
| `MAGI_TOKEN_FILE` of the apprentice (Secret `magi-token-apprentice`) | The token for Magi without the linkchain values | `magi-linkchain-apprentice` (`APPRENTICE_LINKCHAIN_SECRET`, this stage) |
| `token_file` of `magi-runner`, `connect.token_file` of `magi-inference`, `-token-file` of `magi-world` | The magi1 token of a machine or a tool | `linkchain_url` and `credential_file` (already there) |
| `MAGI_INFERENCE_KEY_FILE` of magi (Secret `magi-inference-token`) | A magi1 token with the scope `inference:use` for the local inference hosts of the persona | A linkchain token of `service:magi` for the audience of the inference host |
| `MAGI_TOKEN_FILE` of the `magi` CLI, of `tools/demo-check.sh`, of `magi/cmd/health-eval`, and of the evals (`evals/*/run.py`) | A token file instead of the login profile | The login profile of linkchain (`magi login`), or a linkchain token in the file |
| `MAGI_MODEL_API_KEY_FILE` of an apprentice on a runner (`<state_dir>/magi-token`) | The current token of the runner for the model proxy of Magi | Already a linkchain token when the runner has a credential. A later change reads the file again for each call |
| `MAGI_DETECTOR_TOKEN_FILE` of magi, and `MAGI_SPEECH_ENGINE_TOKEN_FILE` of speech (Secret `magi-speech-engine`) | The bearer token of the speech engine host. The engine compares it as a shared secret (`primitives/speech/engine/server.py`). It is not a magi1 token | No change for magi1. A later stage can give the engine linkchain tokens of its own audience |
| The legacy renewal of `tokenstest` (`Magi1`) | Tests the move of a machine from a magi1 token file | Remove it when `tokensource` drops the legacy renewal |
