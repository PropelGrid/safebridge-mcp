#!/bin/sh
# Installs SafeBridge from its GitHub release, after checking the download against the release's checksums.
#   SAFEBRIDGE_VERSION=v0.1.0  picks a version (default: the newest)
#   SAFEBRIDGE_DIR=/some/dir   picks the folder (default: ~/.local/bin)
set -eu

main() {
  repo=${SAFEBRIDGE_REPO_URL:-https://github.com/PropelGrid/safebridge-mcp}
  dir=${SAFEBRIDGE_DIR:-$HOME/.local/bin}
  case $dir in /*) ;; *) dir=$PWD/$dir ;; esac
  for tool in curl tar awk; do has "$tool" || fail "this installer needs $tool"; done
  has sha256sum || has shasum || fail "this installer needs sha256sum or shasum"
  case $(uname -s) in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) fail "this installer is for Linux and macOS. For Windows, get the zip from $repo/releases" ;;
  esac
  case $(uname -m) in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "there is no build for $(uname -m)" ;;
  esac
  if [ -n "${SAFEBRIDGE_VERSION:-}" ]; then from=$repo/releases/download/v${SAFEBRIDGE_VERSION#v}; else from=$repo/releases/latest/download; fi
  file=safebridge_${os}_$arch.tar.gz

  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 130' INT TERM HUP
  get "$from/$file" -o "$tmp/$file" || fail "could not download $from/$file"
  get "$from/checksums.txt" -o "$tmp/checksums.txt" || fail "could not download $from/checksums.txt"
  want=$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/checksums.txt")
  if has sha256sum; then got=$(sha256sum "$tmp/$file"); else got=$(shasum -a 256 "$tmp/$file"); fi
  [ -n "$want" ] && [ "$want" = "${got%% *}" ] || fail "the download does not match its checksum, so nothing was installed"

  tar -xzf "$tmp/$file" -C "$tmp" safebridge
  mkdir -p "$dir"
  [ ! -d "$dir/safebridge" ] || fail "$dir/safebridge is a folder. Pick another place with SAFEBRIDGE_DIR"
  # Move into place in one step, so a running copy is never half replaced.
  new=$dir/.safebridge.$$
  cp "$tmp/safebridge" "$new"
  chmod 755 "$new"
  version=$("$new" --version) || { rm -f "$new"; fail "the program does not run from $dir, so nothing was installed"; }
  mv "$new" "$dir/safebridge"
  echo "Installed $version in $dir"
  case :$PATH: in *:"$dir":*) ;; *) echo "Add it to your PATH: export PATH=\"$dir:\$PATH\"" ;; esac
}

has() { command -v "$1" >/dev/null 2>&1; }
# A redirect may only lead to another https address.
get() { curl -fsSL --proto-redir '=https' --retry 3 --connect-timeout 20 "$@"; }
fail() { echo "safebridge: $1" >&2; exit 1; }

main
