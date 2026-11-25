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
