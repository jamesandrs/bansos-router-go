#!/usr/bin/env bash
set -euo pipefail
# make-pages-index.sh <site-dir> <version>
#
# Write the GitHub Pages landing page. Pages hosts only the installer
# (index.html + install.sh, a few KB); the Termux package repository
# (indices + .deb/.pkg.tar.xz) and desktop tarballs stay on GitHub
# Releases, served via releases/latest/download — unlimited download
# bandwidth, indices and packages always from the same release.
# This is a port, not an upstream tracker: no scheduled upstream
# check, releases are tagged manually.
site_dir="${1:?usage: make-pages-index.sh <site-dir> <version>}"
version="${2:?usage: make-pages-index.sh <site-dir> <version>}"
mkdir -p "$site_dir"

cat > "$site_dir/index.html" <<EOF
<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>bansos-router-go — bansos-go</title>
<style>
  body { font-family: system-ui, sans-serif; margin: 2rem auto; max-width: 44rem; padding: 0 1rem; line-height: 1.5; }
  code, pre { background: #f0f0f0; border-radius: 4px; }
  code { padding: 0.1em 0.3em; }
  pre { padding: 0.8rem; overflow-x: auto; }
  @media (prefers-color-scheme: dark) {
    body { background: #111; color: #eee; }
    code, pre { background: #222; }
    a { color: #7ab8ff; }
  }
</style>
</head>
<body>
<h1>bansos-router-go</h1>
<p>Go port of <a href="https://github.com/ihsan-ramadhan/bansos-router">bansos-router</a> — single static binary <code>bansos-go</code>,
embedded dashboard, no Node/Bun runtime. Desktop (linux/darwin/windows)
and Termux (Android arm64). Current release:
<strong>v${version}</strong>.</p>
<h2>Install</h2>
<pre>curl -fsSL https://jamesandrs.github.io/bansos-router-go/install.sh | sh</pre>
<p>Auto-detects desktop vs Termux. On Termux it registers the
bansos-router-go repository (flat apt/pacman repo served from GitHub
Releases); upgrade later with <code>apt upgrade bansos-go</code> or
<code>pacman -Syu bansos-go</code>. Or register it manually:</p>
<pre># apt — \$PREFIX/etc/apt/sources.list.d/bansos-router-go.list
deb [trusted=yes arch=aarch64] https://github.com/jamesandrs/bansos-router-go/releases/latest/download/ ./

# termux-pacman — \$PREFIX/etc/pacman.conf
[bansos-router-go]
SigLevel = Optional TrustAll
Server = https://github.com/jamesandrs/bansos-router-go/releases/latest/download</pre>
<p><a href="https://github.com/can1357/oh-my-pi">oh-my-pi</a> plugin:</p>
<pre>omp plugin marketplace add jamesandrs/bansos-router-go
omp plugin install pi-bansos-router@bansos</pre>
<p>Source and releases:
<a href="https://github.com/jamesandrs/bansos-router-go">github.com/jamesandrs/bansos-router-go</a>.</p>
</body>
</html>
EOF
echo "make-pages-index: wrote $site_dir/index.html (v${version})"
