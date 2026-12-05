#!/usr/bin/env bash
#
# cluster-up.sh — creates and provisions the k8s lab on Incus (QEMU/KVM VMs).
#
#   1. builds the linux binary and generates the lab SSH key (incus/.ssh/)
#   2. creates the managed bridge, the k8s-lab profile and the VMs
#   3. provisions the storage node first (NFS, Vault, lab DNS, SeaweedFS, Gitea):
#      the Kubernetes nodes mount its NFS export and talk to its Vault
#   4. provisions controlplane + workers in parallel; the kubeadm join command
#      is relayed from the controlplane to the workers as soon as it exists
#   5. installs the workloads from the controlplane, then exports the lab CAs
#      to incus/certs/ for the host setup
#
# Idempotent: existing VMs are started, not recreated, and a node that already
# finished provisioning (stamp under /var/lib/k8s-lab/) is skipped. To rebuild
# from scratch run ./clean.sh first.
#
# Usage: ./cluster-up.sh       (needs incus, yq, make, go, ssh-keygen)
#
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/.." && pwd)
SETTINGS="$HERE/settings.yaml"
CONFIG="$REPO/config.yaml"
LOG_DIR="$HERE/logs"
KEY="$HERE/.ssh/id_ed25519"
PROFILE="k8s-lab"
REMOTE=/opt/k8s-lab                              # staging dir inside the VMs
STAMP_DIR=/var/lib/k8s-lab
JOIN_FILE=/etc/k8s-provisioner/join-command.sh   # see internal/provisioner (joinCommandFile)

say()  { printf '\n\033[1;34m== %s ==\033[0m\n' "$*"; }
warn() { printf '\033[1;33mWARNING:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31mERROR:\033[0m %s\n' "$*" >&2; exit 1; }

# val FILE EXPR DEFAULT — a scalar from a YAML file, DEFAULT when null/empty.
# Works with both yq flavours (mikefarah v4 and the jq wrapper).
val() {
  local v
  v=$(yq -r "$2" "$1")
  if [ -z "$v" ] || [ "$v" = "null" ]; then echo "$3"; else echo "$v"; fi
}

# cidr_network 192.168.56.1/24 -> 192.168.56.0/24
cidr_network() {
  local ip=${1%/*} len=${1#*/} a b c d n m
  IFS=. read -r a b c d <<<"$ip"
  n=$(( (a << 24) | (b << 16) | (c << 8) | d ))
  m=$(( len == 0 ? 0 : (0xFFFFFFFF << (32 - len)) & 0xFFFFFFFF ))
  n=$(( n & m ))
  echo "$(( n >> 24 & 255 )).$(( n >> 16 & 255 )).$(( n >> 8 & 255 )).$(( n & 255 ))/$len"
}

# ---------------------------------------------------------------- preflight --
for bin in incus yq make go ssh-keygen tar; do
  command -v "$bin" >/dev/null 2>&1 || die "'$bin' not found (see README Prerequisites)"
done
[ -e /dev/kvm ] || die "/dev/kvm missing: enable virtualization (VT-x/AMD-V) — Incus VMs need KVM"
incus info >/dev/null 2>&1 || die "cannot talk to Incus: is it initialised (incus admin init) and are you in the incus-admin group?"
if command -v docker >/dev/null 2>&1 && systemctl is-active --quiet docker 2>/dev/null; then
  warn "Docker is running: its iptables FORWARD policy (DROP) can cut the VMs off the internet."
  warn "If apt-get hangs in the VMs, see README Troubleshooting \"VMs have no internet access\"."
fi

# ----------------------------------------------------------------- settings --
IMAGE=$(val "$SETTINGS" '.image' 'images:debian/13/cloud')
POOL=$(val "$SETTINGS" '.storage_pool' 'default')
NET=$(val "$SETTINGS" '.network.name' 'k8slab0')
GATEWAY=$(val "$SETTINGS" '.network.gateway' '192.168.56.1/24')
DHCP_RANGE=$(val "$SETTINGS" '.network.dhcp_range' '192.168.56.100-192.168.56.149')
LAB_USER=$(val "$SETTINGS" '.user' 'lab')
VAULT_VERSION=$(val "$SETTINGS" '.vault_version' '2.2.1')
LAB_CIDR=$(cidr_network "$GATEWAY")

# The provisioner config is the single source of truth for the lab domain and
# the versions of what runs on the storage node outside the cluster.
DOMAIN=$(val "$CONFIG" '.dns.domain' 'lab.internal')
LAB_TIMEZONE=$(val "$CONFIG" '.cluster.timezone' 'UTC')
ETCD_VERSION=$(val "$CONFIG" '.versions.etcd' 'v3.7.3')
COREDNS_VERSION=$(val "$CONFIG" '.versions.coredns' '1.15.0')
NODE_EXPORTER_VERSION=$(val "$CONFIG" '.versions.node_exporter' 'v1.12.1')
SEAWEEDFS_VERSION=$(val "$CONFIG" '.versions.seaweedfs' '4.53')
GITEA_VERSION=$(val "$CONFIG" '.versions.gitea' '28.4.0')
S3_PORT=$(val "$CONFIG" '.backup.s3_port' '8333')
BUCKET_ETCD=$(val "$CONFIG" '.backup.buckets.etcd' 'etcd-backups')
BUCKET_VELERO=$(val "$CONFIG" '.backup.buckets.velero' 'velero')
CFG_SSH_USER=$(val "$CONFIG" '.provisioning.ssh_user' 'lab')
[ "$CFG_SSH_USER" = "$LAB_USER" ] || die "settings.yaml user ($LAB_USER) != config.yaml provisioning.ssh_user ($CFG_SSH_USER)"

# name ip memory cpus disk role, one VM per line
VMS=$(yq -r '.vm[] | [.name, .ip, .memory, .cpus, (.disk // "40GiB"), .role] | @tsv' "$SETTINGS")
LAB_HOSTS=$(printf '%s\n' "$VMS" | awk -F'\t' '{print $2, $1}')
STORAGE=$(printf '%s\n' "$VMS" | awk -F'\t' '$6 == "storage" {print $1; exit}')
STORAGE_IP=$(printf '%s\n' "$VMS" | awk -F'\t' '$6 == "storage" {print $2; exit}')
CP=$(printf '%s\n' "$VMS" | awk -F'\t' '$6 == "controlplane" {print $1; exit}')
mapfile -t WORKERS < <(printf '%s\n' "$VMS" | awk -F'\t' '$6 == "worker" {print $1}')
[ -n "$STORAGE" ] && [ -n "$CP" ] || die "settings.yaml needs a storage and a controlplane VM"
ip_of() { printf '%s\n' "$VMS" | awk -F'\t' -v n="$1" '$1 == n {print $2}'; }

case "$(uname -m)" in
  arm64 | aarch64) ARCH=arm64 ;;
  *) ARCH=amd64 ;;
esac
BINARY="$REPO/build/k8s-provisioner-linux-$ARCH"

mkdir -p "$LOG_DIR"

# ------------------------------------------------------------ incus helpers --
vm_status() { incus info "$1" 2>/dev/null | awk '/^Status:/ {print $2}'; }

# run NODE SCRIPT [VAR=value ...] — runs incus/scripts/SCRIPT as root in NODE.
run() {
  local node=$1 script=$2 envs=() kv
  shift 2
  for kv in "$@"; do envs+=(--env "$kv"); done
  echo ">>> [$node] $script"
  incus exec "$node" "${envs[@]}" -- bash "$REMOTE/scripts/$script"
}

done_phase() { incus exec "$1" -- test -f "$STAMP_DIR/$2" >/dev/null 2>&1; }
mark_phase() { incus exec "$1" -- sh -c "mkdir -p $STAMP_DIR && touch $STAMP_DIR/$2"; }

# create_vm NAME IP MEMORY_MIB CPUS DISK — creates (or starts) one VM.
create_vm() {
  local name=$1 ip=$2 mem=$3 cpus=$4 disk=$5 st
  st=$(vm_status "$name")
  if [ -n "$st" ]; then
    [ "$st" = "RUNNING" ] || { echo "Starting $name ($st)"; incus start "$name"; }
    return
  fi
  echo "Creating VM $name ($ip, ${cpus} vCPU, ${mem} MiB, $disk)"
  incus init "$IMAGE" "$name" --vm --profile "$PROFILE" \
    -c limits.cpu="$cpus" -c limits.memory="${mem}MiB"
  incus config device override "$name" eth0 ipv4.address="$ip"
  incus config device override "$name" root size="$disk"
  incus start "$name"
}

# wait_vm NAME IP — until the incus-agent answers and the static IP is up.
wait_vm() {
  local name=$1 ip=$2 i
  for i in $(seq 1 120); do
    if incus exec "$name" -- sh -c "ip -4 -o addr show | grep -q ' $ip/'" >/dev/null 2>&1; then
      return 0
    fi
    sleep 2
  done
  die "$name: agent/network not ready after 4 minutes (incus console $name --show-log)"
}

# stage NODE — pushes the provisioning scripts and the lab public key.
stage() {
  local node=$1
  incus exec "$node" -- sh -c "rm -rf $REMOTE/scripts && mkdir -p $REMOTE && chmod 700 $REMOTE"
  tar -C "$HERE" -cf - scripts | incus exec "$node" -- tar -C "$REMOTE" -xf -
  incus file push --mode 0644 "$KEY.pub" "$node$REMOTE/lab.pub"
}

base() {
  run "$1" base.sh "LAB_TIMEZONE=$LAB_TIMEZONE" "LAB_HOSTS=$LAB_HOSTS" \
    "LAB_USER=$LAB_USER" "LAB_PUBKEY=$REMOTE/lab.pub"
}

# --------------------------------------------------------------- pipelines --
provision_storage() {
  local n=$STORAGE
  if done_phase "$n" node; then echo "$n already provisioned — skipping"; return; fi
  stage "$n"
  base "$n"
  run "$n" storage-nfs.sh "LAB_CIDR=$LAB_CIDR"
  run "$n" storage-vault.sh "VAULT_VERSION=$VAULT_VERSION" "STORAGE_IP=$STORAGE_IP" "DOMAIN=$DOMAIN"
  # Lab DNS: etcd + CoreDNS serving $DOMAIN (records from ExternalDNS)
  run "$n" storage-dns.sh "DOMAIN=$DOMAIN" "STORAGE_IP=$STORAGE_IP" "ETCD_VERSION=$ETCD_VERSION" \
    "COREDNS_VERSION=$COREDNS_VERSION" "LAB_HOSTS=$LAB_HOSTS"
  # node_exporter: host + NFS-export metrics for the Storage dashboard
  run "$n" storage-node-exporter.sh "NODE_EXPORTER_VERSION=$NODE_EXPORTER_VERSION"
  # SeaweedFS S3: the backup object store (etcd snapshots + Velero)
  run "$n" storage-seaweedfs.sh "SEAWEEDFS_VERSION=$SEAWEEDFS_VERSION" "STORAGE_IP=$STORAGE_IP" \
    "S3_PORT=$S3_PORT" "BUCKET_ETCD=$BUCKET_ETCD" "BUCKET_VELERO=$BUCKET_VELERO"
  # Gitea: git + container registry + Actions (the CI/CD source)
  run "$n" storage-gitea.sh "GITEA_VERSION=$GITEA_VERSION" "STORAGE_IP=$STORAGE_IP" "DOMAIN=$DOMAIN"
  mark_phase "$n" node
}

provision_k8s_node() {
  local n=$1
  if done_phase "$n" node; then echo "$n already provisioned — skipping"; return; fi
  stage "$n"
  incus file push --mode 0755 "$BINARY" "$n$REMOTE/k8s-provisioner-linux-$ARCH"
  incus file push --mode 0644 "$CONFIG" "$n$REMOTE/config.yaml"
  incus file push --mode 0600 "$KEY" "$n$REMOTE/id_ed25519"
  base "$n"
  run "$n" node-nfs-mount.sh "STORAGE_IP=$STORAGE_IP"
  run "$n" node-provision.sh "ARCH=$ARCH"
  run "$n" node-shell.sh "LAB_USER=$LAB_USER"
  mark_phase "$n" node
}

# relay_join — copies the controlplane's join command to every worker as soon
# as kubeadm init has produced it (the workers wait for the file).
relay_join() {
  local i cmd w
  for i in $(seq 1 360); do
    if incus exec "$CP" -- test -s "$JOIN_FILE" >/dev/null 2>&1; then
      cmd=$(incus exec "$CP" -- cat "$JOIN_FILE")
      for w in "${WORKERS[@]}"; do
        printf '%s\n' "$cmd" | incus exec "$w" -- sh -c \
          "umask 077 && mkdir -p ${JOIN_FILE%/*} && cat > $JOIN_FILE.tmp && mv $JOIN_FILE.tmp $JOIN_FILE"
      done
      echo ">>> join command relayed to: ${WORKERS[*]}"
      return 0
    fi
    sleep 10
  done
  warn "no join command on $CP after 60 minutes"
  return 1
}

# =================================================================== main ===
say "Building k8s-provisioner for linux-$ARCH"
make -C "$REPO" "build-linux-$ARCH"

if [ ! -f "$KEY" ]; then
  say "Generating the lab SSH key ($KEY)"
  mkdir -p "${KEY%/*}" && chmod 700 "${KEY%/*}"
  ssh-keygen -q -t ed25519 -N '' -C "k8s-lab" -f "$KEY"
fi

say "Network $NET ($GATEWAY) and profile $PROFILE"
if ! incus network show "$NET" >/dev/null 2>&1; then
  incus network create "$NET" ipv4.address="$GATEWAY" ipv4.nat=true \
    ipv4.dhcp.ranges="$DHCP_RANGE" ipv6.address=none
fi
incus profile show "$PROFILE" >/dev/null 2>&1 || incus profile create "$PROFILE"
# Secure Boot off: with it the Debian kernel enables lockdown, which restricts
# some of the eBPF features Tetragon relies on.
incus profile edit "$PROFILE" <<EOF
description: k8s-provisioner lab VMs (managed by incus/cluster-up.sh)
config:
  security.secureboot: "false"
devices:
  eth0:
    type: nic
    network: $NET
    name: eth0
  root:
    type: disk
    path: /
    pool: $POOL
EOF

say "Virtual machines ($IMAGE)"
while IFS=$'\t' read -r name ip mem cpus disk _role; do
  create_vm "$name" "$ip" "$mem" "$cpus" "$disk"
done <<<"$VMS"
while IFS=$'\t' read -r name ip _; do
  wait_vm "$name" "$ip"
done <<<"$VMS"

# Storage first: the Kubernetes nodes mount its NFS export and use its Vault.
say "Provisioning $STORAGE (NFS, Vault, lab DNS, SeaweedFS, Gitea)"
provision_storage 2>&1 | tee "$LOG_DIR/$STORAGE.log"

# Controlplane and workers in parallel. Workers install CRI-O/kubeadm while the
# controlplane initialises, then join once relay_join hands them the command.
say "Provisioning $CP and ${WORKERS[*]} in parallel (logs: incus/logs/<node>.log)"
if done_phase "$CP" node; then
  # Controlplane already up from an earlier run: give new workers a fresh token.
  incus exec "$CP" -- sh -c "umask 077 && kubeadm token create --print-join-command > $JOIN_FILE"
fi
relay_join >"$LOG_DIR/join-relay.log" 2>&1 &
RELAY_PID=$!

declare -A PIDS
for n in "$CP" "${WORKERS[@]}"; do
  provision_k8s_node "$n" >"$LOG_DIR/$n.log" 2>&1 &
  PIDS[$n]=$!
done
FAILED=()
for n in "${!PIDS[@]}"; do
  if wait "${PIDS[$n]}"; then
    echo "✓ $n"
  else
    echo "✗ $n — last lines of incus/logs/$n.log:"
    tail -n 20 "$LOG_DIR/$n.log" | sed 's/^/    /'
    FAILED+=("$n")
  fi
done
kill "$RELAY_PID" 2>/dev/null || true
wait "$RELAY_PID" 2>/dev/null || true
[ ${#FAILED[@]} -eq 0 ] || die "provisioning failed on: ${FAILED[*]} (fix, then re-run ./cluster-up.sh)"

# After the last worker joined: DaemonSets spread across every node.
if done_phase "$CP" workloads; then
  echo "Workloads already installed — skipping"
else
  say "Installing workloads on $CP"
  incus exec "$CP" -- bash -c \
    'k8s-provisioner provision workloads -c /etc/k8s-provisioner/config.yaml -v 2>&1 | tee /var/log/k8s-provisioner-workloads.log; exit ${PIPESTATUS[0]}' \
    | tee "$LOG_DIR/workloads.log"
  mark_phase "$CP" workloads
fi

say "Karpor AI node placement"
run "$CP" ai-node-label.sh || warn "AI node labelling failed (non-fatal)"

say "Exporting the lab CAs to incus/certs/"
mkdir -p "$HERE/certs"
if incus exec "$CP" -- sh -c 'cd /etc/k8s-provisioner/certs && tar -cf - *.crt' | tar -C "$HERE/certs" -xf -; then
  ls -1 "$HERE/certs"
else
  warn "could not export the CAs (see the host setup output of the workloads step)"
fi

cat <<EOF

Cluster ready. From the incus/ directory:

  # kubeconfig (already points at https://$(ip_of "$CP"):6443)
  incus exec $CP -- cat /etc/kubernetes/admin.conf > ~/.kube/config-lab
  export KUBECONFIG=~/.kube/config-lab && kubectl get nodes

  # shell on a node
  incus shell $CP

Then run the host setup printed above (lab DNS + trust incus/certs/*.crt).
EOF
