package installer

import (
	"strings"
	"testing"

	"github.com/techiescamp/k8s-provisioner/internal/config"
)

func TestGiteaCertInstall_SkipsWhenDisabled(t *testing.T) {
	cfg := &config.Config{}
	cfg.Components.Gitea = "none"
	sh := &fakeShell{}

	if err := NewGiteaCert(cfg, sh).Install(); err != nil {
		t.Fatalf("Install() with gitea disabled: %v", err)
	}
	if len(sh.calls) != 0 {
		t.Fatalf("expected no shell calls when gitea is disabled, got %v", sh.calls)
	}
}

func TestGiteaHTTPSPromoteScript_FlipsConfigAndRestarts(t *testing.T) {
	script := giteaHTTPSPromoteScript("gitea.lab.internal")

	wants := []string{
		"install -o git -g git -m600 /tmp/gitea.key /etc/gitea/tls/gitea.key",
		"PROTOCOL = https",
		"ROOT_URL = https://gitea.lab.internal:3000/",
		"CERT_FILE = /etc/gitea/tls/gitea.crt",
		"GITEA_URL=https://gitea.lab.internal:3000",
		"systemctl restart gitea",
	}
	for _, w := range wants {
		if !strings.Contains(script, w) {
			t.Errorf("promote script missing %q\n---\n%s", w, script)
		}
	}
	// The private key must never be echoed; the script only references its path.
	if strings.Contains(script, "BEGIN") {
		t.Errorf("promote script unexpectedly contains key material")
	}
}

func TestGiteaOIDCScript_TrustsCAAddsSourceAndMapsAdmins(t *testing.T) {
	script := giteaOIDCScript("keycloak.lab.internal", "s3cr3t!@#")

	wants := []string{
		"/usr/local/share/ca-certificates/lab-ca.crt",       // trust the lab CA
		"update-ca-certificates",                             // so Gitea can reach Keycloak HTTPS
		"admin auth add-oauth --name keycloak",              // the OIDC source
		"--provider openidConnect",                           // OIDC, not plain OAuth2
		"--key gitea",                                        // the Keycloak client id
		"https://keycloak.lab.internal/realms/k8s/.well-known/openid-configuration",
		"--group-claim-name groups",
		"--admin-group k8s-admins",                           // k8s-admins -> Gitea admin
		"grep -qx keycloak",                                  // idempotent: skip if present
		"systemctl restart gitea",
	}
	for _, w := range wants {
		if !strings.Contains(script, w) {
			t.Errorf("gitea OIDC script missing %q\n---\n%s", w, script)
		}
	}
	// The secret is single-quoted (the password charset has no single quote) and
	// passed to the CLI via a shell variable, never echoed.
	if !strings.Contains(script, `SECRET='s3cr3t!@#'`) {
		t.Errorf("client secret must be injected single-quoted")
	}
	if strings.Contains(script, `--secret "s3cr3t`) {
		t.Errorf("secret must come from the variable, not be inlined on the command")
	}
}

func TestGiteaConfigureOIDC_NoopWithoutKeycloak(t *testing.T) {
	cfg := &config.Config{}
	cfg.Components.Keycloak = "disabled"
	sh := &fakeShell{}
	if err := NewGiteaCert(cfg, sh).configureOIDC(); err != nil {
		t.Fatalf("configureOIDC without Keycloak: %v", err)
	}
	if len(sh.calls) != 0 {
		t.Fatalf("no Keycloak, no OIDC wiring; got %v", sh.calls)
	}
}

func TestGiteaCertClusterNodes_WorkersAndControlPlaneNotStorage(t *testing.T) {
	cfg := &config.Config{}
	cfg.Nodes = []config.NodeConfig{
		{Name: "storage", IP: "192.168.56.20", Role: "storage"},
		{Name: "controlplane", IP: "192.168.56.10", Role: "controlplane"},
		{Name: "node01", IP: "192.168.56.11", Role: "worker"},
		{Name: "node02", IP: "192.168.56.12", Role: "worker"},
	}
	g := NewGiteaCert(cfg, &fakeShell{})

	got := map[string]bool{}
	for _, n := range g.clusterNodes() {
		got[n.Name] = true
	}
	for _, want := range []string{"controlplane", "node01", "node02"} {
		if !got[want] {
			t.Errorf("clusterNodes() missing %q", want)
		}
	}
	if got["storage"] {
		t.Errorf("clusterNodes() must exclude the storage node")
	}
}
