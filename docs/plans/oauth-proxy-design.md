# Design: host-side OAuth token broker (issue #18, P4)

Status: návrh — implementácia blokovaná na overení auth toku
opencode/agy TUI (token refresh, lokálny auth stav). Neimplementovať
naslepo; OAuth súbory v gueste zatiaľ ostávajú (bezpečnostná poznámka
v `microvm-egress-spec.md` §6).

## Cieľ

Guest drží len syntetický token; host broker refreshuje OAuth tokeny
(`~/.local/share/opencode/auth.json`, `antigravity-oauth-token`) a
vstrekuje skutočné hodnoty host-side (rovnaký MITM mechanizmus ako
`egress_secrets`, ale pre súborové tokeny).

## Návrh

1. **Proxy súborov**: broker (alebo `microvm secret` backend) drží
   refresh token v `internal/secrets`; guest dostane placeholder
   súbor s rovnakou JSON štruktúrou, kde `access_token` je
   placeholder. Presety prestanú kopírovať reálne `auth.json` /
   `antigravity-oauth-token` do guestu.
2. **Refresh**: broker obnoví access token cez token endpoint
   (OAuth2 refresh grant), cacheuje ho v pamäti, nikdy nezapisuje
   do guestu.
3. **Injektovanie**: pri HTTPS spojení na OAuth API domény MITM
   nahradí placeholder skutočným tokenom v `Authorization` hlavičke
   (rovnaké pravidlá ako `SubstituteHeaders`).
4. **TUI kompatibilita**: overiť, že opencode/agy akceptujú
   placeholder ako "platný" token (formát/prefix) a nehrozia
   refresh pokusy z guestu (guest nemá refresh token).

## Overenie (vyžaduje reálne účty)

- `microvm run .` (opencode) prihlásený cez host refresh, žiadny
  reálny token v `env` ani v guest súborovom systéme.
- Expiry access tokenu -> broker obnoví, agent naďalej funguje.
- `microvm egress log` zaznamená `secret_injected` pre OAuth API.
