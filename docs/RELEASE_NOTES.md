# DigitDNS v5.20.1 — restored live-log status names and sizing

A small UI patch for the status pills shipped in v5.20.0.

## Restored

- Live-log pills use the v5.18 labels and natural width again:
  - `PROXY HTTPS SINK`
  - `PROXY IPV6 SINK`
  - `PROXY FAILED`
  - `SERVFAIL`
  - `BLOCKED`
  - `RATE LIMITED`
  - `QUOTA`
  - `REWRITE`
  - `DIRECT`
  - `STALE`
  - `PROXY`
- Domain and custom-sinkhole statuses are back to `Blocked` and the v5.18 pill width.
- Android status pills render in uppercase.
- Web already matched v5.18 for these names and widths; no web behaviour was changed.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.20.1`, version code 615.
- No database schema migration is required.
