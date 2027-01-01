# Globálny microvm SSH kľúč Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Jeden microvm-riadený globálny `ed25519` kľúč namiesto auto-detectu `~/.ssh/*.pub`, a vnútorné `ssh`/`scp`/`sftp` volania bez čítania hostovského `~/.ssh/config`.

**Architecture:** Nový leaf balíček `internal/sshkey` (generovanie + efektívne kľúče) nad `paths.MicrovmKeyPath()`; `Engine.Start` ho len pri prázdnych `ssh.keys` zabezpečí a injektuje `.pub` cez existujúci `hostbootstrap`. `sshcfg` pre prázdne kľúče používa globálny pár, všetky vnútorné volania idú cez `ssh -F ~/.config/microvm/ssh_config vm-<name>`. Explicitné kľúče a `ssh_agent_keys` sa nemenia.

**Tech Stack:** Go, OpenSSH (`ssh-keygen`/`ssh`/`scp`/`sftp`), Cobra, existujúce `paths`/`sshcfg`/`vm` balíčky. Žiadna nová Go závislosť.

**Spec:** Dizajn schválený v konverzácii (prístup B + `-F` refactor + fix staged kľúčov); súbor špecifikácie neexistuje.

## Global Constraints

- Privátny kľúč len host-side: `$XDG_CONFIG_HOME/microvm/id_ed25519`, `0600`, dir `0700`; do guestu len `.pub` obsah.
- Kľúč sa generuje **len raz** a **len v `Engine.Start`**; nikdy v `sshcfg.Generate`/`ResolveConn`. Existujúci privátny kľúč sa nikdy nere-generuje.
- Explicitné `--ssh-key` / `ssh.keys:` / `ssh key add` vždy vyhrávajú nad globálnym kľúčom.
- Existujúce `spec.yaml` s uloženými `~/.ssh/*.pub` zostanú funkčné (legacy, bez migrácie); prepnutie = `rm` + re-create.
- `ssh_agent_keys` (guest → von) sa nemení. `config-install` ostáva len pre holé `ssh vm-<name>`.
- Žiadne čítanie `~/.ssh/*.pub` alebo `~/.ssh/config` v kľúčovej ceste po tejto zmene (grep-overiteľné, okrem `sshcfg.Install`/`Uninstall`).

## Review Focus

1. `ssh-keygen` chýba/zlyhá → `Start` zlyhá, žiadny fallback na používateľské kľúče. *(Task 1 test s prázdnym `PATH`)*
2. Privátny kľúč existuje, `.pub` zmizol → obnoviť cez `ssh-keygen -y`, privátny sa nemení. *(Task 1 test)*
3. Explicitné + staged + globálny → explicitné vyhráva, globálny sa neinjektuje, staged sa zachovajú. *(Task 3 helper test)*
4. Stale/chýbajúci generovaný `ssh_config` pri vnútornom volaní → refresh best-effort pred volaním; vnútorné volania len pre running VM (`ResolveConn` guard). *(Task 5)*
5. Guest nikdy neuvidí privátny kľúč a host ssh klient agent/default kľúče neponúkne. *(Task 1 perms, Task 2 `IdentitiesOnly`, Task 5 grep)*

---

## File Structure

- `internal/paths/paths.go` — `MicrovmKeyPath()`.
- `internal/sshkey/sshkey.go` *(nový)* — `Ensure`, `EffectiveKeys`, `Identities`; jediný zdroj pravdy o globálnom páre.
- `internal/sshcfg/sshcfg.go` — efektívne kľúče + `IdentitiesOnly`, `Conn` bez `Identity`.
- `internal/vm/engine_start.go` — fallback na globálny kľúč, zachovanie staged bootstrap kľúčov.
- `cmd/microvm/cmd_session.go` — explicit-only `resolveSSHKeys`, všetky ssh volania cez `-F`.
- `cmd/microvm/cmd_run.go`, `cmd_doctor.go`, `cmd_patch.go`, `cmd/microvm/main.go` — texty/volania.
- `internal/config/template.go`, `README.md` — dokumentácia.

### Task 1: `paths.MicrovmKeyPath` + balíček `internal/sshkey`

**Files:**
- Create: `internal/sshkey/sshkey.go`, `internal/sshkey/sshkey_test.go`
- Modify: `internal/paths/paths.go`, `internal/paths/paths_test.go`

**Interfaces:**
- Produces: `paths.MicrovmKeyPath() string` → `filepath.Join(configHome(), "microvm", "id_ed25519")`
- Produces: `sshkey.Ensure() (priv, pub string, err error)` — idempotentné; dir `0700`, priv `0600`, pub `0644`; chýbajúci priv → `ssh-keygen -t ed25519 -N "" -q -f <priv>`; chýbajúca pub → `ssh-keygen -y -f <priv>`; chyba `ssh-keygen` sa propaguje.
- Produces: `sshkey.EffectiveKeys(keys []string) []string` — prázdne → `[]string{paths.MicrovmKeyPath() + ".pub"}`, inak vstup bez zmeny.
- Produces: `sshkey.Identities(pubKeys []string) []string` — len položky končiace na `.pub`, bez suffixu.

- [ ] **Step 1: Failing testy** — `TestMicrovmKeyPathHonorsXDGConfigHome`; `TestEnsureCreatesEd25519PairAndIsIdempotent` (obsah/fingerprint rovnaký pri 2. volaní, perms); `TestEnsureRestoresMissingPubWithoutRegeneratingPrivate`; `TestEnsureFailsWithoutSSHKeygen` (`PATH` = prázdny temp dir); `TestEffectiveKeys` (prázdne/explicitné); `TestIdentities` (`.pub` strip, ne-`.pub` vynechať).
- [ ] **Step 2: Run** `go test ./internal/paths/ ./internal/sshkey/ -run 'TestMicrovmKeyPath|TestEnsure|TestEffectiveKeys|TestIdentities' -v` — Expected: FAIL (neexistuje).
- [ ] **Step 3: Implementovať** rozhrania vyššie; `Ensure` robí `MkdirAll(dir, 0700)`, po každej ceste `Chmod(priv, 0600)`.
- [ ] **Step 4: Run** rovnaký príkaz — Expected: PASS.
- [ ] **Step 5: Commit** `git add internal/paths internal/sshkey && git commit -m "sshkey: global microvm-managed ed25519 key"`

### Task 2: `sshcfg` — efektívne kľúče a `IdentitiesOnly`

**Files:**
- Modify: `internal/sshcfg/sshcfg.go`, `internal/sshcfg/sshcfg_test.go`

**Interfaces:**
- Consumes: `sshkey.EffectiveKeys`, `sshkey.Identities` (Task 1).
- Produces: `Generate` a `ResolveConn` používajú efektívne kľúče; `Generate` píše `IdentityFile` pre všetky efektívne `.pub` a riadok `IdentitiesOnly yes`.

- [ ] **Step 1: Failing testy** — `TestGenerateUsesGlobalKeyWhenNoKeysConfigured` (nil kľúče → obsah obsahuje `IdentityFile <XDG>/microvm/id_ed25519` a `IdentitiesOnly yes`); `TestGenerateExplicitKeysWinOverGlobal`.
- [ ] **Step 2: Run** `go test ./internal/sshcfg/ -run TestGenerate -v` — Expected: FAIL.
- [ ] **Step 3: Implementovať** — efektívny zoznam v `Generate` aj `ResolveConn`; `IdentitiesOnly yes` vedľa `IdentityFile`.
- [ ] **Step 4: Run** `go test ./internal/sshcfg/ -v` — Expected: PASS.
- [ ] **Step 5: Commit** `git add internal/sshcfg && git commit -m "sshcfg: fall back to global microvm key, IdentitiesOnly"`

### Task 3: `Engine.Start` — globálny fallback + zachovanie staged kľúčov

**Files:**
- Modify: `internal/vm/engine_start.go`, `internal/vm/engine_test.go`

**Interfaces:**
- Consumes: `sshkey.Ensure` (Task 1).
- Produces: `func bootstrapKeyContents(bootDir string, keys []string) ([]string, error)` — `keys` sú orezy obsahov (po `sshKeyContents`); číta zoradené `bootDir/*.pub`, pripája ich (trim, dedup podľa obsahu), chyba čítania → error.

- [ ] **Step 1: Failing testy** — `TestBootstrapKeyContentsPreservesStagedKeys`; `TestBootstrapKeyContentsNoStagedDir`.
- [ ] **Step 2: Run** `go test ./internal/vm/ -run TestBootstrapKeyContents -v` — Expected: FAIL.
- [ ] **Step 3: Implementovať** — v `prepareArtifacts` nahradiť scan `~/.ssh` za `sshkey.Ensure` fallback; v bootstrap bloku pred `RemoveAll` zavolať `bootstrapKeyContents` a zapísať vrátený zoznam.
- [ ] **Step 4: Run** `go test ./internal/vm/ -v` — Expected: PASS.
- [ ] **Step 5: Commit** `git add internal/vm && git commit -m "vm: use global ssh key by default, preserve staged keys"`

### Task 4: `run` — explicit-only; `doctor`

**Files:**
- Modify: `cmd/microvm/cmd_session.go` (`resolveSSHKeys`), `cmd/microvm/cmd_run.go`, `cmd/microvm/cmd_doctor.go`, `cmd/microvm/main.go` (komentár ~479)

**Interfaces:**
- Consumes: `paths.MicrovmKeyPath` (Task 1).
- Produces: `resolveSSHKeys(explicit string) ([]string, error)` → len explicitný, inak `nil, nil`.

- [ ] **Step 1: Failing test** — `TestResolveSSHKeysExplicitOnly` v `cmd/microvm/main_test.go` (temp `HOME` s `~/.ssh/*.pub`: explicitný → `[explicit]`, prázdny → `nil`).
- [ ] **Step 2: Run** `go test ./cmd/microvm/ -run TestResolveSSHKeys -v` — Expected: FAIL.
- [ ] **Step 3: Implementovať** — zjednodušiť `resolveSSHKeys`; v `cmd_run.go` zrušiť warning pri prázdnych kľúčoch, `spec.SSH` len keď `len(keys) > 0 || flagSet["ssh-user"] || flagSet["u"]`; help `--ssh-key`: `(default: microvm-managed global key)`; `doctor`: namiesto glob `~/.ssh/*.pub` stav `paths.MicrovmKeyPath()`.
- [ ] **Step 4: Run** `go test ./cmd/microvm/ -v` — Expected: PASS.
- [ ] **Step 5: Commit** `git add cmd/microvm && git commit -m "run: stop auto-detecting user ssh keys"`

### Task 5: Všetky vnútorné volania cez `-F`, `Conn.Identity` preč

**Files:**
- Modify: `cmd/microvm/cmd_session.go` (`runSSH`, `runSession`, `runGUI`, `cp` scp/sftp), `cmd/microvm/cmd_patch.go`, `internal/sshcfg/sshcfg.go` (`Conn`)

**Interfaces:**
- Consumes: Task 2 (`IdentitiesOnly` v generovanom súbore), existujúci `refreshSSHConfig` (main.go).
- Produces: `func sshTarget(name string) string` → `"vm-" + name`.

- [ ] **Step 1: Failing test** — `TestSSHTarget` (`sshTarget("devbox") == "vm-devbox"`).
- [ ] **Step 2: Run** `go test ./cmd/microvm/ -run TestSSHTarget -v` — Expected: FAIL.
- [ ] **Step 3: Implementovať** — migrovať 6 volaní na `refreshSSHConfig(e)` + `-F <SSHConfigPath>` + cieľ `sshTarget(name)`; odstrániť `Conn.Identity` a jeho slučky; `cmd_patch` cez `-F ... vm-<name>`.
- [ ] **Step 4: Run** `go test ./... -v` a grep za zvyšky `Identity`/`user+"@"`/`-i` v ssh cestách — Expected: žiadne (okrem `sshagent`).
- [ ] **Step 5: Commit** `git add cmd/microvm internal/sshcfg && git commit -m "ssh: internal calls via generated -F config only"`

### Task 6: Dokumentácia + celková verifikácia

**Files:**
- Modify: `README.md` (auto-detect zmienky, SSH sekcia), `internal/config/template.go:118`

- [ ] **Step 1:** Aktualizovať texty: globálny kľúč generovaný pri prvom `Start` (`~/.config/microvm/id_ed25519`), explicitné kľúče vyhrávajú, `config-install` len pre holé `ssh vm-<name>`, rotácia = vymazať pár + reštart VM.
- [ ] **Step 2: Run** `go test ./... && go vet ./... && grep -rn 'auto-detect.*\.ssh\|~/.ssh/\*\.pub' --include='*.go' .` — Expected: PASS; grep len legitímne (komentáre o nečítaní).
- [ ] **Step 3: Commit** `git add README.md internal/config/template.go && git commit -m "docs: global microvm ssh key"`
