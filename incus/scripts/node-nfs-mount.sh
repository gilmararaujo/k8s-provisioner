#!/usr/bin/env bash
# Mount the storage node's NFS export on a Kubernetes node (/mnt/nfs-storage).
#
# Inputs (env): STORAGE_IP
set -euo pipefail

: "${STORAGE_IP:?}"
SRC="${STORAGE_IP}:/exports/k8s-volumes"
MNT=/mnt/nfs-storage

echo "=== Mounting NFS ==="
for i in $(seq 1 30); do
  if showmount -e "$STORAGE_IP" >/dev/null 2>&1; then
    echo "NFS server available!"
    break
  fi
  echo "Waiting for NFS server... ($i/30)"
  sleep 5
done

mkdir -p "$MNT"
mountpoint -q "$MNT" || mount -t nfs "$SRC" "$MNT"
grep -q "^${SRC} ${MNT} " /etc/fstab || echo "${SRC} ${MNT} nfs defaults,_netdev 0 0" >> /etc/fstab

echo "=== NFS mounted at ${MNT} ==="
df -h "$MNT"
