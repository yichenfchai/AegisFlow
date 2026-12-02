#!/usr/bin/env bash
# Install the AegisFlow host agent as a systemd service.
#
# Usage (as root):
#   sudo ./install-linux.sh <AegisFlow URL> <one-time-enrollment-token> [host-name] [path-to-aegis-agent]
#
# The enrollment token is exchanged once; the resulting per-host token is stored
# in /etc/aegisflow/agent.json with mode 0600. The service runs as root because
# systemd service/process actions require it; the agent itself only accepts the
# typed allowlist and never opens an inbound port.
set -euo pipefail

SERVER="${1:?AegisFlow base URL is required}"
TOKEN="${2:?one-time enrollment token is required}"
NAME="${3:-$(hostname -s)}"
BIN_SRC="${4:-./aegis-agent}"
CONFIG_DIR="/etc/aegisflow"
CONFIG="${CONFIG_DIR}/agent.json"
UNIT="/etc/systemd/system/aegisflow-agent.service"

if [[ "$(id -u)" -ne 0 ]]; then
  echo "error: run as root" >&2
  exit 1
fi
if [[ ! -x "${BIN_SRC}" ]]; then
  echo "error: agent binary not found or not executable: ${BIN_SRC}" >&2
  exit 1
fi

install -m 0755 "${BIN_SRC}" /usr/local/bin/aegis-agent
install -d -m 0700 "${CONFIG_DIR}"
install -m 0644 "$(dirname "$0")/aegisflow-agent.service" "${UNIT}"

if [[ ! -f "${CONFIG}" ]]; then
  /usr/local/bin/aegis-agent \
    -server "${SERVER}" \
    -enroll-token "${TOKEN}" \
    -name "${NAME}" \
    -config "${CONFIG}" \
    -once
  chmod 0600 "${CONFIG}"
else
  echo "existing ${CONFIG} found; skipping enrollment"
fi

systemctl daemon-reload
systemctl enable --now aegisflow-agent.service
systemctl --no-pager --full status aegisflow-agent.service || true
