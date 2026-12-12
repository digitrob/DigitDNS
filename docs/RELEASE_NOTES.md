# DigitDNS v5.25.1 — local network forwarding and faster statistics

## Added

- **Local network forwarding** on web and Android: Settings → Local network sends `home.arpa`, `lan` and private reverse zones to the router that owns your DHCP leases. `nas.home.arpa` and `dig -x 192.168.1.10` work without static records.
- Local zones are checked before per-domain rules, never fall back to a public resolver, and skip DNSSEC validation because a router's LAN zone has no signed chain of trust.
- **Android parity:** Settings → Resolvers → Local network, with suffix, local resolver, enable toggle, add/remove and save.

## Changed

- **Aggregate statistics run off the resolver goroutine.** The live log, latency histograms and SSE stay exact; the aggregate store update moves to a bounded worker with a drop counter. A busy resolver no longer waits on statistics.
- New Prometheus metric: `digitdns_stats_samples_dropped_total`.

## Upgrade

- **Server:** pull the new image (`ghcr.io/digitrob/digitdns:latest`) or use **Settings → Server Update**.
- **Android:** install the APK attached to this release (`android-v5.25.1`, version code 625).
- No database migration is required.
