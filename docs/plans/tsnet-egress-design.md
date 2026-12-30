# Design: tsnet egress routing (issue #17)

Status: návrh — implementácia blokovaná na živom Headscale serveri
a `<gateway VM name>` microVM. Nič z tohto sa nedá reálne overiť bez nich.

## Cieľ

Dev VM pripojí broker cez `tailscale.com/tsnet` (userspace) na
serverové `<gateway VM name>` microVM a vybrané domény/CIDRy smeruje cez
SOCKS5 `<gateway VM name>:1080`, zvyšok priamo cez host dialer.

## Návrh

1. **Config**: `tailscale.login_server` (už existuje, #12) +
   `egress_routes: [{match: "corp.example.com", via: "headscale:gw-att"}]`
   a `via: headscale:<gateway VM name>` na VM. Ak VM nemá `via`, tsnet sa
   vôbec nespúšťa (nulové náklady).
2. **Broker**: pri štarte (paralelne s QEMU) otvorí tsnet `Server`
   v `stateDir/egress/tsnet`, `TS_AUTHKEY` cez pipe FD z
   `internal/secrets` (nikdy argv). Dialer rozhodne podľa
   `egress_routes`: match -> SOCKS5 dial cez tsnet na
   `<gateway VM name>:1080` (ATYP=0x03, remote DNS), inak host dialer
   (CheckIP fail-closed zostáva).
3. **2FA watchdog**: pred session ping `<gateway VM name>:1081/health`
   (iface, PID, DNS); pri neúspechu upozorniť (`microvm gw login
   <klient>`, `--auto-login` spustí interaktívne prihlásenie).
4. **Presety** `claude`/`codex` s `egress: balanced` — len po reálnom
   teste s reálnymi nástrojmi (mise + auth mounty).

## Overenie (vyžaduje KVM host s Headscale)

- `microvm run .` s `via: headscale:gw-att` -> `curl corp.example.com`
  prechádza cez `gw-att:1080`, `curl api.openai.com` priamo.
- `microvm egress log` ukazuje `via=tsnet` pre routované toky.
- Po páde 2FA na serveri: `microvm run` varuje a ponúkne `gw login`.
