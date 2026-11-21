package installer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

// giteaCertName is both the cert-manager Certificate name and the istio-system
// secret stem (<name>-tls) that holds Gitea's lab-CA keypair.
const giteaCertName = "gitea"

// giteaPort is the HTTP(S) port Gitea listens on (kept in sync with
// vagrant/scripts/storage-gitea.sh).
const giteaPort = 3000

// GiteaCert promotes the storage-node Gitea from plain HTTP to HTTPS using a
// certificate issued by the lab CA (the same trust anchor as every other lab
// service), so git-over-HTTP and the built-in OCI registry are served over TLS
// that the Mac, the cluster nodes (CRI-O) and in-cluster builders already trust.
//
// Gitea runs as a systemd service on the storage node, outside the cluster, so
// this installer issues the certificate in the cluster (cert-manager) and copies
// the keypair onto the storage node over SSH, mirroring how VaultInstaller moves
// init data. It is idempotent: re-running re-issues/refreshes the cert.
type GiteaCert struct {
	config *config.Config
	exec   executor.ShellExecutor
}

// NewGiteaCert creates the Gitea TLS promoter.
func NewGiteaCert(cfg *config.Config, exec executor.ShellExecutor) *GiteaCert {
	return &GiteaCert{config: cfg, exec: exec}
}

// Name identifies the installer in provisioner output.
func (g *GiteaCert) Name() string { return "Gitea TLS" }

// Install issues the lab-CA certificate for gitea.<domain> and switches the
// storage-node Gitea to HTTPS. A no-op unless components.gitea is "enabled".
func (g *GiteaCert) Install() error {
	if !g.config.GiteaEnabled() {
		return nil
	}
	host := g.config.Host(giteaCertName)
	fmt.Printf("Issuing lab-CA TLS certificate for Gitea (%s)...\n", host)

	secret, err := ensureGatewayCert(g.exec, giteaCertName, host)
	if err != nil {
		return fmt.Errorf("issue gitea certificate: %w", err)
	}

	crt, err := g.readSecretValue(secret, "tls.crt")
	if err != nil {
		return err
	}
	key, err := g.readSecretValue(secret, "tls.key")
	if err != nil {
		return err
	}

	if err := g.promoteStorageToHTTPS(host, crt, key); err != nil {
		return err
	}
	fmt.Printf("Gitea now serves HTTPS (git + OCI registry) at https://%s:%d\n", host, giteaPort)

	fmt.Println("Trusting the lab CA on the cluster nodes for registry pulls...")
	if err := g.ensureNodeTrust(host); err != nil {
		return err
	}
	fmt.Printf("Nodes can now pull over verified HTTPS: %s:%d/<owner>/<image>\n", host, giteaPort)
	return nil
}

// ensureNodeTrust installs the lab-CA root on every cluster node so CRI-O (the
// kubelet's container runtime) can pull from the Gitea registry over verified
// HTTPS rather than needing an insecure-registry exception. The containers
// library reads per-registry CAs from /etc/containers/certs.d/<host:port>/*.crt,
// consulted at pull time, so no runtime restart is needed. Only the public root
// is distributed (no private key), over the same SSH path used for the keypair.
func (g *GiteaCert) ensureNodeTrust(host string) error {
	ca, err := g.exec.RunShell(
		"kubectl get secret lab-ca-secret -n cert-manager -o jsonpath='{.data.tls\\.crt}' | base64 -d")
	if err != nil || strings.TrimSpace(ca) == "" {
		return fmt.Errorf("read lab CA root: %w", err)
	}

	dir, err := os.MkdirTemp("", "lab-ca")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, []byte(ca), 0o644); err != nil {
		return err
	}

	// certs.d is keyed by the exact registry reference, port included.
	certsDir := fmt.Sprintf("/etc/containers/certs.d/%s:%d", host, giteaPort)
	env, opts, user, usesPassword := sshConnFor(g.config)
	if usesPassword {
		if _, err := g.exec.RunShell("apt-get install -y sshpass 2>/dev/null || true"); err != nil {
			fmt.Printf("Warning: could not install sshpass: %v\n", err)
		}
	}

	for _, n := range g.clusterNodes() {
		scp := fmt.Sprintf("%sscp %s %s %s@%s:/tmp/gitea-registry-ca.crt",
			env, opts, caPath, user, n.IP)
		if _, err := g.exec.RunShell(scp); err != nil {
			return fmt.Errorf("copy lab CA to %s: %w", n.Name, err)
		}
		remote := fmt.Sprintf(
			"sudo install -D -m644 /tmp/gitea-registry-ca.crt '%s/ca.crt' && rm -f /tmp/gitea-registry-ca.crt",
			certsDir)
		// -n: never read stdin, so ssh cannot swallow a caller's input stream.
		ssh := fmt.Sprintf("%sssh -n %s %s@%s %q", env, opts, user, n.IP, remote)
		if _, err := g.exec.RunShell(ssh); err != nil {
			return fmt.Errorf("install lab CA on %s: %w", n.Name, err)
		}
		fmt.Printf("  trusted Gitea registry CA on %s\n", n.Name)
	}
	return nil
}

// clusterNodes are the nodes whose kubelet may pull images: the workers plus the
// control plane (covered too, in case a pod tolerates its taint). The storage
// node runs Gitea itself and is excluded.
func (g *GiteaCert) clusterNodes() []config.NodeConfig {
	nodes := g.config.Workers()
	if cp := g.config.ControlPlaneNode(); cp != nil {
		nodes = append(nodes, *cp)
	}
	return nodes
}

// readSecretValue decodes one PEM field (tls.crt / tls.key) from the istio-system
// certificate secret. The dotted data key is escaped for jsonpath.
func (g *GiteaCert) readSecretValue(secret, dataKey string) (string, error) {
	jsonKey := strings.ReplaceAll(dataKey, ".", `\.`)
	out, err := g.exec.RunShell(fmt.Sprintf(
		"kubectl get secret %s -n istio-system -o jsonpath='{.data.%s}' | base64 -d",
		secret, jsonKey))
	if err != nil {
		return "", fmt.Errorf("read %s from secret %s: %w", dataKey, secret, err)
	}
	if strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("secret %s has no %s", secret, dataKey)
	}
	return out, nil
}

// promoteStorageToHTTPS copies the keypair to the storage node and runs the
// promotion script there (as root, over SSH). The private key travels only over
// the SSH channel and a short-lived 0600 temp file — never through stdout.
func (g *GiteaCert) promoteStorageToHTTPS(host, crt, key string) error {
	storageIP := g.config.StorageIP()
	env, opts, user, usesPassword := sshConnFor(g.config)
	if usesPassword {
		if _, err := g.exec.RunShell("apt-get install -y sshpass 2>/dev/null || true"); err != nil {
			fmt.Printf("Warning: could not install sshpass: %v\n", err)
		}
	}

	dir, err := os.MkdirTemp("", "gitea-tls")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	crtPath := filepath.Join(dir, "gitea.crt")
	keyPath := filepath.Join(dir, "gitea.key")
	if err := os.WriteFile(crtPath, []byte(crt), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(keyPath, []byte(key), 0o600); err != nil {
		return err
	}

	scp := fmt.Sprintf("%sscp %s %s %s %s@%s:/tmp/", env, opts, crtPath, keyPath, user, storageIP)
	if _, err := g.exec.RunShell(scp); err != nil {
		return fmt.Errorf("copy gitea tls to storage: %w", err)
	}

	ssh := fmt.Sprintf("%sssh %s %s@%s 'sudo bash -s'", env, opts, user, storageIP)
	if _, err := g.exec.RunShellWithStdin(ssh, giteaHTTPSPromoteScript(host)); err != nil {
		return fmt.Errorf("promote gitea to https on storage: %w", err)
	}
	return nil
}

// giteaHTTPSPromoteScript is the root shell script run on the storage node: it
// installs the keypair (git-owned), flips app.ini and admin.env to https, and
// restarts Gitea. Fed to `bash -s` over stdin, so its single quotes are safe. It
// matches the HTTPS branch that storage-gitea.sh reconciles on a re-provision, so
// the two converge on the same app.ini.
func giteaHTTPSPromoteScript(host string) string {
	return fmt.Sprintf(`set -e
install -o git -g git -m750 -d /etc/gitea/tls
install -o git -g git -m640 /tmp/gitea.crt /etc/gitea/tls/gitea.crt
install -o git -g git -m600 /tmp/gitea.key /etc/gitea/tls/gitea.key
rm -f /tmp/gitea.crt /tmp/gitea.key
sed -i 's|^PROTOCOL = .*|PROTOCOL = https|' /etc/gitea/app.ini
sed -i 's|^ROOT_URL = .*|ROOT_URL = https://%[1]s:%[2]d/|' /etc/gitea/app.ini
grep -q '^CERT_FILE = ' /etc/gitea/app.ini || sed -i '/^\[server\]/a CERT_FILE = /etc/gitea/tls/gitea.crt' /etc/gitea/app.ini
grep -q '^KEY_FILE = ' /etc/gitea/app.ini || sed -i '/^\[server\]/a KEY_FILE = /etc/gitea/tls/gitea.key' /etc/gitea/app.ini
[ -f /etc/gitea/admin.env ] && sed -i 's|^GITEA_URL=.*|GITEA_URL=https://%[1]s:%[2]d|' /etc/gitea/admin.env
systemctl restart gitea
`, host, giteaPort)
}
