# DigitDNS v5.21.1 — Apple DNS profiles install again

## Fixed

- Exported DoH and DoT `.mobileconfig` profiles now use Apple's correct nested payload identifier:
  - `com.apple.dnsSettings.managed`
- The old `com.apple.dns.managed` value caused **Unknown Payload** on iOS and prevented installation even though the outer profile was valid.
- Fixed in both the web dashboard and the Android app, with regression tests for DoH and DoT.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Android:** `android-v5.21.1`, version code 617.
- No database schema migration is required.
