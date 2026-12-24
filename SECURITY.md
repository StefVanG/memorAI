# Security

## Reporting a vulnerability

Please report privately through GitHub: the repository's **Security** tab → **Report a vulnerability**. Do not open a public issue for a vulnerability.

## What memorAI protects, and how

- **The data home** (`~/.memorai` or `$MEMORAI_HOME`) is created `0700`, its files `0600`, and must sit outside every git work tree. memorAI writes outside the data home only when you confirm a `memorai connect` — the agent tool configs and a tool's global instruction file it edits (never your repos; every file is backed up in the data home before the edit, and `memorai connect --undo` removes only memorAI's own entries) — plus the backup file you name and the temporary staging folder `restore` creates next to the data home (removed afterwards).
- **Secrets** matching known patterns (API keys, tokens, private keys, credentials in URLs, high-entropy values in assignments) are refused at write time and shown as `[hidden]` on every output, MCP replies included. Detection is pattern-based: it catches known shapes, not every possible secret.
- **Backups** are age-encrypted with a passphrase; there is no recovery without it.
- **The network:** no telemetry, and no listener except the page you open yourself: `memorai ui` listens on `127.0.0.1` only, on a random port, while it runs (until Ctrl-C, its Quit button, or 15 minutes idle). It is entered through a one-time link that leads to a secret address (no cookie); requests for another host name, without the secret address, or forms posted from another site are refused; the link is handed to the browser through a private file, never through a program's arguments; it loads nothing from the network. memorAI's own git runs never fetch a missing object from a partial clone's remote (with git 2.44 or later; older git ignores the setting that turns lazy fetching off). Outbound requests happen only for the optional mining: `memorai setup model` probes the known local model servers on this machine (loopback only) and checks the agent CLIs you are logged into; `memorai mine` sends secret-cleaned windows to the endpoint or agent CLI you configured, after a short self-test (canary) of an agent CLI.

## Known limits (by design)

- The identity of an agent is the name its MCP client declares. It is recorded, not authenticated: a trust assumption for cooperating local agents. Any process running as you can also open the database file directly.
- `memorai guard` and the pre-push hook are an additional check before publishing, not a guarantee.
