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

## Revocation and sessions

Revocation and the session checks of the identity primitive do not apply
to linkchain tokens. Linkchain tokens have a short life, and linkchain
controls their sessions.
