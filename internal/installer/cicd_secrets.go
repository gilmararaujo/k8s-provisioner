package installer

import (
	"fmt"
	"strings"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

const (
	// cicdVaultPath is the KV v2 path (under the VSO-readable k8s-provisioner/
	// prefix) holding the scoped Gitea CI credential.
	cicdVaultPath = "k8s-provisioner/cicd"
	// cicdTokenScopes is the least privilege a build needs: push packages (the
	// registry) and read/write the repo (clone + write-back).
	cicdTokenScopes   = "write:package,write:repository,read:repository"
	cicdRegistryUser  = "labadmin"
	cicdTokenName     = "cicd-runner"
	cicdGiteaCISecret = "gitea-ci"
)

// CICDSecrets provisions the CI/CD registry credential the Vault way instead of
// a hand-made Secret: it mints a scoped Gitea access token (not the admin
// password), stores it in Vault, and has VSO sync it into cicd/gitea-ci (docker
// config.json + git username/password) for Kaniko to build, push and clone.
type CICDSecrets struct {
	config *config.Config
	exec   executor.ShellExecutor
}

// NewCICDSecrets creates the CI/CD secrets installer.
func NewCICDSecrets(cfg *config.Config, exec executor.ShellExecutor) *CICDSecrets {
	return &CICDSecrets{config: cfg, exec: exec}
}

// Name identifies the installer in provisioner output.
func (c *CICDSecrets) Name() string { return "CI/CD secrets" }

// Install stores a scoped Gitea CI token in Vault (once) and wires VSO to sync
// it into cicd/gitea-ci. A no-op unless the runner is enabled and Vault is on.
func (c *CICDSecrets) Install() error {
	if !c.config.CICDRunnerEnabled() {
		return nil
	}
	token := ResolveVaultToken(c.config.Vault.Token)
	if !c.config.Vault.Enabled || c.config.VaultAddress() == "" || token == "" {
		fmt.Println("Vault unavailable; skipping Vault-managed CI secrets")
		return nil
	}
	vault := NewVaultClient(c.config.VaultAddress(), token, c.config.VaultCACert())

	existing, err := vault.ReadSecret(cicdVaultPath)
	if err != nil {
		return fmt.Errorf("read CI credential from Vault: %w", err)
	}
	// Mint + store only once: the Gitea CLI shows a token value only at creation,
	// so re-minting on every run would orphan tokens. If it is already in Vault,
	// just (re)apply the VSO wiring.
	if existing["registry_token"] == "" {
		giteaToken, genErr := c.generateGiteaToken()
		if genErr != nil {
			return genErr
		}
		if err := vault.WriteSecret(cicdVaultPath, map[string]string{
			"registry_user":  cicdRegistryUser,
			"registry_token": giteaToken,
		}); err != nil {
			return fmt.Errorf("store CI token in Vault: %w", err)
		}
		fmt.Printf("Stored a scoped Gitea CI token in Vault (secret/%s)\n", cicdVaultPath)
	}

	manifest := cicdGiteaCISecretManifest(c.config.Host(giteaCertName), giteaPort)
	if _, err := c.exec.RunShellWithStdin("kubectl apply -f -", manifest); err != nil {
		return fmt.Errorf("apply VSO CI secret: %w", err)
	}
	fmt.Printf("VSO syncs the CI registry credential into %s/%s\n", cicdNamespace, cicdGiteaCISecret)
	return nil
}

// generateGiteaToken mints a scoped access token on the storage node via the
// Gitea CLI (no admin password needed) and returns its value. --raw prints only
// the token; the last field guards against any trailing output.
func (c *CICDSecrets) generateGiteaToken() (string, error) {
	storageIP := c.config.StorageIP()
	env, opts, user, usesPassword := sshConnFor(c.config)
	if usesPassword {
		if _, err := c.exec.RunShell("apt-get install -y sshpass 2>/dev/null || true"); err != nil {
			fmt.Printf("Warning: could not install sshpass: %v\n", err)
		}
	}
	remote := "sudo -u git env GITEA_WORK_DIR=/var/lib/gitea HOME=/var/lib/gitea " +
		"gitea admin user generate-access-token -u " + cicdRegistryUser +
		" -t " + cicdTokenName + " --scopes " + cicdTokenScopes +
		" --raw --config /etc/gitea/app.ini"
	// -n so ssh never consumes a caller's stdin.
	out, err := c.exec.RunShell(fmt.Sprintf("%sssh -n %s %s@%s %q", env, opts, user, storageIP, remote))
	fields := strings.Fields(out)
	if err != nil || len(fields) == 0 {
		return "", fmt.Errorf("generate Gitea access token on storage: %w", err)
	}
	return fields[len(fields)-1], nil
}

// cicdGiteaCISecretManifest renders the VaultAuth + VaultStaticSecret that mirror
// the Vault CI credential into cicd/gitea-ci, shaped for Kaniko: a username,
// a password (the token) and a docker config.json for the Gitea registry.
func cicdGiteaCISecretManifest(registryHost string, port int) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: secrets.hashicorp.com/v1beta1
kind: VaultAuth
metadata:
  name: vault-auth
  namespace: %[1]s
spec:
  method: kubernetes
  mount: kubernetes
  kubernetes:
    role: k8s-provisioner
    serviceAccount: default
---
apiVersion: secrets.hashicorp.com/v1beta1
kind: VaultStaticSecret
metadata:
  name: %[5]s
  namespace: %[1]s
spec:
  vaultAuthRef: vault-auth
  mount: secret
  type: kv-v2
  path: %[2]s
  refreshAfter: 60s
  destination:
    name: %[5]s
    create: true
    overwrite: true
    transformation:
      excludeRaw: true
      excludes: [".*"]
      templates:
        username:
          text: '{{- get .Secrets "registry_user" -}}'
        password:
          text: '{{- get .Secrets "registry_token" -}}'
        config.json:
          text: '{"auths":{"%[3]s:%[4]d":{"auth":"{{- printf "%%s:%%s" (get .Secrets "registry_user") (get .Secrets "registry_token") | b64enc -}}"}}}'
`, cicdNamespace, cicdVaultPath, registryHost, port, cicdGiteaCISecret)
}
