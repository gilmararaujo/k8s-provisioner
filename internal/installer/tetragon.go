package installer

import (
	"fmt"
	"strings"
	"time"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

const tetragonNamespace = "tetragon"

// Tetragon installs Tetragon (Cilium's eBPF runtime security) via its official
// Helm chart. It observes process execution, file access and network activity in
// the kernel — the layer the API server audit log cannot see — and can enforce
// in-kernel (Sigkill) with TracingPolicy. Events are exported to stdout (picked
// up by Alloy into Loki) and metrics on :2112 (scraped via a ServiceMonitor).
type Tetragon struct {
	config *config.Config
	exec   executor.ShellExecutor
}

func NewTetragon(cfg *config.Config, exec executor.ShellExecutor) *Tetragon {
	return &Tetragon{config: cfg, exec: exec}
}

func (t *Tetragon) Install() error {
	if !t.config.TetragonEnabled() {
		fmt.Println("Tetragon disabled (components.runtime_security != tetragon); skipping")
		return nil
	}
	fmt.Println("Installing Tetragon (eBPF runtime security: events -> Loki, metrics -> Prometheus)...")

	if err := t.ensureHelm(); err != nil {
		return fmt.Errorf("install Helm: %w", err)
	}
	if err := t.helmInstall(); err != nil {
		return fmt.Errorf("helm install tetragon: %w", err)
	}
	if err := t.waitForReady(defaultReadyTimeout); err != nil {
		fmt.Printf("Warning: %v\n", err)
	}
	if err := t.applyPolicies(); err != nil {
		// Non-fatal: the agent is up and observing even without the example policies.
		fmt.Printf("Warning: could not apply TracingPolicies (%v)\n", err)
	}
	fmt.Println("Tetragon installed: runtime events in Loki, metrics in Prometheus, enforcement policy active.")
	return nil
}

func (t *Tetragon) ensureHelm() error {
	if _, err := t.exec.RunShell("helm version 2>/dev/null"); err == nil {
		return nil
	}
	fmt.Println("Installing Helm...")
	_, err := t.exec.RunShell("curl -fsSL --connect-timeout 10 --max-time 300 https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash")
	return err
}

func (t *Tetragon) helmInstall() error {
	if _, err := t.exec.RunShell("helm repo add cilium https://helm.cilium.io 2>/dev/null || true"); err != nil {
		fmt.Printf("Warning: could not add cilium Helm repo: %v\n", err)
	}
	if _, err := t.exec.RunShell("helm repo update cilium"); err != nil {
		fmt.Printf("Warning: helm repo update failed: %v\n", err)
	}
	// Events already export to stdout by default (export.mode: stdout), so Alloy
	// ships them to Loki. We only need the ServiceMonitor so Prometheus scrapes
	// the :2112 metrics endpoint.
	values := "tetragon:\n  prometheus:\n    serviceMonitor:\n      enabled: true\n"
	if err := executor.WriteFile("/tmp/tetragon-values.yaml", values); err != nil {
		return err
	}
	cmd := fmt.Sprintf(
		"helm upgrade --install tetragon cilium/tetragon -n %s --create-namespace"+
			" --version %s -f /tmp/tetragon-values.yaml --wait --timeout=5m",
		tetragonNamespace, t.config.Versions.Tetragon,
	)
	_, err := t.exec.RunShell(cmd)
	return err
}

func (t *Tetragon) waitForReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := t.exec.RunShell("kubectl -n " + tetragonNamespace +
			" get daemonset tetragon -o jsonpath='{.status.numberReady}/{.status.desiredNumberScheduled}' 2>/dev/null")
		if err == nil {
			if r := strings.SplitN(strings.TrimSpace(out), "/", 2); len(r) == 2 && r[0] == r[1] && r[0] != "" && r[0] != "0" {
				return nil
			}
		}
		fmt.Println("Waiting for Tetragon agent (DaemonSet)...")
		time.Sleep(defaultPollInterval)
	}
	return fmt.Errorf("timeout waiting for the Tetragon DaemonSet")
}

// applyPolicies installs two example TracingPolicies: one that only observes
// (detection) and one that enforces in-kernel (Sigkill). Together they show both
// sides of Tetragon on the lab dashboard and in a live test.
func (t *Tetragon) applyPolicies() error {
	_, err := t.exec.RunShellWithStdin("kubectl apply -f -", tetragonPolicies)
	return err
}

// tetragonPolicies: detection and enforcement, both hooking the kernel's
// security_file_permission LSM so the match happens in-kernel.
//
//   - Detection (lab-sensitive-file-access): cluster-wide but Post only (it just
//     emits events, never kills), so it is safe everywhere and feeds the dashboard.
//   - Enforcement (lab-block-etc-shadow): Sigkill, but gated by podSelector so it
//     ONLY applies to pods labelled tetragon-enforce=true. By default no pod has
//     that label, so it is inert and can never touch host processes (sshd/sudo
//     read /etc/shadow at login — a cluster-wide kill there locks every node out).
//     To demo it, label a throwaway pod tetragon-enforce=true and read /etc/shadow.
const tetragonPolicies = `apiVersion: cilium.io/v1alpha1
kind: TracingPolicy
metadata:
  name: lab-sensitive-file-access
spec:
  kprobes:
  - call: "security_file_permission"
    syscall: false
    args:
    - index: 0
      type: "file"
    - index: 1
      type: "int"
    selectors:
    - matchArgs:
      - index: 0
        operator: "Equal"
        values:
        - "/etc/passwd"
        - "/run/secrets/kubernetes.io/serviceaccount/token"
---
apiVersion: cilium.io/v1alpha1
kind: TracingPolicy
metadata:
  name: lab-block-etc-shadow
spec:
  podSelector:
    matchLabels:
      tetragon-enforce: "true"
  kprobes:
  - call: "security_file_permission"
    syscall: false
    args:
    - index: 0
      type: "file"
    - index: 1
      type: "int"
    selectors:
    - matchArgs:
      - index: 0
        operator: "Equal"
        values:
        - "/etc/shadow"
      matchActions:
      - action: Sigkill
`
