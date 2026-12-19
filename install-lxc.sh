#!/usr/bin/env bash
set -euo pipefail

# -----------------------------------------------------------------------------
# Hopscotch Proxmox LXC Installer
# Run as root on a Proxmox VE host.
# -----------------------------------------------------------------------------

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Container settings (all overridable via environment variables)
CT_ID="${CT_ID:-}"
CT_HOSTNAME="${CT_HOSTNAME:-hopscotch}"
CT_STORAGE="${CT_STORAGE:-}"
TEMPLATE_STORAGE="${TEMPLATE_STORAGE:-local}"
CT_DISK="${CT_DISK:-20}"           # GB
CT_RAM="${CT_RAM:-256}"            # MB
CT_SWAP="${CT_SWAP:-256}"          # MB
CT_CORES="${CT_CORES:-1}"
CT_BRIDGE="${CT_BRIDGE:-vmbr0}"
CT_IP="${CT_IP:-dhcp}"             # "dhcp" or CIDR e.g. "192.168.1.50/24"
CT_GW="${CT_GW:-}"                 # Required if CT_IP is static and gateway needed
CT_VLAN="${CT_VLAN:-}"             # Optional VLAN tag
CT_ONBOOT="${CT_ONBOOT:-1}"

# Hopscotch app settings
PORT="${PORT:-8080}"
DATA_DIR="${DATA_DIR:-/var/lib/drop}"
RETENTION="${RETENTION:-24h}"
MAX_FILE_SIZE="${MAX_FILE_SIZE:-}"
PIN="${PIN:-}"

# Binary source: local prebuilt binary, URL, or auto-build if go is present
BINARY_PATH="${BINARY_PATH:-${SCRIPT_DIR}/hopscotch}"
BINARY_URL="${BINARY_URL:-}"

TMP_BIN=""
cleanup() {
  if [[ -n "$TMP_BIN" && -f "$TMP_BIN" ]]; then
    rm -f "$TMP_BIN"
  fi
}
trap cleanup EXIT

die() {
  echo "ERROR: $*" >&2
  exit 1
}

info() {
  echo "==> $*"
}

# 1. Pre-flight checks
[[ $EUID -eq 0 ]] || die "Run this script as root on the Proxmox host."
command -v pct >/dev/null 2>&1 || die "'pct' not found. Run this script on a Proxmox VE host."
command -v pveam >/dev/null 2>&1 || die "'pveam' not found. Run this script on a Proxmox VE host."
command -v pvesh >/dev/null 2>&1 || die "'pvesh' not found. Run this script on a Proxmox VE host."

# 2. Resolve or obtain the linux/amd64 Hopscotch binary
if [[ -n "$BINARY_URL" ]]; then
  command -v curl >/dev/null 2>&1 || die "'curl' is required when BINARY_URL is set."
  TMP_BIN="$(mktemp /tmp/hopscotch-bin.XXXXXX)"
  info "Downloading Hopscotch binary from ${BINARY_URL}..."
  curl -fsSL "$BINARY_URL" -o "$TMP_BIN" || die "Failed to download binary from ${BINARY_URL}."
  BINARY_PATH="$TMP_BIN"
elif [[ ! -f "$BINARY_PATH" ]]; then
  if [[ -f "${SCRIPT_DIR}/go.mod" ]] && command -v go >/dev/null 2>&1; then
    TMP_BIN="$(mktemp /tmp/hopscotch-bin.XXXXXX)"
    info "Building Hopscotch linux/amd64 binary on host..."
    (cd "$SCRIPT_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$TMP_BIN" .)
    BINARY_PATH="$TMP_BIN"
  else
    die "Binary not found at '${BINARY_PATH}'. Build it first with:
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o hopscotch .
Then copy 'hopscotch' next to install-lxc.sh (or set BINARY_PATH=/path/to/hopscotch or BINARY_URL=https://...)."
  fi
fi

chmod +x "$BINARY_PATH"

# 3. Pick CT_ID and storage
if [[ -z "$CT_ID" ]]; then
  CT_ID="$(pvesh get /cluster/nextid)"
fi
if pct status "$CT_ID" >/dev/null 2>&1; then
  die "Container ID ${CT_ID} already exists. Choose another with CT_ID=<id>."
fi

if [[ -z "$CT_STORAGE" ]]; then
  CT_STORAGE="$(pvesm status -content rootdir 2>/dev/null | awk 'NR>1 && $3=="active" {print $1; exit}')"
  [[ -n "$CT_STORAGE" ]] || die "Could not detect an active storage supporting rootdir. Set CT_STORAGE=<storage>."
fi

# 4. Download latest Debian standard template if missing
info "Checking Debian standard LXC template on '${TEMPLATE_STORAGE}'..."
pveam update >/dev/null

TEMPLATE="$(pveam available --section system | awk '$2 ~ /^debian-[0-9]+-standard_.*_amd64\.tar\.(zst|gz|xz)$/ {print $2}' | sort -V | tail -n 1)"
[[ -n "$TEMPLATE" ]] || die "Could not find a Debian standard amd64 template via pveam."

if ! pveam list "$TEMPLATE_STORAGE" 2>/dev/null | awk '{print $1}' | grep -qF "vztmpl/${TEMPLATE}"; then
  info "Downloading template ${TEMPLATE}..."
  pveam download "$TEMPLATE_STORAGE" "$TEMPLATE"
else
  info "Template ${TEMPLATE} already present."
fi

# 5. Build network config
NET0="name=eth0,bridge=${CT_BRIDGE},ip=${CT_IP}"
if [[ "$CT_IP" != "dhcp" && -n "$CT_GW" ]]; then
  NET0="${NET0},gw=${CT_GW}"
fi
if [[ -n "$CT_VLAN" ]]; then
  NET0="${NET0},tag=${CT_VLAN}"
fi

# 6. Create and start unprivileged container
info "Creating unprivileged LXC ${CT_ID} (${CT_HOSTNAME}, ${CT_DISK}GB disk, ${CT_RAM}MB RAM, ${CT_CORES} core)..."
pct create "$CT_ID" "${TEMPLATE_STORAGE}:vztmpl/${TEMPLATE}" \
  --hostname "$CT_HOSTNAME" \
  --unprivileged 1 \
  --features nesting=1 \
  --cores "$CT_CORES" \
  --memory "$CT_RAM" \
  --swap "$CT_SWAP" \
  --rootfs "${CT_STORAGE}:${CT_DISK}" \
  --net0 "$NET0" \
  --onboot "$CT_ONBOOT" \
  --start 1

# 7. Wait for container boot & IP address
info "Waiting for container ${CT_ID} to acquire an IPv4 address..."
CT_ADDR=""
for _ in $(seq 1 30); do
  CT_ADDR="$(pct exec "$CT_ID" -- ip -4 -o addr show dev eth0 scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n 1 || true)"
  if [[ -n "$CT_ADDR" ]]; then
    break
  fi
  sleep 1
done

# 8. Install binary, user, data directory, env config, and systemd service
info "Installing Hopscotch inside container ${CT_ID}..."
pct push "$CT_ID" "$BINARY_PATH" /usr/local/bin/hopscotch --perms 0755

pct exec "$CT_ID" -- bash -euo pipefail -s "$DATA_DIR" "$PORT" "$RETENTION" "$MAX_FILE_SIZE" "$PIN" <<'EOF'
DATA_DIR="$1"
PORT="$2"
RETENTION="$3"
MAX_FILE_SIZE="$4"
PIN="$5"

if ! id -u drop >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin drop
fi

mkdir -p "$DATA_DIR"
chown -R drop:drop "$DATA_DIR"
chmod 0750 "$DATA_DIR"

cat > /etc/default/hopscotch <<ENVEOF
PORT=${PORT}
DATA_DIR=${DATA_DIR}
RETENTION=${RETENTION}
MAX_FILE_SIZE=${MAX_FILE_SIZE}
PIN=${PIN}
ENVEOF
chown root:drop /etc/default/hopscotch
chmod 0640 /etc/default/hopscotch

cat > /etc/systemd/system/hopscotch.service <<SVCEOF
[Unit]
Description=Hopscotch LAN File Drop
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=drop
Group=drop
Environment=GOMEMLIMIT=200MiB
EnvironmentFile=-/etc/default/hopscotch
ExecStart=/usr/local/bin/hopscotch
Restart=on-failure
RestartSec=3
LimitNOFILE=65536

NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
ReadWritePaths=${DATA_DIR}

[Install]
WantedBy=multi-user.target
SVCEOF

systemctl daemon-reload
systemctl enable --now hopscotch
sleep 1
systemctl is-active --quiet hopscotch || {
  journalctl -u hopscotch --no-pager -n 30 >&2
  exit 1
}
EOF

echo ""
echo "============================================================"
echo " Hopscotch installed and running in LXC ${CT_ID}"
if [[ -n "$CT_ADDR" ]]; then
  echo " Open:  http://${CT_ADDR}:${PORT}"
else
  echo " Open:  http://<container-ip>:${PORT} (check IP with: pct exec ${CT_ID} -- ip -4 addr)"
fi
echo " Data:  ${DATA_DIR} (retention: ${RETENTION})"
echo "============================================================"
