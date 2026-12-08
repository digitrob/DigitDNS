# DigitDNS v5.24.0 — QR pairing, durable sessions and a QUIC-fast relay agent

## Added

- **QR fast login** on web and Android: a one-time, two-minute pairing ticket, rendered server-side, signs the app in without exposing the password or API key. **Settings → Phone pairing** shows the same code.
- **Subscription QR codes** in the user roster and user detail header. The plain `/sub/<token>` link is the default; including the registration secret is an explicit opt-in.
- **Durable dashboard sessions**: session records are stored as SHA-256 hashes, so a restart or deploy no longer signs every browser out. **Keep me signed in** asks for a 30-day absolute / 7-day idle session.
- **Multi-subscription Android client** with an in-app scanner, saved subscriptions and one-tap switching.
- **QUIC fast-fail on relay agents**: UDP/443 answers a QUIC Initial with a Version Negotiation packet so clients with a cached `h3` hint retry over TCP immediately.
- Smart Watch, Home, A/C, Heating and Media device pictograms on web and Android.

## Changed

- The dashboard idle default is now 24 hours; an ordinary session still has a 7-day absolute lifetime, and a remembered session uses 30 days.
- The login form no longer stores the administrator password in localStorage.
- Pre-update snapshots are pruned to the newest five, so the updater cannot fill the data volume.
- The subscription QR card keeps a fixed size when the secret is toggled and shows the full subscription URL.

## Fixed

- Clearing a LAN device name now actually clears it.
- The Android scanner follows the display orientation and uses the square viewfinder as the framing target.
- An expired dashboard session no longer flashes the dashboard before the login document loads.

## Upgrade

- **Server:** pull the new image, or use **Settings → Server Update**.
- **Relay agents:** allow **UDP 443** in the host firewall and provider security group, then update to this release.
- **Android:** install the APK attached to this release (`android-v5.24.0`, version code 623).
