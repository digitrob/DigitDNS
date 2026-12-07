# DigitDNS v5.23.0 — device pictograms and DNSSEC reverse-space fixes

## Added

- LAN devices can be given a type (PC, Laptop, Phone, Tablet, TV, Server, Router, Printer, Camera, IoT, Speaker, Car, EV Charger, Vacuum Cleaner, Console, NAS, Other) with a coloured icon, saved per device and shared by web and Android.
- Users can choose the pictogram shown beside their name in the roster.
- Filtering-profile pickers in the web LAN card and user editor now carry the same coloured icons as Android, with standard text colour.

## Fixed

- DNSSEC treats private and special-use reverse names as insecure instead of Bogus, so ordinary LAN reverse lookups no longer spam the log or fail when an upstream filters the proof.
- DNSSEC validates delegations below empty non-terminals, fixing SERVFAIL for unsigned public reverse zones such as `4.4.8.8.in-addr.arpa`.
- The web LAN card's Filtering Profile menu opens again (duplicate handler removed).

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** install the APK attached to this release (`android-v5.23.0`).
