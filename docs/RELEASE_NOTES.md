# DigitDNS v5.21.2 — DNSSEC and IPv6 reverse lookups

## Fixed

- DNSSEC validation now accepts the valid empty-non-terminal NODATA proof used by `ip6.arpa`.
- Reverse-IPv6 lookups under names such as `f.ip6.arpa` no longer produce false `Bogus answer` logs or `SERVFAIL`.
- A signed NSEC that names a descendant proves the ancestor exists as an empty non-terminal, so it has no DS or other RRset.
- Added a regression test using the real `0.c.2.ip6.arpa -> d.f.ip6.arpa` NSEC shape.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.21.2`, version code 618.
- No database schema migration is required.
