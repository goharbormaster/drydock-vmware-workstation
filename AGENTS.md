# AGENTS.md — VMware Workstation Drydock

Guidance for AI assistants and maintainers working in this repository
(`goharbormaster/drydock-vmware-workstation`, a HarborMaster drydock plugin).

## Layout

- `main.go` — plugin entry point (go-plugin serve, protocol 1 handshake)
- `const.go` / provider / client files — schemas (connection,
  additional, per-node, settings) and the VM lifecycle implementation;
  provider/client logic lives in the Go files next to `main.go`/`const.go`
- `README.md` — user documentation: keep field tables and behavior
  descriptions in sync with the schemas/code
- `.github/workflows/` — CI (vet, race tests, cross-builds incl.
  windows/arm64) and `release.yml` (tagged releases only)

## Build and test

```bash
go vet ./...
go test ./...           # fake/simulator-backed tests; no live infrastructure needed
gofmt -l .              # must print nothing
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -trimpath -o /tmp/vmware-workstation-windows-arm64.hdp .
```

`go.mod` carries a `replace` to a sibling `harbormaster` checkout for
local development; CI rewrites it against a fresh SDK checkout. Do not
commit machine-specific replace paths beyond the existing relative one.

## Rules

- Protocol 1 (`HARBORMASTER_PLUGIN` / `HARBORMASTER_v1`) is additive
  only — never break older HarborMaster binaries.
- Every schema field needs a `Description` and a `Hint` (locales map
  is optional; the English hint is the fallback).
- Secrets are write-only: never log credential values, alert bodies
  with secrets, or connection strings at rest.
- Commits: one-line subjects. Releases: annotated `vX.Y.Z` tags from
  `main`; tags are immutable once pushed — fix forward with a patch tag.
- **No force-pushes** (branches or tags) without explicit maintainer
  instruction. Docs/CI-only pushes may use `[skip ci]` in the subject
  to avoid burning CI minutes.
- CI checkouts initialize SHA-256 repos
  (`GIT_DEFAULT_HASH`/`GIT_DEFAULT_OBJECT_FORMAT` + pre-checkout
  `git config`); keep new workflows consistent with that pattern.
