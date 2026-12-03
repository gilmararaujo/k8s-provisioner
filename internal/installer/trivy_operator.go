package installer

import (
	"fmt"
	"strings"
	"time"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

const (
	trivyOperatorNamespace      = "trivy-system"
	trivyOperatorLabCAConfigMap = "lab-ca"
)

// TrivyOperator installs the trivy-operator via its official Helm chart. The
// operator runs the CIS Kubernetes Benchmark continuously: it keeps a
// cluster-scoped ClusterComplianceReport (spec k8s-cis-1.23) reconciled on a
// cron, re-deriving it from the config-audit, infra-assessment, RBAC-assessment
// and node (kube-bench) checks it runs across the cluster. Unlike the one-shot
// kube-bench audit, this is standing posture: the pass/fail counts are exported
// to Prometheus (ServiceMonitor on :8080) and charted on the lab dashboard, so a
// control that regresses shows up without re-running anything by hand.
//
// Only the CIS spec is enabled (not NSA/PSS) to keep the panel and the metric
// cardinality focused on the benchmark the lab is audited against.
type TrivyOperator struct {
	config *config.Config
	exec   executor.ShellExecutor
}

func NewTrivyOperator(cfg *config.Config, exec executor.ShellExecutor) *TrivyOperator {
	return &TrivyOperator{config: cfg, exec: exec}
}

func (t *TrivyOperator) Name() string { return "trivy-operator (CIS compliance)" }

func (t *TrivyOperator) Install() error {
	if !t.config.TrivyOperatorEnabled() {
		fmt.Println("trivy-operator disabled (components.cis_scanner != trivy-operator); skipping")
		return nil
	}
	fmt.Println("Installing trivy-operator (continuous CIS benchmark -> Prometheus)...")

	if err := t.ensureHelm(); err != nil {
		return fmt.Errorf("install Helm: %w", err)
	}
	// Mount the lab CA into the image-scan jobs so trivy trusts the lab
	// registry's TLS and can scan images pulled from gitea.lab.internal. Not
	// fatal: without it, CIS compliance and public-image scanning still work;
	// only private-registry image scanning is skipped.
	caMounted := true
	if err := t.ensureLabCAConfigMap(); err != nil {
		fmt.Printf("Warning: lab CA not available for scan jobs (%v); private-registry image scanning will be skipped\n", err)
		caMounted = false
	}
	if err := t.helmInstall(caMounted); err != nil {
		return fmt.Errorf("helm install trivy-operator: %w", err)
	}
	if err := t.waitForReady(defaultReadyTimeout); err != nil {
		fmt.Printf("Warning: %v\n", err)
	}
	fmt.Println("trivy-operator installed: CIS ClusterComplianceReport reconciling; pass/fail counts in Prometheus.")
	return nil
}

func (t *TrivyOperator) ensureHelm() error {
	if _, err := t.exec.RunShell("helm version 2>/dev/null"); err == nil {
		return nil
	}
	fmt.Println("Installing Helm...")
	_, err := t.exec.RunShell("curl -fsSL --connect-timeout 10 --max-time 300 https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash")
	return err
}

// ensureLabCAConfigMap publishes the lab CA root (the same cert-manager root the
// rest of the lab trusts) as a ConfigMap in trivy-system, so the scan jobs can
// mount it. Idempotent via create --dry-run | apply.
func (t *TrivyOperator) ensureLabCAConfigMap() error {
	ca, err := t.exec.RunShell(
		"kubectl get secret lab-ca-secret -n cert-manager -o jsonpath='{.data.tls\\.crt}' | base64 -d")
	if err != nil || strings.TrimSpace(ca) == "" {
		return fmt.Errorf("read lab CA root: %w", err)
	}
	// The scan-job namespace must exist before the ConfigMap is applied into it.
	if _, err := t.exec.RunShell("kubectl create namespace " + trivyOperatorNamespace +
		" --dry-run=client -o yaml | kubectl apply -f -"); err != nil {
		return fmt.Errorf("ensure namespace %s: %w", trivyOperatorNamespace, err)
	}
	cmd := fmt.Sprintf(
		"kubectl create configmap %s -n %s --from-file=ca.crt=/dev/stdin --dry-run=client -o yaml | kubectl apply -f -",
		trivyOperatorLabCAConfigMap, trivyOperatorNamespace)
	if _, err := t.exec.RunShellWithStdin(cmd, ca); err != nil {
		return fmt.Errorf("create %s configmap: %w", trivyOperatorLabCAConfigMap, err)
	}
	return nil
}

func (t *TrivyOperator) helmInstall(caMounted bool) error {
	if _, err := t.exec.RunShell("helm repo add aqua https://aquasecurity.github.io/helm-charts/ 2>/dev/null || true"); err != nil {
		fmt.Printf("Warning: could not add aqua Helm repo: %v\n", err)
	}
	if _, err := t.exec.RunShell("helm repo update aqua"); err != nil {
		fmt.Printf("Warning: helm repo update failed: %v\n", err)
	}
	values := trivyOperatorValues
	if caMounted {
		values += scanJobLabCAMount
	}
	if err := executor.WriteFile("/tmp/trivy-operator-values.yaml", values); err != nil {
		return err
	}
	cmd := fmt.Sprintf(
		"helm upgrade --install trivy-operator aqua/trivy-operator -n %s --create-namespace"+
			" --version %s -f /tmp/trivy-operator-values.yaml --wait --timeout=5m",
		trivyOperatorNamespace, t.config.Versions.TrivyOperator,
	)
	_, err := t.exec.RunShell(cmd)
	return err
}

func (t *TrivyOperator) waitForReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := t.exec.RunShell("kubectl -n " + trivyOperatorNamespace +
			" get deployment trivy-operator -o jsonpath='{.status.readyReplicas}/{.status.replicas}' 2>/dev/null")
		if err == nil {
			if r := strings.SplitN(strings.TrimSpace(out), "/", 2); len(r) == 2 && r[0] == r[1] && r[0] != "" && r[0] != "0" {
				return nil
			}
		}
		fmt.Println("Waiting for trivy-operator...")
		time.Sleep(defaultPollInterval)
	}
	return fmt.Errorf("timeout waiting for the trivy-operator deployment")
}

// trivyOperatorValues configures the operator for the CIS panel:
//   - clusterComplianceEnabled: run the ClusterComplianceReport scanner.
//   - metricsClusterComplianceInfo: also export the per-control detail metric
//     (trivy_compliance_info), so the dashboard can list the failing controls,
//     not just the pass/fail totals (trivy_cluster_compliance).
//   - serviceMonitor.enabled: let Prometheus scrape the operator's :8080 metrics
//     (the cluster Prometheus selects ServiceMonitors in every namespace).
//   - compliance.reportType summary (NOT all): the per-control info metric is
//     emitted from the report's SummaryReport, and the operator's collector
//     skips reports whose format is "all" (it continues past them). "all" only
//     populates the detailReport on the CR, at the cost of the metric the table
//     reads — so "summary" is what feeds the dashboard. Refreshed every 6 hours.
//   - compliance.specs: only the CIS benchmark (drop NSA/PSS) to keep the metric
//     set and the dashboard focused.
//   - operator.scanJobsConcurrentLimit caps how many image-scan jobs run at
//     once. The operator scans every workload image cluster-wide; at the chart
//     default (10) the parallel pulls+scans exhausted a lab node's memory and
//     aborted the VM, so the lab runs a small number at a time. This key lives
//     under operator: (it feeds the operator's OPERATOR_CONCURRENT_SCAN_JOBS_LIMIT
//     env) — NOT under trivyOperator:, where the chart silently ignores it.
const trivyOperatorValues = `operator:
  clusterComplianceEnabled: true
  metricsClusterComplianceInfo: true
  scanJobsConcurrentLimit: 2
serviceMonitor:
  enabled: true
compliance:
  reportType: summary
  cron: "0 */6 * * *"
  specs:
    - k8s-cis-1.23
`

// scanJobLabCAMount mounts the lab CA root into every image-scan job so trivy
// trusts the lab registry's TLS when pulling images from gitea.lab.internal.
// These are keys of the trivyOperator: block (distinct from operator: above; the
// scan-job pod-spec config lives under trivyOperator:). The CA is dropped as a
// single extra file in /etc/ssl/certs via subPath (not a directory mount, which
// would shadow the system roots and break TLS to public registries); trivy, a Go
// binary, appends every cert file in that directory to the system pool. Appended
// only when the lab-ca ConfigMap exists — a subPath mount of a missing ConfigMap
// wedges the scan pods in ContainerCreating. Registry auth is unchanged: the
// operator reads each workload's imagePullSecrets.
const scanJobLabCAMount = `trivyOperator:
  scanJobCustomVolumes:
    - name: lab-ca
      configMap:
        name: lab-ca
  scanJobCustomVolumesMount:
    - name: lab-ca
      mountPath: /etc/ssl/certs/lab-ca.crt
      subPath: ca.crt
      readOnly: true
`
