package installer

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

const (
	// cicdVaultPath is the KV v2 path (under the VSO-readable k8s-provisioner/
	// prefix) holding the scoped Gitea CI credential.
	cicdVaultPath = "k8s-provisioner/cicd"
	// cicdCosignPath holds the persistent cosign signing keypair (+ its password).
	cicdCosignPath = "k8s-provisioner/cosign"
	// cicdGiteaAdminPath holds the Gitea admin login (the interactive UI/API
	// credential), mirrored from the storage node so Vault is a single source of
	// truth for it instead of only the root-only admin.env file.
	cicdGiteaAdminPath = "k8s-provisioner/gitea"
	// giteaAdminEnvRemote is the root-only file on the storage node where the
	// Gitea provisioning script records the generated admin user and password.
	giteaAdminEnvRemote = "/etc/gitea/admin.env"
	// cicdTokenScopes is the least privilege a build needs: push packages (the
	// registry) and read/write the repo (clone + write-back).
	cicdTokenScopes   = "write:package,write:repository,read:repository"
	cicdRegistryUser  = "labadmin"
	cicdTokenName     = "cicd-runner"
	cicdGiteaCISecret = "gitea-ci"
	cicdCosignSecret  = "cosign-key"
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

	// Mirror the Gitea admin login into Vault (once) so it is not only in the
	// storage node's root-only admin.env. Independent of the CI token below.
	if err := c.ensureGiteaAdminCredential(vault); err != nil {
		return err
	}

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

	if err := c.ensureCosignKey(vault); err != nil {
		return err
	}

	manifest := cicdGiteaCISecretManifest(c.config.Host(giteaCertName), giteaPort) +
		cicdCosignSecretManifest()
	if _, err := c.exec.RunShellWithStdin("kubectl apply -f -", manifest); err != nil {
		return fmt.Errorf("apply VSO CI secrets: %w", err)
	}
	fmt.Printf("VSO syncs %s/%s (registry) and %s/%s (cosign key)\n",
		cicdNamespace, cicdGiteaCISecret, cicdNamespace, cicdCosignSecret)
	return nil
}

// ensureGiteaAdminCredential mirrors the Gitea admin login (generated once on the
// storage node and kept in root-only admin.env) into Vault at
// secret/k8s-provisioner/gitea, so the credential has a single source of truth and
// can be retrieved without SSH to storage. Stored once; skipped if already present.
// A missing credential is non-fatal (warn and continue), so provisioning is not
// aborted by it; a Vault read error is propagated like the CI-token path.
func (c *CICDSecrets) ensureGiteaAdminCredential(vault *VaultClient) error {
	existing, err := vault.ReadSecret(cicdGiteaAdminPath)
	if err != nil {
		return fmt.Errorf("read Gitea admin credential from Vault: %w", err)
	}
	if existing["admin_password"] != "" {
		return nil
	}
	user, password, err := c.readGiteaAdminCredential()
	if err != nil {
		fmt.Printf("Warning: Gitea admin credential not stored in Vault (%v)\n", err)
		return nil
	}
	if err := vault.WriteSecret(cicdGiteaAdminPath, map[string]string{
		"admin_user":     user,
		"admin_password": password,
	}); err != nil {
		return fmt.Errorf("store Gitea admin credential in Vault: %w", err)
	}
	fmt.Printf("Stored the Gitea admin credential in Vault (secret/%s)\n", cicdGiteaAdminPath)
	return nil
}

// readGiteaAdminCredential reads the Gitea admin user and password from the
// root-only admin.env on the storage node over SSH. The file is returned whole and
// parsed in Go, so the password is only ever a captured value — never placed on a
// command line and never printed.
func (c *CICDSecrets) readGiteaAdminCredential() (user, password string, err error) {
	storageIP := c.config.StorageIP()
	env, opts, sshUser, usesPassword := sshConnFor(c.config)
	if usesPassword {
		if _, ierr := c.exec.RunShell("apt-get install -y sshpass 2>/dev/null || true"); ierr != nil {
			fmt.Printf("Warning: could not install sshpass: %v\n", ierr)
		}
	}
	// -n so ssh never consumes a caller's stdin; the remote command has no shell
	// variables, so local quoting (%q) cannot expand the password away.
	out, err := c.exec.RunShell(fmt.Sprintf("%sssh -n %s %s@%s %q",
		env, opts, sshUser, storageIP, "sudo cat "+giteaAdminEnvRemote))
	if err != nil {
		return "", "", fmt.Errorf("read %s on storage: %w", giteaAdminEnvRemote, err)
	}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "GITEA_ADMIN_USER":
			user = v
		case "GITEA_ADMIN_PASSWORD":
			password = v
		}
	}
	if user == "" || password == "" {
		return "", "", fmt.Errorf("admin credential not found in %s", giteaAdminEnvRemote)
	}
	return user, password, nil
}

// ensureCosignKey mints a persistent cosign signing keypair (once) and stores it
// in Vault, so image signatures are verifiable across runs instead of using a
// throwaway per-build key. Skipped if one is already present.
func (c *CICDSecrets) ensureCosignKey(vault *VaultClient) error {
	existing, err := vault.ReadSecret(cicdCosignPath)
	if err != nil {
		return fmt.Errorf("read cosign key from Vault: %w", err)
	}
	if existing["cosign_key"] != "" {
		return nil
	}
	key, pub, pw, err := c.generateCosignKeypair()
	if err != nil {
		return err
	}
	if err := vault.WriteSecret(cicdCosignPath, map[string]string{
		"cosign_key":      key,
		"cosign_pub":      pub,
		"cosign_password": pw,
	}); err != nil {
		return fmt.Errorf("store cosign key in Vault: %w", err)
	}
	fmt.Printf("Stored a persistent cosign keypair in Vault (secret/%s)\n", cicdCosignPath)
	return nil
}

// generateCosignKeypair downloads cosign on the control node and generates a
// password-encrypted keypair, returning the (PEM) private key, public key and
// password. The key material is base64-framed through the shell so the multiline
// PEM survives, and is never printed.
func (c *CICDSecrets) generateCosignKeypair() (key, pub, pw string, err error) {
	ver := c.config.Versions.Cosign
	if ver == "" {
		ver = cosignDefaultVersion
	}
	script := fmt.Sprintf(`set -e
d=$(mktemp -d); cd "$d"
case "$(uname -m)" in x86_64) a=amd64;; aarch64) a=arm64;; *) a=amd64;; esac
curl -sL -o cosign "https://github.com/sigstore/cosign/releases/download/v%s/cosign-linux-${a}"
chmod +x cosign
pw=$(head -c 24 /dev/urandom | base64 | tr -d '\n')
COSIGN_PASSWORD="$pw" ./cosign generate-key-pair >/dev/null
printf '%%s\t%%s\t%%s' "$pw" "$(base64 -w0 cosign.key)" "$(base64 -w0 cosign.pub)"
cd /; rm -rf "$d"`, ver)

	out, err := c.exec.RunShell(script)
	if err != nil {
		return "", "", "", fmt.Errorf("generate cosign keypair: %w", err)
	}
	parts := strings.Split(strings.TrimSpace(out), "\t")
	if len(parts) != 3 {
		return "", "", "", fmt.Errorf("unexpected cosign keygen output")
	}
	keyB, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", "", fmt.Errorf("decode cosign key: %w", err)
	}
	pubB, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return "", "", "", fmt.Errorf("decode cosign pub: %w", err)
	}
	return string(keyB), string(pubB), parts[0], nil
}

// cicdCosignSecretManifest renders the VaultStaticSecret mirroring the Vault
// cosign keypair into cicd/cosign-key (cosign.key, cosign.pub, password), which
// the runner mounts to sign images. VaultAuth is created by the gitea-ci manifest.
func cicdCosignSecretManifest() string {
	return fmt.Sprintf(`
---
apiVersion: secrets.hashicorp.com/v1beta1
kind: VaultStaticSecret
metadata:
  name: %[3]s
  namespace: %[1]s
spec:
  vaultAuthRef: vault-auth
  mount: secret
  type: kv-v2
  path: %[2]s
  refreshAfter: 60s
  destination:
    name: %[3]s
    create: true
    overwrite: true
    transformation:
      excludeRaw: true
      excludes: [".*"]
      templates:
        cosign.key:
          text: '{{- get .Secrets "cosign_key" -}}'
        cosign.pub:
          text: '{{- get .Secrets "cosign_pub" -}}'
        password:
          text: '{{- get .Secrets "cosign_password" -}}'
`, cicdNamespace, cicdCosignPath, cicdCosignSecret)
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
