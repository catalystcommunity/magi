#!/usr/bin/env bash
# Convenience commands for this repository.
#
# Usage: ./tools.sh <command>
#
# Commands:
#   build-cli   Build the magi CLI to bin/magi and print its path.
#   help        Print this list of commands. This is the default.

set -euo pipefail
root=$(cd "$(dirname "$0")" && pwd)
cd "$root"

# The comment at the top is the help text, so the two cannot differ.
usage() {
  awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$root/tools.sh"
}

case "${1:-help}" in
  build-cli)
    # The root cannot hold a file named magi: the directory magi/ is there.
    mkdir -p bin
    (cd magi && GOWORK=off go build -buildvcs=false -o "$root/bin/magi" ./cmd/magi)
    echo "$root/bin/magi"
    ;;
  help | -h | --help)
    usage
    ;;
  *)
    echo "unknown command: $1" >&2
    usage >&2
    exit 2
    ;;
esac
