# lib/authn-rs

This crate verifies the bearer tokens of Magi for the Rust services:
`primitives/release` and `primitives/egress`. Each service uses it as a
path dependency. The rules are the rules of `lib/authn` (Go). Refer to
`lib/authn/README.md`. Change the two together.

## Tokens

A `Verifier` accepts two types of token:

- A magi1 token: `magi1.<payload>.<signature>`. The issuer keys of Magi
  sign it with Ed25519.
- A linkchain token: a JWT with the header `alg` ML-DSA-44 and `typ`
  `at+jwt`, for the audience `magi`.

The JWT header selects the verifier (`is_linkchain`). A token goes to one
verifier only. A linkchain token that fails its verification is not tried
as a magi1 token.

The subject kind of a linkchain token gives the `kind` of the principal:

| Subject | `kind` |
| --- | --- |
| `user:...` | `user` |
| `service:...` | `service` |
| `runner:...` | `service` |
| `inference:...` | `service` |
| `bridge:...` | `service` |

A token with a different subject kind, or with no name after the colon,
is invalid.

## Linkchain verification

`src/linkchain.rs` applies the rules of section 4.4 of the linkchain
design. The reference is `verify/verify.go` of the linkchain module, which
`lib/authn` uses.

- The token has at most 8,192 bytes.
- The header has only `alg`, `kid` and `typ`. `typ` is `at+jwt`. `alg` is
  `ML-DSA-44`. The verifier refuses `none`, `HS*`, `crit`, `jku`, `x5u`,
  `jwk` and `x5c`.
- EdDSA tokens are for other audiences. The audience `magi` uses
  ML-DSA-44 only. The verifier ignores JWKS keys with an other `alg`.
- The signature is ML-DSA-44 with an empty context, with the key of the
  `kid` in the JWKS.
- `iss` is the issuer. `aud` is one string, `"magi"`.
- The verifier refuses a token when `now >= exp + 60 s`. It also refuses
  a token when `iat` is more than 60 s in the future.
- `scope` is a list of scopes, separated by spaces.
- The decoding of base64url is strict.

The JWKS:

- The verifier gets the JWKS at the start. When it cannot, the service
  does not start.
- It gets the JWKS again after 10 minutes, at the next verification.
- It gets the JWKS again for an unknown `kid`, at most one time in 60 s.
- When a fetch fails, it keeps the last good key set.
- The JWKS URL must be `https`. Only a test can use `http` with a loopback
  host.
- The `kid` of a key must be its RFC 7638 thumbprint.

Each service gets the JWKS with its own HTTP client (`Fetch`, in the
`src/auth.rs` of the service). The client must not follow redirects.

## Configuration

`Verifier::load_env` reads two environment variables:

| Variable | Value |
| --- | --- |
| `MAGI_LINKCHAIN_ISSUER` | The issuer of the linkchain tokens. |
| `MAGI_LINKCHAIN_JWKS` | The URL of the JWKS of that issuer. |

- Keep the two variables empty to accept only magi1 tokens.
- Set the two variables together. When only one is set, the service does
  not start.

`deploy/render.py` sets the two variables for egress and release from the
values `LINKCHAIN_ISSUER` and `LINKCHAIN_JWKS`.

## Tests

```sh
cd lib/authn-rs
cargo test --offline
```

- `testdata/authn-vector.json` has magi1 tokens of Go `lib/authn`.
  `primitives/release/testdata/gen` makes this file.
- `testdata/linkchain-tokens.json` is `testdata/interop/tokens.json` of
  linkchain, commit b8069d9. The token package of linkchain made it. The
  tests use the clock 1797400000.
- Other tests sign tokens with an ML-DSA-44 key from a fixed seed. They
  test the rules that the fixture does not cover.
