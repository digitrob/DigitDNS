# DigitDNS v5.20.0 — LAN devices, ranged query windows and a faster roster

The Users page now treats a LAN account as an account with named child devices, and the roster can show queries for a chosen historical window on web and Android.

## LAN devices

- Per-account **LAN devices** policy: Off, Automatic or Manual.
- Automatic discovery from DNS source addresses; manual mode lists observed addresses for explicit add.
- Friendly names stored with the account.
- Web device card in the Domains-table style, with per-range query counts, add and remove.
- Android parity: fixed bottom-right device chip, full device card, rename/add/remove, and live-log names.
- Named devices always sit above unnamed discovered devices.
- Proxied traffic stays at account level because the LAN shares the router's NAT address.

## Users roster

- `1h`, `24h`, `7d`, `30d` and `90d` query windows on web and Android.
- The web list paints immediately; egress options and counts load in parallel.
- Proxied Traffic column on web.
- Add an IP **or CIDR** to an existing account.

## Android polish

- Fixed-width uppercase status pills matching the Domains list (`BLOCK`, not `Blocked`).
- Live-log user pictogram fixed at the trailing edge.
- Pull-to-refresh keeps a visible, animating indicator and fetches the list/counts first.
- Inset user-details and LAN-device dialogs; only content scrolls, with Save/Cancel above the navigation bar.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.20.0`, version code 614.
- No database schema migration is required.
