package provisioner

import (
	"fmt"
	"strings"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

// writeFile writes content to path, or prints the intent and skips when in
// dry-run mode (file writes bypass the executor, so they need their own guard).
func (p *Provisioner) writeFile(path, content string) error {
	if p.dryRun {
		fmt.Printf("[dry-run] write %s\n", path)
		return nil
	}
	return executor.WriteFile(path, content)
}

func (p *Provisioner) InstallCommon() error {
	steps := []struct {
		name string
		fn   func() error
	}{
		{"Setting timezone", p.setTimezone},
		{"Disabling swap", p.disableSwap},
		{"Loading kernel modules", p.loadKernelModules},
		{"Configuring sysctl", p.configureSysctl},
		{"Configuring DNS", p.configureDNS},
		{"Installing dependencies", p.installDependencies},
		{"Installing CRI-O", p.installCRIO},
		{"Installing gVisor (runsc) sandbox runtime", p.installGVisor},
		{"Installing Kubernetes tools", p.installKubernetesTools},
	}

	for _, step := range steps {
		fmt.Printf("\n>>> %s...\n", step.name)
		if err := step.fn(); err != nil {
			return fmt.Errorf("%s failed: %w", step.name, err)
		}
		fmt.Printf("✓ %s completed\n", step.name)
	}

	return nil
}

// setTimezone sets the node clock's timezone (logs, journald, cron). Timestamps
// stored by Prometheus and Loki stay UTC; Grafana displays them in this zone.
func (p *Provisioner) setTimezone() error {
	_, err := p.exec.RunShell("timedatectl set-timezone " + p.config.Timezone())
	return err
}

func (p *Provisioner) disableSwap() error {
	if _, err := p.exec.RunShell("swapoff -a"); err != nil {
		return err
	}
	if _, err := p.exec.RunShell("sed -i '/ swap / s/^/#/' /etc/fstab"); err != nil {
		return err
	}
	return nil
}

func (p *Provisioner) loadKernelModules() error {
	modules := `overlay
br_netfilter`
	if err := p.writeFile("/etc/modules-load.d/k8s.conf", modules); err != nil {
		return err
	}

	if _, err := p.exec.Run("modprobe", "overlay"); err != nil {
		return err
	}
	if _, err := p.exec.Run("modprobe", "br_netfilter"); err != nil {
		return err
	}
	return nil
}

func (p *Provisioner) configureSysctl() error {
	sysctl := `net.bridge.bridge-nf-call-iptables  = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.ipv4.ip_forward                 = 1`

	if err := p.writeFile("/etc/sysctl.d/k8s.conf", sysctl); err != nil {
		return err
	}

	_, err := p.exec.RunShell("sysctl --system")
	return err
}

func (p *Provisioner) configureDNS() error {
	// VirtualBox NAT DHCP advertises the host's home router IP as DNS, which is
	// unreachable from inside the 10.0.2.x NAT network. Override with public resolvers,
	// prevent dhcpcd from overwriting on renewal, and lock the file with chattr.
	if _, err := p.exec.RunShell("chattr -i /etc/resolv.conf 2>/dev/null; rm -f /etc/resolv.conf"); err != nil {
		return err
	}
	if err := p.writeFile("/etc/resolv.conf", nodeResolvConf(p.config)); err != nil {
		return err
	}
	if _, err := p.exec.RunShell("chattr +i /etc/resolv.conf"); err != nil {
		return err
	}
	_, err := p.exec.RunShell(`grep -q 'nohook resolv.conf' /etc/dhcpcd.conf 2>/dev/null || echo 'nohook resolv.conf' >> /etc/dhcpcd.conf`)
	return err
}

// nodeResolvConf puts the lab DNS on the storage node first: it serves the lab
// domain (needed by the apiserver to reach the Keycloak issuer) and forwards the
// rest upstream. The public resolvers remain as fallback, with a short timeout so
// a storage node that is down does not stall every lookup.
func nodeResolvConf(cfg *config.Config) string {
	var b strings.Builder
	if dnsIP := cfg.StorageIP(); dnsIP != "" {
		fmt.Fprintf(&b, "nameserver %s\n", dnsIP)
	}
	b.WriteString("nameserver 8.8.8.8\nnameserver 1.1.1.1\noptions timeout:2 attempts:2\n")
	return b.String()
}

func (p *Provisioner) installDependencies() error {
	if _, err := p.exec.RunShell("apt-get update"); err != nil {
		return err
	}

	pkgs := "apt-transport-https ca-certificates curl gnupg conntrack ethtool socat"
	_, err := p.exec.RunShell(fmt.Sprintf("apt-get install -y %s", pkgs))
	return err
}

func (p *Provisioner) installCRIO() error {
	version := p.config.Versions.CriO

	// Add CRI-O repository
	keyCmd := fmt.Sprintf("curl -fsSL https://download.opensuse.org/repositories/isv:/cri-o:/stable:/%s/deb/Release.key | gpg --dearmor -o /etc/apt/keyrings/cri-o-apt-keyring.gpg", version)
	if _, err := p.exec.RunShell(keyCmd); err != nil {
		return err
	}

	repoLine := fmt.Sprintf("deb [signed-by=/etc/apt/keyrings/cri-o-apt-keyring.gpg] https://download.opensuse.org/repositories/isv:/cri-o:/stable:/%s/deb/ /", version)
	if err := p.writeFile("/etc/apt/sources.list.d/cri-o.list", repoLine); err != nil {
		return err
	}

	if _, err := p.exec.RunShell("apt-get update"); err != nil {
		return err
	}

	if _, err := p.exec.RunShell("apt-get install -y cri-o"); err != nil {
		return err
	}

	if _, err := p.exec.Run("systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, err := p.exec.Run("systemctl", "enable", "crio"); err != nil {
		return err
	}
	if _, err := p.exec.Run("systemctl", "start", "crio"); err != nil {
		return err
	}

	return nil
}

// installGVisor installs the gVisor (runsc) sandbox runtime and registers it as
// a CRI-O runtime handler named "runsc", so workloads can opt in through the
// "gvisor" RuntimeClass (created later, cluster-wide, by the GVisor installer).
// It pins the dated release from config and verifies the tarball's SHA-512.
//
// The sandbox runs on the systrap platform, which executes entirely in userspace
// and needs no nested KVM — the only platform that works inside the lab VMs.
// gVisor on CRI-O is best-effort: any failure here logs a warning and leaves the
// node on the default runc runtime rather than aborting provisioning.
func (p *Provisioner) installGVisor() error {
	if !p.config.GVisorEnabled() {
		fmt.Println("gVisor disabled (components.sandbox != gvisor); skipping")
		return nil
	}

	// Download and verify the release tarball (runsc + containerd-shim-runsc-v1 +
	// the gvisor-bin helpers) and extract them into /usr/local/bin.
	script := fmt.Sprintf(`set -e
apt-get install -y zstd
mkdir -p /etc/containerd /etc/crio/crio.conf.d
ARCH=$(uname -m)
URL=https://storage.googleapis.com/gvisor/releases/release/%s/${ARCH}
cd /tmp
curl -fsSL --connect-timeout 10 --max-time 300 -O ${URL}/gvisor.tar.zstd
curl -fsSL --connect-timeout 10 --max-time 60 -O ${URL}/gvisor.tar.zstd.sha512
sha512sum -c gvisor.tar.zstd.sha512
tar --zstd -xf gvisor.tar.zstd -C /usr/local/bin
chmod 0755 /usr/local/bin/runsc /usr/local/bin/containerd-shim-runsc-v1
rm -f gvisor.tar.zstd gvisor.tar.zstd.sha512`, p.config.Versions.GVisor)
	if _, err := p.exec.RunShell(script); err != nil {
		fmt.Printf("Warning: gVisor download/verify failed (%v); node stays on runc\n", err)
		return nil
	}

	// runsc shim config: pin the systrap platform so no nested KVM is needed.
	runscToml := "binary_name = \"/usr/local/bin/runsc\"\n" +
		"grouping = true\n" +
		"[runsc_config]\n" +
		"  platform = \"systrap\"\n"
	if err := p.writeFile("/etc/containerd/runsc.toml", runscToml); err != nil {
		fmt.Printf("Warning: could not write runsc.toml (%v); node stays on runc\n", err)
		return nil
	}

	// CRI-O runtime handler "runsc" (opt-in; runc stays the default runtime).
	crioDropIn := "[crio.runtime.runtimes.runsc]\n" +
		"runtime_path = \"/usr/local/bin/containerd-shim-runsc-v1\"\n" +
		"runtime_config_path = \"/etc/containerd/runsc.toml\"\n" +
		"runtime_type = \"vm\"\n" +
		"runtime_root = \"/run/runsc\"\n"
	if err := p.writeFile("/etc/crio/crio.conf.d/99-gvisor.conf", crioDropIn); err != nil {
		fmt.Printf("Warning: could not write CRI-O gVisor drop-in (%v); node stays on runc\n", err)
		return nil
	}

	if _, err := p.exec.Run("systemctl", "restart", "crio"); err != nil {
		fmt.Printf("Warning: could not restart CRI-O after gVisor config (%v)\n", err)
		return nil
	}
	fmt.Println("gVisor installed: runsc handler registered (systrap platform); use runtimeClassName: gvisor")
	return nil
}

func (p *Provisioner) installKubernetesTools() error {
	version := p.config.Versions.Kubernetes

	// Add Kubernetes repository
	keyCmd := fmt.Sprintf("curl -fsSL https://pkgs.k8s.io/core:/stable:/v%s/deb/Release.key | gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg", version)
	if _, err := p.exec.RunShell(keyCmd); err != nil {
		return err
	}

	repoLine := fmt.Sprintf("deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v%s/deb/ /", version)
	if err := p.writeFile("/etc/apt/sources.list.d/kubernetes.list", repoLine); err != nil {
		return err
	}

	if _, err := p.exec.RunShell("apt-get update"); err != nil {
		return err
	}

	if _, err := p.exec.RunShell("apt-get install -y kubelet kubeadm kubectl"); err != nil {
		return err
	}

	if _, err := p.exec.RunShell("apt-mark hold kubelet kubeadm kubectl"); err != nil {
		return err
	}

	_, err := p.exec.Run("systemctl", "enable", "kubelet")
	return err
}
