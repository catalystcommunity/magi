#!/usr/bin/env bash
# Install the toolchains that runner sandboxes use, for the current user,
# without root, into ~/.local/share/magi-runner-tools (TOOLS):
#   go       Go GO_VERSION (go.dev, checked against its SHA-256)
#   rust     Rust stable through rustup (CARGO_HOME and RUSTUP_HOME in TOOLS).
#            tools/install-runner.sh adds the Rust targets of the repository
#            (magi-runner rust-targets): the list is in the runner.
#   python   Python 3.13 (python-build-standalone) when python3 is older than 3.11
#   csilgen  csilgen CSILGEN_VERSION with its generators (GitHub, checked
#            against its SHA-256). A contract change needs it for
#            tools/gen.sh. There is no build for x86_64 macOS. The script
#            skips csilgen there.
#   postgres PostgreSQL PG_VERSION (theseus-rs relocatable builds, checked
#            against their SHA-256) for the database tests of
#            tools/test-db.sh. The server version of Magi is 18.
#   cloud-hypervisor  Cloud Hypervisor CH_VERSION (Linux, static, checked
#            against its SHA-256) for task VMs
#   virtiofsd  for task VMs, when the system has none: the package of the
#            distribution (apt-get download, no root), extracted to TOOLS/vm
#   browser  a headless Chromium for the browser tests of the web client
#            (magi/web/*browser_test.go), linked as TOOLS/browser/chrome. On
#            linux/amd64: chrome-headless-shell CHS_VERSION of Chrome for
#            Testing (checked against its SHA-256). On other machines: a
#            Chromium of the system, when there is one (SYSTEM_BROWSERS).
# Run it on the runner machine, for example:
#   ssh user@host 'bash -s' < tools/install-runner-tools.sh
# Each tool is installed only when it is missing. The runner configuration
# makes TOOLS read-only in the sandbox and puts its bin directories on PATH.
# A runner configuration that already exists keeps its settings. Add the
# settings of the new tools to it by hand (magi/README.md, "Runner tools").
set -euo pipefail
GO_VERSION=${GO_VERSION:-1.27.0}
PY_RELEASE=${PY_RELEASE:-20261026}
PY_VERSION=${PY_VERSION:-3.13.18}
CH_VERSION=${CH_VERSION:-v54.0}
CSILGEN_VERSION=${CSILGEN_VERSION:-0.3.0}
PG_VERSION=${PG_VERSION:-18.7.0}
CHS_VERSION=${CHS_VERSION:-158.0.8127.107}
CHS_SHA=${CHS_SHA:-a471489f6d63a8bf235009d2a74f4465e9adff3c79eb8620602775a284b999af}
declare -A CH_SHA=(
  [amd64]=4f4f98a3d661a40f3e5272627cc895a1b2e525f2f6bedf5f895f9cd21ba5c65b
  [arm64]=e8a6d9786ea678e739f1a386682846e93742dcb9c7b6e3e0c62e3bda6cff0ef3
)
declare -A CSILGEN_SHA=(
  [x86_64-unknown-linux-gnu]=e447cc78221407f788dac404d089e530e27f2fdee868687e3d0251a4a3c8876f
  [aarch64-unknown-linux-gnu]=7954055f8e7340b78117ae69b0f6719f2eebc48c6fe7a5c9bf065e0c6bcea00a
  [aarch64-apple-darwin]=6288f7ad3ac6cb4e4616a060722139e75f4e25db3b83ca033fb781e7a2b27008
  [generators]=319ee21052bde44282e7e373349717e804626408e3df2f7caefb3e7ebc6bec80
)
declare -A PG_SHA=(
  [x86_64-unknown-linux-gnu]=53ca01952cb581145e4fb16b6b3b675da345a82879f350707b9f65863a0642f4
  [aarch64-unknown-linux-gnu]=6fcf45163aa044fe58597885b0e27c4b1614c53ad088d4d0ebbbfdf5df510eaf
  [aarch64-apple-darwin]=86456c0ed99d2466524eaa074db6580cf7d748b91042e252c83eaca9a9d216e7
  [x86_64-apple-darwin]=9cd649259d6bf4af60a235e772c83853df215b63f4c1967c2eed7f9376aefb89
)
TOOLS=${TOOLS:-$HOME/.local/share/magi-runner-tools}
mkdir -p "$TOOLS"
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case $(uname -m) in
  x86_64|amd64) arch=amd64; pyarch=x86_64 ;;
  aarch64|arm64) arch=arm64; pyarch=aarch64 ;;
  *) echo "unsupported machine $(uname -m)" >&2; exit 1 ;;
esac
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
sha() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }
# unzip_to extracts the zip $1 into the directory $2. Python is the
# fallback for a system with no unzip; it keeps the mode of each file.
unzip_to() {
  if command -v unzip >/dev/null; then unzip -q "$1" -d "$2"; return; fi
  python3 -c 'import os, sys, zipfile
with zipfile.ZipFile(sys.argv[1]) as z:
  for i in z.infolist():
    p = z.extract(i, sys.argv[2])
    if i.external_attr >> 16 & 0o777: os.chmod(p, i.external_attr >> 16 & 0o777)' "$1" "$2"
}

if [[ $("$TOOLS/go/bin/go" version 2>/dev/null) != *"go$GO_VERSION "* ]]; then
  f="go$GO_VERSION.$os-$arch.tar.gz"
  want=$(curl -fsSL "https://go.dev/dl/?mode=json&include=all" | python3 -c "import json,sys
for r in json.load(sys.stdin):
  for f in r['files']:
    if f['filename'] == '$f': print(f['sha256'])")
  [[ -n $want ]] || { echo "no checksum for $f" >&2; exit 1; }
  curl -fsSL -o "$tmp/$f" "https://go.dev/dl/$f"
  [[ $(sha "$tmp/$f") == "$want" ]] || { echo "checksum mismatch for $f" >&2; exit 1; }
  rm -rf "$TOOLS/go" && tar -C "$TOOLS" -xzf "$tmp/$f"
  echo "installed $("$TOOLS/go/bin/go" version)"
fi

export CARGO_HOME=$TOOLS/cargo RUSTUP_HOME=$TOOLS/rustup
if ! "$CARGO_HOME/bin/cargo" --version >/dev/null 2>&1; then
  curl -fsSL -o "$tmp/rustup-init.sh" https://sh.rustup.rs
  sh "$tmp/rustup-init.sh" -y -q --no-modify-path --profile minimal --default-toolchain stable
  echo "installed $("$CARGO_HOME/bin/cargo" --version)"
fi

if ! python3 -c 'import sys; sys.exit(sys.version_info < (3, 11))' 2>/dev/null && ! "$TOOLS/python/bin/python3" --version >/dev/null 2>&1; then
  case $os in darwin) triple=$pyarch-apple-darwin ;; linux) triple=$pyarch-unknown-linux-gnu ;; esac
  f="cpython-$PY_VERSION+$PY_RELEASE-$triple-install_only.tar.gz"
  base="https://github.com/astral-sh/python-build-standalone/releases/download/$PY_RELEASE"
  curl -fsSL -o "$tmp/py.tgz" "$base/${f//+/%2B}"
  want=$(curl -fsSL "$base/SHA256SUMS" | awk -v f="$f" '$2 == f {print $1}')
  [[ -n $want && $(sha "$tmp/py.tgz") == "$want" ]] || { echo "checksum mismatch for $f" >&2; exit 1; }
  rm -rf "$TOOLS/python" && tar -C "$TOOLS" -xzf "$tmp/py.tgz"
  echo "installed $("$TOOLS/python/bin/python3" --version)"
fi

# csilgen writes the code of a contract change (tools/gen.sh). The release
# has no build for x86_64 macOS.
if [[ $os == darwin && $pyarch == x86_64 ]]; then
  echo "csilgen has no x86_64 macOS build: not installed"
elif [[ $("$TOOLS/csilgen/lib/csilgen" --version 2>/dev/null) != "csilgen $CSILGEN_VERSION" ]]; then
  case $os in darwin) triple=$pyarch-apple-darwin ;; linux) triple=$pyarch-unknown-linux-gnu ;; esac
  base="https://github.com/catalystcommunity/csilgen/releases/download/csilgen/v$CSILGEN_VERSION"
  f="csilgen-$CSILGEN_VERSION-$triple.tar.gz"
  curl -fsSL -o "$tmp/csilgen.tgz" "$base/$f"
  [[ $(sha "$tmp/csilgen.tgz") == "${CSILGEN_SHA[$triple]}" ]] || { echo "checksum mismatch for $f" >&2; exit 1; }
  mkdir -p "$tmp/csilgen" && tar -C "$tmp/csilgen" -xzf "$tmp/csilgen.tgz"
  f="csilgen-generators-$CSILGEN_VERSION.tar.gz"
  curl -fsSL -o "$tmp/generators.tgz" "$base/$f"
  [[ $(sha "$tmp/generators.tgz") == "${CSILGEN_SHA[generators]}" ]] || { echo "checksum mismatch for $f" >&2; exit 1; }
  rm -rf "$TOOLS/csilgen" && mkdir -p "$TOOLS/csilgen/lib" "$TOOLS/csilgen/generators" "$TOOLS/csilgen/bin"
  install -m 755 "$tmp/csilgen/csilgen" "$TOOLS/csilgen/lib/csilgen"
  tar -C "$TOOLS/csilgen/generators" -xzf "$tmp/generators.tgz"
  # csilgen reads its generators only from ~/.csilgen/generators. TOOLS is
  # read-only in the sandbox. The wrapper links that path to the generators
  # of this install. It finds them through $0, so TOOLS works at any path.
  cat > "$TOOLS/csilgen/bin/csilgen" <<'WRAP'
#!/bin/sh
set -e
dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
mkdir -p "$HOME/.csilgen"
[ -e "$HOME/.csilgen/generators" ] || ln -s "$dir/../generators" "$HOME/.csilgen/generators"
exec "$dir/../lib/csilgen" "$@"
WRAP
  chmod 755 "$TOOLS/csilgen/bin/csilgen"
  echo "installed $("$TOOLS/csilgen/lib/csilgen" --version)"
fi

# The database tests need a PostgreSQL server (tools/test-db.sh). The
# relocatable builds of theseus-rs need no root and no system libraries.
# postgres --version prints the server version, major.minor only.
if [[ $("$TOOLS/postgres/bin/postgres" --version 2>/dev/null) != "postgres (PostgreSQL) ${PG_VERSION%.*}"* ]]; then
  case $os in darwin) triple=$pyarch-apple-darwin ;; linux) triple=$pyarch-unknown-linux-gnu ;; esac
  base="https://github.com/theseus-rs/postgresql-binaries/releases/download/$PG_VERSION"
  f="postgresql-$PG_VERSION-$triple.tar.gz"
  curl -fsSL -o "$tmp/pg.tgz" "$base/$f"
  [[ $(sha "$tmp/pg.tgz") == "${PG_SHA[$triple]}" ]] || { echo "checksum mismatch for $f" >&2; exit 1; }
  # The archive has one top directory, postgresql-<version>-<triple>.
  # --strip-components puts its content in $TOOLS/postgres, dotfiles too.
  rm -rf "$TOOLS/postgres" && mkdir -p "$TOOLS/postgres" && tar -C "$TOOLS/postgres" --strip-components=1 -xzf "$tmp/pg.tgz"
  echo "installed $("$TOOLS/postgres/bin/postgres" --version)"
fi

if [[ $os == linux ]] && [[ $("$TOOLS/vm/cloud-hypervisor" --version 2>/dev/null) != *"${CH_VERSION#v}"* ]]; then
  f=cloud-hypervisor-static; [[ $arch == arm64 ]] && f=$f-aarch64
  curl -fsSL -o "$tmp/ch" "https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/$CH_VERSION/$f"
  [[ $(sha "$tmp/ch") == "${CH_SHA[$arch]}" ]] || { echo "checksum mismatch for $f" >&2; exit 1; }
  mkdir -p "$TOOLS/vm" && install -m 755 "$tmp/ch" "$TOOLS/vm/cloud-hypervisor"
  echo "installed $("$TOOLS/vm/cloud-hypervisor" --version)"
fi
sysfsd=$(ls /usr/libexec/virtiofsd /usr/lib/virtiofsd /usr/lib/qemu/virtiofsd 2>/dev/null | head -1 || true)
if [[ $os == linux && -z $sysfsd && ! -x $TOOLS/vm/virtiofsd ]]; then
  if command -v apt-get >/dev/null; then
    (cd "$tmp" && apt-get download -q virtiofsd >/dev/null)
    dpkg-deb -x "$tmp"/virtiofsd_*.deb "$tmp/fsd"
    mkdir -p "$TOOLS/vm" && install -m 755 "$(ls "$tmp"/fsd/usr/libexec/virtiofsd "$tmp"/fsd/usr/lib/virtiofsd 2>/dev/null | head -1)" "$TOOLS/vm/virtiofsd"
    echo "installed virtiofsd $("$TOOLS/vm/virtiofsd" --version)"
  else
    echo "task VMs need virtiofsd: install the virtiofsd package" >&2
  fi
fi
# The browser tests of the web client (magi/web/*browser_test.go) need a
# Chromium. The guest root of a task VM is a view of the host /usr, so a
# Chrome in /opt does not start there. The runner gives TOOLS/browser/chrome
# to the tests as MAGI_TEST_BROWSER.
browser=$TOOLS/browser
# The packages of the shared libraries of chrome-headless-shell: Arch, Debian.
declare -A LIB_PKG=(
  [libnss3.so]="nss libnss3" [libnssutil3.so]="nss libnss3" [libsmime3.so]="nss libnss3"
  [libnspr4.so]="nspr libnspr4" [libplc4.so]="nspr libnspr4" [libplds4.so]="nspr libnspr4"
  [libatk-1.0.so.0]="at-spi2-core libatk1.0-0" [libatk-bridge-2.0.so.0]="at-spi2-core libatk-bridge2.0-0"
  [libatspi.so.0]="at-spi2-core libatspi2.0-0" [libcups.so.2]="libcups libcups2"
  [libdrm.so.2]="libdrm libdrm2" [libgbm.so.1]="mesa libgbm1" [libxkbcommon.so.0]="libxkbcommon libxkbcommon0"
  [libpango-1.0.so.0]="pango libpango-1.0-0" [libcairo.so.2]="cairo libcairo2" [libasound.so.2]="alsa-lib libasound2"
  [libdbus-1.so.3]="dbus libdbus-1-3" [libexpat.so.1]="expat libexpat1" [libudev.so.1]="systemd-libs libudev1"
  [libglib-2.0.so.0]="glib2 libglib2.0-0" [libgobject-2.0.so.0]="glib2 libglib2.0-0" [libgio-2.0.so.0]="glib2 libglib2.0-0"
  [libX11.so.6]="libx11 libx11-6" [libXext.so.6]="libxext libxext6" [libxcb.so.1]="libxcb libxcb1"
  [libXcomposite.so.1]="libxcomposite libxcomposite1" [libXdamage.so.1]="libxdamage libxdamage1"
  [libXfixes.so.3]="libxfixes libxfixes3" [libXrandr.so.2]="libxrandr libxrandr2"
)
# browser_libs tells which shared libraries of the browser $1 do not
# resolve from /usr. A library outside /usr resolves on the host, but not
# in a task VM.
browser_libs() {
  if ! command -v ldd >/dev/null; then
    echo "no ldd: the shared libraries of the browser are not checked" >&2
    return
  fi
  local name arrow path real lib pkg arch_pkgs=() deb_pkgs=() lines=()
  while read -r name arrow path _; do
    [[ $arrow == "=>" ]] || continue
    if [[ $path == not ]]; then
      lib="$name: not found"
    else
      real=$(readlink -f "$path" 2>/dev/null || echo "$path")
      [[ $real == /usr/* ]] && continue
      lib="$name: $real is outside /usr"
    fi
    pkg=${LIB_PKG[$name]:-}
    if [[ -n $pkg ]]; then
      lines+=("$lib (Arch: ${pkg% *}, Debian: ${pkg#* })")
      [[ " ${arch_pkgs[*]} " == *" ${pkg% *} "* ]] || arch_pkgs+=("${pkg% *}")
      [[ " ${deb_pkgs[*]} " == *" ${pkg#* } "* ]] || deb_pkgs+=("${pkg#* }")
    else
      lines+=("$lib (package not known: find the package that has $name)")
    fi
  done < <(ldd "$1" 2>&1)
  [[ ${#lines[@]} -eq 0 ]] && return
  echo "the browser needs shared libraries that /usr does not have; the browser tests fail without them:" >&2
  printf '  %s\n' "${lines[@]}" >&2
  if [[ ${#arch_pkgs[@]} -gt 0 ]]; then
    echo "install them on the runner:" >&2
    echo "  Arch:   sudo pacman -S --needed ${arch_pkgs[*]}" >&2
    echo "  Debian: sudo apt-get install ${deb_pkgs[*]}" >&2
  fi
}
if [[ $os == linux && $arch == amd64 ]]; then
  # Chrome for Testing has chrome-headless-shell for linux64: a zip with no
  # installer. VERSION is the version of the install, so a browser that
  # does not start for a missing library is not downloaded again.
  chs=$browser/chrome-headless-shell-linux64/chrome-headless-shell
  if [[ ! -x $chs || $(cat "$browser/VERSION" 2>/dev/null) != "$CHS_VERSION" ]]; then
    f=chrome-headless-shell-linux64.zip
    curl -fsSL -o "$tmp/$f" "https://storage.googleapis.com/chrome-for-testing-public/$CHS_VERSION/linux64/$f"
    [[ $(sha "$tmp/$f") == "$CHS_SHA" ]] || { echo "checksum mismatch for $f" >&2; exit 1; }
    mkdir -p "$tmp/browser" && unzip_to "$tmp/$f" "$tmp/browser"
    [[ -x $tmp/browser/chrome-headless-shell-linux64/chrome-headless-shell ]] || { echo "$f has no chrome-headless-shell" >&2; exit 1; }
    rm -rf "$browser" && mv "$tmp/browser" "$browser"
    # A relative link: TOOLS has the same path on the host and in the VM,
    # but the link must not depend on it.
    ln -s chrome-headless-shell-linux64/chrome-headless-shell "$browser/chrome"
    echo "$CHS_VERSION" > "$browser/VERSION"
    echo "installed chrome-headless-shell $CHS_VERSION"
  fi
  browser_libs "$chs"
else
  # There is no chrome-headless-shell for this machine. A Chromium of the
  # system serves when a task VM can see it: on Linux, in /usr.
  if [[ -n ${SYSTEM_BROWSERS:-} ]]; then
    IFS=: read -ra cands <<<"$SYSTEM_BROWSERS"
  elif [[ $os == linux ]]; then
    cands=(/usr/bin/chromium /usr/bin/chromium-browser /usr/lib/chromium/chromium)
  else
    cands=("/Applications/Chromium.app/Contents/MacOS/Chromium" "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome")
  fi
  sys=""
  for b in "${cands[@]}"; do
    if [[ -x $b ]]; then sys=$b; break; fi
  done
  if [[ -n $sys ]]; then
    if [[ $(readlink "$browser/chrome" 2>/dev/null) != "$sys" ]]; then
      mkdir -p "$browser" && ln -sfn "$sys" "$browser/chrome"
      echo "browser: $browser/chrome is the Chromium of the system, $sys"
    fi
  else
    # A link to a browser that was removed is not a browser.
    [[ -L $browser/chrome && ! -e $browser/chrome ]] && rm -f "$browser/chrome"
    echo "browser: not installed. There is no chrome-headless-shell for $os/$arch, and the system has no Chromium (${cands[*]}). The browser tests of the web client skip on this runner. Install Chromium (Debian: apt-get install chromium), then run this script again."
  fi
fi
echo "tools in $TOOLS:"
"$TOOLS/go/bin/go" version
"$TOOLS/cargo/bin/cargo" --version
"$TOOLS/cargo/bin/rustup" target list --installed | tr '\n' ' '; echo
{ "$TOOLS/python/bin/python3" --version 2>/dev/null || python3 --version; }
[[ -x $TOOLS/csilgen/lib/csilgen ]] && "$TOOLS/csilgen/lib/csilgen" --version
[[ -x $TOOLS/postgres/bin/postgres ]] && "$TOOLS/postgres/bin/postgres" --version
[[ $os == linux ]] && "$TOOLS/vm/cloud-hypervisor" --version
if [[ -e $TOOLS/browser/chrome ]]; then
  echo "browser $TOOLS/browser/chrome: $("$TOOLS/browser/chrome" --version 2>/dev/null || echo "does not start (see the shared libraries above)")"
else
  echo "browser: none (the browser tests of the web client skip)"
fi
