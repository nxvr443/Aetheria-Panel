#!/usr/bin/env bash
set -euo pipefail

if [[ "${EUID}" -ne 0 ]]; then
  echo "error: run with sudo or as root" >&2
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PANEL_DIR="/opt/aetheria-panel"
ENV_FILE="${PANEL_DIR}/panel.env"
SERVICE_FILE="/etc/systemd/system/aetheria-panel.service"

mkdir -p "${PANEL_DIR}/data" "${PANEL_DIR}/web"
chmod 0700 "${PANEL_DIR}/data"

if [[ ! -f "${ENV_FILE}" ]]; then
  cp "${SCRIPT_DIR}/panel.env.example" "${ENV_FILE}"
  chmod 0600 "${ENV_FILE}"
  echo "==> Created ${ENV_FILE} (edit AETHERIA_API_SECRET before starting)"
else
  echo "==> Keeping existing ${ENV_FILE}"
fi

install -m 0644 "${SCRIPT_DIR}/aetheria-panel.service" "${SERVICE_FILE}"
systemctl daemon-reload
systemctl enable aetheria-panel

if grep -q "replace-with-trafficStats-secret" "${ENV_FILE}"; then
  echo "==> Edit ${ENV_FILE} with your real AETHERIA_API_SECRET, then run:"
  echo "    sudo systemctl start aetheria-panel"
else
  systemctl restart aetheria-panel
  systemctl status --no-pager --lines=5 aetheria-panel || true
fi
