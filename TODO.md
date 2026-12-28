# TODO — Zjednodušenie `microvm.yaml`, vstavané YAML presety a Out-of-Box Workflow

Tento dokument obsahuje **presnú implementačnú špecifikáciu** na zjednodušenie konfiguračného formátu `microvm.yaml`, zjednotenie `templates:` / `layers:` / `base:`, prepracovanie `mounts:` na `mode: rw | ro | copy`, pridanie vstavaných deklaratívnych YAML presetov a opravu Out-of-the-Box (OOBE) používateľského workflowu.

---

## 0. Dizajnové invarianty (NEMENIŤ)

1. **Žiadny daemon:** stav je čisto v súboroch (`~/.cache/microvm`, `~/.local/state/microvm`, `~/.config/microvm`).
2. **Jediná runtime (aj layer-build) závislosť na hoste:** `qemu-system-x86_64` + `qemu-img` (voliteľne rootless `virtiofsd`). Žiadny `podman`, `docker` ani `sudo` pri behu VM alebo stavaní vrstiev.
3. **Boot `< 2000 ms`** (`scripts/e2e.sh` kontrakt): žiadne rekurzívne `chown -R` pri každom štarte, žiadne zbytočné prebudovávanie vrstiev.
4. **Nemenné (`0444`) Merkle-hashované `qcow2` vrstvy:** každá vrstva má identitu `sha256(parentHash + "\n" + canonicalSpec)`. Globálna vrstva používateľa sa stavia **raz** pre celý stroj; projektová vrstva sa stavia len ako malá delta nad ňou; VM zapisuje výhradne do vlastného COW overlayu `disk.qcow2`.
5. **Žiadny Go hardcode pre konkrétnych agentov:** v Go kóde (`internal/vm`, `internal/layer`, `cmd/microvm`) **nesmie** byť žiadny `switch agent` ani špeciálne funkcie pre `opencode`/`claude` atď. Všetky vstavané integrácie sú čistý embednutý YAML (`internal/config/presets.yaml`) používajúci tie isté primitívy ako používateľský config.

---

## 1. Cieľový formát `microvm.yaml` a User Workflow (Prehľad)

### 1.1 Tri úrovne použitia (Out-of-Box → Osobný setup → Projekt → Custom)

1. **Zero-config (0 súborov, funguje okamžite po stiahnutí):**
   ```bash
   cd ~/my-project
   microvm run .                    # čistý Debian sandbox, SSH kľúče auto z ~/.ssh/*.pub
   microvm run opencode .           # bez -t: rozpozná vstavaný preset `opencode`, pripojí ho a spustí `opencode`
   microvm run agy .                # bez -t: rozpozná vstavaný preset `agy` (vrátane keyring OAuth) a spustí `agy`
   microvm run -t opencode,agy .    # explicitné zloženie viacerých presetov cez -t
   ```
2. **Osobný globálny config (`microvm config init --global` → `~/.config/microvm/config.yaml`):**
   ```yaml
   # ~/.config/microvm/config.yaml
   use: [opencode, agy, git]
   packages: [ripgrep, jq, tmux]
   cpus: 4
   mem: 4G
   command: tmux new-session -A -s main
   mounts:
     - ~/.tmux.conf:copy?
   ```
   Odteraz kdekoľvek stačí `microvm run .` (otvorí `tmux`), `microvm run agy .` (otvorí rovno `agy`) alebo `microvm run shell .` (otvorí čistý shell).
3. **Projektový config v git repozitári (`microvm config init` → `./microvm.yaml`):**
   Plochý formát bez povinného `defaults:` / `vms:` obalu — popisuje len potreby projektu (nevnucuje kolegom osobného AI agenta ani SSH kľúče):
   ```yaml
   # ./microvm.yaml
   packages: [build-essential, pkg-config, libssl-dev, postgresql-client]
   mise: [node@22, pnpm]
   forwards:
     - 3000:3000
   env_file: [.env.example]
   ```
   Pri `microvm run .` sa použije globálna vrstva vývojára a nad ňu sa postaví len kešovaná projektová delta vrstva.
4. **Pokročilé rozšírenia (`templates:` a `vms:` v tom istom schémate):**
   ```yaml
   templates:
     corp-k8s:
       from: debian
       use: [dev]
       mise: [kubectl, helm, k9s]
       vpn: openconnect
       mounts:
         - ~/.kube:ro?

   vms:
     cluster-box:
       from: corp-k8s
       mem: 8G
     browser:
       from: debian
       gui: true
       window_color: red
       packages: [chromium]
       apps: [chromium]
   ```

---

## 2. Krok za krokom: Presné inštrukcie pre implementáciu

### Krok 1 — Zjednotenie `Spec`, `templates:`, `layers:` a plochého `microvm.yaml`
**Súbor:** `internal/config/config.go`

1. **Zrušiť oddelený typ `Preset` a `MiseSpec`:**
   - `File.Templates` zmeniť z `map[string]Preset` na `map[string]Spec`.
   - Každý záznam v `templates:`, `defaults:`, `vms.<name>:` aj plochý koreň dokumentu používa **jediný typ `Spec`**.
2. **Rozšíriť `Spec` o jednotné build & kompozičné polia:**
   - `From string` (`yaml:"from"`) — meno OS base image (`debian` | `ubuntu` | `alpine` | custom Containerfile) **alebo** meno iného templatu v `templates:` (reťazenie vrstiev). Default: `"debian"`.
   - `Use StringList` (`yaml:"use"`) — zoznam templatov/mixinov na pripojenie. Custom `UnmarshalYAML`: akceptuje skalár (`use: opencode` → `["opencode"]`) aj sekvenciu (`use: [opencode, agy]`). Pridať bool príznak `UseSet bool` (alebo pointer `*StringList`), aby explicitné `use: []` vo VM dokázalo vyčistiť zdedené `use` z `defaults` (opt-out z globálnych agentov).
   - `Packages []string` (`yaml:"packages"`) — OS balíky inštalované cez `microvm-pkg` pri builde vrstvy.
   - `Mise MiseList` (`yaml:"mise"`) — nástroje inštalované cez `mise` pri builde vrstvy. Custom `UnmarshalYAML` musí akceptovať **všetky 3 formy**:
     1. YAML sekvenciu: `[opencode, node@22, pnpm]` (nová kanonická forma; položka bez `@ver` znamená `@latest`),
     2. YAML mapu: `{ node: "22", python: "3.12" }` (spätná kompatibilita s `layers:`),
     3. YAML objekt s kľúčom `use`: `{ use: [opencode, agy] }` (spätná kompatibilita s predchádzajúcim `Preset`).
   - `Run string` (`yaml:"run"`) — shell príkazy na konci buildu vrstvy.
   - `Env map[string]string` (`yaml:"env"`) — session environment premenné (pri merge sa mapy zlučujú po kľúčoch, neskoršia vrstva prepisuje skoršiu; zároveň ich možno exportovať aj počas layer buildu pre kompatibilitu s `layer.Spec.Env`).
   - **Spätná kompatibilita aliasov v `Spec`:**
     - `Base string` (`yaml:"base"`) — ak `From == ""` a `Base != ""`, použiť `Base` ako `From`.
     - `Template string` (`yaml:"template"`) — ak `Template != ""`:
       - ak meno existuje v `templates:` (vrátane vstavaných presetov), správa sa ako pripojenie daného templatu (`use: [<Template>]`),
       - ak meno **nie je** v `templates:`, ale je to známy OS base image (`debian`, `ubuntu`, `alpine` — napr. `defaults.template: debian` v `scripts/e2e.sh`!), správa sa ako `from: <Template>` (nevyhadzovať chybu!).
3. **Plochý (flat) `microvm.yaml` a kompatibilita `layers:` pri načítaní (`loadFile`):**
   - V `loadFile(path)`:
     - Dekódovať top-level polia (`version`, `artifacts_url`, `defaults`, `templates`, `layers`, `vms`).
     - Zároveň dekódovať koreňový YAML uzol (odfiltrovaný o top-level sekcie `version`, `artifacts_url`, `defaults`, `templates`, `layers`, `vms`) do `flatDefaults Spec`.
     - Výsledné `f.Defaults` vznikne tak, že sa najprv vezme `flatDefaults` a naň sa aplikuje `mergeSpec(&flatDefaults, explicitDefaults)`. Vďaka tomu funguje 4-riadkový `./microvm.yaml` bez `defaults:` aj klasický zápis s `defaults:`.
     - Ak súbor obsahuje legacy `layers: map[string]layer.Spec`, skonvertovať každý záznam na `Spec` (`From`, `Packages`, `Mise`, `Run`, `Env`) a vložiť do `f.Templates` (ak kľúč ešte v `f.Templates` nie je).

---

### Krok 2 — Nový `mounts:` formát s `mode: rw | ro | copy`
**Súbory:** `internal/config/config.go`, `internal/vm/engine.go`, `internal/image/files/init-busybox.sh`

1. **Štruktúra `Mount` (`internal/config/config.go`):**
   ```go
   type Mount struct {
       Host     string `yaml:"host,omitempty"`
       To       string `yaml:"to,omitempty"`
       Mode     string `yaml:"mode,omitempty"`     // "rw" | "ro" | "copy"
       Optional bool   `yaml:"optional,omitempty"` // true = chýbajúci host zdroj nezhodí štart
       Inline   string `yaml:"inline,omitempty"`
       Keyring  string `yaml:"keyring,omitempty"`  // "service/username"
       RO       *bool  `yaml:"ro,omitempty"`       // legacy alias: true -> "ro", false -> "rw"
       // interné metadáta nastavené pri načítaní configu:
       baseDir  string // adresár config súboru pre relatívne cesty
       origHome bool   // true ak pôvodná Host cesta začínala na "~/" alebo bola "~"
       raw      string
   }
   ```
2. **Parsovanie string skratky `HOST[:TO][:rw|:ro|:copy][?]` (funkcia `ParseMountString`):**
   - Ak string končí na `?`, nastaviť `Optional = true` a orezať `?` (ak je `?` na konci segmentu módu alebo cesty, napr. `~/.config/opencode:ro?`, `~/.tmux.conf:copy?`, `~/.kube?`).
   - Rozdeliť podľa `:` — prvý segment je `Host`. Ostatné segmenty:
     - `"rw"`, `"ro"`, `"copy"` → `Mode`
     - segment začínajúci na `"/"`, `"~"` (`"~"` alebo `"~/"`) → `To`
     - čokoľvek iné → zrozumiteľná chyba `unknown segment %q in mount %q (want /guest/path, ~/guest/path, rw, ro, or copy)`.
3. **Odvodenie implicitného `To` a riešenie host ciest (OPRAVA BUGU s `~`):**
   - **Dôležité:** Ak `Host` začína na `"~/"` (alebo je `"~"`) a `To == ""`, **pred** expanziou `Host` na hostiteľské `/home/<hostUser>/...` nastaviť `To = Host` (teda napr. `"~/.config/opencode"`). V gueste sa `To` následne expanduje cez `expandGuestPath(To, vm.SSH.User)` na `/home/<guestUser>/.config/opencode` (nikdy nie na `/home/<hostUser>/...`!).
   - Ak `Host` je relatívna cesta v config súbore (nezačína `/` ani `~`), vyriešiť ju voči adresáru daného config súboru (`filepath.Join(cfgDir, Host)`). V takom prípade (ak `To == ""`) použiť doterajší default: `shared_at_host` → absolútna host cesta, inak `/workspace/<basename>`.
   - Rovnaké pravidlo platí pre string formu aj mapovú formu (`host: ~/.local/share/opencode/auth.json` + `mode: copy` bez `to:` automaticky dostane `to: ~/.local/share/opencode/auth.json`!).
   - Ak `RO != nil` a `Mode == ""`: `*RO == true` → `Mode = "ro"`, `*RO == false` → `Mode = "rw"`.
   - Validácia `Mode`: povolené hodnoty iba `""`, `"rw"`, `"ro"`, `"copy"`.
4. **Vykonanie `Mount` v `engine.go` + `init-busybox.sh` (`copy` sa VŽDY vykoná pri každom štarte VM):**
   - **Jednotné pravidlo bez výnimiek:** Žiadne rozlišovanie „seed iba ak chýba“ vs „prepísať pri štarte“. `mode: copy` (aj `inline:` a `keyring:`) **pri každom štarte VM (`Start`)** skopíruje aktuálnu verziu z hostu do guest overlayu ako zapisovateľný súbor. Počas behu si doň guest môže voľne zapisovať (nič nejde späť na host) a po re-logine alebo úprave súboru na hoste stačí reštartovať VM (netreba `microvm reset`).
   - Manifest v `stateDir/files/manifest` už nepotrebuje stĺpec `overwrite` — formát riadku je `staged|guest|mode` (alebo `overwrite` je vždy `1`).
   - **`m.Inline != ""`**:
     - Vyžaduje `m.To != ""` (inak chyba).
     - `mode == "ro"` → `stage(to, []byte(m.Inline), 0o444)` (read-only v gueste, obnoví sa pri každom štarte).
     - inak (`""` alebo `"copy"`) → `stage(to, []byte(m.Inline), 0o644)` (zapisovateľný v gueste, obnoví sa pri každom štarte).
   - **`m.Keyring != ""`**:
     - Vyžaduje `m.To != ""` (inak chyba). Vždy sa správa ako optional `copy` pri každom štarte (`0600`).
     - Rozdeliť `service, username, _ := strings.Cut(m.Keyring, "/")`.
     - Ak `username` končí na `"-unified"`, fallback username je `strings.TrimSuffix(username, "-unified")`.
     - Ak `readKeyringToken(service, username, fallback)` nenájde token → preskočiť (žiadna chyba).
     - Stage-núť dokument do `m.To` (`0600`).
     - Ak `username` končí na `"-unified"`: stage-núť ten istý dokument aj do alternatívnej cesty (s/bez `"-unified"`, ako doteraz) **a** ak cesta obsahuje `"antigravity-cli/"`, stage-núť aj prázdny marker súbor `~/.gemini/antigravity-unified-session` (`0600`), aby `agy` 1.5+ aj 1.6+ spoľahlivo rozpoznali unified session.
   - **`m.Host != ""` (vrátane naparsovanej string formy):**
     - Expandovať `hostPath` (`ExpandPath`).
     - `fi, err := os.Stat(hostPath)`:
       - Ak `errors.Is(err, os.ErrNotExist)`:
         - ak `m.Optional` → `continue` (potichu preskočiť),
         - inak → vrátiť chybu `fmt.Errorf("VM %q: mount %s: not found on host (append '?' or set optional: true if optional)", name, m.Host)`.
       - Ak `err != nil` → vrátiť chybu.
     - **Ak `fi.IsDir()` (adresár):**
       - Default `mode` (ak `""`): `"rw"`.
       - `"rw"` alebo `"ro"` → pridať živý 9p share (`extrashareN`) s príslušným `"rw"` alebo `"ro"` (opraviť doterajší bug, kde mapová forma ignorovala mód a vždy dávala `"ro"`!).
       - `"copy"` → rekurzívne prejsť adresár (`filepath.WalkDir`) a každý regulárny súbor stage-núť do `hostfiles` pri každom štarte s právami `(info.Mode().Perm() | 0o200)` (vždy zapisovateľný vlastníkom v gueste, zachová exec bit).
     - **Ak `!fi.IsDir()` (regulárny súbor):**
       - Default `mode` (ak `""`): `"copy"`.
       - `"rw"` → vrátiť jasnú chybu `fmt.Errorf("VM %q: mount %s: single file cannot use mode: rw (9p mounts directories only; use mode: copy or mode: ro)", name, m.Host)`.
       - `"copy"` → prečítať súbor pri každom štarte, práva `(fi.Mode().Perm() | 0o200)` (napr. host `0600` `auth.json` ostane `0600`, host `0644` `.tmux.conf` ostane `0644`, skript s `+x` ostane `+x`), `stage(to, data, perm)`.
       - `"ro"` → prečítať súbor pri každom štarte, práva `0444` (`0555` ak executable), `stage(to, data, perm)`.
   - **Úprava `internal/image/files/init-busybox.sh` (riadok ~230):**
     - Pri každej položke v `/run/microvm-files/manifest` pred `cp` vždy spraviť `rm -f "$_dst" 2>/dev/null || true`, aby sa spoľahlivo prepísali aj existujúce súbory (vrátane `0444` z predchádzajúceho behu), následne `cp`, `chmod "$_mode"` a `chown "$GUEST"`.
5. **Deduplikácia `dedupMounts` (`internal/config/config.go`):**
   - Keďže string aj mapová forma sa normalizujú do `Mount` s vyriešeným `To`, `dedupMounts` porovnáva `expandGuestTarget(m.EffectiveTo(sharedAtHost), guestUser)` (posledný záznam vyhráva, poradie ostáva zachované). Tým projektový alebo VM mount spoľahlivo prebije rovnaký cieľ z presetu.

---

### Krok 3 — Vstavané deklaratívne YAML presety (`internal/config/presets.yaml`)
**Súbory:** `internal/config/presets.yaml` (nový), `internal/config/presets.go` (nový)

1. Vytvoriť `internal/config/presets.yaml` a embednúť ho cez `//go:embed presets.yaml`:
   ```yaml
   # Built-in microvm templates (inspect with `microvm template show <name>`).
   # Override any entry under `templates:` in ~/.config/microvm/config.yaml or ./microvm.yaml.
   templates:
     dev:
       run: |
         if command -v apt-get >/dev/null 2>&1; then
           microvm-pkg git ripgrep fd-find jq yq curl wget vim tmux htop unzip xz-utils zstd build-essential pkg-config cmake gdb strace lsof podman fuse-overlayfs uidmap
         elif command -v apk >/dev/null 2>&1; then
           microvm-pkg git ripgrep fd jq yq curl wget vim tmux htop unzip xz zstd build-base pkgconf cmake gdb strace lsof podman fuse-overlayfs shadow
         else
           microvm-pkg git ripgrep fd jq yq curl wget vim tmux htop unzip xz zstd gcc make pkg-config cmake gdb strace lsof podman fuse-overlayfs shadow-utils
         fi
         GUEST=$(cat /etc/microvm/user 2>/dev/null || echo guest)
         grep -q "^$GUEST:" /etc/subuid 2>/dev/null || echo "$GUEST:100000:65536" >> /etc/subuid
         grep -q "^$GUEST:" /etc/subgid 2>/dev/null || echo "$GUEST:100000:65536" >> /etc/subgid

     dev-essentials:
       use: [dev]

     git:
       packages: [git]
       mounts:
         - ~/.gitconfig:copy?
         - ~/.config/git:ro?

     opencode:
       mise: [opencode]
       command: opencode
       mounts:
         - ~/.config/opencode:ro?
         - ~/.local/share/opencode/auth.json:copy?

     agy:
       mise: [agy]
       command: agy
       mounts:
         - ~/.gemini/config:ro?
         - keyring: gemini/antigravity-unified
           to: ~/.gemini/antigravity-cli/antigravity-oauth-token
       env:
         AGY_CLI_FORCE_FILE_TOKEN_STORAGE: "1"
         AGY_CLI_DISABLE_AUTO_UPDATE: "1"
   ```
2. **Pravidlá pre vstavané presety:**
   - **Aktualizácia 2026-12-28 (rozhodnutie majiteľa — nahrádza pôvodné znenie tohto bodu):** `default` preset v `presets.yaml` **ostáva a implicitný fallback v `Merge` ostáva**. Je to osobný nástroj, nie generický produkt: `microvm run .` bez configu zámerne otvorí opencode + agy + tmux prostredie namiesto čistého base image. Vlastné `templates.default` v project/global configu prebije vstavaný (poradie `FindTemplate`: project → global → builtin). Kto chce čistý base, použije explicitný opt-out `use: []`.
   - Funkcia `config.BuiltinTemplates() map[string]Spec` vracia naparsované vstavané presety (s expandovanými `~` cestami).
   - `Loaded.FindTemplate(name)` hľadá v poradí: `Project.Templates` → `Global.Templates` → `BuiltinTemplates()`.

---

### Krok 4 — Viacúrovňové vrstvenie (`BuildSteps`) a Merge sémantika
**Súbory:** `internal/config/config.go`, `internal/vm/engine.go`, `internal/layer/layer.go`

1. **Prečo nesplynúť všetky `packages`/`mise`/`run` do jedného kroku:**
   Ak má vývojár v `~/.config/microvm/config.yaml` svoje `use: [opencode, agy]` + `packages: [tmux]` a v 10 rôznych projektoch malé `./microvm.yaml` (napr. `mise: [node@22]`), globálna vrstva sa musí postaviť **iba raz** a každý projekt nad ňou postaví len svoju malú deltu!
2. **Presný model `VM.BuildSteps []BuildStep` (`internal/config/config.go`):**
   ```go
   type BuildStep struct {
       Kind string     // napr. "template" | "global" | "project"
       Name string     // meno pre CachePath, napr. "opencode", "global", vmName
       Spec layer.Spec // Packages, Mise, Env, User, Run
   }
   ```
   Pri `Loaded.Merge(name)`:
   - **Rozvinutie `from:` reťazca:**
     - Začať od efektívneho `from` (default `"debian"`). Ak `from` ukazuje na záznam v `FindTemplate(from)`, kráčať po `parent.From` až ku koreňovému OS base image (`debian` / `ubuntu` / `alpine` / custom Containerfile). Detegovať cykly (chyba pri cykle).
     - Pre každý template v `from:` reťazci (od koreňa nadol):
       1. najprv rekurzívne rozbaliť jeho `use:` mixiny,
       2. zmergovať jeho runtime polia do `spec`,
       3. ak má template (vrátane jeho `use:` mixinov) neprázdny build recept (`packages`/`mise`/`run`), pridať `BuildStep{Kind: "template", Name: tmplName, Spec: ...}`.
   - **Rozvinutie `Global.Defaults`:**
     - Rozbaliť `Global.Defaults.Use` + samotné `Global.Defaults` runtime polia do `spec`.
     - Zozbierať build recept z `Global.Defaults.Use` + `Global.Defaults` do **jedného** `BuildStep{Kind: "template", Name: "global", Spec: globalBuildSpec}` (ak nie je prázdny).
     - *Opt-out pravidlo:* Ak neskoršia vrstva (`Project.Defaults`, `VMs[name]` alebo `Adhoc`) explicitne nastaví `use: []` (`UseSet && len(Use) == 0`) alebo zmení `from:` na iný OS base image bez `use`, môže buď vynechať `global` step, alebo `use: []` vyčistí globálne `use` pred zostavením `BuildSteps`! **Najčistejšie riešenie:** `Merge` si najprv zistí, či nejaká vyššia vrstva nastavila `UseSet && len(Use) == 0` (explicitný reset `use: []`). Ak áno, `Global.Defaults.Use` sa neaplikuje.
   - **Rozvinutie projektovej / VM / adhoc úrovne (`Project.Defaults` + `Global.VMs[name]` + `Project.VMs[name]` + `Adhoc.VMs[name]`):**
     - Rozbaliť ich `Use` + runtime polia do `spec`.
     - Zozbierať ich kombinovaný build recept do `BuildStep{Kind: "template", Name: name, Spec: vmBuildSpec}` (ak nie je prázdny).
3. **Vykonanie v `engine.Start` (`internal/vm/engine.go`):**
   - Vyriešiť koreňový OS base image `image.Ensure(vm.Base, ...)` → `(diskImg, topHash)`.
   - Prejsť `for _, step := range vm.BuildSteps`:
     ```go
     diskImg, topHash, err = layer.StackRecipe(step.Kind, step.Name, step.Spec, diskImg, topHash, kernelPath, logf)
     ```
     *(Pozor: vždy aktualizovať `topHash`! Doteraz sa návratový hash v `StackRecipe` zahadzoval cez `_`, čo by rozbilo Merkle identitu ďalšej vrstvy alebo VPN vrstvy nad ňou!)*
   - Ak `vm.VPN != "" && vm.VPN != "none"`:
     ```go
     diskImg, topHash, err = layer.StackVPN(vm.VPN, diskImg, topHash, kernelPath, logf)
     ```
   - Vytvoriť per-VM overlay `image.EnsureVMOverlay(name, built, vm.Disk, logf)` nad finálnym `diskImg`.

---

### Krok 5 — Out-of-Box UX, CLI a Validácia
**Súbory:** `internal/vm/engine.go`, `cmd/microvm/main.go`, `internal/config/template.go`, `internal/config/config.go`

1. **Auto-detekcia `~/.ssh/*.pub` pre VŠETKY VM (`internal/vm/engine.go`):**
   - V `engine.go` pred `sshKeyContents(vm.SSH.Keys)`: ak `len(vm.SSH.Keys) == 0`, automaticky načítať všetky `~/.ssh/*.pub` (rovnaká logika ako `resolveSSHKeys("")` v `cmd/microvm/main.go`). Ak žiadny `.pub` kľúč neexistuje, len zalogovať varovanie (nezhodiť boot — serial konzola `microvm shell` stále funguje).
   - Odstrániť hardcoded `keys: [~/.ssh/id_ed25519.pub]` zo všetkých generovaných šablón v `internal/config/template.go`!
2. **Pozičný template `microvm run <template> .`, oprava `microvm run shell .` a `microvm attach` (`cmd/microvm/main.go`):**
   - V `cmdRun` načítať `e, err := newEngine(false)` **pred** vyhodnotením `cmdTokens`, aby boli dostupné všetky user aj vstavané templaty (`e.Loaded.FindTemplate`).
   - Vyhodnotenie `cmdArgs` (za `--`) a `cmdTokens` (pozičné non-path tokeny pred `--`):
     1. Ak `len(cmdArgs) > 0`: `command = quoteArgs(cmdArgs)`.
     2. Inak ak `len(cmdTokens) == 1 && cmdTokens[0] == "shell"`:
        - `explicitShell = true`, `command = ""` (vynúti čistý interaktívny shell, obíde `v.Command`).
     3. Inak ak `len(cmdTokens) > 0` a `t, ok := e.Loaded.FindTemplate(cmdTokens[0]); ok`:
        - Pozičná skratka `microvm run opencode .` / `microvm run agy .` / `microvm run dev . make test` (bez nutnosti písať `-t`)!
        - Nastaviť `posTemplate = cmdTokens[0]`: pri vytváraní novej sandbox VM (`!exists`) pridať `posTemplate` do `spec.Use` (za prípadné `-t` položky).
        - Ak `len(cmdTokens) > 1` (napr. `microvm run dev . make test`), nastaviť `command = quoteArgs(cmdTokens[1:])`.
        - Inak ak `t.Command != nil && *t.Command != ""` (napr. `opencode` má `command: opencode`), nastaviť `command = *t.Command` (takže `microvm run agy .` spustí `agy` aj pri pripojení na už bežiacu multi-agent VM, ktorá má z globálneho configu `v.Command == "tmux ..."`).
     4. Inak ak `len(cmdTokens) > 0`: `command = quoteArgs(cmdTokens)` (bežný príkaz v gueste, napr. `microvm run . make test`).
   - Pri aplikovaní defaultného príkazu z VM kontrolovať:
     ```go
     if !explicitShell && command == "" && v.Command != "" {
         command = v.Command
     }
     ```
   - *Poznámka k merge poradiu `Command`:* Pri rozbaľovaní `Spec` sa vždy najprv rozbalia `s.Use` presety a až potom sa aplikujú vlastné polia `s` (`mergeSpec`). Takže ak má používateľ v `~/.config/microvm/config.yaml` `use: [opencode, agy]` a zároveň `command: tmux new-session -A -s main` (alebo `command: ""` pre čistý shell), jeho vlastné `command:` čisto prebije `command:` z presetov.
   - V `cmdAttach`: pridať flag `--shell` (`bool`, default `false`). Ak `!shellFlag && v.Command != ""`, spustiť `v.Command` namiesto holého shellu, aby `microvm attach` na odpojenú (`-d`) sandbox VM otvoril rovnaký `command` (napr. `tmux`) ako `microvm run`.
   - V `cmdRun`: flag `-t` / `--template` (pridať aj alias `--use`) akceptuje čiarkou oddelený zoznam (`-t opencode,agy` → `spec.Use = ["opencode", "agy"]`).
3. **Nové šablóny pre `microvm config` (`internal/config/template.go` + `cmd/microvm/main.go`):**
   - V `cmdConfig` pridať flag `-g` / `--global` (`write to ~/.config/microvm/config.yaml`, pred zápisom spraviť `os.MkdirAll(filepath.Dir(target), 0o755)`).
   - Rozdeliť generované texty v `internal/config/template.go` na 3 čisté, krátke šablóny (žiadny 30-riadkový inline Nerd-Font `.tmux.conf`, žiadne `shared: ~/work`, žiadne `ssh.keys`, žiadny otvorený port `51820/udp`!):
     - **`ProjectTemplate()`** (použije `microvm config init`):
       ```yaml
       # Project sandbox configuration (microvm run .)
       # Inherits your global ~/.config/microvm/config.yaml and stacks project tools on top.

       # packages: [build-essential, pkg-config]   # OS packages (apt/apk/dnf)
       # mise: [node@22, pnpm]                     # toolchains via mise
       # forwards: [3000:3000]                     # host:guest port forwards
       # env_file: [.env]                          # session env files
       ```
     - **`GlobalTemplate()`** (použije `microvm config init --global`):
       ```yaml
       # Personal microvm defaults (~/.config/microvm/config.yaml)
       # Applied to every `microvm run .` sandbox across your machine.
       # Inspect built-in presets with: microvm template list / microvm template show <name>

       use: [opencode, agy, git]
       packages: [ripgrep, jq, tmux]
       cpus: 4
       mem: 4G
       # command: tmux new-session -A -s main
       mounts:
         - ~/.tmux.conf:copy?
       ```
     - **`Template()`** (použije `microvm config` na stdout — kompletný, ale stručný prehľad všetkých možností do ~55 riadkov: globálne/projektové polia, `mounts` s `mode: rw|ro|copy`, `templates:` a `vms:`).
4. **Prehľadné `microvm template` CLI (`cmd/microvm/main.go`):**
   - `microvm template list`:
     - Sekcia `templates:` — všetky user templaty (`(project)`, `(global)`) + vstavané presety z `presets.yaml` (`(builtin)`), abecedne, s krátkym súhrnom (napr. `mise: [opencode], mounts: 2`).
     - Sekcia `base images:` — Containerfile obrazy (`debian`, `ubuntu`, `alpine`).
   - `microvm template show <name>` — nájde v `Loaded.FindTemplate(name)` (vrátane builtin!) a vypíše čistý YAML; ak nenájde, skúsi `templates.Resolve(name)` (Containerfile).
   - `microvm template build <name>` — postaví kompletný layer chain templatu (podporuje `from:` reťazenie aj `use:` mixiny, funguje aj pre builtin presety napr. `microvm template build opencode`).
5. **Kompletná validácia `unknownKeys` (`internal/config/config.go`):**
   - Zo `specKeys()` odstrániť mŕtve `"inline_files"` a `"files"`.
   - Do `specKeys()` pridať `"use"`, `"packages"`, `"mise"`, `"run"`, `"env"`.
   - Na top-leveli povoliť `topKnown` (`version`, `artifacts_url`, `defaults`, `templates`, `layers`, `vms`) **zjednotené so `specKeys()`** (kvôli plochému `microvm.yaml`).
   - Validovať kľúče vo vnútri `templates.<name>:` (voči `specKeys()`), `layers.<name>:`, a mapové položky v `mounts:` (povolené kľúče: `host`, `to`, `mode`, `optional`, `inline`, `keyring`, `ro`) — aby preklep ako `target:` namiesto `to:` okamžite vypísal jasný warning v `microvm check` aj pri štarte.

---

### Krok 6 — Testy, `scripts/e2e.sh` a Dokumentácia

1. **Unit testy (`internal/config/config_template_test.go` a `cmd/microvm/main_test.go`):**
   - Plochý `./microvm.yaml` (top-level `packages`, `mise`, `forwards`) sa správne zmerguje s globálnym `config.yaml` (`use: [opencode, agy]`) a vytvorí **2 oddelené `BuildSteps`** (`global` a projektový), nie jeden zlepený.
   - Vstavané presety (`opencode`, `agy`, `git`, `dev`, `dev-essentials`) sú dostupné cez `FindTemplate` bez akéhokoľvek súboru na disku a používateľský `templates.opencode` ich dokáže prebiť.
   - `use: []` na VM vyčistí zdedené globálne `use`.
   - Všetky 3 YAML formy `mise:` (`[node@22, opencode]`, `{node: "22"}`, `{use: [opencode]}`) sa naparsujú identicky.
   - `mounts:` parsovanie:
     - `~/.config/opencode:ro?` → `To == "~/.config/opencode"` (v gueste `/home/guest/.config/opencode`, NIE `/home/<hostUser>/...`!), `Mode == "ro"`, `Optional == true`.
     - `host: ~/.local/share/opencode/auth.json`, `mode: copy` (bez `to:`) → `To == "~/.local/share/opencode/auth.json"`, `Mode == "copy"`.
     - Neplatný `mode: foo` vráti chybu; neznámy kľúč `target:` v `mounts:` vygeneruje warning v `unknownKeys`.
   - Pozičné vyhodnotenie v `cmdRun`: `microvm run opencode .` (bez `-t`) rozpozná vstavaný template `opencode`, pridá ho do `spec.Use` a nastaví session `command = "opencode"`; `microvm run . make test` (kde `make` nie je template) spustí príkaz `make test` bez pridania templatu.
   - Spätná kompatibilita: config s `layers:` + `defaults: { template: debian }` (ako v `scripts/e2e.sh`) prejde bez chyby.
2. **Guest image rebuild & E2E overenie:**
   - Keďže sa upravuje `internal/image/files/init-busybox.sh` (`rm -f` pred `cp` pri každom štarte), prebuildovať guest image:
     ```bash
     go build -o microvm ./cmd/microvm
     ./scripts/build-image.sh debian guest
     ```
   - Spustiť všetky Go testy a vet:
     ```bash
     go vet ./...
     go test ./...
     ```
   - Overiť `scripts/e2e.sh ./microvm` a zero-config E2E beh:
     - V prázdnom `/tmp/zctest` **bez akéhokoľvek `microvm.yaml` a bez `~/.config/microvm/config.yaml`** spustiť `microvm run -d --name zctest opencode .` (bez `-t`!) aj `-t opencode,agy` → overiť cez `microvm exec zctest`, že `opencode` aj `agy` sú v `PATH`, `~/.config/opencode` je namountovaný RO, `~/.local/share/opencode/auth.json` má `0600` (writable copy) a `agy login --status` hlási prihlásenie (ak má host keyring token), následne `microvm stop zctest`.
     - Overiť `mode: copy` pri opakovanom štarte trvalej VM: zmeniť súbor v guestovi a zároveň zmeniť zdrojový súbor na hoste → po `microvm stop` + `microvm start` sa v guestovi objaví čerstvá, zapisovateľná kópia z hostu.
     - Overiť `microvm run shell .` pri nastavenom `command: tmux` → spustí čistý shell, nie `tmux`.
3. **Aktualizácia `README.md`:**
   - Upraviť sekcie *Quick start*, *Templates*, *Configuration* a *Layers* tak, aby ukazovali nový zjednodušený workflow (Zero-config `microvm run opencode .` → `microvm config init --global` → plochý projektový `./microvm.yaml` → `mounts` s `mode: rw|ro|copy` kde `copy` kopíruje pri každom štarte → vlastné `templates:`).

---

## Planned / Backlog (Samostatné budúce úlohy — neimplementovať v tomto kroku)

### Ďalšie vstavané YAML presety (`claude`, `codex`)

- Doplniť do `internal/config/presets.yaml` až keď budú potrebné a reálne otestované (Claude Code: `mise: [claude]`, `command: claude`, `~/.claude/skills:ro?`, `~/.claude/{settings.json,CLAUDE.md,.credentials.json}:copy?`, `~/.claude.json:copy?`; Codex: `mise: [codex]`, `command: codex`, `~/.codex/skills:ro?`, `~/.codex/{config.toml,auth.json}:copy?`).

### Egress proxy (`iron-proxy` vo VM) — credential injection bez tajomstiev v guest user priestore

- **Prečo vo VM, nie na hoste:** `iron-proxy` potrebuje viazať `:53/:80/:443`. Vo VM beží ako `root`, DNS-trick (`dns.proxy_ip: "127.0.0.1"`) funguje bez konfigurácie klienta, tajomstvá drží `root`-only tmpfs (`/run/iron-proxy`), neprivilegovaný `guest` user ich nevidí.
- **Návrh (pinned: `iron-proxy` v0.66.1, `paradigmxyz/iron-proxy`):**
  - Vstavaná vrstva `egress-proxy` (checksum-verifikovaný download `iron-proxy_0.66.1_linux_<arch>.tar.gz` do `/usr/local/bin/iron-proxy`, `openssl` v base balíkoch).
  - Config pole `egress_proxy: true` + CLI flag `run --egress-proxy`: stackne `egress-proxy` vrstvu nad posledný `topHash` z `BuildSteps` / `StackVPN`, vygeneruje `proxy.yaml` + `secrets.env` do `stateDir/egress` (`hostegress` RO 9p share, `microvm.egress=1`), v `init-busybox.sh` vygeneruje lokálnu MITM CA (`update-ca-certificates`), spustí `iron-proxy` pod `root`om a do user session podhodí len placeholdery `proxy-<VAR>` + `SSL_CERT_FILE`/`NODE_EXTRA_CA_CERTS`.

### CLI robustnosť a UX audit (re-audit 2026-12-28) — exit kódy, signály, deštruktívne operácie, ergonómia

> Toto znenie **nahrádza** predchádzajúcu auditnú sekciu tam, kde sa líši. Re-audit: statická
> kontrola `cmd/microvm/main.go` (2859 riadkov), `internal/vm`, `internal/sshcfg`,
> `internal/paths`, `internal/image`, `internal/qemu` + runtime testy čerstvo zostaveného
> binárneho súboru (`go build -o /tmp/opencode/microvm-audit ./cmd/microvm`) s presmerovaným
> `HOME`/`XDG_*` do `/tmp/opencode/audit*` — reálny domovský adresár sa nedotkol, deštruktívny
> `rm ..` sa skúšal len v izolovanom strome. `go vet ./...` a `go test ./...` prechádzajú.
> Body označené „runtime overené“ sa reprodukovali tak, ako je napísané; ostatné sú statické
> zistenia z kódu. Všetky body sú v aktuálnom kóde stále prítomné.
> Aktualizácia 2026-12-28 (P1 oprava podľa `cli-design` review): čiastočne P1-6, P2-2
> a P3-1 — pozri poznámky pri jednotlivých bodoch. Ostatné body zostávajú otvorené.

**Korektúry oproti predchádzajúcemu auditu:** (1) `ssh_config` sa pri `start` **neregeneruje**
(všetky cesty: `sshcfg.Generate` volajú len `ssh config-install`/`refresh`, `grep` — problém je
horší, nie lepší); (2) `stop ../../etc` nevracia „bez kontroly úspech“, ale chybu zalogovanú
na **stdout** a exit 0; (3) `rm ..` v izolovanom strome zmazal nielen `XDG_STATE_HOME`, ale
aj `~/.config/microvm` (cez `BootstrapDir("..")`, pozri P1-1).

**P1 — kritické logické chyby (bezpečnosť, strata dát, klamlivé exit kódy):**

- [ ] **P1-1 Path traversal cez meno VM → `RemoveAll` mimo state dir.** `validateName`
  (`main.go:2676`) sa volá len v `cmdRun:1680`; `requireVM` (`main.go:578`) ho nevolá a
  `paths.VMStateDir`/`BootstrapDir` (`internal/paths/paths.go:32,36`) sú holé `filepath.Join`
  bez kontroly. Runtime overené (izolovaný strom): `microvm rm ..` → exit 0 a zmizol celý
  `XDG_STATE_HOME` **aj** `~/.config/microvm` (`Join(…, "bootstrap", "..")` =
  `~/.config/microvm`); `stop ../../etc` a `reset ..` → exit 0. Rovnako nekontrolované
  kľúče `vms:`/`templates:` pri `Load` a mená adresárov v `loadAdhoc` (`config.go:658`).
  **Oprava:** validácia v `requireVM` + centrálna obrana v `VMStateDir`/`BootstrapDir`
  (odmietnuť `..`, `/`, prázdne, mená začínajúce `-`); validovať aj pri načítaní configu.
- [ ] **P1-2 Neúspech maskovaný ako úspech: neznámy objekt → exit 0, hláška na stdout, často
  dvakrát.** `cmdStop`/`cmdRm`/`cmdReset` (`main.go:614-673, 678-709`) chyby len zalogujú
  (`e.Logf` = `logf2` → stdout, `main.go:558`) a vrátia `nil`; `vm.removeState`
  (`engine.go:848`) nekontroluje existenciu; `vm.Reset` (`engine.go:819`) pri chýbajúcom
  overlaye ignoruje `IsNotExist` a hlási úspech; `secretDelete` (`main.go:2201`) ignoruje
  `IsNotExist` a chybu z keyringu. Runtime overené: `rm zzz`, `stop zzz`, `reset zzz`,
  `secret rm zzz` → všetky exit 0, `rm`/`reset` s dvojitou hláškou „removed“/„reset“
  (engine aj cmd). Hromadné príkazy pri parciálnom zlyhaní tiež končia exit 0.
  **Oprava:** kontrola existencie pred mazaním, hlásenie len raz na stderr, exit 1;
  hromadné príkazy počítajú zlyhania a končia exit 1 so súhrnom „k/N zlyhalo“.

  **Stav (2026-12-28, čiastočne):** `stop`/`rm` počítajú zlyhania a končia exit 1
  so súhrnom; `removeState` kontroluje existenciu (neznámy VM už nie je „removed“).
  Zostáva: `vm.Reset` pri chýbajúcom overlaye, `secretDelete` pri `IsNotExist`,
  dvojité hlásenie (engine `Logf` na stdout + cmd) — viz aj P2-1.
- [ ] **P1-3 Chýba signal handling a cleanup po úspešnom `Start`.** V kóde nie je žiadny
  `signal.Notify`. `cmdRun` (`main.go:1811-1891`) zastaví/rm-nie len pri korektnom konci
  session; zlyhanie po `Start` (`waitGuestReady` 1827, `Merge` 1837, `mergeSessionEnv` 1854)
  vráti chybu bez upratovania, vrátane nesplneného `--rm`. `cmdAttach` (2562-2589) a
  `cmdExec` (2637-2664) to robia rovnako. SIGINT/SIGTERM zabije proces pred `defer`mi →
  unikne bežiaca VM aj adhoc spec. Pri `attachConsole` (`main.go:1159`, `MakeRaw` 1167)
  pozn.: v raw móde je Ctrl-C bajt 0x03 pre guest, nie signál; externé SIGTERM však
  `defer term.Restore` nespustí → terminál ostane v raw móde. **Oprava:**
  `signal.NotifyContext(SIGINT, SIGTERM)` v `main`, signál preposlať ssh dieťaťu,
  cleanup „started-by-us“ preniesť do `defer` (aj pre `--rm` a chyby po štarte),
  terminál obnoviť aj v signal handleri.
- [ ] **P1-4 `Start` zanecháva osirelé procesy.** (a) Po `qemu.Run` s `-daemonize`
  (`engine.go:643`, `internal/qemu/qemu.go:284`) chybové cesty `WaitReady`/timeout
  (703-711) a dokonca zlyhanie `saveState` (688) vrátia chybu bez zabitia QEMU;
  `state.json` zostáva s `PID: -1` (675), príp. `PID: 0` po neúspešnom `readPidFile`/
  `findQEMUPID` (712-716) → `Running()` povie „stopped“, `ps` ukazuje bežiacu VM, `stop`
  len vyčistí súbory. (b) Chyby medzi `virtiofs.Start` (309) a `qemu.Run` (napr.
  `vpn_conf`, staging mountov, `addMount`, medzera v `shared_at_host`) nespúšťajú
  `virtiofs.Stop` — unikne daemon. (c) `stopVM` po SIGKILL zavolá `cleanup` (zmaže
  `state.json`) **pred** kontrolou `st.Running()` (798-803) → pri neúspechu ostane
  neviditeľný orphan. **Oprava:** `defer` v `Start` od `virtiofs.Start`/`qemu.Run`:
  zabiť PID z `qemu.pid` (fallback `findQEMUPID`) a odstrániť state; kontrolu
  „stále beží“ v `stopVM` robiť pred `cleanup`.
- [ ] **P1-5 `Reset`/`Rm` pokračujú v mazaní za živej VM.** `engine.go:819-831, 837-844`
  pri zlyhaní `stopVM` len zalogujú „stop failed — continuing“ a pokračujú
  (`os.Remove(disk.qcow2)`, `RemoveAll(stateDir)`). Guest píše do unlinked inode →
  tichá strata stavu. `rm --force` (`main.go:685-686`) je tichý no-op shim bez efektu.
  **Oprava:** pri zlyhaní zastavenia abort; pokračovanie len s explicitným `--force`
  preneseným do engine, po ňom re-kontrola `Running()`.
- [x] **P1-6 Deštruktívne príkazy ignorujú neznáme vlajky a preklep spustí reálnu likvidáciu.**
  `cmdPrune` (`main.go:2696-2702`) rozpoznáva len doslovné `--dry-run`/`-n`, zvyšok zahodí:
  runtime overené `prune --help` aj `prune --dryrun` (preklep) vykonajú skutočný prune.
  `cmdRm` berie `--verbose` ako meno VM (runtime overené: „VM "--verbose" removed“, exit 0).
  `rm --all`, `image prune` a `reset` nemajú `--dry-run`; `image.Prune`
  (`internal/image/image.go:334-399`) je fail-open: ak `backingChain` zlyhá
  (chýbajúce `qemu-img`, zamknutý overlay), `reachable` obsahuje len `meta.json` a
  stále referencovaný base sa môže zmazať. **Oprava:** všade `flag.FlagSet`, neznáma
  vlajka → chyba + exit 2, `--help` bez vedľajších účinkov; `--dry-run` pre `rm --all`
  a `image prune`; pri neistote `backingChain` abort. Interaktívne potvrdenie
  *nep*ridávať (SPEC: `rm` je vedome neinteraktívny) — bulk chrániť `--dry-run`.

  **Stav (2026-12-28, splnené):** `prune`, `rm`, `reset` aj `image prune` sú na
  `flag.FlagSet` (neznáma vlajka → exit 2, `--help` bez vedľajších účinkov);
  `--dry-run`/`-n` majú `rm` (vrátane `--all`), `image prune` aj `reset`;
  `image.Prune` je fail-closed — chyba `backingChain`, nečitateľný `meta.json`
  alebo chyba čítania abortuje pred akýmkoľvek mazaním (testy v
  `internal/image/image_test.go`). Pozn.: `rm --force` ako no-op shim zostáva
  témou P1-5 (prenos do engine), nie P1-6.
- [ ] **P1-7 `run` uloží neplatný spec pred validáciou a potom sa „zamkne“.** Runtime
  overené: `run -d --name badfwd -p 0:80 .`, `run -m 8G -M 2G .`, `run -t nosuch .`
  → najprv na stdout „created sandbox“, až potom chyba `Merge` (range forward,
  `mem <= max_mem`, neznámy template) — `SaveVMState` (1796) predchádza validácii.
  Ďalší `run --name …` vidí `exists`, vlajky ignoruje (1688), takže používateľ sa
  z chyby nedostane bez `rm`. `parseForward` (512) navyše nerobí range check.
  **Oprava:** validovať spec (`config.validate`/`Merge`) pred `SaveVMState`; range
  check v `parseForward`; hlásku „created sandbox“ až po úspešnom `Start`.
- [ ] **P1-8 `run -d` lže o pripravenosti a ignoruje ďalšie vlajky.** `main.go:1818-1824`
  návratovú hodnotu `waitGuestReady` zahodí a vždy vypíše „VM … running“, exit 0 —
  aj keď guest nikdy nepovedal `MICROVM_READY`. A `-d` predčasne vráti aj príkaz
  po `--`, `--rm` (tak sa nikdy neodstráni) a `-s/--console` bez varovania.
  **Oprava:** kontrolovať `waitGuestReady` (alebo definovať `-d` ako „len QMP“ a
  napísať to do helpu); kombinácie `-d` + `--rm`/`-s`/`-- cmd` buď vyhodnotiť,
  alebo explicitne odmietnuť.
- [ ] **P1-9 Preklep workspace sa ticho vytvorí (a nabootuje prázdna VM).** `engine.go:285-289`
  pri zlyhaní `Stat` zavolá `MkdirAll(vm.Shared)`. Validácia je až po kernel/image/layer
  buildoch, preto na „teplom“ cache vznikne prázdny adresár a sandbox; `--mount` na
  neexistujúci host naopak zlyhá (`addMount` 517) — nekonzistentné.
  **Oprava:** existenciu workspace overiť na vstupe `cmdRun` (adresár vytvárať len
  s explicitným opt-inom, napr. `--create`), nie v engine.

**P2 — skriptovanie/automatizácia (podmienka použitia v CI):**

- [ ] **P2-1 Diagnostika aj chyby idú na STDOUT.** `logf2` (`main.go:558`) = `fmt.Printf`;
  engine `Logf` takto tlačí „downloading…“, warningy, „created sandbox“ aj chyby
  `stop`/`rm`/`prune`/`reset`. Runtime overené: `stop zzz 2>/dev/null` — chyba zostáva
  na stdout. Výnimka: config warningy v `newEngine(true)` (571) idú správne na stderr.
  **Oprava:** diagnostika/warningy/progress → stderr; stdout len dátový výstup;
  zvážiť `--quiet`.
- [ ] **P2-2 Chyby parsera vlajiek: exit 1, help exit 1, duplicitné hlásenie.** Runtime
  overené: `run --name` aj `run --help` → exit 1, flag balík vypíše celú ~47-vlajkovú
  stenu a `main` pridá ešte „microvm: flag needs an argument: -name“ /
  „microvm: flag: help requested“. Všetky `flag.FlagSet` majú `ContinueOnError` bez
  vlastného `Usage`. **Oprava:** `flag.ErrHelp` → usage na stdout + exit 0; iné flag
  chyby → exit 2, hlásenie raz, kurátorská (nie auto-generovaná) nápoveda.

  **Stav (2026-12-28, čiastočne):** exit kódy, stdout a jednotné hlásenie sú hotové
  (`parseFlags`/`parseInterleaved`, `setUsage`); kurátorská nápoveda ešte nie —
  stále ide o usage riadok + auto-generovaný `PrintDefaults` (príklady len v `run`).
- [ ] **P2-3 Panika `logs -n -1`; `-n 0` vytlačí nič a visí.** Runtime overené:
  `logs -n -1 <vm>` → `panic: slice bounds out of range` (`main.go:1018`),
  exit 2 + goroutine dump (v `main` chýba `recover()`). `-n 0` dá `start = len(lines)`
  → prázdny tail a nekonečný follow. `followFile` (1002) nacita celý log do pamäte.
  **Oprava:** odmietnuť `-n < 1`; top-level `recover()` s ľudskou správou; follow
  od offsetu, nie celé súbory.

  **Stav (2026-12-28, čiastočne):** `-n < 1` sa odmieta usage chybou (exit 2) ešte
  pred lookupom VM — panika je preč. Zostáva: top-level `recover()`, follow od
  offsetu namiesto načítania celého súboru.
- [x] **P2-4 `check` pri chybe VM vracia exit 0.** Runtime overené: projekt s
  `cpus: 0, mem: 8G, max_mem: 2G` → `check` vypíše `bad ERROR: …` (na stdout)
  a exit 0. `cmdList`/`cmdStatus` chyby z `Merge` tiež ignorujú (`main.go:929, 960`).
  **Oprava:** ak niektorý VM zlyhá, `check` končí exit 1; ERROR/warningy na stderr.
  **Stav (2026-12-28, splnené):** `check`/`list` počítajú zlyhania `Merge` a končia
  exit 1, ERROR/warningy idú na stderr; `status` chybu `Merge` vracia namiesto
  ignorovania.
- [ ] **P2-5 `cp` nekontroluje, či VM beží, a čaká na zastaraný marker.** `cmdCP`
  (`main.go:2761`) volá `waitGuestReady` (iba číta `serial.log`) bez `Running()`:
  runtime overené — zastavená VM so starým `MICROVM_READY` v logu prejde okamžite
  a zlyhá až v `ResolveConn` („not running“); bez markeru visí plných 25 s.
  Host súbor sa nestatuje pred čakaním, `cp vm:/x vm:/y` sa interpretuje ako
  host cesta, všetky chyby `scp` končia exit 1. **Oprava:** `Running()` hneď na
  začiatku (jasné „VM not running — start it first“), stat host súboru, presne
  jedna VM referencia, exit kód `scp` propagovať.
- [ ] **P2-6 Nejednotná semantika zastavenia.** `run` po session VM zastaví (adhoc aj
  zmaže, README to sľubuje); `attach`/`exec`/`shell` po vlastnom štarte zastavenú
  VM nechajú bežať (bez cleanup). **Oprava:** jedno pravidlo pre všetky (napr.
  `attach`/`exec` flag `--stop`/`--detach`) alebo presný rozdiel zdokumentovať
  v helpi každého príkazu.
- [ ] **P2-7 Chýba strojovo čitateľný výstup.** Žiadne `--json` pre `ls`/`status`/
  `inspect`/`df`/`check`; `ls` vždy končí ľudským riadkom „enter one from anywhere…“
  (`main.go:943`). **Oprava:** `--json` pre `ls`/`status`/`df`, footer len na TTY.
- [ ] **P2-8 `logs` na zastavenej VM visí donekonečna.** Runtime overené (timeout 2 s):
  vypíše tail a pokračuje v „--- following (Ctrl-C to stop) ---“, hoci VM neběží —
  stav sa do `followFile` nepreniesie. **Oprava:** stav VM predávať do `followFile`;
  zastavená VM → varovanie „VM not running — last N lines“ + exit, alebo flag `--follow`.
- [x] **P2-9 `template show <builtin>` zlyhá, hoci `template list` ho ukazuje.** Runtime
  overené: `template show opencode` → `unknown template "opencode" (available: alpine,
  debian, ubuntu)`. Príčina: `findConfigTemplate` (`main.go:354`) hľadá len
  Project/Global, nie `BuiltinTemplates()`. **Oprava:** použiť `Loaded.FindTemplate`.
  **Stav (2026-12-28, splnené):** `template show` používa `Loaded.FindTemplate`
  (project → global → builtin), pomocná `findConfigTemplate` bola odstránená.
- [ ] **P2-10 Vlajky po pozičnom argumente sa ticho ignorujú.** Go `flag.Parse` sa
  zastaví na prvom non-flag argumente: runtime overené `config init --force`
  (hlási „already exists (use --force)“ aj keď `--force` bol zadaný); staticky
  `start <vm> --time`, `exec <vm> -w src -- cmd` (`cmdExec` 2614/2622), `gui <vm>
  --no-gpu -- app`. `template`/`layer build` navyše skenujú `--kernel` ručne:
  chýbajúca hodnota sa tichо ignoruje (runtime overené: `template build opencode
  --kernel` si stiahne „latest“), `build --kernel v name` berie `--kernel` za meno.
  `layer export` volá `Resolve` (build celej chainy) **pred** kontrolou chýbajúceho
  výstupného argumentu (868 vs. 876). **Oprava:** `parseInterleaved` všade, striktná
  arita, validácia argumentov pred akýmkoľvek side efektom.

**P3 — ergonómia CLI (nový používateľ, konzistentnosť):**

- [ ] **P3-1 Help ide na stderr aj pri explicitnej požiadavke, bez príkladov.** Runtime
  overené: `microvm help 2>/dev/null` → 0 riadkov (exit 0, 4009 B na stderr).
  `microvm help run` neexistuje; `run --help` je abecedná stena 47 vlajok.
  **Oprava:** explicitný help → stdout; pridať 2–3 reálne príklady a
  kurátorský per-command help, vlajky `run` zoskupiť (Sandbox / Resources / Network /
  Sharing / Diagnostics).

  **Stav (2026-12-28, čiastočne):** explicitný help ide na stdout (exit 0) pre všetky
  príkazy; príklady má zatiaľ len `run --help`, zoskupenie vlajok `run` a
  kurátorská per-command help zostávajú otvorené.
- [ ] **P3-2 Pozičné argumenty `run` majú 4 správania a jedno sa ticho zahadzuje.**
  `:` → mount spec; existujúci adresár → ďalší mount; známy template → preset; iný
  token → **príkaz v guest-e bez varovania** (`run . make`). Neplatný mount
  (`ParseMountString` zlyhá, napr. `x:y:zz`) sa ticho zahodí — runtime overené:
  `run --mount x:y:zz` pokračuje až k kernel downloadu. Rovnaký drop v `main.go:1620-1639`
  a 1770-1774. **Oprava:** neplatný mount = chyba; pozičný guest príkaz spúšťať
  len po `--` alebo aspoň varovať na stderr.

  **Stav (2026-12-28, čiastočne):** neplatný mount v pozičných argumentoch `run`
  je teraz chyba, nie tiché zahodenie. Zostáva DEC-1: pozičný guest príkaz
  bez `--` a varovanie na stderr.
- [ ] **P3-3 Explicitné vlajky pri existujúcom spec sú tichý no-op.** Spec sa tvorí
  len pri `!exists` (1688): `run --name x -m 8G .` pri existujúcom `x` (2G) beží
  so starým specom — vrátane pozičného workspace a `-t`/`-p`. **Oprava:** varovanie
  zoznamujúc ignorované vlajky, prípadne odporúčanie `microvm rm`/`reset` na zmenu.
- [ ] **P3-4 Generovaný `ssh_config`: zastaraný, pre nezostartované VM `Port 2200`.**
  `internal/sshcfg/sshcfg.go:33, 49-51` — komentár „rewritten on install/start“
  je nepravdivý (pri `start` sa neregeneruje, pozri korektúru vyššie). Nezostartovaná
  VM dostane `Port 2200`, od ktorého začína auto-alokácia portov (`engine.go:272`) —
  `ssh vm-x` môže trafiť inú, práve bežiacu VM (rovnaké auto-detekované kľúče,
  `UserKnownHostsFile=/dev/null`). **Oprava:** regenerovať pri úspešnom `start`/`stop`;
  pre nezostartované VM zakomentovať celý `Host` blok, nie len port.
- [ ] **P3-5 Apostrof v ceste zlomí guest shell reťazec.** `cd '<workspace>'` v
  `main.go:1329, 1972` sa neescapuje, hoci `shQuote` (1491/1998) existuje a používa
  sa pre env/argv. Cesty s medzerami sú v poriadku (argv, nie shell). **Oprava:**
  `cdTarget` aj `workdir` dávať cez `shQuote` (aj v `cmdSSH`).
- [ ] **P3-6 Externé binárky bez priateľskej kontroly (`LookPath`).** Bez hints:
  `qemu-system-x86_64` (`internal/qemu/qemu.go:296`, len „qemu launch failed“),
  `qemu-img` (`image.go`, `layer.go`, `main.go:757,880`), `ssh`/`scp`, `systemctl`
  (autostart). `du` v `df` (`main.go:2811`) chybu úplne zahodí a tlačí „-“.
  Vzorná výnimka: `waypipe` (`main.go:1404`). **Oprava:** preflight kontrola
  s návodom na inštaláciu na začiatku `Start` a pred použitím príkazu.
- [ ] **P3-7 Destruktívne/úpravné operácie bez zálohy.** `config init --force`
  prepíše `./microvm.yaml` bez `.bak`; `ssh config-install` upraví `~/.ssh/config`
  bez backupu (idempotentné cez markery, ale `config-uninstall` bez `EndMark` ticho
  odstráni len generovaný súbor a vráti úspech); `config --output f.yaml` píše
  generické `Template()` namiesto projektovej šablóny (runtime overené), hoci help
  sľubuje „implies init semantics“. **Oprava:** `.bak` pred `--force`/install,
  `--output` = projektová šablóna, uninstall overiť markery.

  **Stav (2026-12-28, čiastočne):** `config --output` píše projektovú šablónu
  ako help sľubuje. Zostáva: `.bak` pred `--force`/`ssh config-install`,
  overenie markerov pri `config-uninstall`.
- [ ] **P3-8 25 s ticha pri čakaní na `MICROVM_READY`.** `waitGuestReady`
  (`main.go:2465`) každých 100 ms prečíta celý `serial.log` (O(n²)), bez feedbacku.
  **Oprava:** heartbeat na stderr raz za 2–3 s („waiting for guest… (Ns)“), čítať
  od posledného offsetu, pri mŕtvom QEMU procesoch skončiť skôr.
- [ ] **P3-9 Menšie nekonzistentnosti.** `secret set` s prázdnym stdin uloží prázdnu
  hodnotu bez varovania a na TTY čaká na EOF bez promptu; `balloon` fallback
  `ParseInt` (`main.go:1225`) prijme `0`/`-1`, ktoré `ParseSize` odmietne → chyba
  až z QMP; guest exit 255 sa v `exec` kolabuje do 125 (rozhodnúť/dokumentovať,
  nie je jednoznačne rozlíšiteľné od chyby ssh); `status` tlačí `qmp` mapu v
  náhodnom poradí; navyše pozičné argumenty sa všade ticho ignorujú
  (`attach <vm> extra`, `image show extra` — runtime overené, `status`/`shell`/`balloon`).

  **Stav (2026-12-28, čiastočne):** `status` tlačí `qmp` mapu v zoradenom poradí,
  `balloon` odmieta `0`/`-1`, nadbytočné pozičné argumenty sú usage chybou
  (`attach`, `shell`, `balloon`, `status`, `reset`, `list`, `df`, `image show`).
  Zostáva: varovanie pri prázdnom `secret set`, kolaps guest exit 255 v `exec`,
  chyby `du` v `df`.

**Pozitívne referencie (neporušovať — audit vyhodnotil ako dobre spravené):**
exit-code mapa `exec` (125 vs. guest kód, dokumentovaná, okrem kolapsu 255 pozri P3-9);
`0700`/`0600` perms na state adresáre, sockety a secret súbory; `MICROVM_READY` gating
v `run`/`attach`/`exec` namiesto slepeho čakania na ssh; secrets výlučne zo stdin
(neuniknú do `ps`/histórie); `shQuote` pre env aj argumenty guest príkazov; jasná chyba
pre medzery v `shared_at_host` (`engine.go:582-584`); žiadne interaktívne potvrdenia,
ktoré by blokovali skriptovanie (pri `rm` je to vedomá voľba, chrániť bulk `--dry-run`).

---

# DX AUDIT — dizajn rozhrania CLI (2026-12-28, zlúčená verzia)

> Táto sekcia **nahradzuje** dve súbežne vzniknuté auditné pasáže (povrchovú aj
> „Principal DevOps") — duplicitné nálezy sú zlúčené do jedného zápisu. Metóda: statická
> kontrola kódu + runtime testy zostaveného binárneho súboru s presmerovaným
> `HOME`/`XDG_*`; ✔ označuje runtime-overené chovanie. **Opravné špecifikácie** signálov,
> prepisovania, záloh, exit kódov a preflight kontrol ostávajú v P1–P3 audite vyššie —
> táto vrstva ich len nadväzuje prostredníctvom krížových odkazov. Podľa pokynu z
> 2026-12-28 komentáre, help ani dokumentácia neodkazujú na iné nástroje —
> popísaním vlastného správania, nie paritnými odkazmi. Otvorené rozhodnutia: **DEC-1…DEC-4**.

## 1. Kill list (vyradiť / zlúčiť / premenovať)

### 1.1 Príkazy, aliasy a vlajky

| # | Prvok | Rozhodnutie | Dôvod / odkaz |
|---|-------|-------------|----------------|
| K1 | `layer` (celá skupina) ✔ | **Zlúčiť do `template`** (`template list\|show\|build\|export`); `layer` len ako skrytý alias | Config-strana už je zlúčená (`layers:` → `templates:` pri `Load`, Krok 1); CLI má dva názvy jedného mechanizmu. Dôkaz: `layer list` ukazuje inú množinu ako `template list`, hoci čítajú tú istú merge vrstvu. |
| K2 | `run --use` | **Zrušiť** (tretie meno pre rovnakú vec po `-t/--template` a pozičnom presetu) | „alias for" v helpe je signál nezrelého návrhu; tri názvy jedného konceptu. |
| K3 | `inspect` (alias `status`) | **Zrušiť**, kanonický zostáva `status` | Jeden názov = jeden význam; finálna podoba entry pointov viazne na DEC-2. |
| K4 | `image show` | Premenovať na **`image ls`**, `show` nechať ako alias po 1 release | Konzistencia s `list`/`ls`; dnes koexistujú tri dialekty jedného slovesa. |
| K5 | `snapshot save\|rm` | Premenovať na **`snapshot create\|delete`** | CLI publikum očakáva `create/list/restore/delete`. |
| K6 | `create` (alias `run -d`) | **Skryť z primárneho helpu** (presunúť do skupiny *advanced*/parita) | Aliase necháť, ale primárny obrazovkový povrch má byť minimalistický. |
| K7 | `check --project DIR` ✔ | Odstrániť z príkazu → **globálny `--project`** (C2) | Lokálny flag je dnes ignorovaný, keď sleduje pozičné argumenty; umiestnenie configu nepatrí do jedného príkazu. |
| K8 | `rm --force`, `exec -i` — mŕtve vlajky | **Spraviť funkčnými, nie zabíjať** | `--force` prenášať do engine podľa P1-5 (pokračovanie v mazaní iba s explicitným force); `exec -i` buď dostane zmysluplnú semantiku alebo hlási pri použití, že je no-op. Mŕtvy flag tvrdiaci niečo, neurobí nič. |
| K9 | Ručné parsovacie slučky (`--kernel` v `template/layer build`, vlajkové spracovanie v `prune`, `gui`) ✔ | **`flag.FlagSet` + `parseInterleaved` všade** (súčasť C2) | Zdroj tieňových bugov P1-6/P2-10: preklep `--dryrun` spustí likvidáciu, `--kernel` bez hodnoty sa ticho ignoruje, vlajky po pozičnom argumente miznú. |
| K10 | `--ts-authkey` vlajka a `ts_authkey:` v YAML | **Vyradiť — tajomstvá len do úložiska** | argv uniká do shell histórie a `ps`. Cesta: `microvm secret set` (stdin → keyring), alebo `env_file:` + holé `-e KEY` resolvené z lookupu (VM > group > global > host env — existuje už dnes). `vpn_conf` ostáva ako *cesta* v configu. |
| K11 | Globálna skratka `-v` | **Nedá sa využiť ako globálna vlajka** — `-v` je dnes v `run` obsadené ako `--vpn`; globálne verbose ponúknuť iba dlhou formou `--verbose`. Root `-v` = `version` je podľa `cli-design` (`flags.md`: `-v`/`--version`) už implementovaný a nie je s tým v konflikte — ide o root dispatch, nie globálnu vlajku subpríkazov | Kolízia skratiek; rozlíšenie v C2. |
| K12 | `-a` (`run --autostart`) vs. `-a` (`rm --all`) ✔ | Zjednotiť jednou politikou krátkych vlajiek (§2.4); dnes `-a` znamená dve rôzne veci v rôznych podmnožinách | Krátke vlajky musia byť naprieč CLI konzistentné. |

### 1.2 Config kľúče a hodnoty

| # | Prvok | Rozhodnutie | Dôvod / odkaz |
|---|-------|-------------|---------------|
| K13 | `base:` (legacy alias k `from:`) | Čítať ako kompatibilita, deprecovať (DEC-3) | Dva kľúče pre rootfs meno; kanonický je `from:` (reťazec vrstiev má širší význam). |
| K14 | `template:` v `Spec` vs. `use:` | `use:` kanonický; `template: <name>` sugar pre jediný preset ponechať len cez DEC-3 | Rovnaká kompozícia existuje dvoma cestami. |
| K15 | Obal `defaults:` (zložitý tvar) | Plochý koreň je primárny tvar; `defaults:` nechať len legacy (DEC-3) | 4-riadkový plochý config je ideálny DX (§2.3). |
| K16 | Tri formy `mise:` (sekvencia, mapa, `{use: …}`) a `ro:` bool v `mounts:` | Kanonické: sekvencia / `mode:` skratka; ostatné deprecovať (DEC-3) | Kompatibilitu rieši DEC-3; každá dodatočná forma vyžaduje vlastnú dokumentáciu. |
| K17 | `kernel.source` + `image_source` | Zlúčiť na jednu politiku `source: auto\|local\|download`; expert polia `image_url`/`kernel.url` preskupiť pod common sekciu (`artifacts:`) | Dve nezávislé kópie tej istej otázky („čo robiť pri cache miss"). |
| K18 | `restart:` kľúč | **Odstrániť zo schémy už teraz** | Parsuje sa a varuje „not supported yet", runtime ho nikde nevyužíva (`config.go:97, 932-935`). Kľúč, ktorý generuje varovanie, nie je funkcia; prípadná implementácia je samostatná úloha. |
| K19 | Expert knob-y (`machine`, `share_driver`, `shared_mode`, `shared_at_host`, `memory_mode`, `init`, `group`) | Zostať v schéme a plne fungovať, ale **zmiznúť z bežnej dokumentácie** — patria len do *Advanced* sekcie referencie | Patrí minorite; bežné rozhranie musí byť ploché a čitateľné aj bez nich. |
| K20 | vlajka `config init [--output P]` + priorita `--minimal > --global > init(+output)` | Nahradiť **`config init [--path P]`** a skrútiť varianty na minimum (§2.2) | Skrytá semantika priority; `--output` „implies init semantics", no napíše iný layout než init (P3-7 runtime potvrdzuje zlý layout). |

### 1.3 Obsah generovaných configov

| # | Prvok | Rozhodnutie |
|---|-------|-------------|
| K21 | `microvm config` (bez argumentov) ✔ | Dnes vypisuje 71-riadkovú plnú referenciu obsahujúcu konkrétne osobné presety (agentské env, keyring pomenovania, inline tmux konfig). **Po:** default výstup = krátky neutral quickstart (~15 riadkov, „uncomment what you need"); komplexná referencia patrí do `config example` (názov podľa DEC-4). |
| K22 | `--minimal` flag a `--init` ako vlajka ✔ | **Zabiliť oba:** projektová šablóna už má 8 riadkov, nič ďalej minimalizovať niet; pozícia `init` naďalej stačí na rozlíšenie variant. |
| K23 | Osobný obsah presetov (`templates.default`, inline tmux, agent keys) | **Ponechať** — vid. rozhodnutie nižšie (1.4). Mení sa len *objem* default výstupu (K21), nie *obsah* presetov. |

### 1.4 Rozuzlenia auditov (konflikt → víťazné riešenie)

| Konflikt | Rozhodnutie |
|----------|-------------|
| „Prestahovať osobný obsah z referenčného configu preč" vs. **pokyn majiteľa (2026-12-28), že `microvm` je osobný nástroj** | **Ponechať `templates.default` a implicitný fallback** (`presets.yaml:6` → opencode/agy/tmux prostredie pre `run .` bez configu; fallback v `config.go:1328-1355`). Opt-out ostáva `use: []` a prebitie vlastným `templates.default` (project > global > builtin). Predchádzajúci text „default preset musí zmiznúť" je touto sekcii rušený. |
| `rm --force` — zabíjať (mŕtvy flag) vs. P1-5 (nutno spraviť funkčným) | **P1-5 má prednosť** (K8): force doslova prepojiť s enginom a re-kontrolou `Running()` pred mazaním. |
| `check --project` — odstrániť vs. globalizovať | **Globalizovať** ako `--project` (C2), z `check` odstrániť (K7). |
| Povrch `config` — explicitné podpríkazy (`example`) vs. minimum zmien (ponechať `init [--output]`, pridať `show`) | **DEC-4** (§2.2), odporúčaná varianta B; výsledné pomenovanie konzistentné s K4 (kde `show` inde rušíme). |

## 2. Návrh ideálneho povrchu (pred → po)

### 2.1 Najčastejšie operácie

Dnešné najčastejšie scenáre sú už nízkoúderové a meniť sa nemajú:

```bash
microvm run .                  # zero-config: cwd ako sandbox (bez config súboru) ✔
microvm run -t opencode .      # preset prostredia
microvm attach <vm>            # reknexia (skriptovateľné)
microvm ssh <vm> -- CMD        # jednorazový príkaz v guestovi
```

Práca auditu teda nie je pridávať vlajky, ale (a) zúžiť vstupné cesty dovnútra VM na
jeden kanonický model (§2.2 + DEC-2) a (b) zabezpečiť, aby help a chybové hlášky
sľubovali iba to, čo reálne funguje (C2; P2-2, P3-1).

### 2.2 Rodina `config` — pred → po

**Pred (dnešné ✔):**

```bash
microvm config                     # 71 riadkov osobnej referencie na stdout
microvm config init [--output P] [--minimal] [--global] [--force]
```

**Po — odporúčaná B (explicitné podpríkazy; DEC-4):**

```bash
microvm config example             # neutral quickstart + odkaz na pokročilú referenciu
microvm config init [DIR]          # ./microvm.yaml (dnešný init)
microvm config init --global       # ~/.config/microvm/config.yaml
microvm config init --path P       # nahradzaajúce --output; prepísanie len cez --force
```

Pravidlá: prepísanie výhradne cez `--force` (s `.bak` conforme P3-7); mutácie idempotentné;
žiadne skryté priority variant. Implementačná poznámka: dnes sa vlajky za pozičným
argumentom ticho stratia (`config init DIR --global` zapíše `./microvm.yaml` — rootcause
opravuje C2).

**Po — varianta A (minimum zmien):** ponechať `config init [--global] [--force]`, zabiť
`--minimal` a `--init` vlajku (K22), `--output` premenovať na `--path`, doplniť
`config show`. Rozhoduje DEC-4.

### 2.3 `microvm.yaml` — cieľová podoba

```yaml
# ./microvm.yaml — generované `microvm config init`
# Project needs. Inherits your global config; unset fields keep built-in defaults.
packages: [build-essential, pkg-config]
mise: [node@22, pnpm]
forwards: [3000:3000]
env_file: [.env.example]
# Named multi-VM setups: add a `vms:` block — see `microvm config example`.
```

Referencia pre pokročilých (`config example`) má ukázať kompozíciu (`use:` → `packages:`
→ `mounts:` → voliteľne `vms:`) ako **jeden súvislý príbeh**, nie štyri nezávislé sekcie
plné neznámyh kľúčov.

### 2.4 Kanonický(model) vstupu, vlajky `run` a terminológia

Dnešný stav má štyri prekrývajúce sa cesty dovnútra VM (`run`, `shell`, `attach`, `exec`) +
`create` ako piatu alias, kolíziu terminológie (VM vs. sandbox aj v rámci jedného výstupu)
a 45 definovaní vlajiek pre 27 konceptov v `run` (tlačené Go `flag` abecedne).

- **Model:** `run` = vytvoriť/pripojiť; `attach` = rekonexia (tiež skriptovateľná cesta);
  `console <vm>` = sériová konzola (dnešné meno `shell`, DEC-2); `start/stop` = čisté
  lifecycle; interaktívne `ssh <vm>` = alias `attach` do 1.0.
- **Vlajky primárne:** `-n -t -d -c -m -p -e -w --mount --rm --clone`. Ostatné
  (`--base --from --init --ssh-key --ssh-user --group --max-mem --time --autostart
  `--allow-sensitive`) patria iba do `run --help`; v help sa tlačia iba **dlhé** mená
  so skratkou v zátvorke — jeden zápis na koncept.
- **Terminológia:** externá konstanta (navrhom „sandbox") v helpu, výstupoch aj chybách;
  „VM" zostáva interne. Rozhodnutie raz a vydrží.
- Akceptovateľné chyby odkazujú na ďalší krok: „VM name required" →
  „specify a sandbox name — see `microvm ls`".

### 2.5 `--help` — 10-sekundový test (mock-up)

`--help` príkazov dnes vracia **exit 1** s reťazcom „flag: help requested", ide na stderr,
`run --help` je holá abecedná stena vlajiek; root help je 60-riadkový monológ bez skupín
(✔, P2-2, P3-1). Cieľová podoba:

```
microvm — disposable QEMU microVM sandboxes

ESSENTIAL
  run [dir]        start/join a sandbox for this dir (workspace = cwd)
  ls, list         show sandboxes
  attach <vm>      reconnect to a sandbox (start if stopped)
  ssh <vm> -- CMD  run a command in the sandbox
  logs <vm>        follow the console
  rm <vm>...       delete sandbox and all its state

ADVANCED / lifecycle
  start|stop|reset|snapshot|mem|df|image|template|config|secret|gui|exec|cp|check|reset

Run 'microvm <command> --help' for details. Common flows:

  microvm run .                    # sandbox for the current project
  microvm run -t opencode .        # opencode preset environment
  microvm run -d --name ci .       # named, detached
  microvm rm ci && microvm run .   # fresh rebuild of the same name

GLOBAL FLAGS
  -q, --quiet      --verbose       --no-color
  -o, --output table|json|yaml
  --config PATH    --project DIR
  precedence: flag > MICROVM_* env > project config > global config > built-ins
```

Pravidlá: explicitná prosba o help → **stdout, exit 0** (P2-2/P3-1; never side effects);
príkazy `help <cmd>`, `completion bash|zsh|fish`, `doctor` — C5.

### 2.6 Hierarchia konfigurácie a ENV vrstva

Dnešná (overená v `config.Load` + `Merge`):

```
flag (pri create, ukladá sa iba explicitne) > adhoc spec.yaml > project microvm.yaml > global config > vstavané defaulty
```

Chýba stredná **ENV vrstva**. Cieľ (úzko škárované — nie 40 premenných mapujúcich celý Spec):

```
flag > MICROVM_* env > project > global > vstavané defaulty
MICROVM_CONFIG   — explicitná cesta k config suboru (analogicky správanie iných nástrojov)
MICROVM_CPUS / MICROVM_MEM / MICROVM_BASE / MICROVM_TEMPLATE — bežné override pri create
```

Zdokumentovať diagram priamo v hlavičke `config example` a v root `--help`.

## 3. Chýbajúce štandardy — kontrakt, ktorý DevOps CLI berie ako daný

- [ ] **C1 Strojoviteľný výstup pre všetky listing príkazy.** `-o text|json|yaml` (nie
  len `--json` — config je YAML a publikum ho očakáva symetricky) pre `ls`, `status`,
  `check`, `df`, `kernel status`, `image ls`, `template list`, `secret list`. Bez TTY na
  stdout žiadné footery/rady („enter one from anywhere…", `main.go:943`), žiadné
  „no layers defined — add a …" typy advisory výpisy, farby — až s prvým použitím farieb
  plus rešpekt `NO_COLOR`. Rozširuje P2-1/P2-7, neduplikuje ich opravu.
- [ ] **C2 Striktne parsovanie + globálne vlajky.** `--config`/`MICROVM_CONFIG`, globálny
  `--project` (K7), `-q/--quiet`, verbose **len dlho** (`--verbose`, K10), `--no-color`.
  `parseInterleaved` dnes existuje len pre `run`/`attach`/`secret` — použiť všade
  (`config`, `start`, `exec`, `gui`, `template/layer build`); neznáma vlajka → chyba +
  exit 2. P1-6/P2-10 špecifikujú opravný kód, C2 je kontrakt nad nim.
- [ ] **C3 Exit-kódová konvencia.** Konvencia 125 z `exec` rozšíriť na infra zlyhania všade;
  hromadné príkazy (`stop`, `rm`, `prune`, `image prune`) pri parciálnom zlyhaní → exit 1
  so súhrnom (3 of 5 failed) a zlyhanie loggenuté raz na stderr; exit-code tabuľku
  (0/1/2/125) uverejniť v root helpu. Základ staví na P1-2.
- [ ] **C4 `run -d --wait` + zamietanie nezmyselných kombinacií.** Dnes sa návratová
  hodnota `waitGuestReady` zahadzuje a `-d` vracia aj napriek tomu, že guest nepripravený
  (P1-8). `-d` ostáva („štart a return"); `--wait` čaká na ready marker a končí exit 1 pri
  timeoute; kombinácie `-d` + `--rm` + `-s/--console` + `-- cmd` explicitne odmietnuť.
- [ ] **C5 shell completion, `help <príkaz>`, `doctor`.** Completion generovaná z rovnakého
  deklaratívneho zdroja ako dispatch (dnešný ručný switch `main.go:44-109` — migrácia na
  Cobra, alebo generovať zo switcha, je samostatné rozhodnutie pri implementácii;
  pozn.: sekcia Cobra/Viper v `cli-design` skillu pochádza z upstream repozitára
  `qjcg/arcadia` a na `microvm` sa nevzťahuje — tu je stdlib `flag` +
  `parseInterleaved`, v `go.mod` žiadny Cobra/Viper; skill vyžaduje len
  clig.dev princípy, nie konkrétny balíček);
  `doctor` zjednotí preflight celého P3-6: KVM, `qemu-system-x86_64`, `qemu-img`,
  `ssh`/`scp`, `virtiofsd`, `waypipe`, `~/.ssh/*.pub`, stav cache — s inštalačnými hintmi.
- [ ] **C6 Moderný `cp` transport.** Legacy scp protokol (v OpenSSH 9+ depresikovaný):
  preferovať `sftp`-batch, fallback `ssh tar`; jasná chyba pri nedostupnej ceste. Nadviaže
  na P2-5 (`Running()` kontrola hneď na začiatku, stat host súboru pred čakáním,
  presná arita operandov).
- [ ] **C7 (backlog) Config deklaratívnosť.** `check --diff` zobrazí rozdiel medzi
  configom a bežiacim stavom (`spec.yaml`); prípadne `up/down`/`apply` pre `vms:` — až po
  C1/C2. Dnešná zmena `vms:` + manuálny reštart je imperatívna cesta, ktorú bežný tok
  (`attach`) len tlmí.

## 4. Rozhodnutia — implementovať až po schválení

- [ ] **DEC-1 Pozičné argumenty `run`:** ponechať viacnásobnú pozičnú mágiu ako dnes
  (mount spece, existujúce adresáre, preset tokeny — predpísané §1.1 a Krokom 5.2), alebo
  v 1.0 zjednotiť na **jedinú pozíciu** (workspace) + `-t` + `-- cmd`? Odporúčané: druhé.
  Dotýka sa aj testov Krok 6.
- [ ] **DEC-2 Pomenovanie vstupnej konzoly:** `console <vm>` (s `shell` ako skrytým
  aliasom) a interaktívny vstup zjednotiť pod `attach` (navrhované v §2.4) alebo ponechať
  dnešné pomenovanie? Blokuje finálnu podobu §2.4 a K3.
- [ ] **DEC-3 Kompatibilita config aliasov** (`base:`, `template:`, `layers:`, `defaults:`,
  mapové formy `mise:`, `ro:` v `mounts:`): ticho čítať a varovať v 0.x, zmiznúť v 1.0.
  Blokuje K13–K17.
- [ ] **DEC-4 Povrch `config`:** explicitná podpora (`example`/`init`, §2.2 varianta B) vs.
  minimum zmien (varianta A). Konzistentne s K4/K21–K23.

## 5. Zjednotné poradie implementácie

1. **P0 — bug-triedy už špecifikované v P1–P3 (predbehy goals):** `--help`/flag chyby →
  exit kódy a stdout (P2-2/P3-1), advisory footery len na TTY (P2-7), hromadné exit aggr.
  (P1-2), validácia pred `SaveVMState` (P1-7).
2. **P1 — kontrakty:** C1 (`-o json/yaml`), C2 (globálne vlajky, striktne parsovanie),
   C3 (exit kódová tabuľka), C4 (`--wait`), ENV vrstva (§2.6, implementačne spolu s C2).
3. **P2 — povrch (po DEC-1…4):** rodina `config` (K20–K23, DEC-4); K1–K12; kanonický
   model vstupu (K3/K6, §2.4, DEC-2); redukcia vlajiek `run`; K10 tajomstvá mimo argv.
4. **P3 — backlog doplnkov:** `kernel list|prune` (dnes iba `status`), `ssh key rm|list`,
   `secret ls` alias, `df -o json` ( pokryté C1), `image list` (s K4), snapshot verbá
   (s K5), C6, C7.

**Netknúť bez dôvodu (obidva audity označili za dobre spravené — zachovať):**

- exit-code mapa `exec` 125↔guest (len kolaps 255 rieši P3-9), `0700`/`0600` perms na
  state/secrets, `MICROVM_READY` gating, secrets výhradne zo stdin (ani do `ps`),
  `shQuote` na guest argv/env, chybové hlášky pri nezvládnuteľných medzerách (`shared_at_host`),
  neinteraktívny `rm` ako vedomá voľba (ochrana `--dry-run`).
- architektonické invarianty: stav v súboroch bez daemonu, qcow2 hash vrstvy s `0444`,
  rootless runtime, XDG umiestenia, `use: []` opt-out, `decodeFlat` plochý config,
  auto-detekcia `~/.ssh/*.pub`, unknown-keys = varovanie (nie chyba), **zámerné osobné
  `templates.default` prostredie** (rozhodnutie majiteľa 2026-12-28, §1.4), zero-config
  `microvm run .` bez akéhokoľvek súboru.

---

## Rozhodnutia DEC-1…4 (2026-12-28, implementované)

- **DEC-1 — Pozičné argumenty `run`: ponechaná viacnásobná pozičná mágia**
  (workspace / mount spec / známy preset token / guest príkaz). Dôvod: Kroky 1.1,
  5.2 a 6.1 ju predpisujú explicitne vrátane testov (`run opencode .`,
  `run . make test`); jednotná pozícia by zlomila zero-config tok. Neplatný mount
  je chyba, nie tiché zahodenie.
- **DEC-2 — Konzola zostáva `shell`**; `console` je pridelený alias. `attach` je
  kanonický reconnect vstup, `shell`/`console` sériová konzola — rozdiel je
  zdokumentovaný v helpe.
- **DEC-3 — Alias kompatibilita (0.x): čítať a varovať.** `base:`, `template:`,
  `layers:`, `defaults:` a mapové formy `mise:`/`ro:` sa stále čítajú
  (`template: debian` = `from: debian`); deprecation varovania: `layers:` pri
  načítaní, `ts_authkey:` v `collectWarnings`. `restart:` zo schémy odstránený
  (K18). Odstránenie aliasov ostáva na 1.0.
- **DEC-4 — Povrch `config`: varianta B.** `microvm config` = krátky quickstart,
  `config example` = plná referencia, `config init [DIR] [--global] [--path P]
  [--force]` (prepísanie s `.bak`). `--minimal`/`--init`/`--output` zrušené.
  `templates.default` a osobný obsah presetov ponechané (rozhodnutie majiteľa).

## Implementačný stav (2026-12-28, overené)

- Kroky 1–6: implementované; `make image` + `scripts/e2e.sh` = **E2E PASS**
  (boot < 2 s, snapshot/reset/layer DAG, `MICROVM_READY`).
- Živé overenie: zero-config `run -d --name zctest --wait opencode .` (auto
  `~/.ssh/*.pub`, presety v `/opt/mise/shims`), `mode: copy` re-staging pri
  restarte (v1 → guest edit → restart → v2, `0600` zachované), `cp` cez
  sftp-batch oboma smermi.
- K10: `--ts-authkey` odstránený; kľúč cez `microvm secret set TS_AUTHKEY`
  (`injectTsAuthkey`, VM > group > global). K17: spoločné `source:` (kernel +
  image), legacy polia zostávajú. C6: sftp-batch s fallbackom na scp.
  C7: `check --diff` (config vs `spec.yaml`).
