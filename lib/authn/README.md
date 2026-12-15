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

## Linkchain verification

`NewLinkchain(issuer, "magi", "ML-DSA-44", jwksURL)` makes the verifier of
linkchain tokens. It has the form of the verifier in
`github.com/catalystcommunity/linkchain/verify`. The verifier does these
checks:

- The signature is ML-DSA-44, with a key of the JWKS. The header gives
  the key ID (`kid`).
- The `iss` claim is the issuer.
- The `aud` claim is `magi`, or an array that contains `magi`.
- The `exp` claim is in the future. A token without `exp` is invalid.
- The `nbf` claim, when it is there, is not in the future.

The JWKS keys have `kty` AKP, `alg` ML-DSA-44 and the public key in `pub`.
The verifier reads the JWKS at the first linkchain token. It reads the
JWKS again after 5 minutes, or for an unknown key ID. It reads the JWKS
not more than one time in 10 seconds. When a read fails, the known keys
stay in use.

## Revocation and sessions

Revocation and the session checks of the identity primitive do not apply
to linkchain tokens. Linkchain tokens have a short life, and linkchain
controls their sessions.
