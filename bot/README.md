# Telegram Bot

The managed Telegram bot worker is implemented in [`../backend/bot.go`](../backend/bot.go) using only the Go standard library against the Telegram Bot HTTP API.

## Commands

- `/start`, `/help` — command list.
- `/status` — node connectivity, version, obfs mode, synced user count, and privacy mode state.
- `/users` — list registered user IDs (passwords omitted).
- `/add <id> [password]` — create or update a user, sync to core, and return the `aetheria://` link if `AETHERIA_PUBLIC_HOST` is configured.
- `/del <id>` — revoke a user and remove from core.
- `/privacy <on|off>` — toggle stream target redaction in the panel backend.

Access is fail-closed: only Telegram user IDs listed in `admin_ids` can run commands.
