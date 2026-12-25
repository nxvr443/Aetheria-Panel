# Web UI

Standalone single-file operator console (`index.html`) for `Aetheria-Panel`.

## Features

- Cold monochrome dark interface with tabular monospace metrics and a single emerald accent (`#10b981`).
- Built-in **Preview demo data** mode so the full UI can be inspected without a live node.
- Live HiDPI canvas throughput chart (`1h live` / `24h` switch and hover crosshair tooltip).
- Tabbed views for **Users** (search, add/update with password generator, kick, revoke), **Active streams**, and **Node health**.
- Safe DOM rendering with delegated event listeners (`data-*` attributes, no inline handlers).
- Talks directly to the HTTP Control API (`Authorization` header only) during local development; in production, point it at `../backend/`.

## Local Preview

Open `index.html` directly in any modern browser and click **Preview demo data**.
