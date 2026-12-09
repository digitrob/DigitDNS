# DigitDNS v5.25.0 — answer-country flags, resolver discovery and faster policy changes

## Added

- **Answer-location flags in the DNS response card.** Every A/AAAA record now shows the country of its address on web and Android, next to the address itself. Private, loopback, link-local, CGNAT and ULA addresses show a LAN glyph. Click or tap the marker to see the country name.
- **RFC 9462 resolver discovery.** `_dns.resolver.arpa` is answered with this server's own DoH endpoint, including ALPN, port and `dohpath`. Devices upgrade to your resolver instead of discovering an upstream one and bypassing the rules. With no DoH configured the answer is NODATA, so the device stays on plain DNS.
- **GeoIP registered-country fallback**, so Cloudflare ranges and `1.1.1.1` get a country instead of an empty marker.

## Changed

- **Live-log answers survive a hidden tab.** Answers are captured for 30 minutes after the last live-log read; hiding the tab, reconnecting or screen-off no longer produces rows without IPs or flags.
- **Policy negative TTL is 15 seconds.** Block, proxy AAAA, HTTPS/SVCB guard and resolver-discovery answers use a short synthetic SOA, so rule changes reach clients faster. Genuine upstream NODATA keeps its upstream SOA.

## Fixed

- IPv4-mapped IPv6 addresses are recognised as private in the web response card.
- A flag stays on the same row as its address, even on narrow cards.

## Upgrade

- **Server:** pull the new image (`ghcr.io/digitrob/digitdns:latest`) or use **Settings → Server Update**.
- **Android:** install the APK attached to this release (`android-v5.25.0`, version code 624).
- No database migration is required.
