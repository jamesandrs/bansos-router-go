#!/usr/bin/env bash
set -euo pipefail
# make-apt-repo.sh <dist-dir> [output-dir]
# FLAT apt index (Packages, Packages.gz, Release) for the .deb in
# <dist-dir>, shipped as GitHub Release assets (omp-termux pattern):
#   deb [trusted=yes arch=aarch64] \
#     https://github.com/jamesandrs/bansos-router-go/releases/latest/download/ ./
# Unsigned; integrity via HTTPS + MD5/SHA256 in Packages (apt verifies).
dist_dir="${1:-}"; out_dir="${2:-$dist_dir}"
[[ -d "$dist_dir" ]] || { echo "usage: $0 <dist-dir> [output-dir]" >&2; exit 1; }
dist_dir="$(realpath -m "$dist_dir")"; out_dir="$(realpath -m "$out_dir")"
mkdir -p "$out_dir"
shopt -s nullglob; debs=("$dist_dir"/*.deb)
[[ ${#debs[@]} -ge 1 ]] || { echo "no .deb in $dist_dir" >&2; exit 1; }
packages="$out_dir/Packages"; : >"$packages"
for deb in "${debs[@]}"; do
  dpkg-deb --info "$deb" >/dev/null || { echo "invalid .deb: $deb" >&2; exit 1; }
  arch="$(dpkg-deb -f "$deb" Architecture)"
  [[ "$arch" == "aarch64" ]] || { echo "wrong arch in $deb: $arch" >&2; exit 1; }
  for field in Package Version Architecture Maintainer Section Priority Installed-Size Description; do
    value="$(dpkg-deb -f "$deb" "$field" 2>/dev/null || true)"
    [[ -n "$value" ]] && printf '%s: %s\n' "$field" "$value" >>"$packages"
  done
  printf 'Filename: %s\n' "$(basename "$deb")" >>"$packages"
  printf 'Size: %s\n' "$(stat -c%s "$deb")" >>"$packages"
  printf 'MD5sum: %s\n' "$(md5sum "$deb" | cut -d' ' -f1)" >>"$packages"
  printf 'SHA256: %s\n\n' "$(sha256sum "$deb" | cut -d' ' -f1)" >>"$packages"
done
gzip -9 -n -c "$packages" >"$packages.gz"
{
  echo "Origin: bansos-router-go"
  echo "Label: bansos-router-go"
  echo "Suite: stable"
  echo "Codename: stable"
  echo "Date: $(date -u '+%a, %d %b %Y %H:%M:%S UTC')"
  echo "Architectures: aarch64"
  echo "Components: main"
  echo "Description: bansos-go for Termux (Android arm64)"
  echo "MD5Sum:"
  for f in Packages Packages.gz; do
    printf ' %s %s %s\n' "$(md5sum "$out_dir/$f" | cut -d' ' -f1)" "$(stat -c%s "$out_dir/$f")" "$f"
  done
  echo "SHA256:"
  for f in Packages Packages.gz; do
    printf ' %s %s %s\n' "$(sha256sum "$out_dir/$f" | cut -d' ' -f1)" "$(stat -c%s "$out_dir/$f")" "$f"
  done
} >"$out_dir/Release"
echo "apt index ready: $out_dir"
