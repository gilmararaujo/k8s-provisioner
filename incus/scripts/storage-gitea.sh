#!/usr/bin/env bash
# Gitea on the storage node: a self-hosted git forge that lives OUTSIDE the
# cluster (like Vault, SeaweedFS, NFS and CoreDNS), so repositories, the built-in
# container registry and CI history survive a rebuild of the cluster nodes (incus delete).
# It is the source side of the lab's CI/CD loop — git host + OCI registry +
# Gitea Actions (GitHub-Actions-compatible) in one lightweight binary.
#
# The build jobs run as an in-cluster act_runner (with Kaniko); this node only
# serves git, the registry and the Actions API, so no container runtime is needed
# here.
#
# Inputs (env):
#   GITEA_VERSION   e.g. 28.4.0   (GitHub release tag without the leading v)
#   STORAGE_IP      the private IP Gitea binds to
#   DOMAIN          lab DNS domain (e.g. lab.internal); Gitea is served as gitea.$DOMAIN
#   GITEA_PORT      HTTP port (default 3000)
set -euo pipefail

: "${GITEA_VERSION:?}"
: "${STORAGE_IP:?}"
: "${DOMAIN:?}"
GITEA_PORT="${GITEA_PORT:-3000}"
# Public hostname served by the lab DNS (static record in storage-dns.sh, like
# vault.$DOMAIN). Clients reach Gitea and its registry by name, never the raw IP.
GITEA_HOST="gitea.${DOMAIN}"

ARCH=$(dpkg --print-architecture)   # arm64 | amd64 — matches Gitea asset names
WORK_DIR=/var/lib/gitea
CONF_DIR=/etc/gitea
APP_INI="$CONF_DIR/app.ini"
ADMIN_ENV="$CONF_DIR/admin.env"     # root-only; the provisioner can read it to push creds to Vault
ADMIN_USER="labadmin"
TLS_DIR="$CONF_DIR/tls"
TLS_CRT="$TLS_DIR/gitea.crt"
TLS_KEY="$TLS_DIR/gitea.key"

# Serve HTTPS only once the lab-CA certificate has been dropped here by the
# `gitea` workload step (provisioner): the storage node comes up on `cluster-up.sh`
# before the cluster/cert-manager exist, so Gitea starts on plain HTTP and is
# later promoted to HTTPS in place. Keying off cert presence means a re-provision
# never downgrades an already-HTTPS install back to HTTP.
if [ -s "$TLS_CRT" ] && [ -s "$TLS_KEY" ]; then
  SCHEME=https
else
  SCHEME=http
fi

echo "=== Installing Gitea ${GITEA_VERSION} (${ARCH}) ==="
# git is required by Gitea for all repository operations.
apt-get install -y curl git openssl

# Binary (a single static `gitea`), re-downloaded only when the pinned version
# changes. The per-asset .sha256 is verified first: third-party binary on the
# storage node.
if ! gitea --version 2>/dev/null | grep -q "Gitea version ${GITEA_VERSION} "; then
  d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
  base="https://github.com/go-gitea/gitea/releases/download/v${GITEA_VERSION}"
  file="gitea-${GITEA_VERSION}-linux-${ARCH}"
  curl -fsSL -o "$d/gitea" "$base/$file"
  curl -fsSL -o "$d/gitea.sha256" "$base/$file.sha256"
  want=$(awk '{print $1}' "$d/gitea.sha256")
  got=$(sha256sum "$d/gitea" | awk '{print $1}')
  [ "$want" = "$got" ] || { echo "checksum mismatch: want $want got $got" >&2; exit 1; }
  install -m0755 "$d/gitea" /usr/local/bin/gitea
fi
gitea --version

# Gitea runs as the unprivileged 'git' user and owns its work dir.
useradd --system --create-home --home-dir "$WORK_DIR" --shell /bin/bash git 2>/dev/null || true
mkdir -p "$WORK_DIR/data" "$WORK_DIR/log" "$CONF_DIR" "$TLS_DIR"
chown -R git:git "$WORK_DIR"
chown git:git "$TLS_DIR"
# If a cert is already present (promoted to HTTPS earlier), keep it readable by
# the git user the service runs as.
[ -f "$TLS_CRT" ] && chown git:git "$TLS_CRT" "$TLS_KEY" && chmod 640 "$TLS_CRT" && chmod 600 "$TLS_KEY"

# app.ini: written once and preserved across re-provisions so the SECRET_KEY /
# INTERNAL_TOKEN (and thus existing sessions and encrypted data) stay valid.
# INSTALL_LOCK skips the web setup wizard. Packages (the OCI/container registry)
# and Actions are enabled; built-in SSH is off to avoid clashing with the host
# sshd (git over HTTP is enough for the lab).
if [ ! -f "$APP_INI" ]; then
  SECRET_KEY=$(gitea generate secret SECRET_KEY)
  INTERNAL_TOKEN=$(gitea generate secret INTERNAL_TOKEN)
  JWT_SECRET=$(gitea generate secret JWT_SECRET)
  cat > "$APP_INI" <<EOF
APP_NAME = Gitea Lab
RUN_USER = git
RUN_MODE = prod
WORK_PATH = ${WORK_DIR}

[server]
PROTOCOL = ${SCHEME}
HTTP_ADDR = 0.0.0.0
HTTP_PORT = ${GITEA_PORT}
DOMAIN = ${GITEA_HOST}
ROOT_URL = ${SCHEME}://${GITEA_HOST}:${GITEA_PORT}/
CERT_FILE = ${TLS_CRT}
KEY_FILE = ${TLS_KEY}
DISABLE_SSH = true
START_SSH_SERVER = false
LFS_START_SERVER = false

[database]
DB_TYPE = sqlite3
PATH = ${WORK_DIR}/data/gitea.db

[repository]
ROOT = ${WORK_DIR}/data/gitea-repositories

[security]
INSTALL_LOCK = true
SECRET_KEY = ${SECRET_KEY}
INTERNAL_TOKEN = ${INTERNAL_TOKEN}

[oauth2]
JWT_SECRET = ${JWT_SECRET}

[service]
DISABLE_REGISTRATION = true
REQUIRE_SIGNIN_VIEW = false

[packages]
ENABLED = true

[actions]
ENABLED = true

[log]
MODE = console
LEVEL = info
ROOT_PATH = ${WORK_DIR}/log
EOF
fi
# Reconcile the public hostname and scheme on every run (the app.ini body above
# is only written once, to preserve SECRET_KEY/INTERNAL_TOKEN/JWT_SECRET). This
# lets an existing Gitea switch from a raw IP to gitea.$DOMAIN, and from HTTP to
# HTTPS once the cert lands, without wiping its data.
sed -i "s|^DOMAIN = .*|DOMAIN = ${GITEA_HOST}|" "$APP_INI"
sed -i "s|^PROTOCOL = .*|PROTOCOL = ${SCHEME}|" "$APP_INI"
sed -i "s|^ROOT_URL = .*|ROOT_URL = ${SCHEME}://${GITEA_HOST}:${GITEA_PORT}/|" "$APP_INI"
# Older app.ini files (written before TLS support) lack the cert lines — add them
# under [server] so an HTTPS promotion has somewhere to point.
if ! grep -q "^CERT_FILE = " "$APP_INI"; then
  sed -i "/^\[server\]/a KEY_FILE = ${TLS_KEY}" "$APP_INI"
  sed -i "/^\[server\]/a CERT_FILE = ${TLS_CRT}" "$APP_INI"
fi

# Gitea writes generated secrets (e.g. oauth2 JWT) back to app.ini on startup,
# so the git user must own it.
chown git:git "$APP_INI"; chmod 640 "$APP_INI"

# Systemd service: `gitea web` serves the UI, git-over-HTTP, the registry and the
# Actions API on $GITEA_PORT, bound to 0.0.0.0 so the host and the cluster reach it.
cat > /etc/systemd/system/gitea.service <<UNIT
[Unit]
Description=Gitea (git + container registry + Actions) — lab CI/CD source
After=network-online.target
Wants=network-online.target

[Service]
User=git
Group=git
WorkingDirectory=${WORK_DIR}
Environment=GITEA_WORK_DIR=${WORK_DIR}
Environment=HOME=${WORK_DIR}
ExecStart=/usr/local/bin/gitea web --config ${APP_INI}
Restart=on-failure
RestartSec=5
NoNewPrivileges=yes
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
UNIT

systemctl daemon-reload
systemctl enable gitea
# restart (not just start) so a re-provision actually applies unit/config changes.
systemctl restart gitea

echo "=== Waiting for Gitea to answer on ${SCHEME}://${STORAGE_IP}:${GITEA_PORT} ==="
for _ in $(seq 1 60); do
  # -k: a local liveness probe hits the IP, which the hostname cert won't match.
  curl -sk -o /dev/null "${SCHEME}://${STORAGE_IP}:${GITEA_PORT}/api/healthz" && break
  sleep 2
done

# Admin user: created once; the password is preserved in $ADMIN_ENV (root-only)
# so re-provisions do not reset it. The provisioner can read it over SSH.
if [ ! -f "$ADMIN_ENV" ]; then
  ADMIN_PW=$(openssl rand -hex 16)
  sudo -u git env GITEA_WORK_DIR="$WORK_DIR" HOME="$WORK_DIR" \
    gitea admin user create --admin --username "$ADMIN_USER" \
    --password "$ADMIN_PW" --email "${ADMIN_USER}@lab.internal" \
    --must-change-password=false --config "$APP_INI" >/dev/null 2>&1 \
    && {
      cat > "$ADMIN_ENV" <<EOF
GITEA_URL=${SCHEME}://${GITEA_HOST}:${GITEA_PORT}
GITEA_ADMIN_USER=${ADMIN_USER}
GITEA_ADMIN_PASSWORD=${ADMIN_PW}
EOF
      chown root:root "$ADMIN_ENV"; chmod 600 "$ADMIN_ENV"
      echo "  admin user '${ADMIN_USER}' created (password in ${ADMIN_ENV})"
    } || echo "  WARN: could not create admin user (may already exist)"
fi
# Keep GITEA_URL in sync with the public hostname on re-provisions (admin.env is
# written once, so an older IP-based URL would otherwise linger).
[ -f "$ADMIN_ENV" ] && sed -i "s|^GITEA_URL=.*|GITEA_URL=${SCHEME}://${GITEA_HOST}:${GITEA_PORT}|" "$ADMIN_ENV"

echo "=== Gitea listening on ${SCHEME}://${GITEA_HOST}:${GITEA_PORT} (UI + git-over-HTTP + OCI registry + Actions) ==="
