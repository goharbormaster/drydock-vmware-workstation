# Contributing to VMware Workstation Drydock

Thanks for your interest in improving this drydock plugin
for HarborMaster! For community standards, see
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md); for the org-wide rules, see
the main [harbormaster repository](https://github.com/goharbormaster/harbormaster).

## Getting started

- Requires Go 1.27+ (see `go.mod`).
- The module depends on the HarborMaster SDK (`pkg/plugins`). In a
  side-by-side checkout the `replace` directive at the bottom of
  `go.mod` points at your local `harbormaster` clone; CI rewrites it
  automatically against a fresh SDK checkout.
- Build and test:

  ```bash
  go vet ./...
  go test ./...
  gofmt -l .   # must print nothing
  ```

- Cross-compile check (releases ship linux/amd64, linux/arm64,
  windows/amd64, windows/arm64, darwin/amd64, darwin/arm64):

  ```bash
  CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -trimpath -o /tmp/vmware-workstation-windows-arm64.hdp .
  ```

## Pull requests

- Branch from `main` with a prefixed slug: `feat/<slug>`,
  `fix/<slug>`, `docs/<slug>`, `ci/<slug>`, `chore/<slug>`
- One-line commit subjects (see the PR template checklist); squash
  merges land as a single commit, so write the subject to read well
  standalone in this repo's history
- Update `README.md` whenever fields, settings, or behavior change,
  and add a `changelogs/<version>.md` entry for user-visible changes
- Every new schema field needs a description **and** a hint — the
  HarborMaster UI renders both
- CI must be green (vet, race tests, cross-builds); Dependabot
  GitHub-Actions PRs may auto-merge after checks pass

## Releases

Releases are cut from annotated `v*` tags on `main` by
`.github/workflows/release.yml` (binaries + `checksums.txt`). Tags are
immutable once published — fix forward with a new patch tag.
