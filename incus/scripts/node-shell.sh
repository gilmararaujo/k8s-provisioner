#!/usr/bin/env bash
# kubectl autocomplete and aliases for root and the lab user (Kubernetes nodes).
#
# Inputs (env): LAB_USER
set -euo pipefail

: "${LAB_USER:?}"
echo "=== Configuring kubectl autocomplete and aliases ==="

cat > /etc/profile.d/k8s-lab-kubectl.sh <<'ALIASES'
# Managed by incus/scripts/node-shell.sh
if command -v kubectl >/dev/null 2>&1 && [ -n "${BASH_VERSION:-}" ]; then
  source <(kubectl completion bash)
  complete -o default -F __start_kubectl k
fi

alias k=kubectl
alias kgp='kubectl get pods'
alias kgs='kubectl get svc'
alias kgn='kubectl get nodes'
alias kga='kubectl get all'
alias kgaa='kubectl get all -A'
alias kd='kubectl describe'
alias kl='kubectl logs'
alias kx='kubectl exec -it'
alias ka='kubectl apply -f'
alias kdel='kubectl delete -f'

# Quick namespace switch
alias kn='kubectl config set-context --current --namespace'

# Dry-run helper
export do='--dry-run=client -o yaml'
ALIASES

# Interactive non-login shells (incus shell, su) read ~/.bashrc, not profile.d.
LAB_HOME=$(getent passwd "$LAB_USER" | cut -d: -f6)
for rc in /root/.bashrc "$LAB_HOME/.bashrc"; do
  touch "$rc"
  grep -q 'k8s-lab-kubectl.sh' "$rc" || echo '[ -f /etc/profile.d/k8s-lab-kubectl.sh ] && . /etc/profile.d/k8s-lab-kubectl.sh' >> "$rc"
done
chown "$LAB_USER:$LAB_USER" "$LAB_HOME/.bashrc"

echo "=== Autocomplete and aliases configured ==="
