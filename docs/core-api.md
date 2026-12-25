# Aetheria Core Control API (Draft)

This document defines the HTTP/JSON boundary between an `Aetheria` node (core) and `Aetheria-Panel`.

## Authentication

- All API endpoints (excluding unauthenticated local health checks if bound to loopback) require the `Authorization` header.
- Tokens are verified in constant time (`crypto/subtle.ConstantTimeCompare`).
- Tokens MUST NOT be accepted via URL query parameters.
- Bind the API listener to `127.0.0.1:9999` by default (`trafficStats.listen: "127.0.0.1:9999"`); expose remotely only over TLS or a private tunnel (e.g., WireGuard / mTLS reverse proxy).
- The panel probes the default local endpoint (`http://127.0.0.1:9999/health`) on startup and only prompts for a custom endpoint URL if no node responds.

## Existing Endpoints (`extras/trafficlogger/http.go`)

| Method | Path | Description |
| :--- | :--- | :--- |
| `GET` | `/traffic` | Per-user TX/RX byte counters (`?clear=true` resets counters). |
| `GET` | `/traffic/history` | Time-series speed and byte history (`?range=live` or `24h`). |
| `GET` | `/online` | Active connection count per user ID. |
| `GET` | `/dump/streams` | Snapshot of currently active proxy streams. |
| `POST` | `/kick` | Disconnects specified user IDs (`JSON string array`). |

## Proposed Endpoints (For `Aetheria` v2.1+)

| Method | Path | Description |
| :--- | :--- | :--- |
| `GET` | `/health` | Node liveness, version, uptime, and WebRTC/QUIC mode summary. |
| `GET` | `/users` | Lists dynamically managed user credentials (never returns raw passwords unless explicitly scoped). |
| `POST` | `/users` | Adds or updates a user credential and refreshes derived STUN secrets without restarting the server. |
| `DELETE` | `/users/{id}` | Revokes a user credential and kicks all active sessions for that user. |

## Error Format

```json
{
  "error": "human-readable message"
}
```
