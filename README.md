# Aetheria-Panel

Standalone management panel and Telegram bot for [Aetheria](https://github.com/nxvr443/Aetheria) nodes (`v2.1.0+`).

It separates management from the core transport binary: `Aetheria` handles QUIC/WebRTC forwarding and exposes a minimal HTTP/JSON control API, while `Aetheria-Panel` handles persistent users, traffic charts, privacy redaction, share links, and Telegram bot lifecycle.

## Features

- **Zero-dependency Go backend (`backend/`)**: stdlib only, builds with `CGO_ENABLED=0` for Linux and Windows.
- **Persistent state + core auto-sync**: stores users, bot settings, and panel preferences atomically in `data/panel.json` (`0600`). Monitors core `GET /health` and re-syncs enabled users automatically when the core restarts.
- **Privacy mode on by default**: redacts stream destination hostnames/IPs (`[redacted]`) in `/api/dump/streams`. Pairs with core-level `trafficStats.hideReqAddr: true`.
- **Single-file web UI (`web/index.html`)**: no bundler or build step required. Includes a live HiDPI canvas throughput chart (`1h` / `24h`), user CRUD, password generator, `aetheria://` link copy, kick/revoke actions, node health view, and a built-in demo mode.
- **Managed Telegram bot (`backend/bot.go`)**: start/stop from the UI or API, fail-closed `admin_ids` allowlist, commands `/status`, `/users`, `/add`, `/del`, and `/privacy`.

## Layout

- `backend/` — HTTP server, disk store, core API sync loop, and Telegram bot worker.
- `web/` — Standalone `index.html` operator console.
- `deploy/` — Hardened `systemd` unit, `panel.env.example`, and `install-service.sh`.
- `docs/core-api.md` — Core Control API contract.

## Quick Start

### 1. Enable the Control API in Aetheria core (`server.yaml`)

```yaml
trafficStats:
  listen: 127.0.0.1:9090
  secret: "YOUR_API_SECRET"
  hideReqAddr: true
```

### 2. Run the panel

Download a binary from [Releases](https://github.com/nxvr443/Aetheria-Panel/releases) or build from source:

```bash
cd backend
go build -trimpath -ldflags="-s -w" -o ../aetheria-panel .
```

Start with environment variables:

```bash
PANEL_LISTEN="127.0.0.1:8081" \
AETHERIA_CORE_URL="http://127.0.0.1:9090" \
AETHERIA_API_SECRET="YOUR_API_SECRET" \
PANEL_WEB_DIR="./web" \
./aetheria-panel
```

Open it over SSH tunnel from your machine:

```bash
ssh -L 8081:127.0.0.1:8081 user@your-server
# open http://127.0.0.1:8081
```

### 3. Install as a `systemd` service

```bash
sudo bash deploy/install-service.sh
sudo nano /opt/aetheria-panel/panel.env
sudo systemctl start aetheria-panel
```

## Configuration

| Variable | Default | Description |
| :--- | :--- | :--- |
| `PANEL_LISTEN` | `127.0.0.1:8080` | Panel HTTP listen address (`deploy/panel.env.example` uses `:8081`). |
| `AETHERIA_CORE_URL` | `http://127.0.0.1:9999` | Core control API URL (`deploy/panel.env.example` uses `:9090`). |
| `AETHERIA_API_SECRET` | _(empty)_ | Shared secret sent in `Authorization` header to core. |
| `PANEL_TOKEN` | _(empty)_ | Optional `Authorization` token required for `/api/*`. |
| `AETHERIA_PUBLIC_HOST` | _(empty)_ | Host or IP used for generated `aetheria://` links. |
| `AETHERIA_PUBLIC_PORT` | `3478` | Port used for generated `aetheria://` links. |
| `AETHERIA_SNI` | _(empty)_ | Optional `sni` parameter in generated links. |
| `AETHERIA_PIN_SHA256` | _(empty)_ | Optional `pinSHA256` parameter in generated links. |
| `PANEL_DATA_FILE` | `data/panel.json` | Persistent JSON state path. |
| `PANEL_WEB_DIR` | `../web` | Directory containing `index.html`. |

## License

[MIT License](LICENSE).
