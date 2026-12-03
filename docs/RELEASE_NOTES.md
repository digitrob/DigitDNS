# DigitDNS v5.21.0 — filtering profiles for people, devices and allowlists

One server can now give different devices different ad-blocking policies.

## New

- **Filtering profiles** on web and Android — named policies with their own blocklists, presets, manual allowlist and uploaded allowlists.
- **Per-account assignment** — Default, No filtering or a custom profile.
- **Per-device override** — a LAN device can inherit the user's policy, use Default, use No filtering or use a custom profile.
- **Allowlist-only mode** — only enabled allowlists are reachable; blocklists are ignored. Useful for children, guests and school devices.
- **Profile-local uploaded allowlists** — TXT, hosts and AdGuard `@@` files with independent enable/disable and delete.
- **Global uploaded allowlists** under Always allow.
- **Profile-only presets** — install a preset for one profile without changing Default.
- **Live active counters** for custom lists, presets and allowlists.
- **Pending uploads on Android** — add files and custom lists before the profile has ever been saved; Save applies everything in order.
- **v3 API** for profiles, allowlist sources and per-device assignment.

## Improved

- Ad Blocking layout: Rule tester under Blocklists, a non-scrolling policy card and Filtering Profiles below the workspace.
- Android filtering editor uses the same cards, buttons, fonts and colours as the rest of the app.
- Android LAN Devices rows are compact and show a `Filtering Option` label.
- Android User Details fits without content scrolling.
- Profile assignment counts refresh when the page opens.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.21.0`, version code 616.
- No database schema migration is required.
