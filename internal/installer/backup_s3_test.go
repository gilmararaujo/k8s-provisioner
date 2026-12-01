package installer

import (
	"strings"
	"testing"
)

// The backup S3 secret must live under the same k8s-provisioner/ prefix as every
// other lab credential; a bare "backup-s3" lands at the Vault root, outside the
// convention, and the inventory scan under the prefix would miss it.
func TestBackupS3VaultPath_CarriesLabPrefix(t *testing.T) {
	if !strings.HasPrefix(backupS3VaultPath, "k8s-provisioner/") {
		t.Fatalf("backupS3VaultPath = %q; want it under the k8s-provisioner/ prefix", backupS3VaultPath)
	}
}
