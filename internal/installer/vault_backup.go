package installer

import (
	_ "embed"
	"fmt"
	"os"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

// vault-backup.sh is embedded (not generated) so it can be edited and
// shell-checked as a real script; it reads its settings at runtime from the env
// file below.
//
//go:embed scripts/vault-backup.sh
var vaultBackupScriptBody string

const (
	vaultBackupScriptPath = "/usr/local/bin/vault-backup.sh"
	vaultBackupEnvDir     = "/etc/vault-backup"
	vaultBackupEnvFile    = "/etc/vault-backup/backup.env"
	vaultBackupUnit       = "vault-backup"
	vaultBackupDataDir    = "/opt/vault/data"  // Vault's file-backend store on the storage node
	vaultBackupLocalDir   = "/var/backups/vault"
	vaultBackupSSHOpts    = "-o StrictHostKeyChecking=accept-new"
)

// VaultBackup installs a control-plane systemd timer that snapshots the Vault
// file-backend store living on the storage node and pulls the tarball back to
// this node (off the storage node) plus SeaweedFS S3. Vault holds the Transit key
// that encrypts etcd's Secrets at rest, so a Vault restore must sit within the
// same RTO as the etcd snapshot — and survive losing the storage node, where
// both Vault and the S3 store live. See docs/exercises/dr-storage-node.md.
//
// The timer runs on the control plane (reusing the control-plane -> storage SSH
// path the Vault installer already relies on) so the DR copy lands off the node
// being protected without a second pull job.
type VaultBackup struct {
	config *config.Config
	exec   executor.ShellExecutor
}

func NewVaultBackup(cfg *config.Config, exec executor.ShellExecutor) *VaultBackup {
	return &VaultBackup{config: cfg, exec: exec}
}

func (b *VaultBackup) Install() error {
	if !b.config.VaultBackupEnabled() {
		fmt.Println("Vault backup disabled (backup.vault.enabled=false, or no storage node / Vault); skipping")
		return nil
	}
	fmt.Println("Installing Vault snapshot backup (control-plane timer -> local + SeaweedFS S3)...")

	// Shared with etcd-backup and Velero: prefer Vault, fall back to the storage node.
	accessKey, secretKey, err := resolveBackupS3Creds(b.config, b.exec)
	if err != nil {
		return fmt.Errorf("resolve SeaweedFS S3 credentials: %w", err)
	}
	if err := b.ensurePrereqs(); err != nil {
		return err
	}
	if err := b.writeEnvFile(accessKey, secretKey); err != nil {
		return fmt.Errorf("write %s: %w", vaultBackupEnvFile, err)
	}
	if err := b.installUnits(); err != nil {
		return err
	}

	// Take one snapshot now to validate the whole path end-to-end. This briefly
	// seals Vault (a second or two) and immediately unseals it; non-fatal, so a
	// hiccup here just defers to the scheduled run rather than aborting the install.
	if _, err := b.exec.RunShell("systemctl start " + vaultBackupUnit + ".service"); err != nil {
		fmt.Printf("Warning: initial Vault backup run failed (%v) - the timer will retry\n", err)
	} else {
		fmt.Println("Initial Vault snapshot taken (local + S3).")
	}
	fmt.Printf("Vault backup installed: %s -> %s + s3://%s (schedule %q, retention %dd)\n",
		vaultBackupScriptPath, vaultBackupLocalDir, b.config.BackupVaultBucket(),
		b.config.VaultBackupSchedule(), b.config.VaultBackupRetentionDays())
	return nil
}

// ensurePrereqs makes sure the control plane can reach the storage node and talk
// S3 at timer time: sshpass (only for password auth) and the aws CLI.
func (b *VaultBackup) ensurePrereqs() error {
	if b.config.Provisioning.SSHKeyPath == "" {
		if _, err := b.exec.RunShell("apt-get install -y sshpass 2>/dev/null || true"); err != nil {
			fmt.Printf("Warning: could not install sshpass: %v\n", err)
		}
	}
	if _, err := b.exec.RunShell("command -v aws >/dev/null 2>&1"); err == nil {
		return nil
	}
	// --no-install-recommends: see EtcdBackup.ensureAwsCLI for the Debian 13 reason
	// (awscli's Recommends can break dpkg on arm64).
	if err := b.exec.RunShellWithOutput("apt-get install -y --no-install-recommends awscli"); err != nil {
		return fmt.Errorf("install aws CLI: %w", err)
	}
	return nil
}

// writeEnvFile writes the root-only env file the backup script sources. SSH auth
// is stored as discrete fields (key path OR password) rather than a pre-assembled
// command string, so sourcing the file never mangles quoting. The password
// defaults to the Vagrant box credential, matching sshConnFor.
func (b *VaultBackup) writeEnvFile(accessKey, secretKey string) error {
	if err := os.MkdirAll(vaultBackupEnvDir, 0o700); err != nil {
		return err
	}
	sshKey := b.config.Provisioning.SSHKeyPath
	sshPass := ""
	if sshKey == "" {
		if sshPass = b.config.Provisioning.SSHPassword; sshPass == "" {
			sshPass = "vagrant"
		}
	}
	content := vaultBackupEnvContent(b.config, accessKey, secretKey, sshKey, sshPass)
	return os.WriteFile(vaultBackupEnvFile, []byte(content), 0o600)
}

// vaultBackupEnvContent builds the root-only env file the backup script sources.
// SSH auth fields are %q-quoted so values with spaces (SSH_OPTS) or an empty key
// path source cleanly; the password defaults to the Vagrant box credential.
func vaultBackupEnvContent(cfg *config.Config, accessKey, secretKey, sshKey, sshPass string) string {
	return fmt.Sprintf(
		"STORAGE_IP=%s\nSSH_USER=%s\nSSH_OPTS=%q\nSSH_KEY=%q\nSSH_PASS=%q\n"+
			"S3_ENDPOINT=%s\nS3_ACCESS_KEY=%s\nS3_SECRET_KEY=%s\nS3_BUCKET=%s\n"+
			"RETENTION_DAYS=%d\nVAULT_DATA_DIR=%s\nLOCAL_DIR=%s\n",
		cfg.StorageIP(), cfg.SSHUser(), vaultBackupSSHOpts, sshKey, sshPass,
		cfg.BackupS3Endpoint(), accessKey, secretKey, cfg.BackupVaultBucket(),
		cfg.VaultBackupRetentionDays(), vaultBackupDataDir, vaultBackupLocalDir,
	)
}

func (b *VaultBackup) installUnits() error {
	// #nosec G306 -- a root-run systemd script; must be executable.
	if err := os.WriteFile(vaultBackupScriptPath, []byte(vaultBackupScriptBody), 0o700); err != nil {
		return err
	}
	svc := "/etc/systemd/system/" + vaultBackupUnit + ".service"
	if err := os.WriteFile(svc, []byte(vaultBackupServiceUnit), 0o600); err != nil {
		return err
	}
	timer := "/etc/systemd/system/" + vaultBackupUnit + ".timer"
	if err := os.WriteFile(timer, []byte(fmt.Sprintf(vaultBackupTimerUnit, b.config.VaultBackupSchedule())), 0o600); err != nil {
		return err
	}
	_, err := b.exec.RunShell("systemctl daemon-reload && systemctl enable --now " + vaultBackupUnit + ".timer")
	return err
}

const vaultBackupServiceUnit = `[Unit]
Description=Vault snapshot backup (DR) to local + SeaweedFS S3
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=` + vaultBackupScriptPath + `
`

const vaultBackupTimerUnit = `[Unit]
Description=Scheduled Vault snapshot backup

[Timer]
OnCalendar=%s
Persistent=true
AccuracySec=1min

[Install]
WantedBy=timers.target
`
