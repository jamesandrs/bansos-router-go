# Workflow drafts (recovery copies)

The live workflows are in `.github/workflows/` (`ci.yml`,
`release.yml`, `pages.yml`). These copies are kept in sync as a recovery fallback:
Muse cannot commit `.github/workflows/*` (GitHub App lacks
Workflows write permission), so if the live files are ever lost,
Jayden restores them with:

```sh
mkdir -p .github/workflows
cp docs/workflows-draft/ci.yml docs/workflows-draft/release.yml docs/workflows-draft/pages.yml .github/workflows/
git add .github/workflows && git commit -m "ci: restore CI + release workflows" && git push
```

- `ci.yml` — push/PR (docs-only skipped): Bun dashboard build,
  gofmt/vet/test, cross-compile smoke. Read-only token, superseded
  runs cancel. Failures never open issues.
- `release.yml` — `v*.*.*` tags + manual dispatch only: dashboard
  build, vet/test, GoReleaser archives/checksums with categorized
  release notes (Added/Fixed/Changed/…), Termux .deb/.pkg.tar.xz +
  flat apt/pacman repo indices uploaded as release assets.
  Re-runs for the same tag are idempotent.
- `pages.yml` — installer landing page + install.sh to GitHub Pages
  on installer changes and release tags. Package repo stays on
  Releases; no scheduled upstream check (this is a port).
