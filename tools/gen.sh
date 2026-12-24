#!/usr/bin/env bash
# Regenerate all code from contracts/*.csil.
# Go server and client code goes to <module>/api. Other languages go to clients/.
# contracts/linkchain.csil gets only the TypeScript, Kotlin, and Python clients.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
csilgen=${CSILGEN:-csilgen}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# contract name -> Go module directory
declare -A godir=(
  [artifacts]=primitives/artifacts
  [knowledge]=primitives/knowledge
  [conversation]=primitives/conversation
  [workflow]=primitives/workflow
  [execution]=primitives/execution
  [source]=primitives/source
  [speech]=primitives/speech
  [inference]=primitives/inference
  [models]=primitives/models
  [release]=primitives/release/goapi
  [egress]=primitives/egress/goapi
  [identity]=primitives/identity
  [credentials]=primitives/credentials
  [magi]=magi
)

for csil in "$root"/contracts/*.csil; do
  name=$(basename "$csil" .csil)
  if [[ -n "${godir[$name]:-}" ]]; then
    out="$root/${godir[$name]}"; [[ $name != release && $name != egress ]] && out="$out/api"
    rm -rf "$tmp/go" "$tmp/goc"
    "$csilgen" generate -q --no-schema -i "$csil" -t go -o "$tmp/go"
    "$csilgen" generate -q --no-schema -i "$csil" -t go-client -o "$tmp/goc"
    mkdir -p "$out"
    rm -f "$out"/*.gen.go
    cp "$tmp/go/"*.go "$tmp/goc/client.gen.go" "$out/"
    # GOWORK=off: the sandbox sets GOFLAGS=-mod=mod, which workspace mode
    # refuses. This module stands alone, so it builds without the workspace.
    (cd "$root/tools/dispatchgen" && GOWORK=off go run . "$out")
    gofmt -w "$out"
  fi
  # linkchain.csil is a pinned copy of the contract of linkchain, a system
  # outside Magi (tools/pinned_contract_test.py). Magi has no server of it,
  # and Go takes the client of linkchain itself. The web app, the Android
  # app, and the apprentice (its own tokens, magi_apprentice/linkchain.py)
  # take a client from Magi.
  py="$root/clients/python/magi_$name"
  rm -rf "$py" && "$csilgen" generate -q --no-schema -i "$csil" -t python-client -o "$py"
  ts="$root/clients/typescript/$name"
  rm -rf "$ts" && "$csilgen" generate -q --no-schema -i "$csil" -t typescript-client -o "$ts"
  # Kotlin (Android) only for the public API and the sign-in. csilgen
  # writes one fixed package, so each contract gets its own package here.
  if [[ $name == identity || $name == magi || $name == linkchain ]]; then
    kt="$root/clients/kotlin/community/catalyst/magi/client/$name"
    rm -rf "$kt" "$tmp/kt" && "$csilgen" generate -q --no-schema -i "$csil" -t kotlin-client -o "$tmp/kt"
    mkdir -p "$kt"
    for f in "$tmp/kt/community/catalyst/csilgen/generated/"*.kt; do
      sed "s/^package community\.catalyst\.csilgen\.generated$/package community.catalyst.magi.client.$name/" "$f" > "$kt/$(basename "$f")"
    done
  fi
done

# The release controller is a Rust server.
if [[ -f "$root/contracts/release.csil" ]]; then
  rs="$root/primitives/release/src/api"
  rm -rf "$rs" && "$csilgen" generate -q --no-schema -i "$root/contracts/release.csil" -t rust -o "$rs"
fi
# The egress proxy is a Rust server.
if [[ -f "$root/contracts/egress.csil" ]]; then
  rs="$root/primitives/egress/src/api"
  rm -rf "$rs" && "$csilgen" generate -q --no-schema -i "$root/contracts/egress.csil" -t rust -o "$rs"
fi
echo "generated"
