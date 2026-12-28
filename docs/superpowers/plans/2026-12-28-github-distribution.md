# GitHub Distribution Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Publish kernel and base images to this repository's GitHub Releases and install `microvm` via mise from those releases, with artifact downloads enabled by default.

**Architecture:** The existing `artifacts.yml` workflow is adapted to run in this repo and publish per-hash tags; a new `release.yml` publishes the linux/amd64 binary tarball on `v*` tags; `Loaded.ArtifactsURL()` gains a built-in default; the mise registry entry is committed as a ready-to-submit proposal.

**Tech Stack:** Go 1.26.8, GitHub Actions (`gh` CLI), mise `github:` backend (Tera templates).

**Spec:** `docs/superpowers/specs/2026-12-28-github-distribution-design.md`

## Global Constraints

- Binary target: linux/amd64 only. Kernel/images are x86_64 guests.
- Default artifacts base: `https://github.com/lmolent/microvm/releases/download`.
- Global config `artifacts_url` overrides the default; project-layer `artifacts_url` stays stripped (security fix).
- Release asset name: `microvm-linux-x86_64.tar.gz` containing a single `microvm` binary, plus `checksums.txt` (sha256sum format).
- Existing artifact tag layout is unchanged: `k-<version>-<hash12>` and `i-<tmpl>[-gui]-<hash12>` / `i-<tmpl>[-gui]-latest`.

## Review Focus

- A fork or a local `artifacts_url` override must win over the baked-in default.
- A `v*` tag that is not semver-clean must not publish a broken asset name.
- The mise `asset_pattern` must render to exactly the asset the release workflow uploads.
- `artifacts.yml` must check out this repo (not `github.repository_owner/microvm` from a separate repo).

---

### Task 1: Default artifacts_url

**Files:**
- Modify: `internal/config/config.go` (`ArtifactsURL()`, add `DefaultArtifactsURL` const)
- Test: `internal/config/load_test.go`

**Interfaces:**
- Produces: `const DefaultArtifactsURL = "https://github.com/lmolent/microvm/releases/download"`; `Loaded.ArtifactsURL()` returns global override, else default.

- [ ] **Step 1: Write the failing test**

```go
func TestArtifactsURLDefaults(t *testing.T) {
    isolateHome(t)
    // No config at all: default applies.
    l, err := Load(t.TempDir())
    if err != nil { t.Fatal(err) }
    if got := l.ArtifactsURL(); got != DefaultArtifactsURL {
        t.Fatalf("ArtifactsURL() = %q, want default %q", got, DefaultArtifactsURL)
    }
    // Global override wins.
    home := isolateHome(t) // (re-isolate; then write global below)
    writeFileAt(t, filepath.Join(home, ".config", "microvm", "config.yaml"), "artifacts_url: https://example.invalid/releases/download\n")
    l, err = Load(t.TempDir())
    if err != nil { t.Fatal(err) }
    if got := l.ArtifactsURL(); got != "https://example.invalid/releases/download" {
        t.Fatalf("ArtifactsURL() = %q, want global override", got)
    }
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/config/ -run TestArtifactsURLDefaults -v`
Expected: FAIL (returns `""`).

- [ ] **Step 3: Implement**

In `ArtifactsURL()`, return `DefaultArtifactsURL` when neither global nor project sets one (project is stripped at Load, so global is the only source). Update the doc comment on the `ArtifactsURL` field and the `ArtifactsURL()` method.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/config/ -run TestArtifactsURL`
Expected: PASS (including `TestArtifactsURLDecoded` and `TestLoadStripsHostFacingProjectFields`).

- [ ] **Step 5: Commit**

```bash
git add internal/config/config.go internal/config/load_test.go
git commit -m "Default artifacts_url to GitHub Releases of this repo"
```

### Task 2: Release workflow + artifacts.yml adaptation

**Files:**
- Create: `.github/workflows/release.yml`
- Modify: `.github/workflows/artifacts.yml`

**Interfaces:**
- Consumes: `make build` (reproducible flags), `scripts/build-kernel.sh`, `scripts/build-image.sh`.
- Produces: release assets `microvm-linux-x86_64.tar.gz` + `checksums.txt` on `v*` tags.

- [ ] **Step 1: Write `release.yml`**

On `push: tags: ["v*"]`, `permissions: contents: write`, job on `ubuntu-latest`: checkout (`persist-credentials: false`), `setup-go` with `go-version-file: go.mod`, `make build`, stage the binary into a temp dir, tar it as `microvm-linux-x86_64.tar.gz`, write `checksums.txt` via `sha256sum`, publish with `gh release create "$TAG" ... || gh release upload ... --clobber` (same idiom as `artifacts.yml`). `GH_TOKEN: ${{ github.token }}`.

- [ ] **Step 2: Adapt `artifacts.yml` to this repo**

Remove `repository: ${{ github.repository_owner }}/microvm` and `path: microvm` from both checkouts (default checkout of this repo at root); change `working-directory: microvm` steps to run at the repo root (drop `working-directory`); keep triggers, matrices, publish steps, `persist-credentials: false`, job `permissions: contents: write`. Update the header comment (no longer a reference for a separate repo).

- [ ] **Step 3: Verify**

Run: `python3 -c "import yaml; yaml.safe_load(open('.github/workflows/release.yml')); yaml.safe_load(open('.github/workflows/artifacts.yml'))"` and `grep -n 'repository:' .github/workflows/artifacts.yml` (expect no matches).
Also build the tarball locally exactly as the workflow does and list it: `make build && mkdir -p /tmp/pkg && cp microvm /tmp/pkg/ && tar -czf /tmp/microvm-linux-x86_64.tar.gz -C /tmp/pkg microvm && tar -tzf /tmp/microvm-linux-x86_64.tar.gz` (expect exactly `microvm`).

- [ ] **Step 4: Commit**

```bash
git add .github/workflows/release.yml .github/workflows/artifacts.yml
git commit -m "GitHub Actions: binary release workflow; artifacts workflow runs in this repo"
```

### Task 3: mise registry entry + README install docs

**Files:**
- Create: `docs/mise-registry/microvm.toml`
- Modify: `README.md` (install section near the top / Quick start)

**Interfaces:**
- Consumes: Task 2 asset name `microvm-linux-x86_64.tar.gz`.
- Produces: entry with `backends = ["github:lmolent/microvm"]`, `os = ["linux"]`, `arch = ["x64"]` (verify exact key names against the registry format in Context7 docs used during brainstorming; keys alphabetical), `asset_pattern = "microvm-{{ os() }}-{{ arch(x64=\"x86_64\", arm64=\"aarch64\") }}.tar.gz"`, `test = { cmd = "microvm --version", expected = "{{version}}" }`.

- [ ] **Step 1: Write the entry**

Keys in alphabetical order (taplo). Include `description`, `url`, `version_order = "semver"`.

- [ ] **Step 2: Verify the pattern renders**

Run: `mise ls-remote github:lmolent/microvm` — expected to fail with 404 (no release yet); instead render the template by hand: `os() -> linux`, `arch(x64="x86_64") -> x86_64` gives `microvm-linux-x86_64.tar.gz`, matching Task 2. Record this check in the README submission notes.

- [ ] **Step 3: README**

Add an "Install" section: `mise use -g microvm` (after registry PR is merged), fallback `mise install github:lmolent/microvm`, and note that kernel/images download by default from GitHub Releases (override `artifacts_url` in the global config; `source: local` builds locally). Link to `docs/mise-registry/microvm.toml` with submission instructions for `jdx/mise-registry` (PR title `registry: add microvm (github:lmolent/microvm)`).

- [ ] **Step 4: Commit**

```bash
git add docs/mise-registry/microvm.toml README.md
git commit -m "mise registry entry proposal and install docs"
```
