package installer

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/techiescamp/k8s-provisioner/internal/config"
)

func testVaultBackupConfig() *config.Config {
	cfg := &config.Config{Nodes: []config.NodeConfig{{Name: "storage", Role: "storage", IP: "192.168.56.20"}}}
	cfg.Backup.Vault.RetentionDays = 5
	cfg.Backup.Buckets.Vault = "vault-backups"
	return cfg
}

func TestVaultBackupEnvContent_PasswordAuth(t *testing.T) {
	out := vaultBackupEnvContent(testVaultBackupConfig(), "ak", "sk", "", "vagrant")

	assert.Contains(t, out, "STORAGE_IP=192.168.56.20\n")
	assert.Contains(t, out, "S3_BUCKET=vault-backups\n")
	assert.Contains(t, out, "RETENTION_DAYS=5\n")
	assert.Contains(t, out, "VAULT_DATA_DIR=/opt/vault/data\n")
	assert.Contains(t, out, "LOCAL_DIR=/var/backups/vault\n")
	// SSH_OPTS has a space, so it must be quoted to source cleanly; an empty key
	// path and the password are quoted too.
	assert.Contains(t, out, `SSH_OPTS="-o StrictHostKeyChecking=accept-new"`)
	assert.Contains(t, out, `SSH_KEY=""`)
	assert.Contains(t, out, `SSH_PASS="vagrant"`)
}

func TestVaultBackupEnvContent_KeyAuth(t *testing.T) {
	out := vaultBackupEnvContent(testVaultBackupConfig(), "ak", "sk", "/home/op/.ssh/id_ed25519", "")
	assert.Contains(t, out, `SSH_KEY="/home/op/.ssh/id_ed25519"`)
	assert.Contains(t, out, `SSH_PASS=""`)
}

func TestVaultBackupScript_SnapshotsAndShipsOffNode(t *testing.T) {
	s := vaultBackupScriptBody
	assert.Contains(t, s, ". /etc/vault-backup/backup.env", "reads settings from the env file")
	assert.Contains(t, s, "systemctl stop vault", "briefly stops Vault for a consistent file-backend copy")
	assert.Contains(t, s, "tar czf /tmp/${REMOTE_SNAP} -C ${VAULT_DATA_DIR}", "tars the Vault data dir")
	assert.Contains(t, s, "systemctl start vault", "always restarts Vault")
	assert.Contains(t, s, "/usr/local/bin/vault-unseal.sh", "closes the seal window immediately")
	assert.Contains(t, s, `run_scp "/tmp/${REMOTE_SNAP}" "${LOCAL_DIR}/${SNAP}"`, "pulls the snapshot off the storage node")
	assert.Contains(t, s, `aws --endpoint-url "$S3_ENDPOINT" s3 cp`, "also uploads to S3")
	assert.Contains(t, s, "RETENTION_DAYS", "prunes old snapshots")
}

func TestVaultBackupEnabled_RequiresStorageAndVault(t *testing.T) {
	cfg := testVaultBackupConfig()
	cfg.Backup.Vault.Enabled = true
	cfg.Vault.Enabled = true
	assert.True(t, cfg.VaultBackupEnabled())

	cfg.Vault.Enabled = false
	assert.False(t, cfg.VaultBackupEnabled(), "needs Vault enabled")

	cfg.Vault.Enabled = true
	cfg.Nodes = nil
	assert.False(t, cfg.VaultBackupEnabled(), "needs a storage node")
}

func TestVaultBackupDefaults(t *testing.T) {
	cfg := &config.Config{}
	assert.Equal(t, "vault-backups", cfg.BackupVaultBucket())
	assert.Equal(t, "*-*-* 02:30:00", cfg.VaultBackupSchedule())
	assert.Equal(t, 7, cfg.VaultBackupRetentionDays())
}
