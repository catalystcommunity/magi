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

- The subject as linkchain gives it: `user:...`, `service:...` or
  `machine:...`. The part before the colon is the kind.
- The scopes from the `scope` claim.
- The expiry of the token.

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

This build does not have the verifier of
`github.com/catalystcommunity/linkchain/verify` yet. Thus, when the two
variables are set, `LoadVerifier` fails and the service does not start.

## Revocation and sessions

Revocation and the session checks of the identity primitive do not apply
to linkchain tokens. Linkchain tokens have a short life, and linkchain
controls their sessions.
