# DigitDNS v5.14.1 — a DoT crash fix, a usable certificate card, and list updates that finish

A patch release. It fixes one remote crash, makes the Certificate source card actually apply to DoH/DoT, stops the plain-HTTP warning from lying once a certificate exists, and repairs the three background fetches (public IP, GeoIP, blocklists) on hosts whose resolver cannot reach GitHub.

## The DoT crash (security fix)

Clearing the dedicated DoH/DoT domain installed a **typed-nil certificate source** into the DNS server. The interface was non-nil, so the nil check passed, and `tls.Config.GetCertificate` was bound to a nil receiver. The next DoT handshake on port 853 panicked the whole daemon — a remote crash triggerable by any client, and one that Docker restarted automatically. The source is now normalised at every layer (main's rebind closure, the DNS server's setter, and a final nil-receiver guard on the holder), with regression tests for the typed-nil case.

## Certificate source card

Choosing **DoH / DoT** in the advanced Certificate source card and applying a PEM pair now always sets `tls.dot_domain`, installs the holder and rebinds the DoH/DoT listeners — the same path the top card takes. Previously the certificate could be recorded while the DoT domain stayed empty, so the listeners kept serving the panel pair until the certificate was re-issued from the card above. A regression test drives the card's endpoint without a pre-set DoT domain.

## Plain-HTTP notice

The dashboard warning was keyed to the wizard's `panel_exposure` flag, which stays `public-http` after a panel domain is configured even though the listener is HTTPS by then. It now appears only while there is no panel domain.

## Public IPv4

- Detection tries `https://1.1.1.1/cdn-cgi/trace` first — an IP literal, so it works when the system resolver is slow, filtered or still starting. The timeout budget is 12 seconds instead of 5.
- If the value is still a placeholder after boot, a background retry fills it in within a minute instead of waiting for the next manual restart. A value set by the operator is never overwritten.
- `-public-ip` is now persisted, not just applied in memory.
- Settings gained an editable **Public IPv4** field (the API already accepted `public_ip`; the UI did not expose it).
- The sidebar country flag follows the corrected address as soon as GeoIP has a database.

## GeoIP and blocklists

- GeoIP tries a list of mirrors (jsDelivr first, GitHub last), retries a failed download on a 15-minute-to-daily backoff, and no longer records a shutdown's `context canceled` as a failure.
- Blocklist downloads get a two-minute budget instead of thirty seconds, and a `raw.githubusercontent.com` URL falls back to the jsDelivr CDN, which serves the same bytes from a host a filtering or VPN resolver can usually reach.
- Lists can be deleted while an update is running. The delete button was disabled for the whole download window, which looked like "some lists cannot be deleted" when an update was stuck.
- The **Add hub** card on *This Server as Relay* survives the agents poll. The list was rebuilt every few seconds, so the form vanished while its URL, key and token were being typed.

## Copying credentials between installs

An egress card now has a key button that copies the SOCKS5 password (or the WireGuard configuration) for the operators who run the same exit on more than one hub, and a relay hub card can copy its stored agent key. Both endpoints are admin-authenticated and served with `Cache-Control: no-store`; the list responses still only say whether a secret is set.

Bulk import also accepts the panel's own JSON configuration export (`.json`) and pulls `custom_proxied`, `custom_blocked` or `custom_records` out of it, so a list exported from one instance no longer has to be converted to CSV by hand.

## Upgrade

- Server: pull the new image (`docker compose pull && docker compose up -d`) or use the one-liner / in-dashboard self-updater.
- Android: `android-v5.14.1`, version code 602.
- No database schema migration is required.
