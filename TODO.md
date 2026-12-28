# TODO — otvorený backlog microvm

> Upratane 2026-12-28 po overení proti aktuálnemu pracovnému stromu
> (vrátane opráv z code review: 2 Critical, 9 Important, 12 Minor).
> Implementačná špecifikácia Krokov 1–6 a DX audit sú odstránené —
> Kroky 1–6 aj DEC-1…DEC-4 sú implementované (zhrnutie v sekcii
> „Hotové“ nižšie). Tento súbor obsahuje len **otvorené** položky.
> Žiadna položka nižšie nie je hotová; „zostáva“ znamená presne to,
> čo treba ešte spraviť.

## 1. Otvorené P položky (CLI robustnosť)

### P2-2 / P3-1 — kurátorská help (zostáva)
Help ide na stdout, exit 0; flag chyby exit 2, jednotné hlásenie.
Kurátorská help (popis + príklad) je už pridaná všetkým príkazom
vrátane subpríkazov. Zostáva len: zoskupenie vlajok v PrintDefaults
pre FlagSet príkazy okrem `run` (stdlib Go `flag` tlačí abecedne).

### P2-6 — semantika zastavenia
`attach` dokumentuje „leaves it running after the session“, `run`
zastaví/rm-nie. Zostáva: `exec` a `shell` to nedokumentujú; nikde
žiadny `--stop`/`--detach` flag. Buď jedno pravidlo pre všetky, alebo
presný rozdiel v helpi každého príkazu.

### P2-10 / C2 — `parseInterleaved` nie všade
`--verbose` už zobrazuje config varovania; `--no-color` je prijatá
ako no-op (microvm farby nevyrába). `snapshot`, `balloon` a `doctor`
teraz používajú `parseInterleaved` (neznáma vlajka → exit 2);
`kernel`/`image` subpríkazy tiež. Zostáva len `ssh` (subpríkazy +
`--` oddelovač vyžadujú vlastné spracovanie).

### P3-2 — pozičný guest príkaz bez `--`
Neplatný mount v pozičných argumentoch je už chyba. Zostáva (DEC-1):
pozičný guest príkaz bez `--` (`run . make`) sa prijíma ticho, bez
varovania na stderr.

### P3-3 — ignorované vlajky pri existujúcom spec
Varovanie zo zoznamom ignorovaných vlajiek teraz padá aj pre
zastavený existujúci VM. Zostáva len: pozičný workspace nie je
v `flagSet`, takže sa v warning zozname neobjaví.

### P3-4 — regenerácia `ssh_config`
Generuje sa pri `start`/`stop`, nezostartované VM majú celý `Host`
blok zakomentovaný. Zostáva: štartové cesty `run`/`attach`/`shell`/
`exec` ssh_config neregenerujú.

### P3-6 — preflight externých binárkov
Preflight pre `qemu-system-x86_64`/`qemu-img` v `Start`, `doctor`
(KVM, qemu, ssh/scp, virtiofsd, waypipe), kontroly v `cp`/`df`/`gui`.
Zostáva: `qemu-img` v `image prune`/`template export`, `ssh`/`scp`
v session, `systemctl` pri autostarte.

### P3-9 — zvyšky
Hotové: varovanie pri prázdnom `secret set`, `balloon` odmieta `0`/`-1`,
zoradená `qmp` mapa v `status`, nadbytočné pozičné argumenty = usage
chyba, guest exit 255 → 125 zdokumentované, `df` vracia chyby `du`
(namiesto tichého `-`). Zostáva: `secret set` na TTY čaká na EOF bez promptu.

## 2. Otvorené K položky (kill list)

- **K2 — konflikt: `run --use`.** Kill list hovorí zrušiť ho (tretie
  meno pre `--template`), ale Step 5.2 ho predpisuje a code review ho
  pridal ako alias. Rozhodnúť: ponechať (Step 5.2) alebo odstrániť
  (K2) — aktuálny kód ho má.
- **K3 — `inspect` alias `status`.** DEC-2 je hotové (`shell` kanonický,
  `console` alias), `inspect` alias ešte ostáva.
- **K8 — `exec -i`.** `rm --force` je už funkčný (prenášaný do enginu);
  `exec -i` je zdokumentovaný no-op („ssh keeps stdin open by default“).
- **K10 — YAML `ts_authkey:`.** Vlajka `--ts-authkey` je odstránená
  (secrets cez `microvm secret set TS_AUTHKEY`), ale YAML kľúč sa
  stále číta a používa, len s deprecation varovaním.
- **K13–K17 / DEC-3 — deprecation varovania a `artifacts:`.**
  Aliasy (`base:`, `template:`, `layers:`, `defaults:`, mapové formy
  `mise:`, `ro:` v `mounts:`) sa čítajú; varovania existujú len pre
  `layers:` a `ts_authkey:`. Chýbajú varovania pre ostatné aliasy;
  spoločné `source:` existuje, ale regrouping `image_url`/`kernel.url`
  pod `artifacts:` nie. `restart:` je už odstránený (K18 hotové).
- **K19 — README.** Expert knob-y (`machine`, `memory_mode`,
  `share_driver`, `shared_mode`, `init`, `group`) fungujú, ale README
  ich dokumentuje v hlavných sekciách namiesto Advanced-only referencie.

## 3. Otvorené C položky (kontrakty)

- **C1 — `-o text|json|yaml`** existuje pre všetky listing príkazy
  (`ls`, `status`, `check`, `df`, `kernel`, `image ls`,
  `template list`, `secret list`). Hotové.
- **C2** — pozri P2-10 (zostáva len `ssh`).
- **C3 — exit kódy.** Tabuľka v root helpi, bulk agregácia
  `stop`/`rm`/`prune`, `image.Prune` vracia chyby mazania. Zostáva:
  125 je len `exec`-only (infra zlyhania inde exit 1).
- **C7 — `check --diff`.** Existuje, ale text-only a porovnáva len
  `cpus`/`mem`/`base`/`from`/`use` proti adhoc `spec.yaml`; žiadne
  `up`/`down`/`apply`.

## 4. Backlog (funkcie, nie opravy)

- **Presety `claude` / `codex`** v `presets.yaml` — len keď budú
  potrebné a reálne otestované (`mise: [claude]`, `command: claude`,
  `~/.claude/skills:ro?`, `~/.claude/{settings.json,CLAUDE.md,.credentials.json}:copy?`,
  `~/.claude.json:copy?`; Codex analogicky `~/.codex/{config.toml,auth.json}:copy?`).
- **Egress proxy (`iron-proxy`) vo VM** — pinned v0.66.1
  (`paradigmxyz/iron-proxy`): vstavaná vrstva `egress-proxy`
  (checksum download do `/usr/local/bin/iron-proxy`), `egress_proxy: true`
  + `run --egress-proxy`, `proxy.yaml`/`secrets.env` v `stateDir/egress`
  (`hostegress` RO 9p share, `microvm.egress=1`), MITM CA + `iron-proxy`
  pod rootom, do session len placeholdery `proxy-<VAR>`.
  Pozn.: README (208–211) iron-proxy popisuje host-side — to je v
  rozpore s týmto návrhom (vo VM), treba sjednotiť.

## Hotové (zhrnutie, detaily v git histórii / kóde)

- **Kroky 1–6** — zjednotený `Spec`, plochý `microvm.yaml`, `layers:` →
  `templates:`, `mounts:` `rw|ro|copy`, `presets.yaml` (project → global
  → builtin), `BuildSteps` + `topHash` stacking, zero-config
  `run .` / `run opencode .` / `run agy .`, `template list|show|build|export`,
  testy + `scripts/e2e.sh`. (Živé E2E na KVM sa v tomto audite
  nedalo overiť — podľa predchádzajúceho stavu E2E PASS.)
- **DEC-1…DEC-4** — pozičná mágia `run` ponechaná; `shell` kanonický,
  `console` alias; aliasy sa čítajú s varovaním v 0.x; `config`
  varianta B (quickstart / `example` / `init [--global] [--path] [--force]`).
- **P1** — P1-1 (ValidName + `safeSegment` + validácia v `requireVM`/`cmdRm`),
  P1-2 (existencia, agregácia zlyhaní, stderr), P1-4 (defer cleanup
  virtiofsd/QEMU, `Running()` pred `cleanup` v `stopVM`), P1-6
  (FlagSet všade, `--dry-run`, fail-closed `image.Prune`), P1-7
  (validácia pred `SaveVMState`, range check forwardov), P1-8
  (`run -d --wait`, zamietnutie nezmyselných kombinácií), P1-9
  (`--create` opt-in, `Start` preflight).
- **P2** — P2-1 (logf2 → stderr, `--quiet`), P2-3 (`-n < 1` odmietnuté,
  top-level `recover()`, offset follow), P2-4 (`check`/`list` exit 1),
  P2-5 (`cp`: `Running()`, stat, arita, propagácia exit kódov),
  P2-7 (`-o` + TTY-only footer), P2-8 (zastavená VM: tail + varovanie),
  P2-9 (`template show` cez `FindTemplate`).
- **P3** — P3-5 (`shQuote` pre `cd`), P3-7 (`.bak`, backup
  `ssh config-install`, overenie markerov pri uninstall, `--path`).
- **K** — K1 (`layer` = skrytý alias `template`), K4 (`image ls`),
  K5 (`snapshot create|delete`), K6 (`create` skrytý), K7 (globálny
  `--project`), K9 (FlagSet + `parseInterleaved` všade okrem P2-10),
  K11/K12 (skratky), K18 (`restart:` odstránený), K20–K23
  (`config init --path`, quickstart, osobné presety ponechané).
- **C** — C4 (`run -d --wait`), C5 (`completion`, `help <cmd>`,
  `doctor`), C6 (`cp` cez sftp-batch s fallbackom na scp).
- **Code review (2026-12-28)** — 2 Critical (`artifacts_url` tag,
  runtime polia cez `use:`/`from:`), 9 Important (`default` fallback,
  `layer` alias, `check -o json`, flat-config chyby, checksum
  fail-closed, symlink `copy` mounty, shared-dir preflight, `run --use`,
  `cmdRm` validácia), 12 Minor (layer hash, mixed `mise`, quoting
  `buildScript`, env kľúče, `prune` exit, `cmdRun` guard, kernel
  verzia, `image_url` fallback, keyring tieňovanie, GUI `-gui`,
  komentár `template.go`).

## Netknúť bez dôvodu

- Dizajnové invarianty: žiadny daemon (stav v súboroch), runtime
  závislosti len `qemu-system-x86_64` + `qemu-img` (+ voliteľné
  rootless `virtiofsd`), boot < 2000 ms, nemenné `0444` Merkle-hashované
  `qcow2` vrstvy, žiadny Go hardcode pre konkrétnych agentov
  (len `presets.yaml`), XDG umiestenia, `use: []` opt-out.
- Dobre spravené (audity): exit-code mapa `exec` (125), `0700`/`0600`
  perms, `MICROVM_READY` gating, secrets výlučne zo stdin, `shQuote`
  pre guest argv/env, neinteraktívny `rm` (bulk chrániť `--dry-run`),
  zámerné osobné `templates.default`, zero-config `microvm run .`.
