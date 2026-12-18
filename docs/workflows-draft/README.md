# Workflow drafts

Muse cannot commit `.github/workflows/*` (GitHub App lacks Workflows
write permission). Jayden: copy these in and commit:

```sh
mkdir -p .github/workflows
cp docs/workflows-draft/ci.yml docs/workflows-draft/release.yml .github/workflows/
git add .github/workflows && git commit -m "ci: add CI + tag-only release workflows" && git push
```

- `ci.yml` — push/PR: Bun dashboard build, `go vet`, `go test`,
  android/windows cross-compile smoke.
- `release.yml` — `v*` tags + manual dispatch only: dashboard build,
  vet/test, GoReleaser archives/checksums, Termux .deb/.pkg.tar.xz +
  flat apt/pacman repo indices uploaded as release assets.
