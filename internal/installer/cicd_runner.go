package installer

import (
	"fmt"
	"strings"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

const (
	cicdNamespace = "cicd"
	// actRunnerImageRepo is the Gitea Actions runner image (the project was
	// renamed act_runner -> gitea/runner upstream; the binary is still act_runner).
	actRunnerImageRepo    = "docker.io/gitea/runner"
	actRunnerDefaultTag   = "6.0.1"
	trivyDefaultVersion   = "0.69.3"
	cosignDefaultVersion  = "3.1.5"
	actRunnerRegSecret    = "act-runner-reg"
	actRunnerLabCAConfig  = "lab-ca"
	actRunnerLabel        = "lab:host" // runs-on: lab executes in the runner pod (no Docker daemon)
	actRunnerReadyTimeout = "180s"
	// toolsImage provides curl in an initContainer that fetches kubectl into a
	// shared volume, so the host-mode runner can launch Kaniko build pods without
	// baking a custom runner image.
	toolsImage = "docker.io/curlimages/curl:8.11.1"
)

// CICDRunner deploys the in-cluster Gitea Actions runner (act_runner). The runner
// registers with Gitea over the lab-CA HTTPS endpoint and polls it outbound for
// jobs; image builds are done by Kaniko pods it launches (wired separately). The
// runner runs in "host" mode because the cluster has no Docker daemon and
// mounting the host socket is exactly what Tetragon would block.
type CICDRunner struct {
	config *config.Config
	exec   executor.ShellExecutor
}

// NewCICDRunner creates the CI/CD runner installer.
func NewCICDRunner(cfg *config.Config, exec executor.ShellExecutor) *CICDRunner {
	return &CICDRunner{config: cfg, exec: exec}
}

// Name identifies the installer in provisioner output.
func (c *CICDRunner) Name() string { return "CI/CD runner" }

// Install deploys the act_runner. A no-op unless components.cicd_runner is
// "enabled". Requires Gitea to be wired for HTTPS (components.gitea) so the lab
// CA and registry exist.
func (c *CICDRunner) Install() error {
	if !c.config.CICDRunnerEnabled() {
		return nil
	}
	fmt.Println("Deploying the in-cluster Gitea Actions runner...")

	if err := c.ensureNamespace(); err != nil {
		return err
	}
	if err := c.ensureLabCAConfigMap(); err != nil {
		return err
	}
	if err := c.ensureRegistrationSecret(); err != nil {
		return err
	}
	if _, err := c.exec.RunShellWithStdin("kubectl apply -f -", c.manifests()); err != nil {
		return fmt.Errorf("apply act_runner manifests: %w", err)
	}
	if _, err := c.exec.RunShell(fmt.Sprintf(
		"kubectl rollout status deploy/act-runner -n %s --timeout=%s", cicdNamespace, actRunnerReadyTimeout)); err != nil {
		return fmt.Errorf("act_runner did not become ready: %w", err)
	}
	fmt.Printf("CI/CD runner online: registered with Gitea, label %q, builds via Kaniko.\n", actRunnerLabel)
	return nil
}

func (c *CICDRunner) ensureNamespace() error {
	_, err := c.exec.RunShellWithStdin("kubectl apply -f -", fmt.Sprintf(
		"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", cicdNamespace))
	return err
}

// ensureLabCAConfigMap copies the lab-CA root into the cicd namespace so the
// runner pod can verify Gitea's HTTPS certificate (a pod can only mount secrets/
// config from its own namespace).
func (c *CICDRunner) ensureLabCAConfigMap() error {
	ca, err := c.exec.RunShell(
		"kubectl get secret lab-ca-secret -n cert-manager -o jsonpath='{.data.tls\\.crt}' | base64 -d")
	if err != nil || strings.TrimSpace(ca) == "" {
		return fmt.Errorf("read lab CA root: %w", err)
	}
	cmd := fmt.Sprintf(
		"kubectl create configmap %s -n %s --from-file=ca.crt=/dev/stdin --dry-run=client -o yaml | kubectl apply -f -",
		actRunnerLabCAConfig, cicdNamespace)
	if _, err := c.exec.RunShellWithStdin(cmd, ca); err != nil {
		return fmt.Errorf("create lab-ca configmap: %w", err)
	}
	return nil
}

// ensureRegistrationSecret generates a runner registration token on the storage
// node (Gitea CLI) and stores it in a Secret. Idempotent: skipped if the Secret
// already exists, so re-provisioning does not mint orphan tokens. The token is
// piped through stdin so it never appears on a command line or in logs.
func (c *CICDRunner) ensureRegistrationSecret() error {
	if out, _ := c.exec.RunShell(fmt.Sprintf(
		"kubectl get secret %s -n %s -o name 2>/dev/null", actRunnerRegSecret, cicdNamespace)); strings.TrimSpace(out) != "" {
		return nil
	}

	storageIP := c.config.StorageIP()
	env, opts, user, usesPassword := sshConnFor(c.config)
	if usesPassword {
		if _, err := c.exec.RunShell("apt-get install -y sshpass 2>/dev/null || true"); err != nil {
			fmt.Printf("Warning: could not install sshpass: %v\n", err)
		}
	}
	// -n so ssh never consumes a caller's stdin.
	token, err := c.exec.RunShell(fmt.Sprintf(
		"%sssh -n %s %s@%s 'sudo -u git env GITEA_WORK_DIR=/var/lib/gitea HOME=/var/lib/gitea "+
			"gitea actions generate-runner-token --config /etc/gitea/app.ini'",
		env, opts, user, storageIP))
	token = strings.TrimSpace(token)
	if err != nil || token == "" {
		return fmt.Errorf("generate runner registration token on storage: %w", err)
	}

	cmd := fmt.Sprintf(
		"kubectl create secret generic %s -n %s --from-file=token=/dev/stdin --dry-run=client -o yaml | kubectl apply -f -",
		actRunnerRegSecret, cicdNamespace)
	if _, err := c.exec.RunShellWithStdin(cmd, token); err != nil {
		return fmt.Errorf("create registration secret: %w", err)
	}
	return nil
}

func (c *CICDRunner) image() string {
	tag := c.config.Versions.ActRunner
	if tag == "" {
		tag = actRunnerDefaultTag
	}
	return actRunnerImageRepo + ":" + tag
}

// manifests renders the runner's PVC (to persist its registration across
// restarts) and Deployment. SSL_CERT_FILE points act_runner at the lab CA so it
// talks verified HTTPS to Gitea; the registration token is injected from the
// Secret and only used on first registration.
func (c *CICDRunner) manifests() string {
	k8s := c.config.Versions.Kubernetes
	if k8s == "" {
		k8s = "1.37"
	}
	trivy := c.config.Versions.Trivy
	if trivy == "" {
		trivy = trivyDefaultVersion
	}
	cosign := c.config.Versions.Cosign
	if cosign == "" {
		cosign = cosignDefaultVersion
	}
	return actRunnerManifests(c.image(), c.config.Host(giteaCertName), giteaPort, k8s, trivy, cosign)
}

// actRunnerManifests renders the runner's ServiceAccount + RBAC (to launch Kaniko
// build pods), a PVC (to persist its registration), and the Deployment. An init
// container fetches kubectl (to drive Kaniko pods), trivy and cosign (image scan
// + signing) into a shared volume, and builds a combined CA bundle (system roots
// + lab CA) so those tools trust both public registries (e.g. the Trivy DB on
// ghcr.io) and the in-cluster Gitea registry — all without a custom runner image.
func actRunnerManifests(image, giteaHost string, port int, k8sMinor, trivyVer, cosignVer string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: act-runner
  namespace: %[4]s
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: act-runner
  namespace: %[4]s
rules:
# Launch Kaniko build pods and read their logs/status, in this namespace only.
- apiGroups: [""]
  resources: ["pods", "pods/log"]
  verbs: ["create", "get", "list", "watch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: act-runner
  namespace: %[4]s
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: act-runner
subjects:
- kind: ServiceAccount
  name: act-runner
  namespace: %[4]s
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: act-runner-data
  namespace: %[4]s
spec:
  accessModes: ["ReadWriteOnce"]
  resources:
    requests:
      storage: 1Gi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: act-runner
  namespace: %[4]s
  labels:
    app: act-runner
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app: act-runner
  template:
    metadata:
      labels:
        app: act-runner
    spec:
      serviceAccountName: act-runner
      securityContext:
        runAsNonRoot: true
        runAsUser: 1000
        fsGroup: 1000
      initContainers:
      # Fetch kubectl (Kaniko driver), trivy (scan) and cosign (sign) into the
      # shared /tools volume, and build a combined CA bundle so they trust both
      # public registries and the lab Gitea registry.
      - name: tools
        image: %[8]s
        command: ["sh", "-c"]
        args:
        - |
          set -e
          case "$(uname -m)" in
            x86_64)  ka=amd64; ca=amd64; ta=64bit;;
            aarch64) ka=arm64; ca=arm64; ta=ARM64;;
            *)       ka=amd64; ca=amd64; ta=64bit;;
          esac
          v=$(curl -sL https://dl.k8s.io/release/stable-%[9]s.txt)
          curl -sL -o /tools/kubectl "https://dl.k8s.io/release/${v}/bin/linux/${ka}/kubectl"
          curl -sL -o /tools/cosign "https://github.com/sigstore/cosign/releases/download/v%[11]s/cosign-linux-${ca}"
          curl -sL "https://github.com/aquasecurity/trivy/releases/download/v%[10]s/trivy_%[10]s_Linux-${ta}.tar.gz" | tar xz -C /tools trivy
          chmod +x /tools/kubectl /tools/cosign /tools/trivy
          cat /etc/ssl/certs/ca-certificates.crt /certs/ca.crt > /tools/ca-bundle.crt
        volumeMounts:
        - name: tools
          mountPath: /tools
        - name: lab-ca
          mountPath: /certs
          readOnly: true
      containers:
      - name: runner
        image: %[1]s
        env:
        - name: GITEA_INSTANCE_URL
          value: "https://%[2]s:%[3]d"
        - name: GITEA_RUNNER_REGISTRATION_TOKEN
          valueFrom:
            secretKeyRef:
              name: %[5]s
              key: token
        - name: GITEA_RUNNER_NAME
          value: "lab-runner"
        - name: GITEA_RUNNER_LABELS
          value: "%[6]s"
        # Combined CA bundle (system roots + lab CA) so steps trust public
        # registries and the lab Gitea; falls back to lab-ca mount for the daemon.
        - name: SSL_CERT_FILE
          value: "/tools/ca-bundle.crt"
        - name: PATH
          value: "/tools:/usr/local/bin:/usr/bin:/bin"
        # HOME on the writable PVC so act_runner's cache dir is creatable.
        - name: HOME
          value: "/data"
        volumeMounts:
        - name: lab-ca
          mountPath: /certs
          readOnly: true
        - name: data
          mountPath: /data
        - name: tools
          mountPath: /tools
          readOnly: true
        # Persistent cosign signing key (VSO-synced from Vault); optional so the
        # runner still starts before the secret exists.
        - name: cosign-key
          mountPath: /cosign
          readOnly: true
        resources:
          requests:
            cpu: 100m
            memory: 128Mi
          limits:
            cpu: "1"
            memory: 512Mi
      volumes:
      - name: lab-ca
        configMap:
          name: %[7]s
      - name: data
        persistentVolumeClaim:
          claimName: act-runner-data
      - name: tools
        emptyDir: {}
      - name: cosign-key
        secret:
          secretName: cosign-key
          optional: true
`, image, giteaHost, port, cicdNamespace, actRunnerRegSecret, actRunnerLabel, actRunnerLabCAConfig, toolsImage, k8sMinor, trivyVer, cosignVer)
}
