#!/usr/bin/env bash
#
# Deletes the Incus lab (VMs, then optionally the k8s-lab profile, the bridge
# and the cached image) so ./cluster-up.sh starts from scratch.
#
set -euo pipefail

cd "$(dirname "$0")"
SETTINGS=settings.yaml

val() {
  local v
  v=$(yq -r "$2" "$1")
  if [ -z "$v" ] || [ "$v" = "null" ]; then echo "$3"; else echo "$v"; fi
}

NET=$(val "$SETTINGS" '.network.name' 'k8slab0')
IMAGE=$(val "$SETTINGS" '.image' 'images:debian/13/cloud')
PROFILE=k8s-lab

echo "==========================================="
echo "  Incus lab cleanup"
echo "==========================================="
echo ""

# 1. Delete the VMs
echo "[1/4] Deleting lab VMs..."
for vm in $(yq -r '.vm[].name' "$SETTINGS"); do
  if incus info "$vm" >/dev/null 2>&1; then
    echo "  - Deleting $vm..."
    incus delete --force "$vm"
  fi
done

# 2. Local state: logs, exported CAs, join command copies
echo "[2/4] Removing local state (logs/, certs/)..."
rm -rf logs certs

# 3. Profile + bridge (only once no instance uses them)
echo "[3/4] Removing profile $PROFILE and network $NET..."
incus profile delete "$PROFILE" 2>/dev/null || echo "  - profile kept (missing or still in use)"
incus network delete "$NET" 2>/dev/null || echo "  - network kept (missing or still in use)"

# 4. Cached image: Incus refreshes it on its own; deleting it is manual.
echo "[4/4] Image $IMAGE kept in the local cache."
echo "  To force a fresh download: incus image list, then incus image delete <fingerprint>"

echo ""
echo "The lab SSH key (.ssh/) is kept; delete it to rotate it on the next run."
echo ""
echo "==========================================="
echo "  Cleanup complete!"
echo "==========================================="
echo ""
echo "To create the cluster again, run:"
echo ""
echo "  ./cluster-up.sh"
echo ""
