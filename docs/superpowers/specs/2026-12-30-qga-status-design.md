# Design: `microvm status` cez QEMU Guest Agent

- Dátum: 2026-12-30
- Stav: návrh, čaká na schválenie
- Rozsah: host-side príkaz `status`, QEMU `virtio-serial` chardev, balíček
  `qemu-guest-agent` v base obraze, derivácia VPN stavu z rozhraní

## Úmysel a prečo

Používateľ chce rýchly prehľad o bežiacom microVM: IP adresy, hostname,
load a stav VPN (tailscale / WireGuard / OpenConnect) — bez SSH a bez
vlastného guest agenta. QEMU Guest Agent (`qemu-ga`) už vie IP, routy,
hostname a load; VPN stav sa dá odvodiť z prítomnosti očakávaného
rozhrania + IP (+ cesta cez neho), pretože microvm pozná očakávané mená
rozhraní z konfigurácie. rx/tx počítadlá z `guest-network-get-interfaces`
poskytujú len hint o aktivite, nie dôkaz funkčnosti.

## Ciele

- `microvm status <vm> [-o text|json|yaml]` — host-only, okamžitý, VM
  nespúšťa; zastavenú VM reportuje ako `stopped`.
- VPN stav `up`/`down` + rx/tx aktivita (`active`/`idle`/`unknown`) pre
  `tailscale`, `wg`, `openconnect`, vrátane fallback detekcie rozhrania
  pri openconnect bez nakonfigurovaného `iface`.
- Žiadna zmena kernelu, žiadny vlastný guest agent, žiadny fork QEMU,
  žiadna guest-side cache. Host-side baseline súbor pre delta rx/tx.

## Neciele / anti-ciele

- **Nie** dôkaz, že VPN je *funkčná*: žiadny `BackendState`, handshake,
  peer info, server/session info. `up` znamená len rozhranie + IP
  (+ cesta, ak je dostupná). `idle` nikdy neznamená „mŕtvy“ — idle
  tunel bez keepalive vyzerá rovnako.
- **Nie** `guest-exec` zo statusu (root shell do guestu).
- **Nie** QGA zariadenie na `microvm` machine (8-slotový virtio-mmio
  rozpočet, `internal/qemu/qemu_test.go:79`).
- **Nie** zmena `microvm ls`, žiadny `inspect` alias, žiadna guest cache.
- **Nie** blokovanie bootu na qemu-ga: `MICROVM_READY` sa na ňom
  nepočíta (invariant boot < 2000 ms).

## Ochrana / overené východiská (proti kódu na `abb33bc`)

- `CONFIG_VIRTIO_CONSOLE=y` už je v `internal/kernel/kernel.fragment:11`
  → virtio-serial potrebuje nový kernel nie.
- Default machine je `q35` (`internal/config/types.go:33`); fallback
  `microvm` → `q35` sa rieši v `setupNetwork` pred `launchAndWaitQMP`
  (`engine_start.go:826-844`), takže gate `machine == "q35"` v
  `launchAndWaitQMP` je spoľahlivý.
- `qemu.BuildArgs` (`internal/qemu/qemu.go:127`) vyberá PCI vs MMIO
  variant cez `dev(mmio, pci)`. QMP socket sa vytvára v `stageMounts`
  (`engine_start.go:258`), drží vo `startWork.qmpPath`, pridáva do
  `Launch` a `State`, po boote sa chmoduje na `0600`
  (`engine_start.go:989-992`), pri stop sa odstraňuje (`engine.go:283`).
  QGA kopíruje presne tento vzorec.
- QMP klient (`internal/qemu/qmp.go`) je vzor pre QGA klienta: dial
  s retry, JSON riadky, `execute`/`arguments`. Rozdiel: QGA nemá
  greeting ani `qmp_capabilities`; odpovedá až na prvý príkaz.
- Merged `config.VM` nesie `VPN []string` (kanonický poradie),
  `Gateway *GatewaySpec` (`merge.go:551`) a `Tailscale *TailscaleSpec`.
  `GatewaySpec.Validate` vyžaduje `iface` len pre non-empty špec
  (`validate.go:93`, `gateway.go:28-51`); holé `vpn: openconnect`
  je tools-only.
- Očakávané mená: tailscale → `tailscale0` (fixne, klient),
  wg → `wg0` **len keď `VpnConf != ""`** (vtedy engine stage-uje
  `wg0.conf`, `engine_start.go:393,405`); bez `vpn_conf` bringuje
  `microvm-net-start.sh` akékoľvek `wg*.conf` zo `$WS` a interface
  sa volá podľa basename confu. Openconnect → `Gateway.Iface`
  alebo `-i` v `gatewayConnectScript` (`engine_start.go:1114`).
- `stopVM` vždy volá `cleanup()` (`engine.go:283-291`), ktorý
  maže `state.json`; adhoc VM sa na stop odstráni kompletne
  (`engine.go:182-192`). `LoadState == nil` teda znamená
  „zastavená“ aj „nikdy neštartovaná“ — `stopped` sa musí
  riešiť cez definíciu (ako `ls`), nie cez `state.json`.
- `provision.sh` inštaluje balíčky podľa PM a pri systemd povolí
  unitky (`provision.sh:327-332`); `init-busybox.sh` štartuje
  služby na pozadí pred `MICROVM_READY`. Obaja sú súčasťou
  `SRC_HASH` v `scripts/build-image.sh:170` → zmena vynúti rebuild.
- QGA príkazy: `guest-network-get-interfaces` (od 1.1, bezpečné),
  `guest-get-host-name` (od 2.10), `guest-network-get-route` (Linux
  ≥ 9.1), `guest-get-load` (≥ 10.0). `GuestNetworkInterface` vracia
  len `name`, `hardware-address`, `ip-addresses`, `statistics`
  (rx/tx bytes/packets/errs/dropped) — žiadny state/carrier.
  `guest-info` vracia `supported_commands` → podľa toho sa volajú
  voliteľné príkazy.

## Zvážené prístupy

1. **SSH-probe** (`microvm exec -- ip/tailscale/wg …`) — rýchle po
   multiplexe, ale závislé na `sshd`, per-query fork subprocessov,
   žiadny rx/tx delta bez host cache. Zamietnuté ako hlavná cesta.
2. **Vlastný guest agent cez vsock s cache** — najlepšia kontrola, ale
   vsock je dnes len GUI, headless kernel nemá `CONFIG_VSOCKETS`,
   treba kernel + zariadenie pre všetky VM + host ACL na
   `/dev/vhost-vsock`. Nadmerné pre „interface + IP + route“.
3. **Fork QEMU + vlastný príkaz v `qga/qapi-schema.json`** — upstream
   nemá plugin API, rozšírenie len patchom zdroja a vlastným buildom
   `qemu-ga` pre všetky distro. Nadmerné; upstream by tailscale/wg
   špecifické príkazy neprijal.
4. **Stock `qemu-ga` + host-side derivácia** — **vybrané**. Žiadny
   kernel/agent/fork, dotazy sú in-process (žiadna cache netreba),
   VPN stav z konfigu + rozhraní, aktivita z host baseline.

## Rozhodnuté časti

### Host: QGA transport (`internal/qemu/qga.go`, nový)

- `Dial(path, timeout)`: unix socket, retry ako `qemu.Dial` (100 ms),
  timeout 3 s. Line-based čítanie (`bufio.Reader`, jeden JSON objekt
  na riadok), ignorovanie async eventov, error → `qga error: …`.
- Prvý príkaz `guest-sync-delimited` s náhodným `int64` id (flush
  stale dát, jedna aktívna konverzácia per agent); čítačka strihne
  úvodný byte `0xFF` pred JSON. Potom `guest-info` → `supported_commands`.
- Typované metódy: `Info()`, `NetworkInterfaces()`,
  `NetworkRoutes()` (len ak podporované), `HostName()`,
  `Load()` (len ak podporované). Vráti typované structy, nie
  `map[string]any` ako QMP.

### Host: zariadenie a životný cyklus

- `qemu.Launch.QGAPath string` (validácia NUL/newline ako `QMPPath`).
  `BuildArgs` pridá, keď je `QGAPath != ""`:
  `-chardev socket,id=qga0,path=<qprop>,server=on,wait=off`,
  `-device virtio-serial-pci`, `-device virtserialport,chardev=qga0,name=org.qemu.guest_agent.0`.
  (Gate na `q35` robí volajúci, nie `BuildArgs`.)
- `startWork.qgaPath = <stateDir>/qga.sock` v `stageMounts`
  (stale súbor odstrániť). `launchAndWaitQMP`: len keď
  `machine == "q35"` → `Launch.QGAPath`, stale odstrániť,
  `State.QGAPath`, po boote `chmod 0600`.
- `vm.State.QGAPath string json:"qga_path,omitempty"`; `cleanup()`
  ho odstraňuje (ako `QMPPath`).
- **Snapshot konfigu pri boote** (nie live `Merge` pri `status`):
  `State.VPN []string`, `State.WgConf bool`, `State.OpenConnectIface string`
  sa zapíšu z merged VM v `launchAndWaitQMP`. Bežiaca VM sa
  hodnotí podľa toho, čo dostala pri štarte — editovanie konfigu
  počas behu nesmie zmeniť očakávané rozhrania. Staré
  `state.json` bez týchto polí → fallback na live `Merge`.

### Guest: balíček a štart

- `provision.sh`: `qemu-guest-agent` do `install_pkgs` na apt/apk/dnf.
- systemd vetva: `systemctl enable qemu-guest-agent` (vzorec
  `ssh`/`sshd`, `|| true`).
- `init-busybox.sh`: po štarte `sshd` a pred `MICROVM_READY`:
  ak `command -v qemu-ga`, tak na pozadí
  `qemu-ga -r -m virtio-serial -p /dev/virtio-ports/org.qemu.guest_agent.0`
  (retry-path pre prípad, že port ešte nie je pripravený).
  Nepatri do boot gatingu.

### Status derivácia (`internal/vm/status.go`, nový)

- Vstup: očakávania z boot snapshotu v `State` (inak live
  `*config.VM` z `Merge`), interfaces/routes z QGA.
- `expectedIface(kind) (name, source, candidates)`:
  - `tailscale` → `tailscale0`, `configured`.
  - `wg` s `WgConf` → `wg0`, `configured`; bez `WgConf` → všetky
    `wg*` s IP, zoradené podľa mena (`fallback`).
  - `openconnect` → `OpenConnectIface` ak nastavené (`configured`);
    inak všetky `tun*` s IP (`fallback`); inak akékoľvek rozhranie
    s IP mimo dynamicky vypočítaného množstva už nájdených
    VPN rozhraní a `{lo, eth0}` (`fallback`).
  - Kandidáti sa vždy triedia podľa mena (QGA poradie nie je
    deterministické); stav a aktivita sa počítajú z prvého
    kandidáta s IP, JSON nesie aj celý zoznam `candidates`.
  - `ocserv` (server) — nedefinuje sa VPN stav, len interfaces.
- Stav: `down` = žiadny kandidát / rozhranie chýba alebo nemá IP;
  `up` = rozhranie + IP. `route: bool` = ak je route príkaz
  dostupný, existuje cesta s `iface == rozhranie` (akákoľvek,
  nie len default).
- Kanonická IP rozhrania: prvá IPv4 z `ip-addresses`, inak prvá
  adresa (zobrazená IP aj kľúč baseline; flapping poradia
  adries nesmie resetovať delta).
- Aktivita z baseline `<stateDir>/qga-baseline.json` (0600,
  tmp+rename) — **mapa per rozhranie**:
  `{started_at, ifaces: {<name>: {ip, rx_bytes, tx_bytes, at}}}`.
  Delta len keď `Δt ≥ 5 s`, rovnaké `started_at`, rovnaká
  kanonická IP a počítadlá nerástli smerom nadol (ináč
  `unknown` + rebaseline). `rx+tx > 0` → `active`, `0` → `idle`.
  Prvý run / nové meno fallback rozhrania → `unknown`.
  Každý úspešný status obnoví baseline všetkých viditeľných
  rozhraní.
- `StatusReport`: `name`, `running`, `hostname` (ak dostupné),
  `load` (len ak podporované), `interfaces []`, `vpn []`
  v poradí snapshotu/`config.VPN`. Zastavená VM: `running: false`,
  prázdne `interfaces`, `vpn` z konfigu (len `kind`, `iface`
  ak je známe, `state: down`, `activity: unknown`).

### CLI (`cmd/microvm/cmd_status.go`, nový; registrácia v `main.go`)

- `microvm status <vm> [-o text|json|yaml]` (`addOutputFlags`,
  `outputFormat`, `printStructured` ako `ls`).
- Validácia mena. Zastavená VM sa rieši cez definíciu, nie
  `state.json` (ten `cleanup()` maže): známa je VM, ak platí
  aspoň jedno — `vmDefined`/`Merge` uspeje, `LoadState != nil`,
  alebo state dir obsahuje `disk.qcow2` (state-only, ako
  `ls -a`). Známa, ale nebežiaca → výstup `stopped`, exit 0,
  bez QGA dialu; `Merge` chyba → chyba (zlomená definícia sa
  netvára na zastavenú). Neznáma → chyba „no such VM“.
  `QGAPath == ""` (machine `microvm` alebo starý obraz) →
  jasná chyba, že VM nemá QGA zariadenie. Dial timeout
  (socket existuje, agent neodpovedá) → chyba s pokynom
  rebuild obrazu (`make image`) — prebuilt artefakty dostanú
  agenta až s ďalším artifacts release (`.github/workflows/artifacts.yml`
  buduje tie isté skripty); custom `init:` bez busybox/systemd
  hookov QGA neštartuje a je mimo rozsahu.
- Textový výstup: riadok VM (hostname, load), potom interfaces,
  potom VPN riadky `kind  iface  ip  up/down  rx/tx  activity`.

## Čo zostáva builderovi

- Presný text chýb a layout textového výstupu (podľa existujúcich
  príkazov).
- Či `guest-sync` alebo `guest-sync-delimited` (návrh: delimited
  s handlingom `0xFF`; ak sa ukáže, že čítačka to komplikuje,
  `guest-sync` je pre line-based klientov podľa dokumentácie
  postačujúci — rozhodnúť pri implementácii a zdokumentovať).
- Testy: `BuildArgs` (q35 s `QGAPath` obsahuje chardev/virtserialport;
  `QGAPath == ""` nič nepridáva; mmio budget test nezmenený),
  QGA klient proti falošnému unix-socket serveru (JSON riadky,
  sync echo, error response), derivácia tabuľkou (expected iface
  vrátane `wg` bez `vpn_conf`, fallback poradie a triedenie,
  down/up, route flag, aktivita: prvý run, active, idle, reset
  počítadiel, zmena IP, zmena `started_at`, `Δt < 5 s`, viacero
  VPN naraz, kanonická IPv4), CLI: zastavená config VM → stopped
  bez dialu, neznáma → chyba, staré `state.json` bez snapshotu
  → live `Merge`. Živé KVM E2E len keď je dostupné (skript podobný
  `scripts/e2e.sh`, nie blokujúce pre unit testy).

## Bezpečnosť

- QGA kanál je host-only (chardev socket v state dir `0700`,
  chmod `0600`); status volá len read-only príkazy. `guest-exec`
  sa zo statusu nikdy nepoužíva. Zúženie `qemu-ga` cez
  `--allow-rpcs` je mimo rozsahu (systemd unit aj busybox štart
  by museli byť konzistentné).
