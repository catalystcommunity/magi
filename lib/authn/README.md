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

- Set the two values of the linkchain form together. When only one is
  set, the program does not start, and the message names the two values.
- With the two values, the linkchain form wins over the token file.
- Without them, the program uses the token file as before.
- The URL is the public URL of linkchain. It must be `https`. Only a test
  can use `http` with a loopback host.

The package `lib/authn/tokens/tokenstest` is a fake linkchain for tests.
It answers `TokenService/exchange` with the generated codec of the
linkchain contract. It also answers the legacy renewal of a magi1 token.

The egress proxy (Rust) and the apprentice (Python) keep their token
files. Their READMEs tell the follow-up.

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
