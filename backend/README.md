# Backend

Standalone zero-dependency Go service for `Aetheria-Panel`.

## Responsibilities

- Holds persistent users and managed Telegram bot settings on disk (`data/panel.json`, atomic writes with `0600` permissions).
- Connects to the `Aetheria` core HTTP/JSON Control API (`AETHERIA_CORE_URL`, default `http://127.0.0.1:9999`) using `AETHERIA_API_SECRET`.
- Automatically syncs all enabled users to the core on startup and whenever the core restarts (`uptime_sec` drops).
- Serves the standalone Web UI (`../web/index.html`) and exposes `/api/*` endpoints.

## Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `PANEL_LISTEN` | `127.0.0.1:8080` | HTTP listen address for the panel. |
| `AETHERIA_CORE_URL` | `http://127.0.0.1:9999` | Base URL of the `Aetheria` core control API. |
| `AETHERIA_API_SECRET` | _(empty)_ | Shared secret sent in `Authorization` header to core. |
| `PANEL_TOKEN` | _(empty)_ | Optional `Authorization` token required for `/api/*`. |
| `PANEL_DATA_FILE` | `data/panel.json` | Persistent state file path. |
| `PANEL_WEB_DIR` | `../web` | Path to static web UI assets. |

## Endpoints

- `GET /api/health`
- `GET /api/users`, `POST /api/users`, `DELETE /api/users/{id}`
- `GET /api/bot`, `PUT /api/bot`, `POST /api/bot/start`, `POST /api/bot/stop`
- `GET /api/traffic`, `GET /api/traffic/history`, `GET /api/online`, `GET /api/dump/streams`, `POST /api/kick`

## Run

```bash
go test ./...
go run .
```
