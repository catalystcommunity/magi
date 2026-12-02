#!/usr/bin/env bash
# Checks that the generated code agrees with contracts/*.csil: it runs
# tools/gen.sh on a copy of the contracts and compares the result with the
# repository. A file that a person or a model changed by hand, or a
# contract change with no tools/gen.sh after it, fails here. Without this
# check, a type file with a new field and a codec without it passed all
# tests: the field never crossed the wire.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
# The version that wrote the generated code of the repository. Another
# version writes other code, so it cannot make this check.
want=$(sed -n 's/^CSILGEN_VERSION=${CSILGEN_VERSION:-\([0-9.]*\)}.*/\1/p' "$root/tools/install-runner-tools.sh")
csilgen=""
for c in "${CSILGEN:-}" "$HOME/.local/share/magi-runner-tools/csilgen/bin/csilgen" "$(command -v csilgen || true)"; do
  if [[ -n $c && -x $c && $("$c" --version 2>/dev/null | head -1) == "csilgen $want" ]]; then
    csilgen=$c
    break
  fi
done
if [[ -z $csilgen ]]; then
  echo "generated code: not checked (no csilgen $want; tools/install-runner-tools.sh installs it)"
  exit 0
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/tools"
cp -r "$root/contracts" "$tmp/contracts"
cp "$root/tools/gen.sh" "$tmp/tools/"
cp -r "$root/tools/dispatchgen" "$tmp/tools/dispatchgen"
# csilgen reads its generators only from ~/.csilgen/generators, and a host
# can have the generators of another version there. The csilgen of the
# runner tools links its own generators into an empty home.
if [[ -d "$(dirname "$csilgen")/../generators" ]]; then
  export GOPATH=$(go env GOPATH) GOCACHE=$(go env GOCACHE) GOMODCACHE=$(go env GOMODCACHE)
  mkdir -p "$tmp/home"
  HOME="$tmp/home" CSILGEN=$csilgen "$tmp/tools/gen.sh" >/dev/null
else
  CSILGEN=$csilgen "$tmp/tools/gen.sh" >/dev/null
fi
bad=0
# Each generated file of the copy must be the same in the repository, and
# the repository must have no generated file that the copy does not have.
while IFS= read -r -d '' f; do
  rel=${f#"$tmp"/}
  if ! cmp -s "$f" "$root/$rel"; then
    echo "generated code differs from the contract: $rel"
    bad=1
  fi
done < <(find "$tmp" -type f -not -path "$tmp/contracts/*" -not -path "$tmp/tools/*" -not -path "$tmp/home/*" -print0)
while IFS= read -r -d '' d; do
  rel=${d#"$tmp"/}
  while IFS= read -r -d '' f; do
    name=${f#"$root/$rel/"}
    case "$rel" in
      */api|*/goapi) [[ $name == *.gen.go ]] || continue ;;
    esac
    if [[ ! -e "$tmp/$rel/$name" ]]; then
      echo "generated file with no contract: $rel/$name"
      bad=1
    fi
  done < <(cd "$root" && git ls-files -z -- "$rel" | sed -z "s|^|$root/|")
done < <(find "$tmp" -type d \( -name api -o -name goapi -o -path '*/clients/python/magi_*' -o -path '*/clients/typescript/*' -o -path '*/clients/kotlin/community/catalyst/magi/client/*' \) -not -path "$tmp/tools/*" -not -path "$tmp/home/*" -prune -print0)
if [[ $bad != 0 ]]; then
  echo "Do not edit generated files. Change contracts/<name>.csil and run tools/gen.sh ($("$csilgen" --version 2>/dev/null | head -1))."
fi
# The web client in magi/web/static/js is the output of tools/build-web.sh.
# A source file that changed after the last build makes the server give the
# old page.
if WEB_OUT="$tmp/js" "$root/tools/build-web.sh" >/dev/null 2>"$tmp/web.err"; then
  if ! diff -rq "$tmp/js" "$root/magi/web/static/js" >"$tmp/web.diff"; then
    sed 's/^/web client: /' "$tmp/web.diff"
    echo "The built web client differs from its sources. Run tools/build-web.sh."
    bad=1
  fi
else
  cat "$tmp/web.err"
  echo "The web client does not build (tools/build-web.sh)."
  bad=1
fi
if [[ $bad != 0 ]]; then
  exit 1
fi
echo "generated code agrees with the contracts, and the web client with its sources"
