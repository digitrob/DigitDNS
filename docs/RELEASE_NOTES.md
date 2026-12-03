# DigitDNS v5.21.3 — resilient DNSSEC denial proofs

## Fixed

- Negative answers that arrive without an SOA, NSEC or NSEC3 are now retried on another upstream instead of becoming SERVFAIL.
- Each resolver that returns an unprovable negative answer is excluded from the recovery walk; every retried answer is still validated before it is served.
- `ip6.arpa` reverse lookups under empty non-terminals such as `f.ip6.arpa` resolve when the pool contains at least one DNSSEC-correct resolver.
- The empty-non-terminal NODATA proof from v5.21.2 remains in place.
- Added regression tests for the upstream exclusion walk and the handler retry.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.21.3`, version code 619.
- No database schema migration is required.

## Note

If every resolver in your pool drops denial records, the recovery walk cannot construct a proof. Keep one DNSSEC-correct resolver in the pool — Google DNS is a verified example.
