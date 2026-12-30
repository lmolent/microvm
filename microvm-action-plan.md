# Akčný plán opráv a refaktoringu `lmolent/microvm`

Stav: audit proti commitu `756f3f3` (2026-12-30).
Súvisiaci dokument: [microvm-egress-spec.md](microvm-egress-spec.md).

Cieľ: opraviť kritické bezpečnostné diery a runtime bugy v jadre `microvm`,
odstrániť race conditions a technický dlh a pripraviť čistý základ pred
implementáciou host-side egress brokera.

---

## Prehľad etáp (PR poradie)

| PR | Zameranie | Riziko | Prerekvizita pre egress? |
|---|---|---|---|
| **PR 1** | Kritické bezpečnostné opravy a runtime bugy (P0) | Nízke | **Áno** (najmä `init-busybox.sh` chown, `sanitizeProjectFile`, `stopVM`/`Running`) |
| **PR 2** | Konkurencia (`flock`), escapovanie QEMU, práva súborov a drift (P1) | Nízke | Odporúčané |
| **PR 3** | Refaktoring monolitov, `internal/secrets`, jednotný `ssh_config`, `TODO.md` (P2) | Stredné (čistý refaktor) | **Áno** (`internal/secrets` + `setupNetwork` pre P1/P2 egressu) |
| **PR 4+** | Egress broker a secret injection podľa `microvm-egress-spec.md` (P0 → P2) | Stredné | Cieľ |

---

## PR 1 — Kritické bezpečnostné opravy a runtime bugy (P0)

### 1.1 `sanitizeProjectFile` obchádzateľný cez `templates:` a nekontrolované host polia
- **Kde**: `internal/config/config.go:744-769`, `internal/config/config.go:1167, 1266`, `internal/vm/engine.go:164-168, 449-618`.
- **Problém**:
  1. `sanitizeProjectFile` čistí iba `f.Defaults` a `f.VMs`, vynecháva `f.Templates`. Nedôveryhodný `microvm.yaml` z naklonovaného repa môže dať `allow_sensitive: true`, `image_url` alebo `kernel.url` do vlastného template a načítať ho cez `use:`/`from:`.
  2. `sensitiveOverlap` sa kontroluje len pre `vm.Shared`, nikdy pre `mounts:`. Projektový `microvm.yaml` môže uviesť `mounts: [~/.ssh:ro, ~/.config/microvm/secrets:ro]` alebo `keyring: gemini/antigravity-unified`.
  3. Projektový `microvm.yaml` môže uviesť `env_file:` mimo projektu (alebo s holými `AWS_SECRET_ACCESS_KEY` z host env), `vpn_conf:`, `ts_authkey:`, `autostart: true` a `apps:` (zapisuje `.desktop`/wrappery na host desktop).
- **Oprava**:
  1. V `sanitizeProjectFile` spustiť `drop(...)` aj pre všetky položky `f.Templates`.
  2. Z projektového `microvm.yaml` zahadzovať (s varovaním do `f.Warnings`, alebo vyžadovať global/CLI trust) host-facing polia:
     - `mounts:` typu `keyring:` a `host:` cesty mimo adresára projektu (po `ExpandPath` + `EvalSymlinks`),
     - `env_file:` cesty mimo projektu (a v `mergeSessionEnv` pre projektové `env_file` zakázať bare `KEY` lookup z host env),
     - `vpn_conf`, `ts_authkey`, `autostart`, `apps`, `ssh.keys` mimo projektu.
  3. V `Engine.Start` spustiť `sensitiveOverlap` pre všetky `dirMounts` aj single-file `mounts` (ak nie je `vm.AllowSensitive` z globálneho configu/CLI).
- **Testy**: rozšíriť `internal/config/config_template_test.go` (projektový template s `allow_sensitive`/`image_url`/`kernel.url`, `mounts: [~/.ssh:ro]`, `keyring:`, `env_file: [~/.env]`, `apps:`) + `internal/vm/mount_test.go` (`sensitiveOverlap` na `mounts:`).

### 1.2 Cross-VM supply-chain poisoning cez RW `hostpkgcache`
- **Kde**: `internal/vm/engine.go:397-400`, `internal/recipe/recipe.go:221, 241`, `internal/image/files/init-busybox.sh:185-188`.
- **Problém**: Každá bežiaca VM mountuje `~/.cache/microvm/pkg-cache` v režime **RW** na `/var/cache/microvm` — ten istý adresár, z ktorého číta recipe builder VM aj všetky ostatné VM. Kompromitovaná VM A môže otráviť cachovaný `mise` tarball a infikovať VM B aj budúce recipe vrstvy.
- **Oprava**:
  - V `init-busybox.sh`: pri `BUILD_MODE != 1` mountovať `hostpkgcache` **read-only** (`-o trans=virtio,version=9p2000.L,ro`), prípadne ho v bežných VM vôbec nemountovať (v `engine.go:397-400` pridať `hostpkgcache` len pri recipe builde, nie v `Engine.Start`, keďže runtime VM používajú už predbudované `mise` vrstvy).
- **Testy**: overiť v `scripts/e2e.sh`, že bežiaca VM nemôže zapísať do `/var/cache/microvm` (alebo ho nemá pripojený), zatiaľ čo `template build` naďalej cachuje toolchains.

### 1.3 `stopVM` nikdy nezabije zaseknutú VM (`pidIsQEMU` bez `"microvm-"` prefixu)
- **Kde**: `internal/vm/engine.go:703`, `internal/vm/engine.go:759`, `internal/vm/engine.go:874`, `internal/vm/engine.go:1156-1166`.
- **Problém**: QEMU dostáva `-name microvm-<name>`, ale `st.Name` je len `<name>`. Riadok `874` volá `pidIsQEMU(st.PID, st.Name)` a `pidIsQEMU` vyžaduje presnú zhodu tokenu (`tok == instName`), takže vždy vráti `false`. Pri zlyhaní/timeoute QMP `powerdown` tak `stopVM` vymaže `state.json` a nechá QEMU bežať ako sirotu.
- **Oprava**:
  - Zmeniť volanie na `pidIsQEMU(st.PID, qemuInstName(st.Name))` s pomocnou funkciou `qemuInstName(name string) string { return "microvm-" + name }` použitou konzistentne na riadkoch `703`, `797`, `874`, `293`.
- **Testy**: unit test v `internal/vm/engine_test.go` (s testovateľným `/proc` readerom / helperom `cmdlineMatchesQEMU(cmdline []byte, instName string) bool`) potvrdzujúci, že `-name\0microvm-foo\0` zhoduje `qemuInstName("foo")` a nezhoduje inú VM (`microvm-foobar`).

### 1.4 `State.Running()` považuje `PID: -1` a recyklovaný PID za živú VM
- **Kde**: `internal/vm/engine.go:127-136`, `internal/vm/engine.go:758-773`.
- **Problém**: `Start()` zapíše `state.json` s `PID: -1` pred čakaním na QMP. Ak sa `Start` preruší, `os.FindProcess(-1).Signal(0)` na Linuxe uspeje (`kill(-1, 0)`), lebo `Running()` kontroluje len `s.PID == 0`. Zároveň bez overenia `pidIsQEMU` dokáže recyklovaný PID natrvalo zablokovať `start`/`rm`.
- **Oprava**:
  - V `Running()`: ak `s == nil || s.PID <= 0`, vrátiť `false`.
  - Overiť `p.Signal(syscall.Signal(0)) == nil && pidIsQEMU(s.PID, qemuInstName(s.Name))`.
  - V `Start()` inicializovať `PID: 0` (nie `-1`) až do načítania skutočného PID z `pidFile`.
- **Testy**: unit testy pre `State{PID: -1}.Running() == false`, `State{PID: 0}.Running() == false`, cudzí živý PID (`os.Getpid()`) → `false`.

### 1.5 Chown systémových adresárov v `init-busybox.sh`
- **Kde**: `internal/image/files/init-busybox.sh:166-171`, `internal/image/files/init-busybox.sh:242-247`.
- **Problém**: Pri extra mounte alebo staged súbore mimo `/home/$GUEST` (napr. `/etc/microvm/egress-ca.crt` alebo `/etc/profile.d/...`) slučka `while [ "$_d" != "/" ]` spustí `chown "$GUEST"` na `/etc`, `/opt`, `/usr`.
- **Oprava**:
  - Slučku na `chown` rodičov aj `chown "$GUEST" "$_dst"` spúšťať **iba** vtedy, keď cieľová cesta začína `/home/$GUEST/` (`case "$_dst" in "/home/$GUEST/"*) ... ;; esac`). Súbory v `/etc/...` ostávajú `root:root` s pôvodným `$_mode`.
- **Testy**: E2E test s `inline:` mountom do `/etc/test-stage.conf` overí, že `/etc` aj `/etc/test-stage.conf` ostávajú vo vlastníctve `root`.

---

## PR 2 — Konkurencia, QEMU escapovanie, práva a drift (P1)

### 2.1 `flock` proti race conditions pri paralelnom štarte a sťahovaní
- **Kde**: `internal/vm/engine.go:328, 695, 1036, 1122`, `internal/image/image.go:106`, `internal/kernel/kernel.go:110`.
- **Problém**: Paralelné `microvm start a & microvm start b &` môžu vybrať rovnaký SSH port alebo vsock CID; paralelný cache-miss v `image.Ensure`/`kernel.Ensure` sťahuje ten istý súbor súčasne do rovnakého adresára.
- **Oprava**:
  - Pridať `withStateLock()` (`flock` nad `filepath.Join(paths.StateDir(), ".alloc.lock")`) okolo alokácie SSH portu + vsock CID + zápisu rezervovaného portu/CID v `Engine.Start`.
  - Pridať per-target `flock` (rovnaký vzor ako `recipe.withRecipeLock` v `internal/recipe/recipe.go:178`) do `image.Ensure` a `kernel.Ensure` s double-checkom cache hitu po získaní zámku.
- **Testy**: konkurentný unit test dvoch gorutín volajúcich alokáciu portov/CID a `Ensure`.

### 2.2 Chybné escapovanie čiarky v `qprop`
- **Kde**: `internal/qemu/qemu.go:64-73`.
- **Problém**: `qprop` mení `,` na `\,`, ale QEMU QemuOpts escapuje čiarku zdvojením (`,,`). Cesta obsahujúca `,` dnes zhodí spustenie QEMU.
- **Oprava**:
  - Nahradiť `,` za `,,` (a v `BuildArgs` validovať, že cesty neobsahujú `\x00` ani `\n`).
- **Testy**: unit test `internal/qemu/qemu_test.go` pre cesty s `,`, medzerou a `=`.

### 2.3 Oprávnenia `~/.ssh/config` a vygenerovaného `ssh_config` (`0600`)
- **Kde**: `internal/sshcfg/sshcfg.go:107, 142, 160, 191`.
- **Problém**: `Generate`, `Install`, `backupFile` aj `Uninstall` zapisujú s módom `0o644`.
- **Oprava**: Zmeniť všetky 4 zápisy na `0o600` (pri existujúcom `~/.ssh/config` zachovať prísnejšie `0o600`).
- **Testy**: rozšíriť `internal/sshcfg/sshcfg_test.go` o kontrolu `fi.Mode().Perm() == 0o600`.

### 2.4 Oprava drobných chýb a driftu
- `internal/vm/engine.go:214-220`: odstrániť duplicitné volanie `sshKeyContents(keys)`.
- `internal/kernel/kernel.go:47`: zosúladiť `pinnedFallbackVersion` (`"6.18.68"`) s `kernel.sha256` (`6.18.71`) — ideálne čítať fallback z embedovaného `kernel.version` / `kernel.sha256`, aby nemohol znova ujsť.
- `internal/image/files/init-busybox.sh:135`: bezpečne predať `$WS_DEST` v `shared_mode: clone` bez shell interpolácie (`su "$GUEST" -s /bin/sh -c 'PATH=... exec git clone /mnt/host "$1"' -- "$WS_DEST"`).
- `internal/fetch/fetch.go:126-128`: pridať `RequireChecksum bool` (alebo aspoň varovanie cez `logf` pri HTTP 404 na `.sha256`), a pre default `artifacts_url` vyžadovať checksum (fail-closed).

---

## PR 3 — Refaktoring a príprava na egress (P2)

Čistý štrukturálny refaktoring bez zmeny CLI správania (overené existujúcimi testami):

### 3.1 Zlúčenie duplicitného D-Bus keyringu do `internal/secrets`
- **Kde**: `cmd/microvm/keyring.go` (243 riadkov) + `cmd/microvm/main.go:3297-3648` + `internal/vm/keyring.go` (103 riadkov).
- **Zmena**:
  - Vytvoriť `internal/secrets/` (`store.go`, `keyring.go`, `store_test.go`) s jednou implementáciou D-Bus Secret Service + 0600 file fallback + `Lookup(name, scopes)` + `ReadKeyringToken(service, user, fallback)`.
  - Odstrániť duplicitné `cmd/microvm/keyring.go` a `internal/vm/keyring.go`.
  - Priamo odomyká P2 z `microvm-egress-spec.md` (`Engine.Start` bude riešiť secrets pre broker bez importu `cmd/microvm`).

### 3.2 Rozdelenie monolitických súborov
- **`cmd/microvm/main.go` (4 359 riadkov)** → rozbiť v rámci `package main`:
  - `main.go` (entrypoint, `newRootCmd`, exit kódy, output formátovanie),
  - `cmd_run.go` (`run`, `create`),
  - `cmd_lifecycle.go` (`start`, `stop`, `reset`, `rm`, `ls`, `status`, `logs`, `snapshot`, `balloon`, `mem`),
  - `cmd_session.go` (`attach`, `exec`, `shell`, `cp`, `ssh`, `gui`, `runSession`, `mergeSessionEnv`),
  - `cmd_secret.go` (`secret`),
  - `cmd_template.go` (`template`, `config`, `check`),
  - `cmd_artifacts.go` (`kernel`, `image`, `prune`, `df`),
  - `cmd_doctor.go` (`doctor`, `version`).
- **`internal/config/config.go` (1 966 riadkov)** → rozbiť v rámci `package config`:
  - `types.go`, `load.go`, `sanitize.go`, `merge.go`, `validate.go`.
- **`internal/vm/engine.go` (1 244 riadkov; `Start` ~665 riadkov)** → rozbiť `Engine.Start` na čitateľné metódy:
  - `preflightStart()`, `prepareArtifacts()`, `setupNetwork()` (pripravený čistý hook pre P1 egress `-netdev stream` + `egress-broker`), `stageMounts()`, `buildCmdline()`, `launchAndWaitQMP()`.

### 3.3 Jednotná regenerácia `ssh_config` a upratanie `TODO.md`
- **Kde**: `cmd/microvm/main.go:1348, 1394`, `TODO.md:13-45`.
- **Zmena**:
  - Vyriešiť P3-4: regenerovať `ssh_config` na jednom mieste (voliteľný hook `OnStateChange` v `Engine` alebo helper `startAndRefreshSSH`/`stopAndRefreshSSH` použitý všade — `start`, `stop`, `run`, `attach`, `shell`, `exec`, `rm`).
  - Prečistiť `TODO.md`: odstrániť neaktuálne položky o `stdlib flag` / `parseInterleaved` (P2-2, P2-10 po Cobra migrácii) a nahradiť položku „Egress proxy (`iron-proxy`) vo VM" odkazom na `microvm-egress-spec.md`.

### 3.4 Doplnenie kľúčových unit testov
- `internal/vm/engine_test.go`: `Running()`, `pidIsQEMU()`, `stopVM` fallback cesta, `allocPort`/`allocVsockCID`, `sensitiveOverlap` na `mounts:`.
- `internal/qemu/qemu_test.go`: `BuildArgs` (`microvm` vs `q35`, `virtio-mem` vs `balloon`, `qprop` escapovanie, kontrola `<= 8` `virtio-mmio` zariadení na `machine: microvm`!).

---

## PR 4+ — Implementácia egressu a secret injection

Po dokončení PR 1–3 pokračovať priamo fázami P0 → P1 → P2 → P3 z
[microvm-egress-spec.md](microvm-egress-spec.md):
- `setupNetwork()` z PR 3.2 priamo prepína medzi `-netdev user` (`egress: open`)
  a `-netdev stream` + `microvm egress-broker` (`egress: balanced|deny`).
- `internal/secrets` z PR 3.1 priamo kŕmi secret hodnoty cez pipe FD v P2.
- Opravený `init-busybox.sh` z PR 1.5 bezpečne doručí `/etc/microvm/egress-ca.crt`
  a `/etc/profile.d/microvm-egress-ca.sh` cez `hostfiles` bez `chown` na `/etc`.
