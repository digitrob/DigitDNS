# DigitDNS v5.13.5 — upstream errors only count real failures

An upstream-accounting patch. The resolver's error column counted queries the pool itself had abandoned, so a healthy upstream looked worse the more it was used.

## What the dashboard was counting

When the pool hedges or races a query, the first usable answer wins and every other in-flight query is cancelled. That is the design: the client gets the fastest answer instead of waiting for the slowest resolver.

The statistics did not follow that rule. The transports report an abandoned query in their own words — plain UDP returns `i/o timeout` after waiting out its read deadline, DoT returns `EOF`, DoQ returns a cancelled stream — and none of those is `context.Canceled`. The pool only filtered that one sentinel, so every loser was recorded as a transport failure on the resolver that lost the race.

The effect scaled with use. DNSSEC validation multiplies upstream queries — a single NXDOMAIN under a signed TLD fans out into DS, DNSKEY and NSEC lookups — so one client question creates several hedge opportunities and several fake errors. A 300-query synthetic run against healthy upstreams with zero packet loss produced six new timeouts and six new transport errors; the health monitor then warned about an 11% error rate on a resolver that had answered every direct probe.

## What changed

- **The exchange is marked abandoned before the cancel.** Both the hedged and the racing path set a flag the moment a usable answer is accepted, and a loser checks it before recording anything. A genuine failure that happened *before* the winner is still recorded, so the dashboard does not lose real trouble.
- **A cancelled UDP query closes its socket.** `miekg/dns` applies the context's deadline to the socket but never watches `Done()`, so cancelling the context alone left the query blocked until the full pool timeout — two seconds by default — before it reported `i/o timeout`. The pool now owns the UDP socket and closes it on cancellation: the loser returns in milliseconds, releases its source port, and is classified as abandoned. A real deadline still closes nothing and keeps its timeout classification.

## Measured on a live resolver

The same 300 unique NXDOMAIN queries through the local resolver, before and after:

```
before:  timeouts +6   UDP errors +3 on 9.9.9.9, +3 on 149.112.112.112
after:   timeouts  0   UDP errors  0,  0
```

Direct probes of the same upstreams showed zero packet loss and ~8 ms latency throughout. The errors that remained after the fix were genuine: a DNSCrypt endpoint that failed every attempt, and one DoT failure in nine queries.

## Upgrade

- Server: pull the new image (`docker compose pull && docker compose up -d`) or use the one-liner / in-dashboard self-updater.
- Android: `android-v5.13.5`, version code 599.
- No database schema migration is required.
