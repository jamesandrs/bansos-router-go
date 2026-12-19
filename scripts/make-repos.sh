#!/usr/bin/env bash
set -euo pipefail
# make-repos.sh <dist-dir> [output-dir] — both Termux repo index sets.
here="$(cd "$(dirname "$0")" && pwd)"
"$here/make-apt-repo.sh" "$@"
"$here/make-pacman-repo.sh" "$@"
