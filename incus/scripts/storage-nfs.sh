#!/usr/bin/env bash
# NFS server on the storage node: the export behind the nfs-* StorageClasses.
#
# Inputs (env): LAB_CIDR (network allowed to mount, e.g. 192.168.56.0/24)
set -euo pipefail

: "${LAB_CIDR:?}"
export DEBIAN_FRONTEND=noninteractive

echo "=== Configuring NFS Server ==="
apt-get install -y nfs-kernel-server

mkdir -p /exports/k8s-volumes/{pv01,pv02,pv03,karpor-etcd,karpor-elasticsearch,ollama}
chmod -R 777 /exports

cat > /etc/exports <<EOF
/exports/k8s-volumes ${LAB_CIDR}(rw,sync,no_subtree_check,no_root_squash)
EOF

exportfs -ra
systemctl enable nfs-kernel-server
systemctl restart nfs-kernel-server

echo "=== NFS Server configured ==="
exportfs -v
