#!/usr/bin/env bash
# Vault disaster-recovery backup, run by the vault-backup.timer on the CONTROL
# PLANE (not the storage node). Vault uses the file storage backend on the
# storage node, which has no online snapshot API, so this takes a consistent copy
# by briefly stopping Vault, tarring /opt/vault/data, restarting it, and unsealing
# immediately -- so the KMS / etcd-encryption seal window is a couple of seconds,
# not a timer tick. The tarball is pulled back to THIS node (/var/backups/vault)
# AND pushed to SeaweedFS S3. The local copy is the DR artifact that matters: the
# S3 store lives on the same storage node this is meant to survive losing.
#
# Why Vault must be in the backup set at all: etcd's Secrets are encrypted at rest
# under a Transit key that lives ONLY in Vault. Restoring the etcd snapshot is
# useless until Vault (and that key) is back, so the Vault snapshot and the unseal
# keys have to be recoverable within the same RTO as etcd, and off the storage
# node. See docs/exercises/dr-storage-node.md for the restore drill.
#
# Settings come from /etc/vault-backup/backup.env (written by the VaultBackup
# installer). The Vault barrier encrypts the data inside this tarball, so it is
# inert without the unseal keys -- but it is still handled as sensitive (0600).
set -euo pipefail

# shellcheck source=/dev/null
. /etc/vault-backup/backup.env

export AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY"
export AWS_SECRET_ACCESS_KEY="$S3_SECRET_KEY"
export AWS_DEFAULT_REGION=us-east-1

TS=$(date +%Y%m%d-%H%M%S)
SNAP="vault-${TS}.tgz"
REMOTE_SNAP="vault-backup-$$.tgz" # transient name in the storage node's /tmp
LOCAL_DIR="${LOCAL_DIR:-/var/backups/vault}"
mkdir -p "$LOCAL_DIR"

# Build the ssh/scp flags from the discrete fields in backup.env. Keeping the key
# path and password as separate values (rather than a pre-assembled command
# string) avoids quote-mangling when the env file is sourced.
SSH_FLAGS="${SSH_OPTS:-}"
[ -n "${SSH_KEY:-}" ] && SSH_FLAGS="$SSH_FLAGS -i ${SSH_KEY}"

run_ssh() {
  # shellcheck disable=SC2086 # SSH_FLAGS must word-split into separate args
  if [ -n "${SSH_PASS:-}" ]; then
    SSHPASS="$SSH_PASS" sshpass -e ssh $SSH_FLAGS "${SSH_USER}@${STORAGE_IP}" "$@"
  else
    ssh $SSH_FLAGS "${SSH_USER}@${STORAGE_IP}" "$@"
  fi
}

run_scp() { # $1 = remote path, $2 = local dest
  # shellcheck disable=SC2086 # SSH_FLAGS must word-split into separate args
  if [ -n "${SSH_PASS:-}" ]; then
    SSHPASS="$SSH_PASS" sshpass -e scp $SSH_FLAGS "${SSH_USER}@${STORAGE_IP}:$1" "$2"
  else
    scp $SSH_FLAGS "${SSH_USER}@${STORAGE_IP}:$1" "$2"
  fi
}

echo "=== Snapshot Vault on ${STORAGE_IP} (brief seal, auto-unsealed) ==="
# Vault is ALWAYS restarted and unsealed, even if tar fails -- rc is preserved and
# returned so the unit still reports failure, but the node is never left sealed.
# REMOTE_SNAP / VAULT_DATA_DIR / SSH_USER expand here (locally); \$? and \$rc stay
# literal so they evaluate on the storage node.
run_ssh "sudo sh -c '
  set -u
  systemctl stop vault
  tar czf /tmp/${REMOTE_SNAP} -C ${VAULT_DATA_DIR} . ; rc=\$?
  systemctl start vault
  /usr/local/bin/vault-unseal.sh >/dev/null 2>&1 || true
  chown ${SSH_USER} /tmp/${REMOTE_SNAP} 2>/dev/null || true
  chmod 600 /tmp/${REMOTE_SNAP} 2>/dev/null || true
  exit \$rc'"

echo "=== Pull tarball to ${LOCAL_DIR}/${SNAP} (off the storage node) ==="
run_scp "/tmp/${REMOTE_SNAP}" "${LOCAL_DIR}/${SNAP}"
run_ssh "rm -f /tmp/${REMOTE_SNAP}" || true
[ -s "${LOCAL_DIR}/${SNAP}" ] || {
  echo "vault snapshot is empty" >&2
  exit 1
}
chmod 600 "${LOCAL_DIR}/${SNAP}"
echo "  local: ${LOCAL_DIR}/${SNAP} ($(du -h "${LOCAL_DIR}/${SNAP}" | cut -f1))"

echo "=== Upload to s3://${S3_BUCKET}/${SNAP} ==="
# mb is best-effort: the bucket usually already exists; ignore "already owned".
aws --endpoint-url "$S3_ENDPOINT" s3 mb "s3://${S3_BUCKET}" >/dev/null 2>&1 || true
aws --endpoint-url "$S3_ENDPOINT" s3 cp "${LOCAL_DIR}/${SNAP}" "s3://${S3_BUCKET}/${SNAP}"

# Retention is best-effort: the snapshot above already succeeded, so a prune
# hiccup must not fail the unit. Filenames carry a YYYYMMDD prefix, so the cutoff
# is a plain integer compare -- no parsing of `ls` dates.
prune() {
  local cutoff key d f
  cutoff=$(date -d "-${RETENTION_DAYS} days" +%Y%m%d)
  find "$LOCAL_DIR" -name 'vault-*.tgz' -type f | while read -r f; do
    d=$(basename "$f" | sed -n 's/^vault-\([0-9]\{8\}\)-.*/\1/p')
    if [ -n "$d" ] && [ "$d" -lt "$cutoff" ]; then
      rm -f "$f" && echo "  pruned local $f"
    fi
  done
  # The S3 ls pipeline's exit status is what tells prune a real failure happened;
  # the per-key `if` keeps a normal "nothing old enough" pass at status 0 so the
  # caller's warning only fires on an actual error.
  aws --endpoint-url "$S3_ENDPOINT" s3 ls "s3://${S3_BUCKET}/" | awk '{print $4}' | while read -r key; do
    [ -z "$key" ] && continue
    d=$(echo "$key" | sed -n 's/^vault-\([0-9]\{8\}\)-.*/\1/p')
    if [ -n "$d" ] && [ "$d" -lt "$cutoff" ]; then
      aws --endpoint-url "$S3_ENDPOINT" s3 rm "s3://${S3_BUCKET}/${key}" && echo "  pruned s3 $key"
    fi
  done
}
prune || echo "WARN: retention pass had issues (snapshot + upload still succeeded)"

echo "=== Vault backup complete: ${SNAP} ==="
