# GitHub distribution: kernel/images on Releases, microvm via mise

## Intent

Users install microvm with `mise use -g microvm` (or `mise install
github:lmolent/microvm`) and then run `microvm run .` without building
kernels or rootfs images: the binary downloads prebuilt artifacts from
this repository's GitHub Releases and verifies each against its
`.sha256` sidecar.

## Goals

- Kernel and base images are built and published by GitHub Actions to
  this repository's Releases (existing tag layout, unchanged).
- A tagged release (`v*`) also publishes the `microvm` binary
  (linux/amd64 only) as a versioned tarball + checksum, installable
  through mise's `github:` backend.
- The binary defaults `artifacts_url` to
  `https://github.com/lmolent/microvm/releases/download`; a global
  config `artifacts_url` (or `--config`) overrides it, `source: local`
  opts out of downloads entirely.
- The mise registry entry is committed here as a ready-to-submit
  proposal; submitting the PR to `jdx/mise-registry` is a manual step.

## Non-goals

- arm64 host binaries: the guest is x86_64 (`qemu-system-x86_64`);
  an arm64 host would need binfmt, out of scope.
- A separate `microvm-artifacts` repository: the existing
  `artifacts.yml` reference workflow is adapted to run in this repo
  and publish here.
- Signed releases (GPG/cosign): `.sha256` sidecars only, as today.

## Approaches considered

1. **Same-repo Releases + `github:` mise backend (chosen).** One
   place to release everything; the binary already knows the tag
   layout (`k-<version>-<hash12>`, `i-<tmpl>[-gui]-<hash12>` /
   `-latest`). No aqua registry, no extra repo to maintain.
2. Separate `microvm-artifacts` repo (as the current `artifacts.yml`
   header suggests). Clean separation of artifact volume, but a second
   repo, second workflow copy, and a second default URL to keep in
   sync. Rejected for now.
3. mise `aqua:` backend. Needs an aqua registry entry (third-party
   repo) and asset naming tied to aqua conventions. Rejected: the
   `github:` backend installs straight from this repo's releases.

## Parts

- `internal/config/config.go`: `ArtifactsURL()` falls back to the
  built-in default when neither project nor global config sets one.
  Project-layer stripping (security fix) still applies; the default
  is only a fallback, not a config value.
- `.github/workflows/artifacts.yml`: adapted to this repo — checkout
  itself (`path: .` default, no `repository:` override), triggers
  unchanged (weekly schedule, `workflow_dispatch`, `v*` tags).
  Build jobs already publish per-hash tags + `-latest` image tags.
- `.github/workflows/release.yml` (new): on `v*` push, build the
  binary with the reproducible flags, package
  `microvm-linux-x86_64.tar.gz` + `checksums.txt` (sha256 of the
  tarball), and create/update the GitHub release with
  `gh release` (permissions: contents write, checkout with
  `persist-credentials: false`).
- `docs/mise-registry/microvm.toml` (new): registry entry proposal
  (`github:lmolent/microvm`, `asset_pattern` with
  `{{ os() }}`/`{{ arch(x64="x86_64") }}`, `test` with
  `microvm --version`). Plus submission notes in the README.
- `README.md`: install section (`mise use -g microvm`, fallback
  `mise install github:lmolent/microvm`), artifact downloads by
  default, override via global config, `source: local` opt-out.

## Verification

- `go test ./...` (new test: `ArtifactsURL()` default + global
  override + project stripping still wins over default).
- `release.yml` and adapted `artifacts.yml` parse as YAML; binary
  tarball layout built locally once via the same commands the
  workflow uses.
- `mise use -g github:lmolent/microvm` is testable only after the
  first tagged release exists; until then, verify the entry against
  the `github:` backend docs (asset pattern renders to the exact
  asset name the release workflow uploads).
