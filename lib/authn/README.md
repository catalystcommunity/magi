# lib/authn

This package verifies the bearer tokens of Magi. Authentication only
tells who the caller is. Each service decides what the caller can do.
Magi issues no tokens: linkchain issues them.

## Tokens

A `Verifier` accepts one type of token: a linkchain access token. It is a
JWT with the header `alg` ML-DSA-44 and `typ` `at+jwt`, for the audience
`magi`. Any other token is invalid (401), also a validly signed token of
the removed magi1 format (see "Removal of the magi1 tokens").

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

- The scopes from the `scope` claim.
- The expiry of the token.
- The session (`sid`) and the display name (`name`), when the token has
  them.

The package `lib/authn/authntest` is a fake linkchain issuer for tests:
it signs linkchain tokens with ML-DSA-44 and serves its JWKS on loopback.
`authntest.Magi1` gives a magi1 token for the tests that a service
refuses it.

## Linkchain configuration

`LoadVerifier` reads two environment variables. The two are required:

| Variable | Value |
| --- | --- |
| `MAGI_LINKCHAIN_ISSUER` | The issuer of the linkchain tokens. |
| `MAGI_LINKCHAIN_JWKS` | The URL of the JWKS of that issuer. |

- When one of the two is not set, `LoadVerifier` fails and the service
  does not start.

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
linkchain tokens with the crate `lib/authn-rs`. That crate has the same
rules and the same configuration. Change the two together.

## Revocation and sessions

Magi has no revocation list and no sessions of its own. Linkchain
tokens have a short life, and linkchain controls their sessions: use
`end-session` and `stop-subject` of linkchain.

## Own tokens

The package `lib/authn/tokens` gives a Go program of Magi its own bearer
token. The program asks the `Source` for the token at each call. Thus a
renewed token is used without a restart. A program uses a linkchain
credential (`Linkchain`). The `Source` gets tokens of the audience `magi`
from linkchain through `github.com/catalystcommunity/linkchain/tokensource`
(linkchain `docs/design.md` sections 5.4 and 7.4). `tokensource` keeps a
token and gets a new one at 2/3 of its life. A machine credential renews
at 2/3 of its life, and `tokensource` writes the new credential to its
file (mode 600, atomic). A service credential does not renew: an admin
writes a new file, and the program starts again.

`Keep` of a machine renews its credential also when the machine makes no
calls.

The configuration of each program. The two values are required:

| Program | Values |
| --- | --- |
| `magi` | `MAGI_LINKCHAIN_URL`, `MAGI_LINKCHAIN_CREDENTIAL_FILE` |
| `magi-runner` | `linkchain_url`, `credential_file` |
| `magi-inference` | `connect.linkchain_url`, `connect.credential_file` |
| `magi-egress` (Rust) | `MAGI_LINKCHAIN_URL`, `MAGI_LINKCHAIN_CREDENTIAL_FILE` (or `--linkchain-url`, `--credential-file`) |
| `magi_apprentice` (Python, the worker in the cluster) | `MAGI_LINKCHAIN_URL`, `MAGI_LINKCHAIN_CREDENTIAL_FILE` |

- When one of the two values is not set, the program does not start, and
  the message names the two values.
- The URL is the public URL of linkchain. It must be `https`. Only a test
  can use `http` with a loopback host.
- A magi1 token in a credential file is an error (`tokens.ErrMagi1`).
  Thus a magi1 token never goes to linkchain.

### Token files that stay

A token file stays only where it has a token that is not a magi1 token:

| Token file | Content |
| --- | --- |
| `-token-file` of `magi-world` and of `magi/cmd/health-eval` | A linkchain access token for one run of the tool. It does not renew. Use it only when the tool has no linkchain credential. `tokens.Load` gives it as a `File` |
| `MAGI_TOKEN_FILE` of the `magi` CLI, of `tools/demo-check.sh`, and of the evals (`evals/*/run.py`) | A linkchain access token instead of the login profile (`magi login`) |
| `MAGI_TOKEN_FILE` of an apprentice on a runner (`apprentice-token-<hex>`) | The random bearer secret of the execution API of the runner on loopback (`magi/runner/local.go`). The loopback server compares it in constant time. It never leaves the machine |
| `MAGI_MODEL_API_KEY_FILE` of an apprentice on a runner (`<state_dir>/magi-token`) | The current linkchain token of the runner for the model proxy of Magi |
| `MAGI_DETECTOR_TOKEN_FILE` of magi, and `MAGI_SPEECH_ENGINE_TOKEN_FILE` of speech (Secret `magi-speech-engine`) | The shared secret of the speech engine host (`primitives/speech/engine/server.py`) |

A `File` with a magi1 token is an error (`tokens.ErrMagi1`), and the
`magi` CLI refuses a magi1 token before its first call.

The package `lib/authn/tokens/tokenstest` is a fake linkchain for tests.
It answers `TokenService/exchange` with the generated codec of the
linkchain contract.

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

A magi1 token in the credential file stops the start. Only the token of
the audience `magi` goes to Magi, never the credential.

Their tests use a fake linkchain of their own language. The fake speaks
the CBOR of the linkchain contract, as `tokenstest` does. A fixture of
the Go codec of linkchain checks the bytes. When the contract or the
rules of `tokensource` change, change the two programs too.

`deploy/render.py` gives each of them its credential: the Secrets
`magi-linkchain-egress` and `magi-linkchain-apprentice`
(`deploy/README.md`, "Linkchain credentials").

## Removal of the magi1 tokens

Magi had its own token format, magi1 (`magi1.<payload>.<signature>`,
signed with Ed25519 by the identity primitive). The format is removed in
three stages. Stage 3 removed these parts:

- The magi1 issuer and verifier of `lib/authn` and `lib/authn-rs`, and
  `MAGI_AUTH_KEYS` (Secret `magi-auth-public`).
- `lib/authn/renew`, `File.Refresh`, and the legacy renewal of a magi1
  token in `tokenstest`.
- In identity: `refresh`, `issue-service-token`, the issuer key
  (`MAGI_ISSUER_KEY`, Secret `magi-issuer`), the commands `identity mint`
  and `identity keygen`, and the tables `identity_sessions` and
  `identity_machines`. A migration drops the two tables. The names of the
  users of the old sessions stay in `identity_known_users`, for
  `list-users`.
- The token files of magi, egress, and the apprentice (Secrets
  `magi-token-magi`, `magi-token-egress`, `magi-token-apprentice`), and
  `MAGI_SERVICE_TOKEN_FILE`.
- `token_file` of the runner and of the inference host, and their magi1
  renewal.
- The `auth_keys` of the inference host, and `MAGI_INFERENCE_KEY_FILE`
  (Secret `magi-inference-token`). The inference host accepts the
  linkchain token of `service:magi` with the scope `inference:use`.
- The Ed25519 issuer of the runner for the loopback execution API
  (`magi/runner/local.go`). It is a random bearer secret now.
- The magi1 branch of `tokenHas` in `magi/runner/approval.go`.

A magi1 token gets 401 from each service. The steps of an installation
are in `deploy/README.md` ("Update from the magi1 tokens").
