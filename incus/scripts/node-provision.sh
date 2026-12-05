#!/usr/bin/env bash
# Kubernetes provisioning with the Go binary (controlplane: kubeadm init;
# workers: join). cluster-up.sh pushed the binary, config.yaml and the lab SSH
# key under /opt/k8s-lab/ beforehand.
#
# Inputs (env): ARCH (amd64 | arm64)
set -euo pipefail

: "${ARCH:?}"

install -m 755 "/opt/k8s-lab/k8s-provisioner-linux-${ARCH}" /usr/local/bin/k8s-provisioner
install -d -m 755 /etc/k8s-provisioner
install -m 644 /opt/k8s-lab/config.yaml /etc/k8s-provisioner/config.yaml
# Node-to-node SSH key (default provisioning.ssh_key_path, see internal/installer/vault.go)
install -d -m 700 /etc/k8s-provisioner/ssh
install -m 600 /opt/k8s-lab/id_ed25519 /etc/k8s-provisioner/ssh/id_ed25519

k8s-provisioner provision all -c /etc/k8s-provisioner/config.yaml -v 2>&1 | tee /var/log/k8s-provisioner.log
exit "${PIPESTATUS[0]}"
