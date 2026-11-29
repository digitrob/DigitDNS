# DigitDNS v5.13.4 — egress traffic no longer dies in the TLS handshake

An egress-correctness patch. A SOCKS5 or WireGuard egress could report `online`, accept a connection, carry bytes one way — and return none. The panel stayed green while every client behind it timed out.

## The symptom: a CONNECT that succeeds and a handshake that never finishes

A relayed connection through a SOCKS5 egress looked healthy at every layer the old code checked. The proxy answered the greeting, accepted the credentials, replied `success` to the CONNECT, and reported a bound address. The hub then wrote the client's TLS ClientHello into the tunnel and waited.

Nothing came back.

Measured on a home UK proxy, the relay log showed the split plainly:

```
relay host=signaler-pa.googleapis.com target=<egress-proxy>:1080 dur=1m30s up=0 down=0
```

Egress counters told the same story: tens of kilobytes out, zero bytes in. The same two hostnames relayed fine when they left through a direct dial or a relay agent.

## Fragmentation is no longer applied through an egress

The hub fragments the ClientHello to defeat on-path SNI inspection. Behind an egress that fragmentation bought nothing: a SOCKS5 proxy terminates the hub's TCP connection and opens its own, so the origin never sees the hub's chunking. On some paths it also actively hurt. A 1.5 KiB ClientHello split into 64 chunks over ~300 ms was dropped by a proxy path with a short handshake budget; the same record in a single write was relayed in under a second.

The relay now writes the opening record in one call whenever the connection went through an egress. Direct dials keep the existing fragmentation behaviour, so DPI evasion where it is actually useful is unchanged.

## The health probe now proves that bytes flow

The old probe stopped after the CONNECT reply. A proxy that accepted the request and then stalled therefore reported `online` at a reassuring 75 ms — the exact state that hid this bug.

The probe now completes a TLS handshake with the origin, so a green egress means the tunnel carries data in both directions. The same proxy that used to report 75 ms now reports ~114 ms and, when it is broken, returns an error that reaches `last_error` in the web panel and the Android app.

## Debug tracing when a relay path misbehaves

Set `DIGITDNS_RELAY_DEBUG=1` to log one line per completed relay: host, client, target address, duration, bytes in each direction, and why each copy ended (`eof`, `timeout`, `closed`, or the socket error). It is off by default.

The SNI proxy also prints its effective idle timeout, fragmentation and QUIC settings at startup, so a "why is this host behaving differently" question can be answered from the log rather than from the database.

## Upgrade

- Server: pull the new image (`docker compose pull && docker compose up -d`) or use the one-liner / in-dashboard self-updater.
- Android: `android-v5.13.4`, version code 598.
- No database schema migration is required.
