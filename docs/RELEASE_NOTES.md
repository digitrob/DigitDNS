# DigitDNS v5.13.3 — a rewrite can no longer bypass the relay

A relay-correctness patch. Two rules that looked right in isolation were quietly wrong in combination: a DNS rewrite outranked the proxy assignment, and locally built replies were missing the envelope fields a forwarder uses to decide whether to trust them.

## A DNS rewrite no longer cancels a proxy assignment

Custom A Records and imported `$dnsrewrite` rules were evaluated **before** the proxy rule. A rewrite on a proxied name therefore won, and the client was handed the rewrite's address instead of the relay — while the panel still showed the domain as proxied. The bypass was invisible: no counter moved and the live log said `CUSTOM`.

Now a proxied name answers its **A/AAAA from the relay** and a rewrite is ignored for those types. TXT, CNAME and other rewrites still apply, because proxying controls addresses, not every record type. The panel's `explain` answer names the conflict instead of pretending the rewrite is in effect:

```
PROXY  Custom Proxy  record=203.0.113.9
       conflict=custom record is ignored for A/AAAA because the name is proxied
```

## Every reply the resolver builds now carries a complete envelope

A proxied A, an AAAA or HTTPS sink, a block and a custom record are all replies the resolver writes itself. They went out with `RA=0`, no OPT and, for NODATA, no SOA, while real upstream answers carried all three:

```
before:  flags: qr rd            ANSWER: 0  AUTHORITY: 0  ADDITIONAL: 0
after:   flags: qr rd ra         ANSWER: 0  AUTHORITY: 1  ADDITIONAL: 1
         OPT udp: 1232
         SOA  ns.digitdns.invalid. hostmaster.digitdns.invalid. 1 60 60 60 60
```

That gap matters on two paths:

- A forwarding resolver that reads `RA=0` as "this server does not recurse" may retry against another resolver, and that answer carries the origin's real IPv6 or HTTPS hints — exactly what the sink exists to remove.
- A NODATA without an SOA is not negative-cached, so every page load asks again and can race a fallback on each connection.

Replies now advertise recursion, echo the client's EDNS0 footprint, and a NODATA carries a synthetic SOA. Refusals stay deliberately record-free so they cannot become an amplification reflector, and a validated answer (`AD=1`) is never touched, so DNSSEC stays honest.

## Upgrade

- Server: pull the new image (`docker compose pull && docker compose up -d`) or use the one-liner / in-dashboard self-updater.
- Android: `android-v5.13.3`, version code 597.
- No database schema migration is required.
