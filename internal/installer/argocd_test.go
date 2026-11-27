package installer

import (
	"encoding/json"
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

func TestArgoCDRepoTLSPatch_EscapesPEMUnderHostKey(t *testing.T) {
	ca := "-----BEGIN CERTIFICATE-----\nABC\n-----END CERTIFICATE-----\n"
	patch, err := argoCDRepoTLSPatch("gitea.lab.internal", ca)
	require.NoError(t, err)

	// Round-trips to the host-keyed CA with newlines preserved (JSON-escaped).
	var got struct {
		Data map[string]string `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(patch), &got))
	assert.Equal(t, ca, got.Data["gitea.lab.internal"])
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

func TestArgoCDReadInitialAdminPassword_ReadsSecretAndTrims(t *testing.T) {
	sh := &fakeShell{outputs: map[string]string{"argocd-initial-admin-secret": "s3cr3t-argo\n"}}
	pw, err := NewArgoCD(&config.Config{}, sh).readInitialAdminPassword()
	require.NoError(t, err)
	assert.Equal(t, "s3cr3t-argo", pw, "trailing newline trimmed")
	require.Len(t, sh.calls, 1)
	assert.Contains(t, sh.calls[0], "get secret argocd-initial-admin-secret")
}

func TestArgoCDReadInitialAdminPassword_ErrorsWhenEmpty(t *testing.T) {
	_, err := NewArgoCD(&config.Config{}, &fakeShell{}).readInitialAdminPassword()
	assert.Error(t, err, "no password yet is an error, not an empty success")
}

func TestArgoCDMirrorAdminCredential_NoopWithoutVault(t *testing.T) {
	// Vault disabled => the resolver has no client => mirroring is a no-op that
	// must not shell out to read the secret.
	sh := &fakeShell{}
	require.NoError(t, NewArgoCD(&config.Config{}, sh).mirrorAdminCredentialToVault())
	assert.Empty(t, sh.calls, "no Vault, no secret read")
}

func TestArgoCDConfigureOIDC_NoopWithoutKeycloak(t *testing.T) {
	sh := &fakeShell{}
	cfg := &config.Config{}
	cfg.Components.Keycloak = "disabled"
	require.NoError(t, NewArgoCD(cfg, sh).configureOIDC())
	assert.Empty(t, sh.calls, "no Keycloak, no OIDC wiring")
}

func TestArgoCDOIDCConfigMapPatch_PointsAtRealmAndTrustsLabCA(t *testing.T) {
	ca := "-----BEGIN CERTIFICATE-----\nABCDEF\n-----END CERTIFICATE-----\n"
	p := argoCDOIDCConfigMapPatch("argocd.lab.internal", "keycloak.lab.internal", ca)

	assert.Contains(t, p, "url: https://argocd.lab.internal", "external URL set for the callback")
	assert.Contains(t, p, "issuer: https://keycloak.lab.internal/realms/k8s")
	assert.Contains(t, p, "clientID: argocd")
	assert.Contains(t, p, "clientSecret: $oidc.keycloak.clientSecret", "secret referenced, not inlined")
	assert.NotContains(t, p, "BEGIN CERTIFICATE-----\n-----END", "the CA body is present, not empty")
	// The PEM is nested under oidc.config (indent 4) then rootCA (indent 2 more).
	assert.Contains(t, p, "      -----BEGIN CERTIFICATE-----", "CA inlined as rootCA, indented into the block")
	assert.Contains(t, p, "      ABCDEF")
}

func TestArgoCDRBACConfigMapPatch_MapsAdminGroup(t *testing.T) {
	p := argoCDRBACConfigMapPatch()
	assert.Contains(t, p, "g, k8s-admins, role:admin", "the admins group gets ArgoCD admin")
	assert.Contains(t, p, "policy.default: role:readonly", "everyone else is read-only")
	assert.Contains(t, p, "scopes: '[groups]'", "RBAC reads the groups claim")
}
