# lib/authn-rs

This Rust crate verifies the bearer tokens of Magi in the Rust services:
`primitives/release` and `primitives/egress`. It has the rules of the Go
package `lib/authn`. Each service uses the crate as the path dependency
`../../lib/authn-rs`. The crate does not issue tokens.

## Tokens

A `Verifier` accepts two types of token:

- A magi1 token: `magi1.<payload>.<signature>`. The issuer keys of Magi
  sign it with Ed25519.
- A linkchain token: a JWT with the header `alg` ML-DSA-44 and `typ`
  `at+jwt`, for the audience `magi`.

The JWT header selects the verifier (`is_linkchain`). A token goes to one
verifier only. A linkchain token that fails its verification is not tried
as a magi1 token.

The principal of a linkchain token has the subject, the scopes of the
`scope` claim, the expiry, the session (`sid`), and the display name
(`name`). The `kind` comes from the subject kind:

| Subject | `kind` |
| --- | --- |
| `user:...` | `user` |
| `service:...` | `service` |
| `runner:...` | `service` |
| `inference:...` | `service` |
| `bridge:...` | `service` |

A subject of a different kind, or with no name after the colon, is
invalid.

## Linkchain verification

The rules are those of section 4.4 of the linkchain design. The reference
is `verify/verify.go` of the Go module
`github.com/catalystcommunity/linkchain/verify`, which `lib/authn` uses.

- The verifier refuses a token longer than 8,192 bytes.
- The header has the fields `alg`, `kid`, and `typ` only. `alg` is
  ML-DSA-44 and `typ` is `at+jwt`. The verifier refuses `none`, `HS*`,
  `crit`, `jku`, `x5u`, `jwk`, and `x5c`.
- The `kid` is a key of the JWKS. The signature is ML-DSA-44 with an empty
  context, as Go `crypto/mldsa` signs.
- `iss` is equal to the issuer. `aud` is one string equal to `magi`.
- The verifier refuses a token when the time is at or after `exp` + 60 s.
  It also refuses a token with an `iat` more than 60 s in the future.
- The base64url decoding is strict.

EdDSA tokens are for other audiences only. The audience `magi` uses
ML-DSA-44.

## JWKS

- The verifier gets the JWKS at the start. When it cannot get the JWKS,
  the service does not start.
- The verifier gets the JWKS again when the key set is 10 minutes old.
- On an unknown `kid`, the verifier gets the JWKS again, at most one time
  in 60 seconds.
- When a fetch fails, the verifier keeps the last good key set.
- A key with an `alg` other than ML-DSA-44 does not go into the key set.
  The `kid` of a key must be its RFC 7638 thumbprint.
- The JWKS URL must be `https`. Only a test can use `http` with a loopback
  host.

The crate has no HTTP client. Each service gets the JWKS with its own
client: it implements the trait `Fetch`. The client does not follow a
redirect.

## Configuration

`linkchain_env` reads two environment variables, as `lib/authn` does:

| Variable | Value |
| --- | --- |
| `MAGI_LINKCHAIN_ISSUER` | The issuer of the linkchain tokens. |
| `MAGI_LINKCHAIN_JWKS` | The URL of the JWKS of that issuer. |

- Keep the two variables empty to accept only magi1 tokens.
- Set the two variables together. When only one is set, the service does
  not start.

`deploy/render.py` sets the two variables from the values
`LINKCHAIN_ISSUER` and `LINKCHAIN_JWKS`.

## Tests

```sh
cd lib/authn-rs
cargo test --offline
```

- `testdata/authn-vector.json` has magi1 tokens that Go `lib/authn` makes.
  It is a copy of `primitives/release/testdata/authn-vector.json`.
- `testdata/linkchain-tokens.json` is `testdata/interop/tokens.json` of
  linkchain at commit b8069d9. The token package of linkchain made it. The
  tests use the clock 1797400000, as the linkchain README tells.

`tools/check.sh` runs these tests.
