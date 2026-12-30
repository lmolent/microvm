# Špecifikácia: Host-side egress politika a secret injection pre `microvm`

Stav: návrh v2 (po technickom audite), 2026-12-30.
Cieľ: priniesť do `microvm` najlepšie bezpečnostné vlastnosti z Docker Sandboxes
(`sbx`), NVIDIA OpenShell, microsandbox, BoxLite, Microsoft Quicksand a Eclipse
Enclave — bez porušenia hlavnej myšlienky `microvm`: jedna Go binárka okolo
QEMU/KVM na Linuxe, žiadny daemon, stav v súboroch, templaty + `mise`,
`microvm run .`, boot `< 2000 ms`.

---

## 1. Súčasný stav (overené v kóde)

| Vlastnosť | Dnes |
|---|---|
| Sieť | `internal/qemu/qemu.go:184` — `-netdev user,id=net0` (QEMU slirp NAT), len `hostfwd`. `10.0.2.2` aliasuje host loopback. |
| DNS | `internal/image/files/init-busybox.sh:28-48` — DHCP od slirp, fallback `10.0.2.15`, gw `10.0.2.2`, DNS `10.0.2.3`. Bez filtrácie. |
| Egress | Otvorený outbound NAT na internet. UDP, ICMP aj raw TCP nič nebráni. |
| Guest root | `internal/image/files/provision.sh:178-197` — guest user má `NOPASSWD:ALL` sudo. Akékoľvek guest-side pravidlo vie obísť. |
| Secrets | `cmd/microvm/main.go:3623` (`resolveBareSecrets`) — hodnota z keyringu/0600 súboru ide cez `-e VAR` ako **plain env premenná do guestu**. `presets.yaml` naviac kopíruje OAuth súbory (`auth.json`, `antigravity-oauth-token`) priamo do guestu. |
| `virtio-mmio` rozpočet | Default `machine: microvm` má limit **8 `virtio-mmio` slotov**; bežná VM už zaberá 6–7 slotov (`blk`, `net`, `balloon`/`virtio-mem`, `hostshare`, `hostbootstrap`, `hostpkgcache`, `hostfiles`). |
| Existujúce návrhy | **Rozpor**: `README.md:255-259` popisuje host-side `iron-proxy` (potrebuje `:53/:80/:443` / setcap), `TODO.md:101-108` in-VM `iron-proxy` so `secrets.env` cez 9p. Oba návrhy sa rušia (§3, D1). |

---

## 2. Čo sa berie od koho (a čo nie)

| Zdroj | Prevziať | Neprevziať, prečo |
|---|---|---|
| Docker `sbx` | Default-deny host proxy, interný DNS resolver, UDP/ICMP drop, credential injection mimo VM, presety `open`/`balanced`/`deny`, audit log. | Proprietárny kód, Docker účet, cloud, privátny Docker Engine (rootless `podman` je už v presete `dev`). |
| Microsoft Quicksand | **`-netdev stream` + Go userspace netstack (`pkg/tcpip`)** ako per-VM sidecar, Fake-IP (`198.18.0.0/15`), fail-closed CIDRs (vrátane IPv6/NAT64), flow limity. | Python-only packaging, QMP `savevm` checkpoint (nefunguje s `virtiofs`/`9p`, §9). |
| microsandbox | Placeholder secret + selektívny host-side TLS MITM len pre bound hosty, SNI passthrough pre ostatné, block pri pokuse o leak na nepovolenú doménu. | libkrun/Firecracker swap (strata virtio-gpu/Venus, virtio-mem, waypipe), MCP server, multi-language SDK. |
| BoxLite | `allow_net`, secret substitúcia default len do hlavičiek, per-VM CA. | Vlastný VMM, cloud Team. |
| NVIDIA OpenShell | Policy ako dáta v konfigurácii, statická verifikácia konfigurácie (`check`). | Gateway/supervisor daemon, Kubernetes, SMT prover. |
| Eclipse Enclave | Jednoduchý audit príkaz (`egress log`), bezpromptový režim agenta. | Kontajner namiesto KVM VM. |

---

## 3. Architektonické rozhodnutia (D1–D9)

- **D1 — Sieťová hranica je výlučne na hoste cez QEMU `-netdev stream`.**
  In-VM `iron-proxy` (`TODO.md`), host-side setcap `iron-proxy` (`README.md`) aj
  guest-side `nftables`+`vsock` sa **zamietajú**. Pri `egress != open` nahradí
  `qemu.go` voľbu `-netdev user,id=net0` za:
  ```text
  -netdev stream,id=net0,addr.type=unix,addr.path=<stateDir>/egress/net.sock
  ```
  (vyžaduje QEMU ≥ 7.2; `microvm` už cieli na moderné QEMU, `doctor` verziu
  overí). Na druhej strane Unix socketu beží `microvm egress-broker` — skrytý
  subpríkaz tej istej Go binárky.
  - **Nulové zmeny v jadre, base image aj `init-busybox.sh` pre P1**: žiadne
    `nftables`, žiadny guest Python forwarder, žiadny `vsock`, žiadny zásah do
    8-slotového `virtio-mmio` limitu, žiadne `/dev/vhost-vsock` oprávnenia.
  - Guest môže naďalej používať `NOPASSWD` sudo (`guest_sudo: false` ostáva len
    ako voliteľný hardening prepínač), lebo fyzicky nemá iný sieťový interfejs
    než `net0` pripojený na host broker.
  - Žiadna nová externá runtime binárka (invariant z `TODO.md` ostáva zachovaný;
    `go.mod` pribudne čisto-Go `gvisor.dev/gvisor/pkg/tcpip` a `github.com/miekg/dns`,
    `CGO_ENABLED=0`).

- **D2 — Životný cyklus brokera kopíruje `virtiofsd` (`internal/virtiofs/virtiofsd.go`).**
  `Engine.Start` v parente otvorí listening Unix socket `stateDir/egress/net.sock`
  (`0700` dir) a odovzdá jeho FD cez `cmd.ExtraFiles` (fd 3) odpútanému
  (`Setsid: true`) procesu `microvm egress-broker`.
  - Žiadny bind/listen race a žiadny background systémový daemon.
  - Broker obsluhuje jedno spojenie od QEMU; pri páde alebo zastavení QEMU
    dostane socket EOF a broker sám okamžite skončí (žiadne zombie procesy).
  - PID ide do `stateDir/egress/broker.pid`, `Stop`/cleanup ho istí rovnako
    ako `virtiofs.Stop`.

- **D3 — Fake-IP (`198.18.0.0/15`) + vstavaný DNS + L7 overenie.**
  Virtuálna podsieť ostáva `10.0.2.0/24` (guest `10.0.2.15`, gw `10.0.2.2`,
  DNS `10.0.2.3:53`), takže existujúci `init-busybox.sh` (DHCP aj static fallback)
  funguje bez úprav — s rozdielom, že `10.0.2.2` **nealiasuje** host `127.0.0.1`.
  - Všetky DNS dotazy (UDP + TCP fallback) vybavuje vstavaný resolver na
    `10.0.2.3:53`. Nepovolené domény dostanú lokálne `REFUSED` **bez**
    kontaktovania upstream DNS (ochrana proti DNS exfiltrácii).
  - Povolené domény dostanú syntetickú Fake-IP z `198.18.0.0/15` (`A` záznam,
    prázdne `AAAA`), zatiaľ čo broker navonok dialuje reálne IPv4/IPv6.
    Nepridelené adresy v `198.18.0.0/15` sa zamietnu.
  - Na každom TCP spojení broker overí: (a) mapovanie Fake-IP → doména (alebo
    explicitné CIDR pravidlo), (b) na porte 443 TLS `ClientHello` SNI (odmietne
    chýbajúce/nezhodné SNI alebo ECH pri doménovom pravidle), (c) na porte 80
    HTTP `Host` na každom requeste (odmietne `CONNECT`/malformed), (d) pri
    `net.Dialer.ControlContext` overí reálnu vyriešenú IP tesne pred `connect(2)`
    (ochrana proti DNS rebindingu / TOCTOU).

- **D4 — Fail-closed CIDRs (IPv4, IPv6 aj NAT64) a `deny` vyhráva.**
  Aj keby doména vyriešila na internú adresu, broker ju pred `connect(2)`
  zablokuje, pokiaľ neexistuje explicitné CIDR pravidlo:
  - Loopback/unspecified: `127.0.0.0/8`, `0.0.0.0/8`, `::1/128`, `::/128`,
    `::ffff:127.0.0.0/104`, `::ffff:0.0.0.0/104`.
  - Private / CGNAT / link-local / cloud IMDS: `10.0.0.0/8`, `172.16.0.0/12`,
    `192.168.0.0/16`, `100.64.0.0/10`, `169.254.0.0/16`, `168.63.129.16/32`,
    `fc00::/7`, `fe80::/10`.
  - NAT64: `64:ff9b::/96` (embedded IPv4 sa rozbalí a overí rovnakou tabuľkou).
  - Guest subnet `10.0.2.0/24` mimo `10.0.2.3:53` (DNS).
  - Pri kolízii pravidiel **`egress_deny` vždy vyhráva nad `egress_allow`**.

- **D5 — Selektívny TLS MITM: len pre domény s naviazaným secretom.**
  Domény bez záznamu v `egress_secrets` idú cez **SNI passthrough** bez
  rozbaľovania TLS (žiadny problém s `git clone`, cert pinningom ani CA store).
  TLS MITM (ephemeral per-VM CA, kľúč len v pamäti brokera) sa aktivuje iba
  pre hosty uvedené v `egress_secrets`.
  - Verejný `ca.crt` a `/etc/profile.d/microvm-egress-ca.sh` sa do guestu
    doručia cez **existujúci `hostfiles` RO 9p share** (`engine.go:439` `stage`)
    — nula nových 9p zariadení a nula extra `virtio-mmio` slotov.
  - V `init-busybox.sh` sa bez `update-ca-certificates` (< 2 ms, žiadne zápisy
    do qcow2) spojí systémový bundle + `ca.crt` do `/run/microvm-ca-bundle.crt`
    a bind-mountne cez systémový bundle (`/etc/ssl/certs/ca-certificates.crt`
    alebo `/etc/pki/tls/certs/ca-bundle.crt`). `/etc/profile.d/microvm-egress-ca.sh`
    exportuje `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`,
    `GIT_SSL_CAINFO` a `NODE_EXTRA_CA_CERTS` (pre Node/Bun/OpenCode/Python).

- **D6 — Default ostáva `open`; agent presety prejdú na `balanced` až v P1.**
  `egress:` je runtime pole ako `vpn:`/`forwards:` — merge: pointer (posledný
  vyhráva), `egress_allow`/`egress_deny` append-merge, `egress_secrets`
  map-merge (override po kľúči).
  - V P0 (model bez enforcementu) presety `opencode`/`agy` **zostávajú `open`**,
    aby `check` nikdy nehlásil ochranu, ktorá nebeží (a `Start` pre
    `egress != open` v P0 failne s jasnou chybou „not yet implemented").
  - Až v P1, po E2E overení allowlistu na reálnom workflowe, dostanú
    `opencode`/`agy` v `presets.yaml` (dáta, nie Go hardcode) `egress: balanced`.
  - Recipe builder VM (`internal/recipe/recipe.go:228`) beží pri builde mimo
    egress politiky (`open`), lebo potrebuje sťahovať distro balíky a `mise`.

- **D7 — Egress a VPN sú navzájom sa vylučujúce trust domény.**
  `egress: balanced|deny` + `vpn: != none` → `Start` aj `check` zlyhajú s jasnou
  chybou. Broker by videl tunelovanú VPN prevádzku len ako šifrovaný tok, takže
  policy by bola falošná záruka.

- **D8 — UDP/ICMP default drop, portové limity, ochrana proti DoS na hoste.**
  - Externý ICMP (`ping`) a UDP sú na hoste dropnuté. `egress_udp: true`
    povoľuje UDP len pre explicitné `egress_udp_allow: [host:port]` (bez L7
    inšpekcie, zdokumentované ako slabšie; QUIC na porte 443 je pre domény
    s L7 inšpekciou blokovaný, klienti automaticky padnú na TCP/HTTPS).
  - Holá doména v `egress_allow` (bez `:port`) povoľuje default len porty
    **`443`** (alebo `80,443` — konfigurovateľné explicitným `:port`, napr.
    `github.com:22` pre git-over-SSH), nie všetkých 65 535 portov.
  - Broker uplatňuje per-VM limity otvorených spojení (napr. 512 TCP egress,
    256 UDP, 64 DNS workerov), aby jedna VM nevyčerpala host FD limity.

- **D9 — Fail-closed.**
  Ak sa broker nespustí alebo socket chýba, QEMU sa nespustí. `egress: open`
  broker vôbec nespúšťa (nulové náklady, 100 % zachované súčasné správanie).

---

## 4. Konfiguračný model a CLI

Nové runtime polia v `Spec` (`internal/config/config.go`), rovnaká merge
sémantika ako `Forwards`/`VPN` (`mergeSpec`, riadky ~1791–1808):

```yaml
# ~/.config/microvm/config.yaml alebo ./microvm.yaml
egress: balanced                  # open | balanced | deny   (default: open)
egress_allow:                     # append-merge; bez :port = port 443 (a 80 pri http)
  - api.example.com
  - "*.example.com:443"
  - "github.com:22"               # raw TCP (Fake-IP -> IP+port, bez SNI)
  - "10.1.0.0/24:5432"            # explicitné CIDR:port (prebije private block)
egress_deny:                      # append-merge, vždy vyhráva nad allow
  - evil.example.com
egress_udp: false                 # default false
egress_udp_allow: []              # len pri egress_udp: true, tvar host:port
egress_secrets:                   # deklaratívny binding; skutočná hodnota len na hoste
  OPENAI_API_KEY: [api.openai.com]
  GITHUB_TOKEN:
    hosts: [api.github.com]
    prefix: "ghp_"                # voliteľné, ak SDK validuje prefix tokenu
    substitute: [headers]         # default [headers]; query|body len explicitne
    on_mismatch: block            # block (default) | passthrough
guest_sudo: true                  # default true; false odstráni /etc/sudoers.d/90-microvm
```

- **`balanced` baseline** je embedované YAML dáta v novom
  `internal/config/egress_presets.yaml` (ako `presets.yaml`, nie Go hardcode):
  AI providri (Anthropic, OpenAI, OpenRouter, Google/Gemini), git hosty
  (GitHub + `objects/release-assets.githubusercontent.com`, GitLab), balíčkové
  registries (npm, PyPI, Go proxy/sumdb, crates.io, `mise.jdx.dev`), Debian/
  Ubuntu/Alpine archívy, OCI registries. Zoznam je pinovaný unit testom a
  overený na reálnom `microvm run .`.
- **CLI** (Cobra):
  - `microvm run --egress <open|balanced|deny> --allow <rule> --deny <rule>` (opakovateľné)
  - `microvm egress check <vm>` — statická kontrola politiky, konfliktu s VPN a secret bindingov
  - `microvm egress log <vm> [-f] [-n N] [--denied-only] [-o json]` — číta `stateDir/egress/log.jsonl`
- **Validácia v `microvm check` / `Start`**:
  - `egress_secrets` bez `hosts` → chyba.
  - Host v `egress_secrets` **nie je povolený výslednou politikou** (po započítaní
    presetu, `egress_allow` a `egress_deny`) → chyba. *(Pozn.: `egress: deny` +
    `egress_allow: [api.openai.com]` + `egress_secrets: { OPENAI_API_KEY: [api.openai.com] }`
    je platný a odporúčaný režim.)*
  - `egress: open` + `egress_secrets` → chyba (bez brokera sa secret nedá injektovať).
  - `vpn: != none` + `egress: != open` → chyba (D7).
  - `egress_udp_allow` bez `egress_udp: true` → chyba.
  - Kľúč z `egress_secrets` dodaný ako literal `-e VAR=hodnota`, v `env_file:`
    alebo v template `env:` → chyba (ochrana pred nechceným únikom reálneho
    secretu do guestu).

---

## 5. Architektúra data-path

```
guest (akýkoľvek proces, aj root)            host (`microvm egress-broker`, unprivileged Go)
─────────────────────────────────            ──────────────────────────────────────────────
eth0 (10.0.2.15)                             gVisor netstack (10.0.2.0/24)
  ├── DNS  10.0.2.3:53 ─────┐                  ├── DNS server (miekg/dns): allow → Fake-IP (198.18.x.y)
  ├── TCP  198.18.x.y:443 ──┼─► -netdev stream ┼──                         deny  → REFUSED (no upstream)
  ├── TCP  198.18.x.y:22  ──┤   (net.sock)     ├── TCP handler:
  ├── UDP / ICMP ───────────┘                  │    ├─ policy check (Fake-IP→host / CIDR + port + deny-wins)
  └── inbound SSH/forwards ◄───────────────────┼────├─ 443 bez secretu → SNI check + TCP passthrough
                                               │    ├─ 443 so secretom → selektívny TLS MITM + substitúcia
                                               │    ├─ 80 → HTTP Host check (+ substitúcia ak povolené)
                                               │    └─ ControlContext: fail-closed IPv4/IPv6/NAT64 check
                                               ├── UDP/ICMP: drop (alebo explicitný egress_udp_allow)
                                               ├── Ingress listeners: hostfwd (SSH :22 + forwards:)
                                               └── Audit log: stateDir/egress/log.jsonl (0600)
```

- **Host súbory** (`stateDir/egress/`, `0700`):
  - `net.sock` — QEMU stream socket (pre-bound v `Engine.Start`).
  - `policy.json` (`0600`) — serializovaná výsledná politika bez secret hodnôt.
  - `broker.pid`, `broker.log` (`0600`).
  - `log.jsonl` (`0600`) — štruktúrovaný audit:
    `{ts, vm, action: "allow"|"deny"|"secret_injected"|"secret_leak_blocked", proto, host, port, ip, reason}`.
    Nikdy neobsahuje skutočné hodnoty secretov ani placeholdery.
- **Odovzdanie secretov brokeru**: `Engine.Start` vyrieši hodnoty cez
  `secretLookup` (VM → group → global → host env) a podá ich brokeru cez
  **anonymous pipe FD** (`ExtraFiles`, nie na disk a nie do argv/env), pričom
  vygeneruje náhodné placeholdery a ich mapu `{VAR: placeholder}` uloží do
  `stateDir/egress/placeholders.json` (`0600`, len placeholdery, nie tajomstvá)
  pre `run`/`exec`/`shell`/`attach`.
- **Port forwards / SSH**: pri `egress != open` obsluhuje `hostfwd` (vrátane
  SSH portu `127.0.0.1:<sshPort> -> 10.0.2.15:22`) priamo broker na netstacku.
  `ssh`, `exec`, `attach`, `cp` a `gui` (waypipe cez vsock pri `gui: true`)
  fungujú bez zmeny.

---

## 6. Secret injection a hranice garancie (P2)

- **Automatické injektovanie placeholderov**: každý kľúč deklarovaný v
  `egress_secrets` sa pri `run`/`exec`/`shell`/`attach` automaticky vloží do
  session env (bez nutnosti písať `-e VAR` na CLI).
- **Nepredvídateľný per-VM placeholder**: namiesto statického `proxy-<VAR>` sa
  pri každom `Start` vygeneruje náhodný token
  `<prefix>microvm_ph_<128-bit-hex>` (napr. `sk-microvm_ph_9f3a...`). Predchádza
  náhodným kolíziám v texte a uspokojí klientske SDK validujúce prefix.
- **Pravidlá substitúcie**:
  1. TLS identity (MITM SNI + HTTP `Host`/`:authority`) zodpovedá jednému z
     `hosts` daného secretu.
  2. Cieľová IP prešla D4 kontrolou.
  3. Placeholder sa nachádza v povolenej časti requestu (default: len HTTP
     hlavičky vrátane Basic auth; `query` a `body` len pri explicitnom opt-in).
- **Ochrana proti exfiltrácii placeholderu**: ak broker zachytí placeholder v
  requeste na doménu, pre ktorú daný secret **nie je** povolený (napr. iná
  povolená doména v `balanced`), pri defaultnom `on_mismatch: block` spojenie
  zablokuje a zapíše `secret_leak_blocked` do `log.jsonl`.
- **Explicitne priznané limity (bez falošného pocitu bezpečia)**:
  - Povolený endpoint prijíma skutočný secret a mohol by ho reflektovať —
    `hosts` udržiavať úzke.
  - **Súborové OAuth tokeny v `presets.yaml`** (`~/.local/share/opencode/auth.json`,
    `keyring: gemini/antigravity-unified` → `antigravity-oauth-token`, prípadne
    budúce `.credentials.json`) ostávajú v P2 ako kopírované súbory v gueste;
    `egress_secrets` v P2 chráni env API kľúče. Nahradenie OAuth tokenov
    placeholderom/host-side refreshom je samostatná budúca fáza (P4).

---

## 7. Fázy implementácie

| Fáza | Obsah | Dotknuté súbory |
|---|---|---|
| **P0 — model & validácia** | `egress*` + `guest_sudo` polia v `Spec`/`VM`, merge, validácia (§4), `egress_presets.yaml`, `guest_sudo: false` v `init-busybox.sh`, `microvm egress check`, CLI flagy. `Start` pri `egress != open` zatiaľ vracia chybu „not implemented". Presety ostávajú `open`. | `internal/config/*`, `internal/image/files/init-busybox.sh`, `cmd/microvm/main.go` |
| **P1 — host netstack broker** | `internal/egress/` (gVisor `pkg/tcpip` + `miekg/dns`, `-netdev stream`, pre-bound FD štart ako `virtiofsd`, Fake-IP, DNS/SNI/HTTP Host policy, IPv4/IPv6/NAT64 fail-closed, UDP/ICMP drop, flow limity, `hostfwd` pre SSH + forwards, audit `log.jsonl`), `egress log`, `doctor` kontrola QEMU ≥ 7.2. Po E2E overení prepnúť `opencode`/`agy` v `presets.yaml` na `egress: balanced`. | `internal/egress/`, `internal/qemu/qemu.go`, `internal/vm/engine.go`, `internal/paths/paths.go`, `internal/config/presets.yaml`, `cmd/microvm/main.go`, `go.mod` |
| **P2 — selektívny MITM + secrets** | Per-VM ephemeral CA v pamäti brokera, doručenie `ca.crt` + `/etc/profile.d/microvm-egress-ca.sh` cez `hostfiles`, `< 2 ms` bind-mount CA bundlu v `init-busybox.sh`, pipe FD pre secret hodnoty, náhodné placeholdery v session env, substitúcia v hlavičkách, `on_mismatch: block`. | `internal/egress/`, `internal/vm/engine.go`, `internal/image/files/init-busybox.sh`, `cmd/microvm/main.go` |
| **P3 — hardening & UX** | Korporátny upstream proxy (`HTTP_PROXY`/`HTTPS_PROXY` na hoste), systemd guests (`provision.sh`), `microvm egress status` (živé počty flowov/denies), nové presety `claude`/`codex` (až po reálnom teste), `egress_udp_allow`. | `internal/egress/`, `internal/image/files/provision.sh`, `internal/config/presets.yaml`, `cmd/microvm/main.go` |
| **P4 — (budúce, voliteľné)** | File-based OAuth token proxy / host-side refresh pre `opencode`/`agy` (`auth.json`, `antigravity-oauth-token`), aby ani OAuth session tokeny nemuseli vstúpiť do VM. | `internal/egress/`, `internal/config/presets.yaml` |

---

## 8. Testy a akceptačné kritériá

- **Unit**:
  - Merge pravidlá (`egress` pointer, `egress_allow`/`egress_deny` append,
    `egress_secrets` map-merge, `use: []` opt-out).
  - Wildcard/CIDR/port matching, `deny` vyhráva, IPv4/IPv6/NAT64 fail-closed.
  - Validácia z §4 (vrátane povolenej kombinácie `egress: deny` + `egress_allow`
    + `egress_secrets`, zamietnutého `egress: open` + `egress_secrets` a VPN + egress).
  - DNS policy (zakázaná doména → `REFUSED` bez upstream volania), Fake-IP
    alokácia a kolízie.
  - Placeholder substitúcia: hlavička áno, query/body default nie; `on_mismatch: block`
    pri pokuse o odoslanie placeholderu na iný povolený host.
- **E2E** (`scripts/e2e.sh` na KVM):
  - `egress: deny` → DNS `REFUSED` pre `example.com`, priamy TCP na IP blokovaný,
    `10.0.2.2` nedosiahne host loopback, UDP/ICMP drop, `ssh`/`exec` funguje.
  - `egress: balanced` → `api.openai.com:443` povolený, neznámy host blokovaný;
    `sudo` v gueste nedokáže policy obísť; `git clone` cez HTTPS prechádza bez MITM.
  - P2 secret injection: skutočný secret nie je v `env` ani nikde v gueste;
    testovací HTTPS server (povolený len v test configu) dostane skutočný secret
    v `Authorization` hlavičke; druhý povolený server dostane `block` a
    `log.jsonl` zaznamená `secret_leak_blocked`.
  - Node/Python/curl v gueste akceptujú MITM CA na bound hoste bez chýb.
  - Boot čas s `egress: balanced` + P2 CA ostáva `< 2000 ms`.
  - Zabitie QEMU (`SIGKILL`) spôsobí ukončenie `microvm egress-broker` do 1 s.
- **Regresia**: `egress: open` generuje identický QEMU príkaz a 0 extra procesov
  oproti dnešku.

---

## 9. Explicitne odmietnuté (a prečo)

- Guest-side `nftables` + `vsock` + `microvm-egressd.py` — bez vypnutia
  slirpu triviálny bypass cez `sudo`; vyžaduje rebuild imagov a jadra; naráža
  na limit 8 `virtio-mmio` slotov a oprávnenia `/dev/vhost-vsock`.
- Externá binárka `iron-proxy` — nevie raw TCP (SSH/DB) bez Fake-IP a
  porušuje invariant „žiadna nová externá runtime závislosť".
- Memory snapshot cez QMP `savevm`/`loadvm` — QEMU blokuje `savevm` pre
  VM s `virtiofs` (`vhost-user-fs`), `9p` aj `vhost-vsock`, ktoré používa každá
  `microvm` VM. Existujúce offline disk snapshoty (`qemu-img snapshot`) ostávajú.
- libkrun / Firecracker / Cloud Hypervisor — strata QEMU funkcií
  (virtio-gpu/Venus, virtio-mem hotplug, `q35`, waypipe).
- macOS / Windows, Kubernetes/gateway, embeddable SDK/MCP, Docker Engine vnútri
  — mimo core scope (Linux KVM, jeden host, žiadny daemon, rootless `podman`
  už existuje).

---

## 10. Upratanie po implementácii

- `TODO.md:101-108`: nahradiť položku „Egress proxy (`iron-proxy`) vo VM"
  odkazom na túto špecifikáciu.
- `README.md:255-259`: prepísať poznámku o `iron-proxy` na host-side
  `egress:` broker a `egress_secrets`.
- Invarianty z `TODO.md:151-161` („Netknúť bez dôvodu") ostávajú všetky
  zachované: žiadny daemon, externé runtime závislosti len `qemu-system-x86_64`
  + `qemu-img` (+ voliteľné `virtiofsd`), boot `< 2000 ms`, nemenné `0444`
  Merkle-hashované `qcow2` vrstvy, žiadny Go hardcode pre konkrétnych agentov
  (len `presets.yaml` + `egress_presets.yaml`), XDG umiestenia, `use: []` opt-out.
