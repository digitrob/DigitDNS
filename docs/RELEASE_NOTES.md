# DigitDNS v5.13.6 — AmneziaWG 3.x egress and a relay-aware Domains list

A feature release. Egress can now leave through AmneziaWG, imported from the link the Amnezia app already produces, and the Domains table answers the question an operator asks first: what actually exits through this relay?

## AmneziaWG 3.x, imported from a link

The WireGuard egress now runs on AmneziaWG's Go implementation, so a stored configuration may carry the whole 3.x parameter set: `Jc`, `Jmin`/`Jmax`, `S1`–`S4`, `H1`–`H4`, `I1`–`I5`, header protection, content padding, random trailers, cookie suppression and the AWG timings. A plain WireGuard configuration is unchanged — with no AWG fields the device behaves exactly like upstream WireGuard — and an existing egress keeps working without an edit.

The egress form accepts the client `vpn://` link the Amnezia app exports. The hub:

- decodes the Qt envelope (base64url + a four-byte length + zlib),
- picks the AmneziaWG/WireGuard container,
- prefers the verbatim INI and fills the DNS tokens (`$PRIMARY_DNS`, `$SECONDARY_DNS`) and the client private key when the export leaves them as placeholders,
- rebuilds the INI from the structured fields when a container has no `config` block,
- rejects a server-installation link (`api_endpoint`/`api_key`) with an explanation instead of storing it.

The raw link is not stored: the server converts it to the INI at save time and keeps only that, encrypted like every other egress secret. The standalone AmneziaWG app's plain base64 INI and a pasted INI both continue to work.

## WireGuard health that means something

Three related fixes:

- **The default MTU is 1280.** A config without an `MTU` line used to get 1420, which some paths do not carry once WireGuard's overhead is added. The symptom is distinctive: the handshake and small requests pass, then full TLS records vanish and services hang. A config that knows its path can still ask for more.
- **The health probe completes a TLS handshake.** A bare TCP connect proved only that the peer answered a SYN, so a path that drops full-size packets still reported `online`. Health now means bytes flow in both directions.
- **The egress card shows the peer's `host:port`**, derived from the stored config, in the same place a SOCKS5 egress shows its address.

## A Domains list you can audit by relay

Both the panel and the Android app can now filter by the relay a domain effectively exits through: a per-domain override wins, then a service default, otherwise This Server. The filter shows a count per relay, country flags, offline markers, and a `No Relay` entry for blocked and direct rows.

- The panel's control sits in the status-chip row, not beside the search field.
- `Sort → Relay (grouped)` orders This Server first, named relays next, and blocked/direct last.
- **View domains** on an agent or egress card opens the Domains tab with that relay already selected.
- Android keeps the egress metadata across rules reloads, so the filter lists every hub-side egress next to the relay agents rather than agents alone.

## Upgrade

- Server: pull the new image (`docker compose pull && docker compose up -d`) or use the one-liner / in-dashboard self-updater.
- Android: `android-v5.13.6`, version code 600.
- No database schema migration is required.
