# DigitDNS v5.22.0 — filtering-profile UI polish

## Changed

- Clearer web profile rows with icon tiles, status pills and list/user/device chips.
- Sectioned web profile editor with state-aware counters, empty states, an allowlist-only card and a pinned action footer.
- The web editor card no longer scrolls as a whole; only the list subcards scroll.
- Imported allowlist rows share one card style across global and profile allowlists.
- Account policy is visible in User Details, and the LAN-device selector distinguishes inherited policy from explicit overrides.
- Android profile rows and editor received the same visual vocabulary and hierarchy.
- Android LAN Devices now has a fixed-width **Filtering Option** picker aligned with its label, with stable layout and no icon flicker.

## Fixed

- The User Details credentials subcard no longer lets its last usage line collide with the card border.
- The Android LAN-device picker no longer shakes when changing between `Inherit` and an explicit policy.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.22.0`, version code 621.
- No database schema migration is required.
