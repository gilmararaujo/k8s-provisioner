package installer

import (
	"strings"
	"testing"

	"github.com/techiescamp/k8s-provisioner/internal/config"
)

func TestCICDSecretsInstall_SkipsWhenRunnerDisabled(t *testing.T) {
	cfg := &config.Config{}
	cfg.Components.CICDRunner = "none"
	sh := &fakeShell{}

	if err := NewCICDSecrets(cfg, sh).Install(); err != nil {
		t.Fatalf("Install() with runner disabled: %v", err)
	}
	if len(sh.calls) != 0 {
		t.Fatalf("expected no shell calls when runner is disabled, got %v", sh.calls)
	}
}

func TestReadGiteaAdminCredential_ParsesEnvAndKeepsPasswordOffCommandLine(t *testing.T) {
	const pw = "0123456789abcdef0123456789abcdef"
	sh := &fakeShell{outputs: map[string]string{
		giteaAdminEnvRemote: "GITEA_URL=https://gitea.lab.internal:3000\n" +
			"GITEA_ADMIN_USER=labadmin\n" +
			"GITEA_ADMIN_PASSWORD=" + pw + "\n",
	}}

	user, got, err := NewCICDSecrets(&config.Config{}, sh).readGiteaAdminCredential()
	if err != nil {
		t.Fatalf("readGiteaAdminCredential: %v", err)
	}
	if user != "labadmin" || got != pw {
		t.Fatalf("parsed user/password = %q/%q, want labadmin and the env password", user, got)
	}
	// The password is sourced from the remote file, never placed on a command line.
	for _, c := range sh.calls {
		if strings.Contains(c, pw) {
			t.Errorf("password leaked onto a command line: %q", c)
		}
		if strings.Contains(c, "sudo cat "+giteaAdminEnvRemote) {
			return
		}
	}
	t.Errorf("expected a 'sudo cat %s' read, got %v", giteaAdminEnvRemote, sh.calls)
}

func TestReadGiteaAdminCredential_ErrorsWhenPasswordMissing(t *testing.T) {
	sh := &fakeShell{outputs: map[string]string{
		giteaAdminEnvRemote: "GITEA_ADMIN_USER=labadmin\n",
	}}
	if _, _, err := NewCICDSecrets(&config.Config{}, sh).readGiteaAdminCredential(); err == nil {
		t.Fatal("expected an error when the admin password is absent")
	}
}

func TestCICDGiteaCISecretManifest_SyncsDockerConfigFromVault(t *testing.T) {
	m := cicdGiteaCISecretManifest("gitea.lab.internal", 3000)

	wants := []string{
		"kind: VaultAuth",                             // k8s-auth into Vault
		"role: k8s-provisioner",                       // reuses the lab VSO role
		"kind: VaultStaticSecret",                     // Vault -> K8s secret
		"path: k8s-provisioner/cicd",                  // the scoped-token KV path
		"name: gitea-ci",                              // destination secret
		`"gitea.lab.internal:3000"`,                   // registry host in config.json
		`get .Secrets "registry_token"`,               // password = the token
		"| b64enc",                                    // docker auth is base64(user:token)
	}
	for _, w := range wants {
		if !strings.Contains(m, w) {
			t.Errorf("manifest missing %q", w)
		}
	}
	// The real token never appears in source; only template references do.
	if strings.Contains(m, "root_token") {
		t.Errorf("manifest unexpectedly references a raw token")
	}
}

func TestCICDCosignSecretManifest_SyncsKeypairFromVault(t *testing.T) {
	m := cicdCosignSecretManifest()
	wants := []string{
		"name: cosign-key",
		"path: k8s-provisioner/cosign",
		`get .Secrets "cosign_key"`,
		`get .Secrets "cosign_pub"`,
		`get .Secrets "cosign_password"`,
	}
	for _, w := range wants {
		if !strings.Contains(m, w) {
			t.Errorf("cosign manifest missing %q", w)
		}
	}
}

func TestActRunnerManifests_MountsCosignKey(t *testing.T) {
	m := actRunnerManifests("img", "gitea.lab.internal", 3000, "1.37", "0.69.3", "3.1.5")
	for _, w := range []string{"mountPath: /cosign", "secretName: cosign-key", "optional: true"} {
		if !strings.Contains(m, w) {
			t.Errorf("runner manifest missing %q", w)
		}
	}
}
