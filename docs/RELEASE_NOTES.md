# DigitDNS v5.19.1 — last seen that stays current

A patch release for the Users roster.

## What was wrong

The query flush was already persisting `last_seen` every 30 seconds in v5.19.0, but the Users page rendered its relative label once and never refreshed. An account that came online could keep showing an old “2h ago” until the tab was reopened. The label also existed in two copies — the list row and the detail card — so they could drift.

## What changed

- **One shared formatter.** The list and detail card now use the same rules: `Never` for the zero timestamp, `just now` under a minute, then minutes, hours and days. A future timestamp from clock skew is clamped to `just now`.
- **Exact time in the tooltip.** Hovering the Last Seen value shows the full local timestamp behind the relative label.
- **The list refreshes while it is open.** A silent 30-second poll runs only while the Clients tab is visible. It is skipped while a modal, the row ⋮ menu, or a search field is active, and it matches the 30-second query flush.
- **Android refreshes while the screen is resumed.** The same 30-second cadence, without showing the pull-to-refresh indicator or interrupting a quick action.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.19.1`, version code 612.
- No database schema migration is required.
