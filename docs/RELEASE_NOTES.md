# DigitDNS v5.19.2 — aligned roster status and a wider Auto Reset

A small Users-page layout patch.

## Status pills are aligned

In the web Users table, the status pill now sits at the end of the User column instead of immediately after the name. The name still truncates, so a long subscriber name cannot push the pill or the action buttons out of place. Active, expired, no-quota and disabled rows now share one right edge.

## Auto Reset has room

The Traffic Limit and Auto Reset fields now share their row 2:3 rather than half and half. `Never (manual)`, `Daily`, `Weekly` and `Monthly` fit without clipping. The wider field is applied to both the edit form and the add form.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.19.2`, version code 613.
- No database schema migration is required.
