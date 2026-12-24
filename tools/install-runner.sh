#!/usr/bin/env bash
# Install a Magi runner for one Magi installation, on this machine or on
# another machine over SSH.
#   tools/install-runner.sh MAGI_HOST [options]
#     --name NAME        runner name (default: the short host name of the target)
#     --ssh USER@HOST    install on that machine (default: this machine)
#     --upstream URL     upstream of the magi repository (default: origin of this checkout)
#     --publish          the runner pushes merged changes with its Git credentials
#     --linkchain URL    public URL of linkchain (required)
#     --credential FILE  copy this linkchain machine credential (subject
#                        runner:NAME, scope magi:runner; with --publish also
#                        magi:publish) to the target when it has none
#     --service          install and start the service (systemd user unit on
#                        Linux, launchd daemon on macOS; macOS needs root over SSH)
#
# It builds the runner package for the target platform from this checkout,
# installs it as the first release, and installs the launcher in
# ~/.local/bin/magi-runner. The launcher supervises the release: Magi
# updates the release later, and the launcher rolls back a failed update.
# It writes a configuration file only when there is none
# (magi-runner new-config).
#
# Toolchains for the sandbox: run tools/install-runner-tools.sh on the
# target first. The configuration uses them when they are there. Each run
# adds the Rust targets of the repository to the Rust toolchain of the
# runner tools (magi-runner rust-targets). A configuration that already
# exists keeps its settings: magi/README.md ("Runner tools") tells how to
# add the settings of the runner tools to it.
set -euo pipefail
usage() { sed -n 2,28p "$0" | sed 's/^# \{0,1\}//'; exit 2; }
host=${1:-}; [[ -n $host && $host != -* ]] || usage; shift
name="" ssh_target="" upstream="" publish=false linkchain="" credential="" service=false
while (( $# )); do
  case $1 in
    --name) name=$2; shift 2 ;;
    --ssh) ssh_target=$2; shift 2 ;;
    --upstream) upstream=$2; shift 2 ;;
    --publish) publish=true; shift ;;
    --linkchain) linkchain=$2; shift 2 ;;
    --credential) credential=$2; shift 2 ;;
    --service) service=true; shift ;;
    *) usage ;;
  esac
done
[[ $host =~ ^[a-z0-9.-]+$ ]] || { echo "bad host $host" >&2; exit 2; }
[[ $linkchain =~ ^https://[a-zA-Z0-9.:/-]+$ ]] || { echo "--linkchain https://HOST is required" >&2; exit 2; }
root=$(cd "$(dirname "$0")/.." && pwd)
on() { if [[ -n $ssh_target ]]; then ssh -o BatchMode=yes "$ssh_target" "$@"; else bash -c "$*"; fi; }
put() { if [[ -n $ssh_target ]]; then scp -q -o BatchMode=yes "$1" "$ssh_target:$2"; else cp "$1" "$2"; fi; }

read -r tos tarch tname < <(on 'echo "$(uname -s) $(uname -m) $(hostname -s)"')
os=$(tr '[:upper:]' '[:lower:]' <<<"$tos")
case $tarch in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported machine $tarch" >&2; exit 1 ;; esac
name=${name:-$(tr '[:upper:]' '[:lower:]' <<<"$tname")}
[[ $name =~ ^[a-z0-9-]+$ ]] || { echo "bad runner name $name" >&2; exit 2; }
upstream=${upstream:-$(git -C "$root" remote get-url origin 2>/dev/null || true)}

version=$(git -C "$root" rev-parse --short=12 HEAD)
[[ -z $(git -C "$root" status --porcelain) ]] || version="$version-dev$(date -u +%Y%m%d%H%M%S)"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
(cd "$root/magi" && GOWORK=off go run ./cmd/runner-package -src .. -out "$tmp" -platforms "$os/$arch" >/dev/null)
pkg=$tmp/magi-runner-$os-$arch.tar.gz
tar -xzf "$pkg" -C "$tmp" magi-runner

rtmp=$(on 'mktemp -d')
put "$pkg" "$rtmp/pkg.tar.gz"
put "$tmp/magi-runner" "$rtmp/magi-runner"
if [[ -n $credential ]]; then
  on "test -f ~/.config/magi-runner/$host.credential" || { put "$credential" "$rtmp/credential"; on "mkdir -p ~/.config/magi-runner && chmod 700 ~/.config/magi-runner && install -m 600 $rtmp/credential ~/.config/magi-runner/$host.credential"; }
fi
on "HOST=$host NAME=$name UPSTREAM=$upstream PUBLISH=$publish LINKCHAIN=$linkchain VERSION=$version RTMP=$rtmp bash -s" <<'SH'
set -euo pipefail
conf=$HOME/.config/magi-runner state=$HOME/.local/share/magi-runner/$HOST cache=$HOME/.cache/magi-runner/$HOST
tools=$HOME/.local/share/magi-runner-tools
mkdir -p "$conf" "$state" "$cache" "$HOME/.local/bin"
chmod 700 "$conf" "$state"
install -m 755 "$RTMP/magi-runner" "$HOME/.local/bin/magi-runner.new"
mv "$HOME/.local/bin/magi-runner.new" "$HOME/.local/bin/magi-runner"
cfg=$conf/$HOST.json
"$HOME/.local/bin/magi-runner" new-config -config "$cfg" -host "$HOST" -name "$NAME" -upstream "$UPSTREAM" -linkchain-url "$LINKCHAIN" -publish="$PUBLISH"
# The sandbox builds for these targets (compose.RustTargets). rustup adds a
# target only when the toolchain does not have it.
if [[ -x $tools/cargo/bin/rustup ]]; then
  CARGO_HOME=$tools/cargo RUSTUP_HOME=$tools/rustup "$tools/cargo/bin/rustup" target add $("$HOME/.local/bin/magi-runner" rust-targets)
else
  echo "missing: the Rust toolchain of the runner tools (run tools/install-runner-tools.sh, then this script again)"
fi
"$HOME/.local/bin/magi-runner" install -config "$cfg" -version "$VERSION" "$RTMP/pkg.tar.gz"
rm -rf "$RTMP"
echo "installed release $VERSION of runner $NAME for $HOST"
[[ -f $conf/$HOST.credential ]] || echo "missing: a linkchain machine credential in $conf/$HOST.credential (mode 600)"
SH

if $service; then
  if [[ $os == linux ]]; then
    put "$root/deploy/runner/magi-runner@.service" /tmp/magi-runner@.service
    on "mkdir -p ~/.config/systemd/user && mv /tmp/magi-runner@.service ~/.config/systemd/user/ && systemctl --user daemon-reload && systemctl --user enable magi-runner@$host && systemctl --user restart magi-runner@$host"
  else
    user=${ssh_target%@*}
    [[ -n $ssh_target ]] || { echo "on macOS, install the service over SSH as root" >&2; exit 1; }
    label=community.catalyst.magi-runner.$host
    uhome=$(on 'echo $HOME')
    sed -e "s|@LABEL@|$label|g" -e "s|@USER@|$user|g" -e "s|@HOME@|$uhome|g" -e "s|@HOST@|$host|g" \
      "$root/deploy/runner/magi-runner.plist" > "$tmp/$label.plist"
    host_only=${ssh_target#*@}
    scp -q -o BatchMode=yes "$tmp/$label.plist" "root@$host_only:/Library/LaunchDaemons/$label.plist"
    ssh -o BatchMode=yes "root@$host_only" "chown root:wheel /Library/LaunchDaemons/$label.plist && chmod 644 /Library/LaunchDaemons/$label.plist && (launchctl bootout system/$label 2>/dev/null || true) && launchctl bootstrap system /Library/LaunchDaemons/$label.plist"
  fi
  echo "service started"
else
  echo "service: run again with --service, or start it by hand (see magi/README.md)"
fi
