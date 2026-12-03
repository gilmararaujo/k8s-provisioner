package installer

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

const (
	argoCDNamespace      = "argocd"
	argoCDDefaultVersion = "v3.6.2"
	// argoCDAdminVaultPath holds the Argo CD admin login in Vault. Argo CD owns
	// this password (it generates argocd-initial-admin-secret on first install),
	// so the lab mirrors it here instead of leaving it only in the K8s secret.
	argoCDAdminVaultPath = "k8s-provisioner/argocd/admin"
)

// ArgoCD installs Argo CD (GitOps continuous delivery) from the upstream
// install manifest and exposes its UI/API through the Istio ingress gateway,
// with TLS terminated at the gateway (the server runs in insecure mode so there
// is no double TLS). It is the delivery half of the lab's CI/CD loop: a pipeline
// builds an image and commits the new tag to a manifests repo, and Argo CD
// reconciles that repo into the cluster.
type ArgoCD struct {
	config *config.Config
	exec   executor.ShellExecutor
}

func NewArgoCD(cfg *config.Config, exec executor.ShellExecutor) *ArgoCD {
	return &ArgoCD{config: cfg, exec: exec}
}

func (a *ArgoCD) Name() string { return "Argo CD" }

func (a *ArgoCD) Install() error {
	if !a.config.ArgoCDEnabled() {
		fmt.Println("ArgoCD disabled (components.argocd != enabled); skipping")
		return nil
	}
	version := a.version()
	fmt.Printf("Installing ArgoCD %s (GitOps continuous delivery)...\n", version)

	if err := a.applyManifests(version); err != nil {
		return fmt.Errorf("apply ArgoCD manifests: %w", err)
	}
	// Behind the Istio Gateway (which terminates TLS) the server's own TLS would
	// be double TLS, so run it insecure and let Istio handle HTTPS.
	if err := a.enableInsecureServer(); err != nil {
		return fmt.Errorf("configure argocd-server for gateway TLS: %w", err)
	}
	if err := a.waitForReady(defaultReadyTimeout); err != nil {
		fmt.Printf("Warning: %v\n", err)
	}
	if err := a.configureIngress(); err != nil {
		fmt.Printf("Warning: failed to configure ArgoCD ingress: %v\n", err)
	}
	if err := a.configureRepoTLS(); err != nil {
		fmt.Printf("Warning: failed to trust the lab CA for Git repos: %v\n", err)
	}
	if err := a.mirrorAdminCredentialToVault(); err != nil {
		fmt.Printf("Warning: could not mirror the ArgoCD admin credential into Vault: %v\n", err)
	}
	if err := a.configureOIDC(); err != nil {
		fmt.Printf("Warning: could not configure ArgoCD OIDC (Keycloak SSO): %v\n", err)
	}

	fmt.Printf("ArgoCD %s installed successfully!\n", version)
	a.printAccessInfo()
	return nil
}

func (a *ArgoCD) version() string {
	if v := a.config.Versions.ArgoCD; v != "" {
		return v
	}
	return argoCDDefaultVersion
}

// applyManifests creates the namespace and applies the upstream install.yaml.
// Server-side apply: the Argo CD CRDs are larger than the 256KiB last-applied
// annotation that client-side apply would try to store.
func (a *ArgoCD) applyManifests(version string) error {
	ns := fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s", argoCDNamespace)
	if _, err := a.exec.RunShellWithStdin("kubectl apply -f -", ns); err != nil {
		return fmt.Errorf("create namespace %s: %w", argoCDNamespace, err)
	}
	url := fmt.Sprintf("https://raw.githubusercontent.com/argoproj/argo-cd/%s/manifests/install.yaml", version)
	cmd := fmt.Sprintf(
		"kubectl apply -n %s --server-side --force-conflicts -f %s", argoCDNamespace, url)
	_, err := a.exec.RunShell(cmd)
	return err
}

// enableInsecureServer sets server.insecure in argocd-cmd-params-cm and restarts
// the server so Istio can terminate TLS in front of it.
func (a *ArgoCD) enableInsecureServer() error {
	if _, err := a.exec.RunShell(fmt.Sprintf(
		`kubectl -n %s patch configmap argocd-cmd-params-cm --type merge -p '{"data":{"server.insecure":"true"}}'`,
		argoCDNamespace)); err != nil {
		return fmt.Errorf("patch argocd-cmd-params-cm: %w", err)
	}
	_, err := a.exec.RunShell(fmt.Sprintf("kubectl -n %s rollout restart deploy/argocd-server", argoCDNamespace))
	return err
}

// configureRepoTLS teaches Argo CD to trust the lab CA when it clones Git repos
// from the in-cluster Gitea over HTTPS, by adding the CA to argocd-tls-certs-cm
// keyed on the Gitea host, then restarting the repo-server. Only relevant when
// Gitea is wired for HTTPS; a no-op otherwise.
func (a *ArgoCD) configureRepoTLS() error {
	if !a.config.GiteaEnabled() {
		return nil
	}
	host := a.config.Host("gitea")
	ca, err := a.exec.RunShell(
		"kubectl get secret lab-ca-secret -n cert-manager -o jsonpath='{.data.tls\\.crt}' | base64 -d")
	if err != nil || strings.TrimSpace(ca) == "" {
		return fmt.Errorf("read lab CA: %w", err)
	}
	patch, err := argoCDRepoTLSPatch(host, ca)
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf(
		"kubectl -n %s patch configmap argocd-tls-certs-cm --type merge --patch-file=/dev/stdin", argoCDNamespace)
	if _, err := a.exec.RunShellWithStdin(cmd, patch); err != nil {
		return fmt.Errorf("patch argocd-tls-certs-cm: %w", err)
	}
	_, err = a.exec.RunShell(fmt.Sprintf("kubectl -n %s rollout restart deploy/argocd-repo-server", argoCDNamespace))
	return err
}

// argoCDRepoTLSPatch builds the merge patch that adds the CA (PEM) under the
// Gitea host key in argocd-tls-certs-cm. JSON marshalling escapes the PEM's
// newlines safely.
func argoCDRepoTLSPatch(host, ca string) (string, error) {
	patch := map[string]any{"data": map[string]string{host: ca}}
	b, err := json.Marshal(patch)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (a *ArgoCD) waitForReady(timeout time.Duration) error {
	if _, err := a.exec.RunShell(fmt.Sprintf(
		"kubectl -n %s rollout status deploy/argocd-server --timeout=%ds",
		argoCDNamespace, int(timeout.Seconds()))); err != nil {
		return fmt.Errorf("argocd-server not ready: %w", err)
	}
	return nil
}

func (a *ArgoCD) configureIngress() error {
	host := a.config.Host("argocd")
	tlsSecret, err := ensureGatewayCert(a.exec, "argocd", host)
	if err != nil {
		return err
	}
	if err := executor.WriteFile("/tmp/argocd-ingress.yaml", argoCDIngressManifest(host, tlsSecret)); err != nil {
		return err
	}
	_, err = a.exec.RunShell("kubectl apply -f /tmp/argocd-ingress.yaml")
	return err
}

// argoCDIngressManifest is the Istio Gateway + VirtualService exposing argocd at
// host. The VirtualService lives in istio-system, so it routes to the server by
// its fully-qualified name in the argocd namespace. TLS is terminated at the
// gateway with the cert-manager-issued secret; the server listens plain HTTP.
func argoCDIngressManifest(host, tlsSecret string) string {
	return fmt.Sprintf(`apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: argocd-gateway
  namespace: istio-system
spec:
  selector:
    istio: ingressgateway
  servers:
  - port:
      number: 80
      name: http
      protocol: HTTP
    hosts:
    - "%[1]s"
    tls:
      httpsRedirect: true
  - port:
      number: 443
      name: https
      protocol: HTTPS
    tls:
      mode: SIMPLE
      credentialName: %[2]s
    hosts:
    - "%[1]s"
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: argocd
  namespace: istio-system
spec:
  hosts:
  - "%[1]s"
  gateways:
  - argocd-gateway
  http:
  - match:
    - uri:
        prefix: /
    route:
    - destination:
        host: argocd-server.argocd.svc.cluster.local
        port:
          number: 80`, host, tlsSecret)
}

func (a *ArgoCD) printAccessInfo() {
	host := a.config.Host("argocd")
	fmt.Printf("  ArgoCD UI:   https://%s\n", host)
	fmt.Println("  user:        admin")
	fmt.Printf("  password:    kubectl -n %s get secret argocd-initial-admin-secret -o jsonpath='{.data.password}' | base64 -d\n", argoCDNamespace)
	fmt.Printf("               (also mirrored in Vault at secret/%s)\n", argoCDAdminVaultPath)
	fmt.Println("  CLI (gRPC):  argocd login " + host + " --grpc-web")
}

// mirrorAdminCredentialToVault copies the admin password Argo CD generates on
// first install (argocd-initial-admin-secret) into Vault at
// secret/k8s-provisioner/argocd/admin, so the one admin login Argo CD owns is not
// the only lab credential living outside Vault. Mirrored once; skipped if already
// present or if Vault is unavailable. Non-fatal.
func (a *ArgoCD) mirrorAdminCredentialToVault() error {
	vault := NewSecretResolver(a.config).Client()
	if vault == nil {
		return nil
	}
	existing, err := vault.ReadSecret(argoCDAdminVaultPath)
	if err != nil {
		return fmt.Errorf("read ArgoCD admin credential from Vault: %w", err)
	}
	if existing["password"] != "" {
		return nil
	}
	password, err := a.readInitialAdminPassword()
	if err != nil {
		return err
	}
	if err := vault.WriteSecret(argoCDAdminVaultPath, map[string]string{
		"username": "admin",
		"password": password,
	}); err != nil {
		return fmt.Errorf("store ArgoCD admin credential in Vault: %w", err)
	}
	fmt.Printf("Stored the ArgoCD admin credential in Vault (secret/%s)\n", argoCDAdminVaultPath)
	return nil
}

// readInitialAdminPassword returns the admin password from the
// argocd-initial-admin-secret. The value is captured and returned, never printed
// nor placed on a command line.
func (a *ArgoCD) readInitialAdminPassword() (string, error) {
	out, err := a.exec.RunShell(fmt.Sprintf(
		"kubectl -n %s get secret argocd-initial-admin-secret -o jsonpath='{.data.password}' | base64 -d",
		argoCDNamespace))
	if err != nil {
		return "", fmt.Errorf("read argocd-initial-admin-secret: %w", err)
	}
	if password := strings.TrimSpace(out); password != "" {
		return password, nil
	}
	return "", fmt.Errorf("argocd-initial-admin-secret has no password yet")
}

// configureOIDC wires ArgoCD login to Keycloak (SSO) while leaving the local
// admin enabled as a break-glass account. It stores the OIDC client secret (from
// Vault) in argocd-secret, points argocd-cm at the Keycloak realm with the lab CA
// inlined as rootCA so argocd-server trusts the HTTPS issuer, and maps the
// k8s-admins group to role:admin in argocd-rbac-cm. No-op without Keycloak or a
// Vault-stored client secret.
func (a *ArgoCD) configureOIDC() error {
	if !a.config.KeycloakEnabled() {
		return nil
	}
	_, clientSecret := NewSecretResolver(a.config).Credential(keycloakArgoCDClientCredential)
	if clientSecret == "" {
		fmt.Println("ArgoCD OIDC: no Keycloak client secret in Vault; keeping local login only")
		return nil
	}
	caPEM, err := a.exec.RunShell(
		"kubectl get secret lab-ca-secret -n cert-manager -o jsonpath='{.data.tls\\.crt}' | base64 -d")
	if err != nil || strings.TrimSpace(caPEM) == "" {
		return fmt.Errorf("read lab CA for ArgoCD OIDC trust: %w", err)
	}
	// The client secret goes in over stdin so it is never on a command line.
	if _, err := a.exec.RunShellWithStdin(
		"kubectl -n "+argoCDNamespace+" patch secret argocd-secret --type merge --patch-file=/dev/stdin",
		fmt.Sprintf(`{"stringData":{"oidc.keycloak.clientSecret":%q}}`, clientSecret)); err != nil {
		return fmt.Errorf("store ArgoCD OIDC client secret: %w", err)
	}
	if _, err := a.exec.RunShellWithStdin(
		"kubectl -n "+argoCDNamespace+" patch configmap argocd-cm --type merge --patch-file=/dev/stdin",
		argoCDOIDCConfigMapPatch(a.config.Host("argocd"), a.config.Host("keycloak"), caPEM)); err != nil {
		return fmt.Errorf("configure argocd-cm for OIDC: %w", err)
	}
	if _, err := a.exec.RunShellWithStdin(
		"kubectl -n "+argoCDNamespace+" patch configmap argocd-rbac-cm --type merge --patch-file=/dev/stdin",
		argoCDRBACConfigMapPatch()); err != nil {
		return fmt.Errorf("configure argocd-rbac-cm for OIDC groups: %w", err)
	}
	if _, err := a.exec.RunShell("kubectl -n " + argoCDNamespace + " rollout restart deploy argocd-server"); err != nil {
		return fmt.Errorf("restart argocd-server: %w", err)
	}
	fmt.Println("ArgoCD OIDC (Keycloak SSO) configured; k8s-admins -> admin, local admin kept as break-glass")
	return nil
}

// argoCDOIDCConfigMapPatch builds the argocd-cm merge patch: the external URL and
// an oidc.config block for the Keycloak realm, with the lab CA inlined as rootCA
// so argocd-server trusts the HTTPS issuer. The client secret is referenced
// indirectly ($oidc.keycloak.clientSecret), never inlined here.
func argoCDOIDCConfigMapPatch(argocdHost, keycloakHost, caPEM string) string {
	oidc := "name: Keycloak\n" +
		"issuer: https://" + keycloakHost + "/realms/k8s\n" +
		"clientID: argocd\n" +
		"clientSecret: $oidc.keycloak.clientSecret\n" +
		`requestedScopes: ["openid", "profile", "email", "groups"]` + "\n" +
		"rootCA: |\n" + indentLines(strings.TrimRight(caPEM, "\n"), 2)
	return "data:\n" +
		"  url: https://" + argocdHost + "\n" +
		"  oidc.config: |\n" + indentLines(oidc, 4)
}

// argoCDRBACConfigMapPatch maps the Keycloak k8s-admins group to ArgoCD's admin
// role; everyone else authenticated is read-only.
func argoCDRBACConfigMapPatch() string {
	return "data:\n" +
		"  policy.default: role:readonly\n" +
		"  scopes: '[groups]'\n" +
		"  policy.csv: |\n" +
		"    g, k8s-admins, role:admin\n"
}

// indentLines prefixes every non-empty line of s with n spaces (keeping a
// trailing newline), for nesting a block scalar inside a YAML patch.
func indentLines(s string, n int) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pad + l
		}
	}
	return strings.Join(lines, "\n") + "\n"
}
