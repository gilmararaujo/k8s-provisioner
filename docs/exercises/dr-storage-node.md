# Exercise: disaster recovery — losing the storage node (Vault-first restore)

The storage node is the lab's most dangerous single point of failure. It hosts
**Vault** (secrets + the KMS key that encrypts etcd at rest), the **SeaweedFS S3**
backup store, lab **DNS**, and **Gitea**. This drill restores from the loss of
that node and proves the one ordering constraint people usually discover the hard
way: **Vault comes back before etcd, or the etcd restore is worthless.**

## Why Vault-first

etcd's Secrets are encrypted at rest with KMS v2 (`vault-kubernetes-kms`, a
systemd unit on the control plane). The data-encryption keys are sealed by a
**Transit key that lives only in Vault** (`etcd`). So:

- A stolen etcd snapshot is inert without Vault — that's the point.
- But it also means a *restored* etcd snapshot is unreadable until Vault, and that
  Transit key, are back. The API server can't decrypt its Secrets, and it will not
  come healthy.

Therefore the **Vault snapshot and the unseal keys must be recoverable within the
same RTO as the etcd snapshot, and off the storage node** — otherwise the two
backups depend on the very node you just lost.

## What the lab backs up (and where it lives)

| Artifact | Primary | DR copy (survives losing storage) |
|---|---|---|
| etcd snapshot | `s3://etcd-backups` (on storage) | `/var/backups/etcd/` on the **control plane** |
| Vault file-backend store | `s3://vault-backups` (on storage) | `/var/backups/vault/` on the **control plane** |
| Vault unseal keys + root token | `/etc/vault.d/vault-init.json` (storage) | `/etc/k8s-provisioner/vault-init.json` on the **control plane** |

The etcd and Vault S3 copies die *with* the storage node — the control-plane local
copies are the ones that make this drill possible. They are produced by the
`etcd-backup.timer` and the `vault-backup.timer` (installed by `EtcdBackup` /
`VaultBackup`, config block `backup:` in `config.yaml`).

> **Check your backups before you need them.** On the control plane:
> `ls -lh /var/backups/vault /var/backups/etcd /etc/k8s-provisioner/vault-init.json`

## Two failure modes

- **A — storage node only** (the cluster kept running): etcd is intact. You only
  need Vault back so the KMS reconnects. No etcd restore.
- **B — full rebuild from the etcd snapshot** (control plane lost too): restore
  Vault **first**, then etcd. This is where the ordering is literal.

---

## Restore

### 1. Rebuild the storage node

```bash
# control machine
vagrant up storage            # re-provisions Vault (systemd), SeaweedFS, DNS, Gitea
```

Vault comes up **uninitialized / empty** — the file backend was lost. Do **not**
`vault operator init` (that would mint new keys and a new barrier; your data and
Transit key would be unrecoverable). Restore the data instead.

### 2. Restore the Vault data, then unseal

Copy the newest `vault-*.tgz` from the control-plane DR copy to the storage node,
unpack it over the (empty) file backend, and unseal with the keys you already hold.

```bash
# control plane: ship the latest Vault snapshot to the rebuilt storage node
SNAP=$(ls -1t /var/backups/vault/vault-*.tgz | head -1)
scp "$SNAP" vagrant@storage:/tmp/vault-restore.tgz
```

```bash
# storage node (sudo)
systemctl stop vault
rm -rf /opt/vault/data/*
tar xzf /tmp/vault-restore.tgz -C /opt/vault/data
chown -R vault:vault /opt/vault/data
systemctl start vault
/usr/local/bin/vault-unseal.sh        # applies the stored Shamir keys
vault status                          # Sealed=false, Initialized=true
```

If `vault-init.json` wasn't restored to the storage node yet, copy the
control-plane DR copy first:

```bash
# control plane -> storage
scp /etc/k8s-provisioner/vault-init.json vagrant@storage:/tmp/vi.json
# storage node (sudo):
mv /tmp/vi.json /etc/vault.d/vault-init.json && chmod 600 /etc/vault.d/vault-init.json
```

### 3. Confirm the KMS key and reconnect the plugin

```bash
# storage node, with VAULT_ADDR/VAULT_CACERT from /etc/profile.d/vault.sh
vault read transit/keys/etcd >/dev/null && echo "Transit key 'etcd' present"
vault list auth/approle/role | grep -q '^kms$' && echo "KMS AppRole present"
```

```bash
# control plane (sudo): point the KMS plugin at the restored Vault again
systemctl restart vault-kms
test -S /opt/kms/vaultkms.socket && echo "KMS socket is up"
```

**Failure mode A ends here.** The API server's KMS provider reconnects, Secret
decryption resumes, and etcd was never touched. Verify:

```bash
# control plane
kubectl get secret -A >/dev/null && echo "Secrets decrypt OK"
```

### 4. (Mode B only) Restore etcd — after Vault is healthy

Only when the control plane was also lost. With Vault unsealed and the KMS socket
up (steps 2–3), restore the etcd snapshot:

```bash
# control plane (sudo): newest snapshot from the local DR copy
SNAP=$(ls -1t /var/backups/etcd/etcd-*.db | head -1)

# Stop the static-pod control plane so etcd is quiescent
mv /etc/kubernetes/manifests /etc/kubernetes/manifests.off
# (wait for the api-server/etcd containers to exit)

ETCDCTL_API=3 etcdctl snapshot restore "$SNAP" \
  --data-dir /var/lib/etcd-restored
rm -rf /var/lib/etcd && mv /var/lib/etcd-restored /var/lib/etcd

mv /etc/kubernetes/manifests.off /etc/kubernetes/manifests   # etcd + api-server restart
```

> `etcdctl` (or `etcdutl snapshot restore` on newer etcd) isn't on the host by
> default — run it from the etcd image, e.g. `ctr -n k8s.io run --rm --mount
> type=bind,src=/var/backups/etcd,dst=/backup,options=rbind:ro <etcd-image> …`, or
> copy the binary out of the image. This is the standard kubeadm single-node etcd
> restore; the only lab-specific part is that it must follow the Vault restore.

Because the KMS key is back, the API server decrypts the restored Secrets and
comes healthy. If you had restored etcd *before* Vault, the API server would stay
down with decryption errors — that's the ordering this drill exists to prove.

---

## Measure the RTO

Time from "storage node declared lost" to "`kubectl get secret -A` succeeds". The
Vault restore (steps 1–3) is the long pole; it must land inside your target. Record
it — a DR step with no measured RTO is a guess.

## Notes

- **Don't re-init Vault.** Restoring the file backend preserves the barrier, the
  Transit key, the AppRoles, and the KV data. `vault operator init` throws all of
  that away.
- **The unseal keys are the crown jewels.** They sit root-only on two nodes
  (storage + control plane). In production, replace Shamir-on-disk with a cloud or
  Transit auto-unseal seal so no plaintext key material is at rest.
- **The Vault snapshot is consistent, not online.** The file backend has no
  snapshot API, so `vault-backup.sh` briefly stops Vault (seconds), tars
  `/opt/vault/data`, restarts, and unseals immediately. Migrating Vault to the
  `raft` backend would allow `vault operator raft snapshot save` with zero downtime
  — a reasonable follow-up.
- **List what you have:** `aws --endpoint-url http://storage:8333 s3 ls s3://vault-backups/`
  (creds in `/etc/vault-backup/backup.env`), or the local DR copies in
  `/var/backups/{vault,etcd}/`.

Related: [`../threat-model.md`](../threat-model.md) ·
[`cicd-kaniko.md`](./cicd-kaniko.md).
