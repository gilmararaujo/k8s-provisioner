package installer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/techiescamp/k8s-provisioner/internal/config"
)

func TestArgoCDVersion_DefaultsAndOverrides(t *testing.T) {
	assert.Equal(t, argoCDDefaultVersion, NewArgoCD(&config.Config{}, &fakeShell{}).version(),
		"falls back to the pinned default")

	cfg := &config.Config{}
	cfg.Versions.ArgoCD = "v9.9.9"
	assert.Equal(t, "v9.9.9", NewArgoCD(cfg, &fakeShell{}).version(), "config version wins")
}

func TestArgoCDIngressManifest_RoutesToServerWithGatewayTLS(t *testing.T) {
	out := argoCDIngressManifest("argocd.lab.internal", "argocd-tls")

	assert.Contains(t, out, "credentialName: argocd-tls", "TLS terminated at the gateway")
	assert.Contains(t, out, "httpsRedirect: true", "port 80 redirects to 443")
	assert.Contains(t, out, "host: argocd-server.argocd.svc.cluster.local",
		"routes to the server by FQDN (VirtualService is in istio-system, server in argocd)")
	assert.Contains(t, out, "number: 80", "server listens plain HTTP in insecure mode")
	assert.Contains(t, out, `- "argocd.lab.internal"`, "scoped to the argocd host")
}

func TestArgoCDInstall_SkipsWhenDisabled(t *testing.T) {
	sh := &fakeShell{}
	require.NoError(t, NewArgoCD(&config.Config{}, sh).Install(), "disabled install is a no-op")
	assert.Empty(t, sh.calls, "nothing is applied when components.argocd != enabled")
}
