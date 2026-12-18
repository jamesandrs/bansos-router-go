#!/usr/bin/env bash
set -euo pipefail
# make-pacman-repo.sh <dist-dir> [output-dir]
# termux-pacman sync dbs (bansos-router-go.db{,.tar.gz},
# .files{,.tar.gz}) for the .pkg.tar.xz in <dist-dir>, shipped as
# GitHub Release assets (omp-termux pattern). Unsigned; SigLevel
# TrustAll client-side, SHA256 in desc entries verified by pacman.
dist_dir="${1:-}"; out_dir="${2:-$dist_dir}"
[[ -d "$dist_dir" ]] || { echo "usage: $0 <dist-dir> [output-dir]" >&2; exit 1; }
dist_dir="$(realpath -m "$dist_dir")"; out_dir="$(realpath -m "$out_dir")"
mkdir -p "$out_dir"
shopt -s nullglob; pkgs=("$dist_dir"/*.pkg.tar.xz)
[[ ${#pkgs[@]} -ge 1 ]] || { echo "no .pkg.tar.xz in $dist_dir" >&2; exit 1; }
stage="$(mktemp -d)"; trap 'rm -rf "$stage"' EXIT
mkdir -p "$stage/db" "$stage/files"
for pkg in "${pkgs[@]}"; do
  xz -t "$pkg" || { echo "invalid pacman package: $pkg" >&2; exit 1; }
  pkginfo="$(tar -xJOf "$pkg" .PKGINFO)"
  field() { sed -n "s/^$1 = //p" <<<"$pkginfo" | head -n1; }
  name="$(field pkgname)"; ver="$(field pkgver)"; arch="$(field arch)"
  entry="$name-$ver"
  mkdir -p "$stage/db/$entry" "$stage/files/$entry"
  {
    printf '%%FILENAME%%\n%s\n\n' "$(basename "$pkg")"
    printf '%%NAME%%\n%s\n\n' "$name"
    printf '%%VERSION%%\n%s\n\n' "$ver"
    printf '%%DESC%%\n%s\n\n' "$(field pkgdesc)"
    printf '%%CSIZE%%\n%s\n\n' "$(stat -c%s "$pkg")"
    printf '%%ISIZE%%\n%s\n\n' "$(field size)"
    printf '%%MD5SUM%%\n%s\n\n' "$(md5sum "$pkg" | cut -d' ' -f1)"
    printf '%%SHA256SUM%%\n%s\n\n' "$(sha256sum "$pkg" | cut -d' ' -f1)"
    printf '%%URL%%\n%s\n\n' "$(field url)"
    printf '%%LICENSE%%\n%s\n\n' "$(field license)"
    printf '%%ARCH%%\n%s\n\n' "$arch"
    printf '%%BUILDDATE%%\n%s\n' "$(field builddate)"
  } >"$stage/db/$entry/desc"
  cp "$stage/db/$entry/desc" "$stage/files/$entry/desc"
  { echo "%FILES%"; tar -tJf "$pkg" | grep -v '^\.' | sort; } >"$stage/files/$entry/files"
done
tar -czf "$out_dir/bansos-router-go.db.tar.gz" -C "$stage/db" .
cp "$out_dir/bansos-router-go.db.tar.gz" "$out_dir/bansos-router-go.db"
tar -czf "$out_dir/bansos-router-go.files.tar.gz" -C "$stage/files" .
cp "$out_dir/bansos-router-go.files.tar.gz" "$out_dir/bansos-router-go.files"
echo "pacman index ready: $out_dir"
