# DigitDNS v5.21.4 — quiet DNSSEC retries

## Changed

- A failed validation that is retried on another upstream is no longer logged as an incident.
- Only a Bogus verdict that reaches the client is written to the system log, with the resolver and reason.
- The v5.21.3 retry and the v5.21.2 empty-non-terminal proof are unchanged.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.21.4`, version code 620.
- No database schema migration is required.
