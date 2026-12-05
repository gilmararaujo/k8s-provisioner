#!/usr/bin/env bash
# Base provisioning, every node: timezone, /etc/hosts, lab user + SSH, tools.
# The timezone is set here so the storage node (not provisioned by the Go
# binary) gets it too.
#
# Inputs (env): LAB_TIMEZONE, LAB_HOSTS, LAB_USER, LAB_PUBKEY (path of the lab
#   public key pushed by cluster-up.sh).
#   LAB_HOSTS: newline-separated "ip name" pairs.
set -euo pipefail

: "${LAB_TIMEZONE:?}" "${LAB_HOSTS:?}" "${LAB_USER:?}" "${LAB_PUBKEY:?}"
export DEBIAN_FRONTEND=noninteractive

# cloud-init runs apt on first boot: wait for it so apt locks don't collide.
if command -v cloud-init >/dev/null 2>&1; then
  cloud-init status --wait >/dev/null 2>&1 || true
fi

timedatectl set-timezone "$LAB_TIMEZONE"
apt-get update -y
apt-get install -y curl netcat-openbsd nfs-common vim bash-completion \
  openssh-server sudo e2fsprogs python3

# /etc/hosts: one line per lab node, idempotent across re-runs.
printf '%s\n' "$LAB_HOSTS" | while read -r ip name; do
  [ -n "$ip" ] || continue
  sed -i "/[[:space:]]${name}\$/d" /etc/hosts
  echo "${ip} ${name}" >> /etc/hosts
done

# Lab user: key-only SSH, passwordless sudo. The controlplane reaches the
# storage node as this user (Vault init data, CA files, S3/Gitea credentials).
if ! id "$LAB_USER" >/dev/null 2>&1; then
  useradd --create-home --shell /bin/bash "$LAB_USER"
fi
echo "${LAB_USER} ALL=(ALL) NOPASSWD:ALL" > "/etc/sudoers.d/90-${LAB_USER}"
chmod 440 "/etc/sudoers.d/90-${LAB_USER}"
LAB_HOME=$(getent passwd "$LAB_USER" | cut -d: -f6)
install -d -m 700 -o "$LAB_USER" -g "$LAB_USER" "$LAB_HOME/.ssh"
install -m 600 -o "$LAB_USER" -g "$LAB_USER" "$LAB_PUBKEY" "$LAB_HOME/.ssh/authorized_keys"
systemctl enable --now ssh

# Vim configured for YAML/Kubernetes
cat > /etc/vim/vimrc.local <<'VIMRC'
" Kubernetes/YAML friendly vim configuration
syntax on
set tabstop=2
set shiftwidth=2
set expandtab
set autoindent
set smartindent
set number
set cursorline
set paste
filetype plugin indent on
autocmd FileType yaml setlocal ts=2 sts=2 sw=2 expandtab
VIMRC
install -m 644 -o "$LAB_USER" -g "$LAB_USER" /etc/vim/vimrc.local "$LAB_HOME/.vimrc"
cp /etc/vim/vimrc.local /root/.vimrc

echo "=== Base provisioning done on $(hostname) ==="
