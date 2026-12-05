#!/usr/bin/env bash
# HashiCorp Vault on the storage node (outside the cluster): TLS with its own CA,
# file storage, and a timer that auto-unseals it after a reboot/stop.
#
# Inputs (env): VAULT_VERSION, STORAGE_IP, DOMAIN
set -euo pipefail

: "${VAULT_VERSION:?}" "${STORAGE_IP:?}" "${DOMAIN:?}"
export DEBIAN_FRONTEND=noninteractive

echo "=== Installing HashiCorp Vault ${VAULT_VERSION} ==="
VM_ARCH=$(dpkg --print-architecture)
apt-get install -y unzip curl openssl

if ! vault --version 2>/dev/null | grep -q "Vault v${VAULT_VERSION} "; then
  curl -fsSL "https://releases.hashicorp.com/vault/${VAULT_VERSION}/vault_${VAULT_VERSION}_linux_${VM_ARCH}.zip" \
    -o /tmp/vault.zip
  unzip -o /tmp/vault.zip -d /usr/local/bin/
  rm /tmp/vault.zip
  chmod +x /usr/local/bin/vault
fi
vault --version

# User and directories
useradd --system --home /etc/vault.d --shell /bin/false vault 2>/dev/null || true
mkdir -p /etc/vault.d /opt/vault/data
chown -R vault:vault /opt/vault

# TLS: a dedicated CA for Vault, generated here because Vault starts before
# the cluster (and its cert-manager lab CA) exists. Only generated once, so
# re-provisioning keeps the CA the host and the cluster already trust.
# The server cert stays within Apple's 825-day limit for private CAs.
TLS_DIR=/etc/vault.d/tls
mkdir -p $TLS_DIR
if [ ! -f $TLS_DIR/ca.crt ]; then
  openssl req -x509 -newkey rsa:4096 -sha256 -days 3650 -nodes \
    -keyout $TLS_DIR/ca.key -out $TLS_DIR/ca.crt \
    -subj "/CN=k8s-lab Vault CA" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign"
  openssl req -newkey rsa:2048 -sha256 -nodes \
    -keyout $TLS_DIR/vault.key -out /tmp/vault.csr \
    -subj "/CN=storage"
  cat > /tmp/vault-ext.cnf <<EXT
subjectAltName=IP:${STORAGE_IP},IP:127.0.0.1,DNS:storage,DNS:storage.${DOMAIN},DNS:vault.${DOMAIN},DNS:localhost
extendedKeyUsage=serverAuth
keyUsage=critical,digitalSignature,keyEncipherment
basicConstraints=critical,CA:FALSE
EXT
  openssl x509 -req -in /tmp/vault.csr -sha256 -days 825 \
    -CA $TLS_DIR/ca.crt -CAkey $TLS_DIR/ca.key -CAcreateserial \
    -out $TLS_DIR/vault.crt -extfile /tmp/vault-ext.cnf
  rm -f /tmp/vault.csr /tmp/vault-ext.cnf
fi
chown root:root $TLS_DIR/ca.key && chmod 600 $TLS_DIR/ca.key
chown vault:vault $TLS_DIR/vault.key $TLS_DIR/vault.crt && chmod 600 $TLS_DIR/vault.key
chmod 644 $TLS_DIR/ca.crt $TLS_DIR/vault.crt

# Vault CLI defaults on this node
cat > /etc/profile.d/vault.sh <<'VAULTENV'
export VAULT_ADDR=https://127.0.0.1:8200
export VAULT_CACERT=/etc/vault.d/tls/ca.crt
VAULTENV

# Vault configuration
cat > /etc/vault.d/vault.hcl <<VAULTCONF
storage "file" {
  path = "/opt/vault/data"
}

listener "tcp" {
  address       = "0.0.0.0:8200"
  tls_cert_file = "/etc/vault.d/tls/vault.crt"
  tls_key_file  = "/etc/vault.d/tls/vault.key"
}

api_addr     = "https://${STORAGE_IP}:8200"
cluster_addr = "https://${STORAGE_IP}:8201"
ui           = true
VAULTCONF
chown vault:vault /etc/vault.d/vault.hcl
chmod 640 /etc/vault.d/vault.hcl

# Systemd service
cat > /etc/systemd/system/vault.service <<'VAULTSERVICE'
[Unit]
Description=HashiCorp Vault
Documentation=https://developer.hashicorp.com/vault/docs
After=network-online.target
Wants=network-online.target

[Service]
User=vault
Group=vault
ExecStart=/usr/local/bin/vault server -config=/etc/vault.d/vault.hcl
ExecReload=/bin/kill --signal HUP $MAINPID
KillMode=process
KillSignal=SIGTERM
Restart=on-failure
RestartSec=5
TimeoutStopSec=30
LimitNOFILE=65536
LimitMEMLOCK=infinity
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
VAULTSERVICE

systemctl daemon-reload
systemctl enable vault
systemctl start vault

# Auto-unseal: after a reboot or stop/start Vault comes back sealed. A timer
# reads the stored unseal keys and unseals, so the API server's KMS dependency
# (etcd encryption at rest) never waits on a manual unseal. Lab-grade: the keys
# live on this node (root-only), which does not widen the threat model the
# encryption addresses (a stolen etcd snapshot). Production would use a cloud
# or Transit auto-unseal seal.
cat > /usr/local/bin/vault-unseal.sh <<'VAULTUNSEAL'
#!/usr/bin/env bash
set -uo pipefail
export VAULT_ADDR=https://127.0.0.1:8200
export VAULT_CACERT=/etc/vault.d/tls/ca.crt
INIT=/etc/vault.d/vault-init.json
[ -f "$INIT" ] || { echo "vault-init.json absent; Vault not initialized yet"; exit 0; }
status() { vault status -format=json 2>/dev/null; }
field()  { printf '%s' "$1" | python3 -c 'import json,sys;print(json.load(sys.stdin).get(sys.argv[1], ""))' "$2" 2>/dev/null; }
s=""
for _ in $(seq 1 30); do
  s=$(status)
  [ -n "$s" ] && [ -n "$(field "$s" sealed)" ] && break
  s=""; sleep 2
done
[ -n "$s" ] || { echo "vault API not reachable; leaving for the next timer tick"; exit 0; }
[ "$(field "$s" initialized)" = "True" ] || { echo "vault not initialized yet"; exit 0; }
[ "$(field "$s" sealed)" = "False" ] && { echo "vault already unsealed"; exit 0; }
while IFS= read -r key; do
  vault operator unseal "$key" >/dev/null 2>&1
  s=$(status)
  [ "$(field "$s" sealed)" = "False" ] && break
done < <(python3 -c 'import json;[print(k) for k in json.load(open("/etc/vault.d/vault-init.json"))["keys"][:3]]')
if [ "$(field "$s" sealed)" = "False" ]; then echo "vault unsealed"; else echo "vault still sealed after applying stored keys" >&2; exit 1; fi
VAULTUNSEAL
chmod 755 /usr/local/bin/vault-unseal.sh

cat > /etc/systemd/system/vault-unseal.service <<'VAULTUNSEALSVC'
[Unit]
Description=Auto-unseal the lab Vault
After=vault.service
Wants=vault.service

[Service]
Type=oneshot
ExecStart=/usr/local/bin/vault-unseal.sh
VAULTUNSEALSVC

cat > /etc/systemd/system/vault-unseal.timer <<'VAULTUNSEALTMR'
[Unit]
Description=Ensure the lab Vault stays unsealed (boot, restart, crash-restart)

[Timer]
OnBootSec=15s
OnUnitActiveSec=30s
AccuracySec=5s

[Install]
WantedBy=timers.target
VAULTUNSEALTMR

systemctl daemon-reload
systemctl enable --now vault-unseal.timer

echo "=== Vault started at https://${STORAGE_IP}:8200 (CA: /etc/vault.d/tls/ca.crt) ==="
echo "=== UI available at https://${STORAGE_IP}:8200/ui ==="
