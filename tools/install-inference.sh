#!/usr/bin/env bash
# Install the supervised form of an inference host (primitives/inference,
# "Updates") on this machine or on another machine over SSH. Linux and
# macOS; for Windows, see primitives/inference/README.md, "Windows".
#   tools/install-inference.sh [options]
#     --ssh USER@HOST    install on that machine (default: this machine)
#     --config FILE      the configuration of the host on the target
#                        (default: ~/.config/magi-inference/config.json)
#     --service          install and start the service (systemd user unit
#                        on Linux, launchd agent on macOS)
#
# It builds the inference host package for the target platform from this
# checkout, installs it as the first release in the state directory of the
# configuration, and installs the launcher in ~/.local/bin/magi-inference.
# The launcher supervises the release: Magi updates the release later, and
# the launcher rolls back a failed update. The configuration must exist and
# have connect (Magi sends the releases), and state_dir or
# connect.credential_file (the releases go there). The script does not write a
# configuration.
set -euo pipefail
usage() { sed -n 2,19p "$0" | sed 's/^# \{0,1\}//'; exit 2; }
ssh_target="" cfg="" service=false
while (( $# )); do
  case $1 in
    --ssh) ssh_target=$2; shift 2 ;;
    --config) cfg=$2; shift 2 ;;
    --service) service=true; shift ;;
    *) usage ;;
  esac
done
root=$(cd "$(dirname "$0")/.." && pwd)
on() { if [[ -n $ssh_target ]]; then ssh -o BatchMode=yes "$ssh_target" "$@"; else bash -c "$*"; fi; }
put() { if [[ -n $ssh_target ]]; then scp -q -o BatchMode=yes "$1" "$ssh_target:$2"; else cp "$1" "$2"; fi; }

read -r tos tarch < <(on 'echo "$(uname -s) $(uname -m)"')
os=$(tr '[:upper:]' '[:lower:]' <<<"$tos")
case $os in linux|darwin) ;; *) echo "unsupported system $tos: see primitives/inference/README.md" >&2; exit 1 ;; esac
case $tarch in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported machine $tarch" >&2; exit 1 ;; esac

version=$(git -C "$root" rev-parse --short=12 HEAD)
[[ -z $(git -C "$root" status --porcelain) ]] || version="$version-dev$(date -u +%Y%m%d%H%M%S)"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
(cd "$root/magi" && GOWORK=off go run ./cmd/runner-package -program inference -src .. -out "$tmp" -platforms "$os/$arch" >/dev/null)
pkg=$tmp/magi-inference-$os-$arch.tar.gz
tar -xzf "$pkg" -C "$tmp" magi-inference

rtmp=$(on 'mktemp -d')
put "$pkg" "$rtmp/pkg.tar.gz"
put "$tmp/magi-inference" "$rtmp/magi-inference"
on "CFG='$cfg' VERSION=$version RTMP=$rtmp bash -s" <<'SH'
set -euo pipefail
cfg=${CFG:-$HOME/.config/magi-inference/config.json}
[[ -f $cfg ]] || { echo "no configuration $cfg (primitives/inference/README.md, \"Configuration\")" >&2; exit 1; }
mkdir -p "$HOME/.local/bin"
install -m 755 "$RTMP/magi-inference" "$HOME/.local/bin/magi-inference.new"
# A rename: the old program can still run from this file.
mv "$HOME/.local/bin/magi-inference.new" "$HOME/.local/bin/magi-inference"
"$HOME/.local/bin/magi-inference" install -config "$cfg" -version "$VERSION" "$RTMP/pkg.tar.gz"
"$HOME/.local/bin/magi-inference" selftest -config "$cfg"
rm -rf "$RTMP"
SH

if $service; then
  if [[ $os == linux ]]; then
    put "$root/deploy/inference/magi-inference.service" /tmp/magi-inference.service
    on "mkdir -p ~/.config/systemd/user && mv /tmp/magi-inference.service ~/.config/systemd/user/ && systemctl --user daemon-reload && systemctl --user enable magi-inference && systemctl --user restart magi-inference"
  else
    label=community.catalyst.magi-inference
    uhome=$(on 'echo $HOME')
    sed -e "s|@LABEL@|$label|g" -e "s|@HOME@|$uhome|g" "$root/deploy/inference/magi-inference.plist" > "$tmp/$label.plist"
    put "$tmp/$label.plist" "/tmp/$label.plist"
    on "mkdir -p ~/Library/LaunchAgents ~/Library/Logs && mv /tmp/$label.plist ~/Library/LaunchAgents/ && (launchctl bootout gui/\$(id -u)/$label 2>/dev/null || true) && launchctl bootstrap gui/\$(id -u) ~/Library/LaunchAgents/$label.plist"
  fi
  echo "service started"
else
  echo "service: run again with --service, or start it by hand (primitives/inference/README.md, \"Updates\")"
fi
echo "installed release $version of the inference host"
