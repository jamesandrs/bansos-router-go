#!/usr/bin/env bash
set -euo pipefail
# make-repos.sh <dist-dir> [output-dir] — both Termux repo index sets.
here="$(cd "$(dirname "$0")" && pwd)"
bash "$here/make-apt-repo.sh" "$@"
bash "$here/make-pacman-repo.sh" "$@"
