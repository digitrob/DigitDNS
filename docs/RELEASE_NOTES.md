# DigitDNS v5.18.0 — local DNS, CNAME rewrites and Android DNS Rules

This release turns **DNS Rewrites** into a local-DNS editor: CNAME aliases, local chain resolution, loop protection and the same record-type selector on web and Android. The Android app also moves the Custom Blocklist and DNS Rewrites editors into **Settings → DNS policy → DNS Rules**.

## CNAME rewrites and local DNS

A rewrite value now decides the record type:

- an IPv4 or IPv6 address is served as A/AAAA,
- a hostname is served as a CNAME,
- `TXT "text"` is served as TXT,
- `NXDOMAIN`, `REFUSED` and `SERVFAIL` return that response code.

When a CNAME target is another local rewrite, the reply carries the whole chain and the final address, so `alias.lab → nas.lab → 10.0.0.5` resolves in one answer. External targets are left for the client to re-query through this resolver, which keeps proxy and block policy on that name in force.

Single-label local names such as `nas` and `router` are accepted in the editor, the bulk importer and the API.

## Safer rewrite validation

The save path now validates the whole rewrite map:

- self-references and CNAME loops are rejected,
- invalid hostnames and mistyped dotted-quad addresses are rejected,
- hostnames are stored lower-case without a trailing dot,
- IPv6 text is canonicalised.

A rejected save names the offending entry instead of storing a rule that can never answer.

## Web and Android editors

- Auto, A, AAAA and CNAME selector with per-type validation.
- Type badges on every rewrite row.
- Bulk import accepts IPv4, IPv6 and CNAME targets.
- Android keeps a **DNS Rules** shortcut in the Domains header, and the Custom Blocklist group still folds into the domain list for bulk selection.
- Android rule rows use the resolver-style inset background, scroll inside their cards, and carry a copy action.

## API fix

`PUT /api/v3/rules` now works as documented. The v3 handler forwarded the method, but the routed handler accepted only POST and answered `400 Method not allowed` before reading the body.

## Android

- Custom Blocklist and DNS Rewrites are under **Settings → DNS policy → DNS Rules**.
- Settings search finds the section by `blocklist`, `sinkhole`, `rewrites` and `cname`.
- `android-v5.18.0`, version code 610.

## Upgrade

- Server: pull the new image or use the in-dashboard updater.
- Android: `android-v5.18.0`, version code 610.
- No database schema migration is required.

---

# DigitDNS v5.17.0 — HTTP egress, live stats and a lighter dashboard

This release adds an HTTP/HTTPS CONNECT proxy as an egress option, pushes dashboard stats over the existing authenticated stream, and moves the AdGuard importer out of the initial bundle. It also carries the faster heartbeat, egress-probe and TCP-tuning work from the performance pass.

## HTTP/HTTPS CONNECT proxy egress

Egress Options now has a third kind alongside SOCKS5 and WireGuard:

- plain `host:port`, `http://` or `https://` — the last one speaks TLS to the proxy itself,
- optional Basic username/password,
- local or remote DNS resolution,
- health probing through a TLS handshake, so a proxy that accepts CONNECT but carries no data is marked offline,
- the existing Test, refresh, edit, toggle and delete actions.

The same option is available on web and Android.

## Dashboard stats are pushed

The live SSE connection the dashboard already holds for the query log now also carries a compact stats snapshot once per second. The dashboard applies those frames directly and skips its own 1-second stats fetch while they are fresh. If the stream goes quiet, polling resumes automatically within a few seconds. The full snapshot still polls every 10 seconds for CPU, RAM and other slow fields.

## Faster control plane and relay

- Agent and full-instance relay heartbeats refresh every **15 seconds**; mirrored agents every 30 seconds.
- Egress health probes run every **30 seconds**, in parallel, with one-failure offline and two-success recovery.
- Linux relay sockets enable QuickACK and not-sent-lowat, with opt-in Fast Open and configurable buffers.
- Relay agents use pooled 64 KiB copy buffers.
- Dashboard stats text writes are batched into one animation frame.

## Lighter first load

The AdGuard upstream-list importer moved into a lazy module loaded only when the Domains tab is opened. The initial bundle drops from about **553 KB to 533 KB minified**, and the importer is **8 KB Brotli-compressed** on demand. The shared live-log quick-action menu keeps working before the module arrives.

## Android

- HTTP/HTTPS proxy egress in Egress Options.
- One combined live-window update instead of two.
- Unchanged polls no longer wake Compose.
- Manual and background refreshes are serialised.
- Resolution reloads are throttled.
- `android-v5.17.0`, version code 609.

## Upgrade

- Server: pull the new image or use the in-dashboard updater.
- Android: `android-v5.17.0`, version code 609.
- No database schema migration is required.

---

# DigitDNS v5.16.1 — real figures on the SNI card

A patch release that makes the SNI Proxy card's Refused and Unreadable figures mean what an operator expects, adds the missing self-dial guard to relay agents, and tightens the Android live-log filter row.

## What the card counts now

**Active** and **Total** are unchanged: successful relays for domains routed as Proxy, summed across the local proxy and online agents.

**Refused** now counts only a real proxied connection that could not be relayed:

- blocked or private target,
- quota exceeded,
- relay table full,
- target resolution failed,
- dial failed or fail-closed egress.

Scanner and guard events are excluded: flood/penalty-box drops, bare-IP probes, clients outside the allowlist, malformed probes, relay-host/catalogue mismatches and self-dial guards. A public relay no longer looks broken because the internet is scanning it.

**Unreadable** counts only connections from registered clients that named no destination. Anonymous probes are ignored; an agent configured with `any` reports 0 because it cannot distinguish a client from a scanner.

The old refused/unreadable history is cleared once so the card starts clean; connection and byte history is preserved.

## Relay agents guard themselves

An agent now refuses a hostname that resolves to its own interface address or configured public IP, instead of relaying back into itself. The new `-public-ip` flag covers agents behind NAT. Self-dial hits are tracked separately and do not inflate the card.

## Android live log

- Reload, Newest, Pause and Clear are back to their text labels.
- **Hide LAN** moved into the filter row, between the All/Proxy/Direct/Block chips and the Live pill.
- The switch is compact, the whole label is tappable, and the row no longer scrolls horizontally.

## Upgrade

- Server: pull the new image or use the in-dashboard updater.
- Android: `android-v5.16.1`, version code 608.
- No database schema migration is required. The aggregate store performs a one-time refusal-counter reset.

---

# DigitDNS v5.16.0 — proxied connections, not phantom relays

This release makes the SNI Proxy card report what it always meant to report: the TCP connections that actually went through the proxy because DNS routed the name as **Proxy**. It also finishes the relay-agent aggregation, fixes the NAT hairpin that produced hundreds of phantom connections, and brings the LAN filters and range-aware cards to web and Android.

## The SNI card now counts proxied connections

The large figure is the live number of successful SNI/TCP relays whose hostname this instance routes as `Proxy` — including `PROXY_HTTPS_SINK` and `PROXY_IPV6_SINK`. It sums the local proxy and every online relay agent.

Deliberately excluded:

- relay-client traffic this server carries for another hub,
- self-dial attempts,
- direct and blocked hosts.

`Total`, `Refused`, `Unreadable` and `QUIC` follow the selected timeframe. The card keeps its name, size and layout, and its tooltip now states the definition.

## Phantom connections had a real cause

A proxied name could resolve to the server's own NAT address. The target guard only knew interface addresses, so the relay dialled its own public IP, the new connection was relayed again, and the counters climbed into the hundreds while the container held hundreds of `CLOSE_WAIT` sockets.

The guard now receives the configured public IPv4 and IPv6 addresses and refuses those targets as self-dials. A one-time migration clears relay-derived history written under the old all-relay definition while preserving DNS history, so 24-hour and 7-day totals start clean.

## Relay agents report their counters

Agent heartbeats now carry active, total, refused and unreadable relay counters. A full instance acting as a relay reports only its hub-relay subset, so its own local proxied traffic is not counted twice. Standalone agents subtract bare-IP scanner refusals, which kept the card's `Refused` actionable instead of showing six-figure probe noise.

## Logs and dashboard cards

- **Hide LAN Queries** sits after Clear in the Live Log on web and Android, is on by default, and filters private and reverse-DNS noise client-side.
- The System Log gains the same LAN filter as a switch, applied server-side.
- System Log **Refresh** highlights, spins and sets `aria-busy` while it runs.
- Query Rate, RAM Cache and Live Traffic cards follow the selected timeframe on web and Android.
- The SNI card no longer scrolls or clips at narrow widths.

## Android

The app carries the proxied SNI counters, the on-by-default **Hide LAN Queries** switch, the System Log switch and refresh busy state, and the range-aware cards. A manual refresh now supersedes a background refresh instead of being ignored.

## Upgrade

- Server: pull the new image or use the in-dashboard updater.
- Android: `android-v5.16.0`, version code 607.
- No database schema migration is required. The aggregate store performs a one-time reset of relay-derived counters.

---

# DigitDNS v5.15.2 — interval saves that stay independent

A patch release for the dashboard and Android. The Adaptive upstream interval can be changed without setting up DNSCrypt first, the mTLS card's CA field and guidance now share a top edge, the AdBlocking switch no longer flashes through OFF on load, and Android names the API exposure instead of printing the stored setting.

## Adaptive interval without DNSCrypt

A record written before the transport chips existed has no stored transport list. The Upstream Resolvers card treated that as every protocol, including DNSCrypt, so changing only the interval sent DNSCrypt back in the save. The applier then tried to start a DNSCrypt listener whose provider keys had never been generated, failed, and rolled the interval back. The only workaround was to toggle DNSCrypt on and off once.

The card now reads the protocols from the client transport switches that are actually on, and a resolution save whose listener set has not changed does not re-apply transports at all. Interval, strategy and other resolution-only edits leave the listeners and DNSCrypt state untouched.

## Dashboard alignment and flash fixes

- **mTLS card.** The client CA bundle and its explanatory note now begin at the same top edge on wide screens; on narrow screens they stack as before.
- **AdBlocking switch.** The saved checked state is painted before the control is revealed, so opening the tab does not replay an OFF→ON slide.
- **Relay hubs.** `This Server as Relay` uses three cards per row at 1024 px and above, two from 768 px, and one on phones. The empty state still spans the row.

## Android

The System card's **API exposure** line now describes the gate: `0.0.0.0` and `::` read as **All interfaces**, loopback or an unset bind as **Local only**, and an allowlist as **Restricted: 10.0.0.0/8** or **Restricted: N networks**. A server that already sends a friendly label is passed through unchanged.

## Upgrade

- Server: pull the new image or use the in-dashboard updater.
- Android: `android-v5.15.2`, version code 606.
- No database schema migration is required.

---

# DigitDNS v5.15.0 — domains that carry their services

A minor release for moving lists between DigitDNS instances without redoing labels by hand, and for making relay hubs feel like first-class egresses. The configuration export now carries an explicit format marker, the dashboard can export selected domains together with their service names and favicons, and bulk import restores those service labels with a safe merge that never overwrites existing services. Saved **This Server as Relay** hubs are read-only cards with one Add/Edit dialog that closes on success, and now use the same card design as relay agents. One agent process can also serve several hubs from the same key. The misleading **Enrolment token (first time only)** field has been removed from the web and Android relay forms; the long-lived agent key (`id:secret`) remains the normal credential, and the token path is still accepted by the API for legacy standalone agents.

## Domain and service bundles

- **Export selected domains** from the proxied bulk bar. The downloaded JSON contains only the selected domains and the service definitions/icons they reference.
- The existing full **Export** is unchanged apart from explicit `format` and `schema` markers; it already includes `services`, `domain_services` and `service_icons`.
- **Bulk import** accepts both formats and can restore service names and favicons. Existing services are never renamed or have their icons replaced: exact matches are reused, same-name services under another ID are reused, and ID collisions create a new `-import` service. Only accepted domains receive an imported label.
- Agent IDs and relay assignments are deliberately not imported; they are instance-specific.
- Paused proxied domains are included in selected bundles and restored as paused, with their service label and Added stamp intact.

## One agent, several hubs

In the web Relay Agents form, the **Agent key** field is now the whole key workflow: **Generate new** clears the field so a create issues a fresh key, **Copy** fetches the saved key, **Rotate** issues a new one, and pasting an `id:secret` adds that exact agent or replaces the current credential. On Android the add/edit dialog owns the same choice.

Paste the `id:secret` key copied from another server, choose a name and country, and the same agent works on this hub too. When replacing an existing agent, the id in the key becomes the local agent id and its domain/service assignments move with it in one database transaction. Adding the same key twice is harmless; registering a different secret under an id that is already occupied is refused. Keys are stored encrypted and never appear in list responses.

The agent itself now accepts comma-separated `-hub` URLs. This is what makes one relay box genuinely shared: it heartbeats to every hub and applies the union of their host/client allowlists. The generated Docker and Compose commands gained an **Additional hub URLs** field; enrolment tokens remain single-hub only.

## Relay hub form

- Saved hubs are read-only cards with status, agent id, URL, counts, traffic and ping. Add and Edit open one modal, matching egress creation.
- Missing hub URL or malformed/empty agent key is reported inline in the dialog before the request; server validation errors are shown inline too.
- The button is always re-enabled after a failed save, and a successful save closes the dialog and repaints the cards. A background poll can no longer leave an editable form behind.
- On Android the add/edit form now lives in a dialog, so a saved hub leaves a normal card instead of an editable card with a lingering Save button.
- Saved hub cards now share the relay-agent card shell — glass panel, header, side rail and key row — while staying read-only. Test connection, the persisted ping badge and the edit/copy/toggle/delete actions are unchanged.

## Dashboard polish

- **GeoIP database date.** The card shows `GeoIP database: <date> · updates daily`, with the same wording in the tooltip and the same unavailable state as Android. A manual refresh is no longer cancelled when the browser navigates away; a slow mirror reports a friendly timeout.
- **Android friendly names persist.** Logging back into a saved server no longer clears the name set in the server list — the login form has no name field, so the saved label is kept.

## Relay counters and Egress Options

A client named `any` is now mapped to the relay hub's policy, so relayed traffic is counted in heartbeats instead of staying at zero. The Egress Options overview counts online relay agents alongside healthy local egresses, lists offline agents as failed egress options, and includes their bytes in the traffic total. `fail-closed` still refers only to local egresses.

## Upgrade

- Server: pull the new image or use the in-dashboard updater.
- Android: `android-v5.15.0`, version code 604.
- No database schema migration is required.

---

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
