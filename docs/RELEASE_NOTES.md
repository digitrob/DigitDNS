# DigitDNS v5.19.0 — live-log client actions and a compact user roster

This release lets an operator act on the client address they can see in the live log, removes the five-device ceiling, and turns the Users page into a roster that stays readable at scale. Last seen now follows real query activity.

## Create, add or move a user from the live log

Every client row now carries an action icon next to the address:

- an **unregistered** address opens **Create new user**, **Add to existing user** and **Copy IP**;
- a **registered** address opens **Move to another user** and **Copy IP**.

Creating a user opens the existing full form with the observed IP prefilled. Adding appends the address to another account; moving removes it from the old account and appends it to the new one in a single transaction. A duplicate address returns `409`, the device limit is enforced, and a host address cannot be moved out of a CIDR by accident.

The same flow is available on Android from the live-log client line.

## Users page is a roster

The card grid is gone from the default view. Web now shows a table with **User**, **Traffic**, **Expiry**, **Queries**, **Last Seen** and **Actions**, using the same fixed-column, zebra-row style as Domains and the Live log. The header stays visible while the list scrolls.

- Clicking the **user name** opens the full details card: UUID, registered IPs and CIDRs, traffic, expiry, queries, last seen, Reg Link, Bot Card and +30 Days.
- The **pencil** opens the editable form.
- **Pause/play** and **delete** stay in the row, and **⋮** holds Registration link, Bot card and +30 Days.

Android uses compact highlighted rows with the same figures. The row keeps a pencil for details, pause/play for enable/disable, and a ⋮ menu for link, bot, +30 days and lifetime. Tapping the row still opens the full details dialog.

## Device limits: blank means unlimited

**Max Devices** no longer has a 1–5 ceiling:

- blank → unlimited (`-1`),
- any positive integer → that many devices,
- legacy `0` → one device, so old accounts do not change.

An unlimited account never evicts or rejects a host address. CIDRs remain exempt from the device count, and the live-log user picker now reports host addresses and shows large limits correctly instead of a misleading `127/5 devices`.

## Last seen follows real activity

Query flushes were updating `total_queries` but not `last_seen`, so an online subscriber could still show the last IP registration or operator edit from hours earlier. A query flush now advances `last_seen` in the same write, so the roster reflects actual use.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update** in the panel.
- **Android:** `android-v5.19.0`, version code 611.
- No database schema migration is required.
