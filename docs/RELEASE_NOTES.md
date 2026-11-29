# DigitDNS v5.14.0 — first-run wizard for every install method

A first-run release. A fresh install no longer starts as a panel with a password printed into a log: it starts as a setup wizard. The same wizard runs in a terminal and in the browser, creates the administrator, chooses how the panel is exposed, and seeds DNS — no JSON or YAML editing.

## No default password, and no panel before setup

A database that has never been configured now carries a `setup` marker and the daemon starts a **setup listener instead of the panel**. Nothing else is exposed: the DNS, DoH/DoT and relay listeners start only after the wizard is finished, and the panel starts in the same process — a container does not restart.

- **Container or systemd:** the log carries a one-time link, `http://<host>:<port>/setup/<token>`.
- **Terminal:** the same wizard runs inline (`docker run -it`, `digitdns -setup`, the interactive installer), with masked password entry.

The token is 32 random bytes, single-use, expires after an hour, and only reaches the wizard; there is no panel API behind it. The setup listener closes the moment the wizard completes.

## What the wizard configures

1. **Administrator** — username and password (minimum 12 characters, predictable passwords rejected). There is no `admin/admin`.
2. **Panel access** — the port, and the exposure:
   - **public HTTP**, the default for a container so the logged link works, with a standing warning in the dashboard until a domain and certificate are added;
   - **loopback only**, the historical fail-closed policy, reached through an SSH tunnel.
   A configured panel domain still forces HTTPS regardless of this choice.
3. **DNS** — upstream resolvers, the **DNS-over-HTTPS port** (8443 by default, changeable when 8443 is taken or blocked), and either "allow any client" (warned as an open resolver) or a first client registered from the browser's address.
4. **Review** — nothing is written until Finish. The final page and the terminal print the hidden admin path and login URL once.

Every port is checked for availability before it is saved, and the panel port and the subscriber portal move together, so nothing is left listening on the old management port.

## Every install method

| Method | First run |
| :--- | :--- |
| Docker `-d` | setup URL in `docker logs`, web wizard |
| Docker `-it` | terminal wizard |
| `install.sh` interactive (including `curl … \| sudo bash`) | terminal wizard before the unit starts |
| `install.sh --yes`, CI | generated password, printed once |
| Offline bundle | same as `install.sh` |
| systemd / bare binary | setup URL in the journal, or `digitdns -setup` |

New flags:

- `-setup` — run the terminal wizard and exit after writing the settings.
- `-no-setup` — skip the wizard and keep the generated-password behaviour.
- `-admin-user` / `-admin-password` — non-interactive credentials for platforms that inject secrets; they count as configured and skip the wizard.

Existing installations are untouched: a database with an administrator record is treated as configured, so upgrading never shows the wizard.

## Android

The companion accepts the public-HTTP panel the wizard can deliberately create. Android refuses cleartext by default, so the HTTP/HTTPS switch the app already had did nothing on a release build; a network security config now permits cleartext for the operator-entered host while keeping normal certificate validation for HTTPS panels.

## Smaller changes

- The dashboard shows a persistent notice when it is served over plain HTTP, with a link to the TLS settings.
- The Docker examples pass `-web-port 27586` and the image exposes it; a container started without the flag still defaults to 8080.
- The installer's health gate can recover the admin path from the wizard output, because a later boot no longer prints it.

## Upgrade

- Server: pull the new image (`docker compose pull && docker compose up -d`) or use the one-liner / in-dashboard self-updater.
- Android: `android-v5.14.0`, version code 601.
- No database schema migration is required. The setup marker is added on first start; an existing install is marked complete without any wizard.
