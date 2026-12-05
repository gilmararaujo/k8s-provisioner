package installer

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

type VaultInstaller struct {
	config  *config.Config
	exec    executor.ShellExecutor
	address string
	http    *http.Client
}

func NewVaultInstaller(cfg *config.Config, exec executor.ShellExecutor) *VaultInstaller {
	return &VaultInstaller{
		config:  cfg,
		exec:    exec,
		address: cfg.VaultAddress(),
		http:    newVaultHTTPClient(cfg.VaultCACert()),
	}
}

// vaultKeyShares / vaultKeyThreshold define the Shamir split for the Vault
// master key: SecretShares unseal keys are generated, of which any
// SecretThreshold are required to unseal. The unseal loop below reuses
// vaultKeyThreshold so the two never drift apart.
const (
	vaultKeyShares    = 5
	vaultKeyThreshold = 3
)

type vaultInitRequest struct {
	SecretShares    int `json:"secret_shares"`
	SecretThreshold int `json:"secret_threshold"`
}

func (v *VaultInstaller) Install() error {
	fmt.Println("Configuring HashiCorp Vault on storage node...")

	// The Vault CA must be in place before the first TLS call; rebuild the client
	// so it trusts the CA that may have just been fetched.
	if err := ensureVaultCA(v.config, v.exec); err != nil {
		return fmt.Errorf("vault TLS setup failed: %w", err)
	}
	v.http = newVaultHTTPClient(v.config.VaultCACert())

	if err := v.waitForVault(vaultReadyTimeout); err != nil {
		return fmt.Errorf("vault not reachable at %s: %w", v.address, err)
	}

	initialized, err := v.isInitialized()
	if err != nil {
		return fmt.Errorf("failed to check vault status: %w", err)
	}

	var rootToken string
	if !initialized {
		fmt.Println("Initializing Vault...")
		rootToken, err = v.initialize()
		if err != nil {
			return fmt.Errorf("vault initialization failed: %w", err)
		}
		fmt.Println("Vault initialized and unsealed successfully")
	} else {
		fmt.Println("Vault already initialized, loading stored credentials...")
		rootToken, err = v.loadRootToken()
		if err != nil {
			return fmt.Errorf("failed to load vault root token: %w", err)
		}
	}

	fmt.Println("Enabling KV v2 secrets engine...")
	if err := v.enableKVSecrets(rootToken); err != nil {
		fmt.Printf("Warning: failed to enable KV secrets engine: %v\n", err)
	}

	fmt.Println("Configuring Kubernetes auth method...")
	if err := v.configureK8sAuth(rootToken); err != nil {
		fmt.Printf("Warning: failed to configure k8s auth: %v\n", err)
	}

	fmt.Println("Storing lab logins and API keys in Vault...")
	if err := v.storeAPISecrets(rootToken); err != nil {
		fmt.Printf("Warning: failed to store secrets in Vault: %v\n", err)
	}

	if v.config.EtcdEncryptionEnabled() {
		fmt.Println("Configuring Transit + AppRole for etcd encryption at rest...")
		if err := v.configureEtcdKMS(rootToken); err != nil {
			fmt.Printf("Warning: failed to configure etcd KMS in Vault: %v\n", err)
		}
	}

	v.printAccessInfo()
	return nil
}

// configureEtcdKMS sets up Vault as the KMS for API server encryption at rest:
// the Transit engine and a key encryption key, a minimal policy, and an AppRole
// the KMS plugin authenticates with. It then writes the plugin's credentials and
// Vault CA to the control plane (kmsEnvFile), where the EtcdEncryption installer
// picks them up. All steps are idempotent; the credentials are generated once.
func (v *VaultInstaller) configureEtcdKMS(token string) error {
	// Transit engine + the key encryption key (idempotent).
	if _, err := v.vaultPost("/v1/sys/mounts/transit", token, map[string]any{"type": "transit"}); err != nil &&
		!strings.Contains(err.Error(), "already in use") {
		return fmt.Errorf("enable transit: %w", err)
	}
	if _, err := v.vaultPost("/v1/transit/keys/"+kmsTransitKey, token, nil); err != nil {
		return fmt.Errorf("create transit key: %w", err)
	}

	// A policy scoped to only encrypt/decrypt with that one key.
	policy := fmt.Sprintf(`path "transit/encrypt/%[1]s" { capabilities = ["update"] }
path "transit/decrypt/%[1]s" { capabilities = ["update"] }
path "transit/rewrap/%[1]s"  { capabilities = ["update"] }
path "transit/keys/%[1]s"    { capabilities = ["read"] }`, kmsTransitKey)
	if _, err := v.vaultPut("/v1/sys/policies/acl/"+kmsApproleRole, token, map[string]any{"policy": policy}); err != nil {
		return fmt.Errorf("write kms policy: %w", err)
	}

	// AppRole auth + the role the plugin logs in as.
	if _, err := v.vaultPost("/v1/sys/auth/approle", token, map[string]any{"type": "approle"}); err != nil &&
		!strings.Contains(err.Error(), "already in use") {
		return fmt.Errorf("enable approle: %w", err)
	}
	if _, err := v.vaultPost("/v1/auth/approle/role/"+kmsApproleRole, token, map[string]any{
		"token_policies": kmsApproleRole, "token_ttl": "20m", "token_max_ttl": "1h", "secret_id_ttl": 0,
	}); err != nil {
		return fmt.Errorf("write approle role: %w", err)
	}

	return v.writeKMSEnv(token)
}

// writeKMSEnv generates the plugin's AppRole credentials once and writes the
// control-plane env file and Vault CA. Existing files are left untouched so a
// re-run does not rotate the credential out from under the running plugin.
func (v *VaultInstaller) writeKMSEnv(token string) error {
	if _, err := os.Stat(kmsEnvFile); err == nil {
		return nil // already provisioned
	}
	roleID, err := v.vaultField("/v1/auth/approle/role/"+kmsApproleRole+"/role-id", token, "GET", "role_id")
	if err != nil {
		return fmt.Errorf("read role-id: %w", err)
	}
	secretID, err := v.vaultField("/v1/auth/approle/role/"+kmsApproleRole+"/secret-id", token, "POST", "secret_id")
	if err != nil {
		return fmt.Errorf("generate secret-id: %w", err)
	}

	if err := os.MkdirAll("/etc/kms", 0o700); err != nil {
		return err
	}
	ca, err := os.ReadFile(v.config.VaultCACert()) // #nosec G304 -- operator-supplied CA path
	if err != nil {
		return fmt.Errorf("read vault CA: %w", err)
	}
	if err := os.WriteFile(kmsVaultCAFile, ca, 0o600); err != nil { // #nosec G703 -- CA content from operator-supplied path, constant dest
		return err
	}
	env := fmt.Sprintf(`VAULT_KMS_APPROLE_ROLE_ID=%s
VAULT_KMS_APPROLE_SECRET_ID=%s
VAULT_KMS_VAULT_ADDR=%s
VAULT_KMS_VAULT_CACERT=%s
VAULT_KMS_AUTH_METHOD=approle
VAULT_KMS_TRANSIT_MOUNT=transit
VAULT_KMS_TRANSIT_KEY=%s
VAULT_KMS_SOCKET=%s
VAULT_KMS_DISABLE_V1=true
`, roleID, secretID, v.config.VaultAddress(), kmsVaultCAFile, kmsTransitKey, kmsSocket)
	return os.WriteFile(kmsEnvFile, []byte(env), 0o600)
}

// vaultField performs a request and returns one string field from data.
func (v *VaultInstaller) vaultField(path, token, method, field string) (string, error) {
	resp, err := v.vaultRequest(method, path, token, nil)
	if err != nil {
		return "", err
	}
	data, ok := resp["data"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("no data in response from %s", path)
	}
	val, ok := data[field].(string)
	if !ok || val == "" {
		return "", fmt.Errorf("%s missing in response from %s", field, path)
	}
	return val, nil
}

func (v *VaultInstaller) waitForVault(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := v.http.Get(v.address + "/v1/sys/health")
		if err == nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				fmt.Printf("Warning: failed to close response body: %v\n", closeErr)
			}
			// 200=active, 429=standby, 501=not initialized, 503=sealed — all mean API is up
			if resp.StatusCode != 0 {
				return nil
			}
		}
		fmt.Printf("Waiting for Vault at %s...\n", v.address)
		time.Sleep(shortPollInterval)
	}
	return fmt.Errorf("timed out after %s", timeout)
}

func (v *VaultInstaller) isInitialized() (bool, error) {
	resp, err := v.http.Get(v.address + "/v1/sys/init")
	if err != nil {
		return false, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Printf("Warning: failed to close response body: %v\n", err)
		}
	}()

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, err
	}

	init, _ := result["initialized"].(bool)
	return init, nil
}

func (v *VaultInstaller) initialize() (string, error) {
	initReq := vaultInitRequest{SecretShares: vaultKeyShares, SecretThreshold: vaultKeyThreshold}
	initResp, err := v.vaultPost("/v1/sys/init", "", initReq)
	if err != nil {
		return "", fmt.Errorf("init request failed: %w", err)
	}

	keys, _ := initResp["keys"].([]interface{})
	rootToken, _ := initResp["root_token"].(string)

	if len(keys) == 0 || rootToken == "" {
		return "", fmt.Errorf("unexpected init response: %v", initResp)
	}

	// Unseal with the first vaultKeyThreshold keys.
	fmt.Println("Unsealing Vault...")
	for i := 0; i < vaultKeyThreshold; i++ {
		key, _ := keys[i].(string)
		if _, err := v.vaultPut("/v1/sys/unseal", "", map[string]interface{}{"key": key}); err != nil {
			return "", fmt.Errorf("unseal attempt %d failed: %w", i+1, err)
		}
	}

	// Mint a scoped, KV-only token for installers and the `vault` CLI so the
	// all-powerful root token is not what every component authenticates with. If
	// this fails we fall back to the root token (ResolveVaultToken prefers the
	// scoped token but falls back), so a failure here is non-fatal.
	provToken, perr := v.createProvisionerToken(rootToken)
	if perr != nil {
		fmt.Printf("Warning: scoped provisioner token not created (%v) — components will use the root token\n", perr)
	}

	// Persist init data on controlplane
	initData := vaultInitData{RootToken: rootToken, ProvisionerToken: provToken}
	for _, k := range keys {
		if s, ok := k.(string); ok {
			initData.Keys = append(initData.Keys, s)
		}
	}
	// Persisting the freshly generated unseal keys + root token is the one step
	// that must not be downgraded to a warning: these secrets cannot be
	// regenerated, and without them Vault is unrecoverable once it seals. Dump
	// them to stdout as a last-resort capture, then fail hard.
	if err := v.saveInitData(initData); err != nil {
		fmt.Println("\n!!! CRITICAL: could not persist Vault init data !!!")
		fmt.Println("!!! Save the following NOW or Vault becomes unrecoverable: !!!")
		fmt.Printf("root_token: %s\n", rootToken)
		for i, k := range initData.Keys {
			fmt.Printf("unseal_key_%d: %s\n", i+1, k)
		}
		return "", fmt.Errorf("vault initialized but init data not persisted: %w", err)
	}

	return rootToken, nil
}

// createProvisionerToken creates a KV-only policy and mints a periodic orphan
// token bound to it. Installers and the `vault` CLI use this token (via
// ResolveVaultToken) instead of root: if leaked it can read/write secrets under
// secret/ but cannot touch sys/ or auth/ (i.e. cannot reconfigure Vault, create
// auth methods, or generate a root token). It is periodic (auto-renews on every
// use) so routine provisioning keeps it alive.
func (v *VaultInstaller) createProvisionerToken(rootToken string) (string, error) {
	policy := `path "secret/data/*" { capabilities = ["create", "read", "update", "delete", "list"] }
path "secret/metadata/*" { capabilities = ["read", "list", "delete"] }`
	if _, err := v.vaultPut("/v1/sys/policies/acl/k8s-provisioner-rw", rootToken, map[string]interface{}{
		"policy": policy,
	}); err != nil {
		return "", fmt.Errorf("create provisioner policy: %w", err)
	}

	resp, err := v.vaultPost("/v1/auth/token/create", rootToken, map[string]interface{}{
		"policies":     []string{"k8s-provisioner-rw"},
		"period":       "8760h",
		"no_parent":    true,
		"display_name": "k8s-provisioner",
	})
	if err != nil {
		return "", fmt.Errorf("create provisioner token: %w", err)
	}

	auth, ok := resp["auth"].(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("token create: missing auth in response")
	}
	tok, _ := auth["client_token"].(string)
	if tok == "" {
		return "", fmt.Errorf("token create: empty client_token in response")
	}
	return tok, nil
}

// sshConn builds the SSH/SCP auth pieces for reaching the storage node.
func (v *VaultInstaller) sshConn() (env, opts, user string, usesPassword bool) {
	return sshConnFor(v.config)
}

// DefaultSSHKeyPath is the lab's node-to-node key, pushed by incus/cluster-up.sh.
// Used when neither provisioning.ssh_key_path nor provisioning.ssh_password is set.
const DefaultSSHKeyPath = "/etc/k8s-provisioner/ssh/id_ed25519"

// SSHConnFor builds the SSH/SCP auth pieces for reaching another node.
func SSHConnFor(cfg *config.Config) (env, opts, user string, usesPassword bool) {
	return sshConnFor(cfg)
}

// sshConnFor builds the SSH/SCP auth pieces for reaching another node, honoring
// provisioning config, in this order: ssh_key_path, ssh_password, then the lab
// key at DefaultSSHKeyPath when present, else plain ssh (agent/default keys).
// Uses StrictHostKeyChecking=accept-new (trust on first use, reject key
// changes) rather than disabling host-key checking entirely.
// usesPassword reports whether sshpass is needed (so the caller can install it).
func sshConnFor(cfg *config.Config) (env, opts, user string, usesPassword bool) {
	p := cfg.Provisioning
	user = cfg.SSHUser()
	opts = "-o StrictHostKeyChecking=accept-new"
	switch {
	case p.SSHKeyPath != "":
		return "", opts + " -i " + p.SSHKeyPath, user, false
	case p.SSHPassword != "":
		return fmt.Sprintf("sshpass -p '%s' ", p.SSHPassword), opts, user, true
	case executor.FileExists(DefaultSSHKeyPath):
		return "", opts + " -i " + DefaultSSHKeyPath, user, false
	default:
		return "", opts + " -o BatchMode=yes", user, false
	}
}

func (v *VaultInstaller) loadRootToken() (string, error) {
	// Try reading from storage node via SSH
	storageIP := v.config.StorageIP()
	env, opts, user, _ := v.sshConn()
	out, err := v.exec.RunShell(fmt.Sprintf(
		"%sssh %s %s@%s 'sudo cat %s'",
		env, opts, user, storageIP, VaultInitFileRemote,
	))
	if err == nil && out != "" {
		var init vaultInitData
		if jsonErr := json.Unmarshal([]byte(out), &init); jsonErr == nil && init.RootToken != "" {
			return init.RootToken, nil
		}
	}

	// Fallback: local controlplane copy
	data, err := os.ReadFile(VaultInitFileLocal)
	if err != nil {
		return "", fmt.Errorf("vault-init.json not found on storage node or controlplane")
	}
	var init vaultInitData
	if err := json.Unmarshal(data, &init); err != nil {
		return "", err
	}
	if init.RootToken == "" {
		return "", fmt.Errorf("root_token is empty in vault-init.json")
	}
	return init.RootToken, nil
}

func (v *VaultInstaller) saveInitData(data vaultInitData) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}

	// Always save locally on controlplane as reliable fallback
	localPath := VaultInitFileLocal
	if err := os.WriteFile(localPath, raw, 0600); err != nil {
		return fmt.Errorf("failed to save vault-init.json locally: %w", err)
	}

	// Copy to storage node via scp (avoids shell-escaping issues with JSON)
	storageIP := v.config.StorageIP()
	env, opts, user, usesPassword := v.sshConn()
	if usesPassword {
		if _, err := v.exec.RunShell("apt-get install -y sshpass 2>/dev/null || true"); err != nil {
			fmt.Printf("Warning: could not install sshpass: %v\n", err)
		}
	}

	scpCmd := fmt.Sprintf(
		"%sscp %s %s %s@%s:/tmp/vault-init.json",
		env, opts, localPath, user, storageIP,
	)
	moveCmd := fmt.Sprintf(
		"%sssh %s %s@%s 'sudo mv /tmp/vault-init.json %s && sudo chmod 600 %s'",
		env, opts, user, storageIP, VaultInitFileRemote, VaultInitFileRemote,
	)

	if _, err := v.exec.RunShell(scpCmd); err != nil {
		fmt.Printf("Warning: could not scp vault-init.json to storage node: %v\n", err)
		fmt.Printf("Vault init data saved locally at %s\n", localPath)
		return nil
	}
	if _, err := v.exec.RunShell(moveCmd); err != nil {
		fmt.Printf("Warning: could not move vault-init.json on storage node: %v\n", err)
	}

	fmt.Printf("Vault init data saved to %s:%s\n", storageIP, VaultInitFileRemote)
	fmt.Printf("Local backup at: %s\n", localPath)
	return nil
}

func (v *VaultInstaller) enableKVSecrets(token string) error {
	// Check if already mounted
	mounts, err := v.vaultGet("/v1/sys/mounts", token)
	if err == nil {
		if _, exists := mounts["secret/"]; exists {
			fmt.Println("KV v2 secrets engine already enabled")
			return nil
		}
	}

	_, err = v.vaultPost("/v1/sys/mounts/secret", token, map[string]interface{}{
		"type":    "kv",
		"options": map[string]string{"version": "2"},
	})
	return err
}

func (v *VaultInstaller) configureK8sAuth(token string) error {
	// Enable kubernetes auth method
	if _, err := v.vaultPost("/v1/sys/auth/kubernetes", token, map[string]interface{}{
		"type": "kubernetes",
	}); err != nil && !strings.Contains(err.Error(), "path is already in use") {
		return fmt.Errorf("enable k8s auth: %w", err)
	}

	// Read Kubernetes CA cert from controlplane
	caCert, err := os.ReadFile("/etc/kubernetes/pki/ca.crt")
	if err != nil {
		return fmt.Errorf("read k8s CA cert: %w", err)
	}

	// Create vault-auth ServiceAccount
	saManifest := `apiVersion: v1
kind: ServiceAccount
metadata:
  name: vault-auth
  namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: vault-auth-tokenreview
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:auth-delegator
subjects:
- kind: ServiceAccount
  name: vault-auth
  namespace: kube-system`

	if err := executor.WriteFile("/tmp/vault-auth-sa.yaml", saManifest); err != nil {
		return err
	}
	if _, err := v.exec.RunShell("kubectl apply -f /tmp/vault-auth-sa.yaml"); err != nil {
		return fmt.Errorf("create vault-auth SA: %w", err)
	}

	// Create a bound token for vault-auth SA
	saToken, err := v.exec.RunShell(
		"kubectl create token vault-auth -n kube-system --duration=8760h",
	)
	if err != nil {
		return fmt.Errorf("create SA token: %w", err)
	}

	k8sHost := fmt.Sprintf("https://%s:%d", v.config.Network.ControlPlaneIP, apiServerPort)
	if _, err := v.vaultPost("/v1/auth/kubernetes/config", token, map[string]interface{}{
		"kubernetes_host":    k8sHost,
		"kubernetes_ca_cert": string(caCert),
		"token_reviewer_jwt": strings.TrimSpace(saToken),
	}); err != nil {
		return fmt.Errorf("configure k8s auth backend: %w", err)
	}

	// Create policy for k8s workloads — data read + metadata list for VSO version checks
	policy := `path "secret/data/k8s-provisioner/*" { capabilities = ["read", "list"] }
path "secret/metadata/k8s-provisioner/*" { capabilities = ["read", "list"] }`
	if _, err := v.vaultPut("/v1/sys/policies/acl/k8s-provisioner", token, map[string]interface{}{
		"policy": policy,
	}); err != nil {
		return fmt.Errorf("create policy: %w", err)
	}

	// Create role bound to all namespaces
	if _, err := v.vaultPost("/v1/auth/kubernetes/role/k8s-provisioner", token, map[string]interface{}{
		"bound_service_account_names":      []string{"default", "vault-auth"},
		"bound_service_account_namespaces": []string{"*"},
		"policies":                         []string{"k8s-provisioner"},
		"ttl":                              "24h",
	}); err != nil {
		return fmt.Errorf("create k8s role: %w", err)
	}

	fmt.Println("Kubernetes auth method configured successfully")
	return nil
}

func (v *VaultInstaller) storeAPISecrets(token string) error {
	store := NewVaultClient(v.address, token, v.config.VaultCACert())

	// Logins first, so VSO can sync them before Keycloak and Grafana install.
	// Every password/secret is randomly generated on first run (never a
	// hardcoded default) and survives cluster rebuilds here.
	if err := seedLabCredentials(store); err != nil {
		return fmt.Errorf("seed lab credentials: %w", err)
	}
	fmt.Printf("Stored %d login(s) under secret/k8s-provisioner/{grafana,keycloak}/\n", len(labCredentials()))

	keys := map[string]string{}
	if v.config.Ollama.APIKey != "" {
		keys["ollama_api_key"] = v.config.Ollama.APIKey
	}
	if v.config.KarporAI.AuthToken != "" {
		keys["karpor_auth_token"] = v.config.KarporAI.AuthToken
	}
	if len(keys) == 0 {
		return nil
	}
	// Merge, so keys added by hand (e.g. alertmanager_config) are kept.
	existing, err := store.ReadSecret(apiKeysPath)
	if err != nil {
		return err
	}
	for k, val := range existing {
		if _, set := keys[k]; !set {
			keys[k] = val
		}
	}
	if err := store.WriteSecret(apiKeysPath, keys); err != nil {
		return err
	}
	fmt.Printf("Stored API keys at secret/%s\n", apiKeysPath)
	return nil
}

func generatePassword(length int) (string, error) {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#$"
	result := make([]byte, length)
	for i := range result {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		if err != nil {
			return "", err
		}
		result[i] = chars[n.Int64()]
	}
	return string(result), nil
}

// vaultGet performs an authenticated GET to the Vault API.
func (v *VaultInstaller) vaultGet(path, token string) (map[string]interface{}, error) {
	return v.vaultRequest("GET", path, token, nil)
}

// vaultPost performs an authenticated POST to the Vault API.
func (v *VaultInstaller) vaultPost(path, token string, body interface{}) (map[string]interface{}, error) {
	return v.vaultRequest("POST", path, token, body)
}

// vaultPut performs an authenticated PUT to the Vault API.
func (v *VaultInstaller) vaultPut(path, token string, body interface{}) (map[string]interface{}, error) {
	return v.vaultRequest("PUT", path, token, body)
}

func (v *VaultInstaller) vaultRequest(method, path, token string, body interface{}) (map[string]interface{}, error) {
	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(raw)
	}

	req, err := http.NewRequest(method, v.address+path, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}

	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Printf("Warning: failed to close response body: %v\n", err)
		}
	}()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("vault %s %s returned %d: %s", method, path, resp.StatusCode, string(respBody))
	}

	if len(respBody) == 0 {
		return map[string]interface{}{}, nil
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (v *VaultInstaller) printAccessInfo() {
	fmt.Println("\n" + strings.Repeat("=", 50))
	fmt.Println("   HashiCorp Vault configured successfully!")
	fmt.Println(strings.Repeat("=", 50))
	fmt.Printf("\nVault UI:  %s/ui\n", v.address)
	fmt.Printf("Vault API: %s\n", v.address)
	fmt.Printf("\nCredentials saved at: %s\n", VaultInitFileLocal)
	fmt.Println("\nTo use Vault:")
	fmt.Printf("  export VAULT_ADDR=%s\n", v.address)
	fmt.Printf("  export VAULT_CACERT=%s\n", v.config.VaultCACert())
	fmt.Printf("  export VAULT_TOKEN=$(cat %s | jq -r .root_token)\n", VaultInitFileLocal)
	fmt.Println("\nTo list the stored logins:")
	fmt.Println("  vault kv list secret/k8s-provisioner/keycloak/users")
	fmt.Println("\nGrafana admin login:")
	fmt.Printf("  vault kv get secret/%s\n", grafanaAdminCredential.path)
	fmt.Println("\nKubernetes authentication (in pods):")
	fmt.Println("  vault write auth/kubernetes/login role=k8s-provisioner jwt=$SA_TOKEN")
	fmt.Println(strings.Repeat("=", 50))
}
