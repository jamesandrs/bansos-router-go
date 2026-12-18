#!/bin/sh
# install.sh — install bansos-go (bansos-router-go).
#
#   curl -fsSL https://raw.githubusercontent.com/jamesandrs/bansos-router-go/main/install.sh | sh
#
# Desktop (linux/darwin, amd64/arm64): downloads the release tarball,
# verifies SHA-256 against checksums.txt, installs to ~/.local/bin
# (override: BANSOS_GO_INSTALL_DIR).
#
# Termux (Android arm64): registers exactly one flat repository served
# as GitHub Release assets via releases/latest/download (omp-termux
# pattern, no gh-pages), so upgrades are `pkg upgrade bansos-go` or
# `pacman -Syu bansos-go`. Auto-detects termux-pacman vs apt/pkg.
#
#   --apt      Termux: force apt/pkg repository mode
#   --pacman   Termux: force termux-pacman repository mode
#   --direct   download + checksum-verify the binary tarball directly
#              (desktop default; on Termux installs to $PREFIX/bin)
#
# Env: BANSOS_GO_VERSION=<x.y.z>   pin a version (direct mode; Termux
#                                  repo mode pins the package version)
#      BANSOS_GO_REPO=<url>        override release-asset base URL
#      BANSOS_GO_INSTALL_DIR=<dir> desktop install dir
set -eu

REPO="jamesandrs/bansos-router-go"
SITE="${BANSOS_GO_REPO:-https://github.com/$REPO/releases/latest/download}"
MODE="auto"
case "${1:-}" in
  --apt) MODE="apt" ;;
  --pacman) MODE="pacman" ;;
  --direct) MODE="direct" ;;
  "") ;;
  *) printf 'Error: unknown argument: %s (want --apt, --pacman or --direct)\n' "$1" >&2; exit 1 ;;
esac

die() { printf 'Error: %s\n' "$*" >&2; exit 1; }

# Termux detection: $PREFIX under com.termux, or the prefix dir exists.
PREFIX="${PREFIX:-/data/data/com.termux/files/usr}"
IS_TERMUX=0
case "$PREFIX" in *com.termux*) [ -d "$PREFIX/bin" ] && IS_TERMUX=1 ;; esac

have_pacman() {
  command -v pacman >/dev/null 2>&1 && [ -f "$PREFIX/etc/pacman.conf" ]
}

install_apt() {
  command -v pkg >/dev/null 2>&1 || die "pkg not found — is this Termux?"
  sources_dir="$PREFIX/etc/apt/sources.list.d"
  mkdir -p "$sources_dir"
  # trusted=yes: unsigned repo; integrity from HTTPS + per-package
  # MD5/SHA256 in the Packages index, which apt verifies.
  printf 'deb [trusted=yes arch=aarch64] %s/ ./\n' "$SITE" \
    > "$sources_dir/bansos-router-go.list"
  printf '==> apt source: %s\n' "$sources_dir/bansos-router-go.list"
  pkg update
  if [ -n "${BANSOS_GO_VERSION:-}" ]; then
    pkg install -y "bansos-go=$BANSOS_GO_VERSION"
  else
    pkg install -y bansos-go
  fi
  printf 'Upgrade later with: pkg upgrade bansos-go\n'
}

install_pacman() {
  have_pacman || die "termux-pacman not set up (no pacman / $PREFIX/etc/pacman.conf)"
  conf="$PREFIX/etc/pacman.conf"
  if grep -q '^\[bansos-router-go\]' "$conf"; then
    printf '==> pacman repo already registered in %s\n' "$conf"
  else
    {
      printf '\n[bansos-router-go]\n'
      printf 'SigLevel = Optional TrustAll\n'
      printf 'Server = %s\n' "$SITE"
    } >> "$conf"
    printf '==> pacman repo registered in %s\n' "$conf"
  fi
  if [ -n "${BANSOS_GO_VERSION:-}" ]; then
    pacman -Sy --noconfirm "bansos-go=$BANSOS_GO_VERSION-1"
  else
    pacman -Sy --noconfirm bansos-go
  fi
  printf 'Upgrade later with: pacman -Syu bansos-go\n'
}

install_direct() {
  command -v curl >/dev/null 2>&1 || die "curl is required"
  case "$(uname -s)" in
    Linux) os="linux"; [ "$IS_TERMUX" = 1 ] && os="android" ;;
    Darwin) os="darwin" ;;
    *) die "unsupported OS: $(uname -s) (Windows: download the .zip from GitHub Releases)" ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64) arch="amd64" ;;
    aarch64|arm64) arch="arm64" ;;
    *) die "unsupported architecture: $(uname -m)" ;;
  esac
  version="${BANSOS_GO_VERSION:-}"
  if [ -z "$version" ]; then
    latest_url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' \
      "https://github.com/$REPO/releases/latest")" \
      || die "could not resolve latest $REPO release (none published yet?)"
    tag="${latest_url##*/}"
    version="${tag#v}"
    [ -n "$version" ] && [ "$version" != "$tag" ] || die "unexpected release tag: $tag"
  fi
  asset="bansos-go_${version}_${os}_${arch}.tar.gz"
  base="${BANSOS_GO_REPO:-https://github.com/$REPO/releases/download/v$version}"
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  printf '==> downloading bansos-go %s (%s/%s)\n' "$version" "$os" "$arch"
  curl -fsSL "$base/$asset" -o "$tmp/$asset" || die "download failed: $base/$asset"
  curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt" \
    || die "download failed: $base/checksums.txt"
  expected="$(grep " $asset\$" "$tmp/checksums.txt" | cut -d' ' -f1 || true)"
  [ -n "$expected" ] || die "$asset not listed in checksums.txt"
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$tmp/$asset" | cut -d' ' -f1)"
  else
    actual="$(shasum -a 256 "$tmp/$asset" | cut -d' ' -f1)"
  fi
  [ "$actual" = "$expected" ] || die "SHA-256 mismatch for $asset (want $expected, got $actual)"
  if [ "$IS_TERMUX" = 1 ]; then
    dest="${BANSOS_GO_INSTALL_DIR:-$PREFIX/bin}"
  else
    dest="${BANSOS_GO_INSTALL_DIR:-$HOME/.local/bin}"
  fi
  mkdir -p "$dest"
  tar -xzf "$tmp/$asset" -C "$tmp" bansos-go
  install -m 0755 "$tmp/bansos-go" "$dest/bansos-go"
  printf '==> installed %s\n' "$dest/bansos-go"
  case ":$PATH:" in
    *":$dest:"*) ;;
    *) printf 'Note: %s is not on your PATH\n' "$dest" ;;
  esac
  "$dest/bansos-go" --version || die "installed bansos-go failed to run"
}

if [ "$MODE" = "auto" ]; then
  if [ "$IS_TERMUX" = 1 ]; then
    if have_pacman; then MODE="pacman"; else MODE="apt"; fi
  else
    MODE="direct"
  fi
fi
case "$MODE" in
  apt) [ "$IS_TERMUX" = 1 ] || die "--apt is Termux-only"; install_apt ;;
  pacman) [ "$IS_TERMUX" = 1 ] || die "--pacman is Termux-only"; install_pacman ;;
  direct) install_direct ;;
esac
printf 'Start it with: bansos-go start --bg   (dashboard on http://127.0.0.1:17070)\n'
