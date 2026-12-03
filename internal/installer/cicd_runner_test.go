package installer

import (
	"strings"
	"testing"

	"github.com/techiescamp/k8s-provisioner/internal/config"
)

func TestCICDRunnerInstall_SkipsWhenDisabled(t *testing.T) {
	cfg := &config.Config{}
	cfg.Components.CICDRunner = "none"
	sh := &fakeShell{}

	if err := NewCICDRunner(cfg, sh).Install(); err != nil {
		t.Fatalf("Install() with runner disabled: %v", err)
	}
	if len(sh.calls) != 0 {
		t.Fatalf("expected no shell calls when runner is disabled, got %v", sh.calls)
	}
}

func TestCICDRunnerImage_DefaultsAndOverride(t *testing.T) {
	cfg := &config.Config{}
	if got := NewCICDRunner(cfg, &fakeShell{}).image(); got != actRunnerImageRepo+":"+actRunnerDefaultTag {
		t.Errorf("default image = %q", got)
	}
	cfg.Versions.ActRunner = "9.9.9"
	if got := NewCICDRunner(cfg, &fakeShell{}).image(); got != actRunnerImageRepo+":9.9.9" {
		t.Errorf("override image = %q", got)
	}
}

func TestActRunnerManifests_HostModeHTTPSAndPersistence(t *testing.T) {
	m := actRunnerManifests("docker.io/gitea/runner:6.0.1", "gitea.lab.internal", 3000, "1.37", "0.69.3", "3.1.5")

	wants := []string{
		"kind: ServiceAccount",                      // runner identity for RBAC
		"kind: Role",                                // RBAC to launch Kaniko pods
		`resources: ["pods", "pods/log"]`,           // least-privilege pod access
		"serviceAccountName: act-runner",            // deployment uses the SA
		"kind: PersistentVolumeClaim",               // registration survives restarts
		"name: act-runner-data",                     // PVC claim
		`value: "https://gitea.lab.internal:3000"`,  // HTTPS instance URL
		`value: "lab:host"`,                         // host executor (no Docker daemon)
		`value: "/tools/ca-bundle.crt"`,             // combined CA bundle (system + lab)
		"stable-1.37.txt",                           // kubectl matches cluster minor
		"releases/download/v0.69.3/trivy_0.69.3",    // pinned trivy
		"releases/download/v3.1.5/cosign-linux",     // pinned cosign
		"ca-bundle.crt",                             // combined bundle built in init
		"runAsNonRoot: true",                        // unprivileged
		"image: docker.io/gitea/runner:6.0.1",
	}
	for _, w := range wants {
		if !strings.Contains(m, w) {
			t.Errorf("runner manifest missing %q", w)
		}
	}
}
