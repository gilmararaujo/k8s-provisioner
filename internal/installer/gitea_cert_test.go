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
