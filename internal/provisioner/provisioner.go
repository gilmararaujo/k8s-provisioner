package provisioner

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
	"github.com/techiescamp/k8s-provisioner/internal/installer"
)

// Timeout constants for provisioner operations
const (
	nodeReadyTimeout      = 5 * time.Minute
	apiServerReadyTimeout = 5 * time.Minute
	joinCommandTimeout    = 20 * time.Minute // controlplane init + relay by incus/cluster-up.sh
	defaultPollInterval   = 10 * time.Second
)

// joinCommandFile holds the kubeadm join command (a bootstrap token, so 0600).
// The controlplane writes it at the end of InitCluster; incus/cluster-up.sh
// copies it to the same path on every worker, where JoinWorker waits for it.
const joinCommandFile = "/etc/k8s-provisioner/join-command.sh"

type Provisioner struct {
	config  *config.Config
	exec    executor.CommandExecutor
	verbose bool
	dryRun  bool
}

// New builds a Provisioner with the production executor.
func New(cfg *config.Config, verbose bool) *Provisioner {
	return NewWithExecutor(cfg, executor.New(verbose), verbose)
}

// NewDryRun builds a Provisioner that previews commands without mutating the
// host. Shell/command calls are printed via the Null-Object executor, file
// writes are skipped, readiness waits short-circuit, and InstallWorkloads prints
// the component plan instead of running installers.
func NewDryRun(cfg *config.Config, verbose bool) *Provisioner {
	p := NewWithExecutor(cfg, executor.DryRunExecutor{}, verbose)
	p.dryRun = true
	return p
}

// NewWithExecutor builds a Provisioner with an injected executor. Tests pass a
// mock CommandExecutor here to assert orchestration without touching the host.
func NewWithExecutor(cfg *config.Config, exec executor.CommandExecutor, verbose bool) *Provisioner {
	return &Provisioner{
		config:  cfg,
		exec:    exec,
		verbose: verbose,
	}
}

// auditPolicy is the kube-apiserver audit policy mounted into the control plane.
// First match wins:
//
//   - Health/metrics probes and coordination heartbeats (leases, events,
//     endpoints, endpointslices): huge volume, no security value.
//   - Reads (get/list/watch) by the admin credential (admin.conf) are kept, so
//     break-glass use is fully visible; reads by service accounts, nodes and
//     the control plane components are dropped (informer traffic). Every other
//     read — people signed in through OIDC, anonymous requests — is kept at
//     Metadata, which is what reveals secret reads and permission probing (403).
//   - RBAC objects at RequestResponse, so the role a binding grants (roleRef) is
//     on record for create and for edits.
//   - Secrets stay at Metadata (the catch-all): Request or RequestResponse would
//     copy secret values into the audit log and Loki.
//   - exec/attach/portforward, and writes to pods and pod-creating workloads, at
//     Request: the pod spec is what shows privileged or host-namespace pods.
//   - Everything else at Metadata.
const auditPolicy = `apiVersion: audit.k8s.io/v1
kind: Policy
omitStages:
  - RequestReceived
rules:
  - level: None
    nonResourceURLs: ["/healthz*", "/livez*", "/readyz*", "/version", "/metrics"]
  - level: None
    resources:
      - group: "coordination.k8s.io"
        resources: ["leases"]
      - group: ""
        resources: ["events", "endpoints"]
      - group: "discovery.k8s.io"
        resources: ["endpointslices"]
  - level: Metadata
    users: ["kubernetes-admin", "kubernetes-super-admin"]
    verbs: ["get", "list", "watch"]
  - level: None
    userGroups: ["system:serviceaccounts", "system:nodes"]
    verbs: ["get", "list", "watch"]
  - level: None
    users: ["system:kube-controller-manager", "system:kube-scheduler", "system:apiserver"]
    verbs: ["get", "list", "watch"]
  - level: Metadata
    verbs: ["get", "list", "watch"]
  - level: RequestResponse
    resources:
      - group: "rbac.authorization.k8s.io"
        resources: ["roles", "rolebindings", "clusterroles", "clusterrolebindings"]
  - level: Request
    resources:
      - group: ""
        resources: ["pods/exec", "pods/attach", "pods/portforward"]
  - level: Request
    verbs: ["create", "update", "patch"]
    resources:
      - group: ""
        resources: ["pods"]
      - group: "apps"
        resources: ["deployments", "daemonsets", "statefulsets", "replicasets"]
      - group: "batch"
        resources: ["jobs", "cronjobs"]
  - level: Metadata
`

// kubeadmConfigTemplate renders InitConfiguration + ClusterConfiguration used in
// place of bare `kubeadm init` flags, so API server audit logging is wired in
// cleanly via extraArgs/extraVolumes — kubeadm injects the flags, volume and mount
// into the static pod manifest idempotently (a sed patch would be far more fragile
// and could crashloop the API server). %s = advertise address, %s = pod subnet.
//
// audit-log-path is "-" (stdout): audit events become part of the kube-apiserver
// container's stdout, so the existing (non-root, hardened) Alloy collector picks them
// up via the Kubernetes API — the same path as every other pod log — and ships
// them to Loki. No file on disk, no privileged log shipper, no host mount for logs.
// Only the read-only audit-policy volume is needed. (Rotation flags are file-only
// and therefore omitted; the container runtime handles stdout log rotation.)
//
// Kubelet serving TLS: by default each kubelet serves port 10250 with a
// self-signed certificate and the apiserver connects without verifying it.
// serverTLSBootstrap makes every kubelet (kubeadm shares this
// KubeletConfiguration with joining nodes) request its serving certificate from
// the cluster CA instead, and kubelet-certificate-authority makes the apiserver
// reject any kubelet that does not present one. kubeadm does not approve those
// CSRs, so approveKubeletServingCSRs does, after checking name and IP.
//
// Control plane metrics: kubeadm binds kube-controller-manager and
// kube-scheduler to 127.0.0.1 and etcd's metrics listener to 127.0.0.1:2381, out
// of Prometheus' reach. They listen on all addresses here. The controller
// manager and scheduler still require an authorized token for /metrics; etcd's
// metrics port serves metrics and health only, over plain HTTP, never data.
//
// CIS hardening: --profiling=false on the apiserver, controller-manager and
// scheduler turns off the debug pprof endpoints (unused, and distinct from the
// /metrics Prometheus scrapes). --service-account-extend-token-expiration=false
// drops the legacy long-token compatibility net; every in-cluster client uses a
// token-refreshing client-go (>=1.22), so no workload relies on the extension
// (apiserver serviceaccount_stale_tokens_total stays 0).
const kubeadmConfigTemplate = `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint:
  advertiseAddress: %s
nodeRegistration:
  criSocket: unix:///var/run/crio/crio.sock
  name: controlplane
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
networking:
  podSubnet: %s
apiServer:
  extraArgs:
  - name: audit-policy-file
    value: /etc/kubernetes/audit/policy.yaml
  - name: audit-log-path
    value: "-"
  - name: kubelet-certificate-authority
    value: /etc/kubernetes/pki/ca.crt
  - name: profiling
    value: "false"
  - name: service-account-extend-token-expiration
    value: "false"
  extraVolumes:
  - name: audit-policy
    hostPath: /etc/kubernetes/audit
    mountPath: /etc/kubernetes/audit
    readOnly: true
    pathType: DirectoryOrCreate
controllerManager:
  extraArgs:
  - name: bind-address
    value: 0.0.0.0
  - name: profiling
    value: "false"
scheduler:
  extraArgs:
  - name: bind-address
    value: 0.0.0.0
  - name: profiling
    value: "false"
etcd:
  local:
    extraArgs:
    - name: listen-metrics-urls
      value: http://0.0.0.0:2381
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
serverTLSBootstrap: true
`

// writeKubeadmConfig writes the API server audit policy and the kubeadm config to
// the control-plane node, returning the config path for `kubeadm init --config`.
// The policy must exist before the API server static pod starts, so it is written
// first. No-op (returns the path) under dry-run.
func (p *Provisioner) writeKubeadmConfig() (string, error) {
	const (
		auditDir   = "/etc/kubernetes/audit"
		policyPath = auditDir + "/policy.yaml"
		configPath = "/etc/kubernetes/kubeadm-config.yaml"
	)

	if p.dryRun {
		fmt.Println("[dry-run] would write kubeadm config + API server audit policy")
		return configPath, nil
	}

	// Past the dry-run guard above, so these writes go straight through
	// executor.WriteFile rather than p.writeFile (which re-checks dry-run).
	if _, err := p.exec.RunShell("mkdir -p " + auditDir); err != nil {
		return "", fmt.Errorf("create audit policy directory: %w", err)
	}
	if err := executor.WriteFile(policyPath, auditPolicy); err != nil {
		return "", fmt.Errorf("write audit policy: %w", err)
	}
	config := fmt.Sprintf(kubeadmConfigTemplate, p.config.Network.ControlPlaneIP, p.config.Cluster.PodCIDR)
	if err := executor.WriteFile(configPath, config); err != nil {
		return "", fmt.Errorf("write kubeadm config: %w", err)
	}
	return configPath, nil
}

// etcdOwnershipScript sets /var/lib/etcd to etcd:etcd for CIS 1.1.12. etcd runs
// as root in its static pod, so root keeps full access regardless of ownership —
// this only relabels the directory to satisfy the benchmark without risking an
// etcd crashloop. Creates the etcd system user/group first if they are absent.
const etcdOwnershipScript = `set -e
getent group etcd >/dev/null || groupadd --system etcd
getent passwd etcd >/dev/null || useradd --system --gid etcd --home-dir /var/lib/etcd --shell /sbin/nologin etcd
chown etcd:etcd /var/lib/etcd`

// hardenEtcdDataDir applies etcdOwnershipScript on the control-plane node after
// kubeadm init has created /var/lib/etcd. Non-fatal for the caller.
func (p *Provisioner) hardenEtcdDataDir() error {
	if p.dryRun {
		fmt.Println("[dry-run] would set /var/lib/etcd ownership to etcd:etcd")
		return nil
	}
	_, err := p.exec.RunShell(etcdOwnershipScript)
	return err
}

// InitCluster bootstraps the Kubernetes control plane and generates the join
// command for worker nodes. It does NOT install any workloads — call
// InstallWorkloads after all workers have joined.
func (p *Provisioner) InitCluster() error {
	cfg := p.config

	configPath, err := p.writeKubeadmConfig()
	if err != nil {
		return fmt.Errorf("prepare kubeadm config: %w", err)
	}

	fmt.Println("\n>>> Initializing Kubernetes cluster (with API server audit logging)...")
	if err := p.exec.RunShellWithOutput("kubeadm init --config=" + configPath); err != nil {
		return err
	}

	fmt.Println("\n>>> Configuring kubectl...")
	if err := p.configureKubectl(); err != nil {
		return err
	}

	fmt.Println("\n>>> Hardening etcd data directory ownership (CIS 1.1.12)...")
	if err := p.hardenEtcdDataDir(); err != nil {
		fmt.Printf("Warning: could not set etcd data dir ownership: %v\n", err)
	}

	fmt.Println("\n>>> Removing control-plane taint...")
	_, _ = p.exec.RunShell("kubectl taint nodes controlplane node-role.kubernetes.io/control-plane:NoSchedule- 2>/dev/null || true")

	fmt.Println("\n>>> Patching CoreDNS upstream DNS...")
	if err := p.patchCoreDNS(); err != nil {
		fmt.Printf("Warning: CoreDNS patch failed: %v\n", err)
	}

	fmt.Println("\n>>> Installing Calico CNI...")
	if p.dryRun {
		fmt.Println("[dry-run] would install Calico CNI")
	} else {
		calicoInstaller := installer.NewCalico(cfg, p.exec)
		if err := calicoInstaller.Install(); err != nil {
			return err
		}
	}

	fmt.Println("\n>>> Waiting for node to be ready...")
	if err := p.waitForNode("controlplane", nodeReadyTimeout); err != nil {
		return err
	}

	fmt.Println("\n>>> Approving the control plane's kubelet serving certificate...")
	if err := p.approveKubeletServingCSRs([]string{"controlplane"}, kubeletServingTimeout); err != nil {
		return err
	}

	fmt.Println("\n>>> Generating join command...")
	if _, err := p.exec.RunShell(fmt.Sprintf(
		"umask 077 && kubeadm token create --print-join-command > %[1]s.tmp && mv %[1]s.tmp %[1]s", joinCommandFile)); err != nil {
		return err
	}

	fmt.Println("\n>>> Control plane ready. Workers can now join the cluster.")
	return nil
}

// workloadStep declares one component in the install sequence. Ordering,
// enablement, and failure policy are data here instead of control flow, so the
// sequence can be read, reordered, and unit-tested in one place.
type workloadStep struct {
	// enabled gates the step; nil means always install.
	enabled func(*config.Config) bool
	// build constructs the installer for this step.
	build func(*config.Config, executor.CommandExecutor) installer.Installer
	// fatal: true aborts the run on failure; false logs a warning and continues.
	fatal bool
	// post runs after a successful (or warned) install, for side effects that
	// must happen immediately after this component (not at the end of the run).
	post func(*Provisioner) error
}

// workloadSteps is the ordered install plan executed by InstallWorkloads.
// Dependency order: networking → mesh → certs → metrics/autoscaling → storage →
// secrets → observability → identity → AI.
func (p *Provisioner) workloadSteps() []workloadStep {
	enabledMonitoring := func(c *config.Config) bool { return c.Components.Monitoring == "prometheus-stack" }

	return append(append(append([]workloadStep{
		{
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewMetalLB(c, e)
			},
			fatal: true,
		},
		{
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewIstio(c, e)
			},
			fatal: true,
		},
		{
			// cert-manager: TLS certificates for all *.local services.
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewCertManager(c, e)
			},
		},
		{
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewMetricsServer(c, e)
			},
			fatal: true,
		},
		{
			enabled: func(c *config.Config) bool { return c.Components.VPA == "enabled" },
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewVPA(c, e)
			},
		},
		{
			enabled: func(c *config.Config) bool { return c.Components.KEDA == "enabled" },
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewKEDA(c, e)
			},
		},
		{
			// NFS provisioner: provides nfs-dynamic and nfs-static StorageClasses.
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewNFSProvisioner(c, e)
			},
			fatal: true,
		},
		{
			// Vault runs on the storage node (secrets management).
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewVaultInstaller(c, e)
			},
		},
		{
			// VSO syncs Vault secrets into K8s Secrets before components start.
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewVaultSecretsOperator(c, e)
			},
		},
		{
			// etcd encryption at rest (Vault KMS): turned on early so Secrets created
			// by later components are encrypted from birth. Not fatal — a failure
			// leaves Secrets unencrypted with a warning rather than aborting the run.
			enabled: (*config.Config).EtcdEncryptionEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewEtcdEncryption(c, e)
			},
		},
		{
			// Before any Istio Gateway, so each lab host is published as soon as its Gateway exists.
			enabled: (*config.Config).ExternalDNSEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewExternalDNS(c, e)
			},
		},
		{
			enabled: enabledMonitoring,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewMonitoring(c, e)
			},
			fatal: true,
		},
		{
			// Logging (Loki + Alloy) requires the monitoring stack and logging: loki.
			enabled: func(c *config.Config) bool { return enabledMonitoring(c) && c.Components.Logging == "loki" },
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewLoki(c, e)
			},
			fatal: true,
		},
		{
			// Tracing requires the monitoring stack and otel-tempo enabled.
			enabled: func(c *config.Config) bool { return enabledMonitoring(c) && c.Components.Tracing == "otel-tempo" },
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewTempo(c, e)
			},
		},
		{
			// Kiali: service mesh observability — requires Prometheus.
			enabled: enabledMonitoring,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewKiali(c, e)
			},
		},
		{
			// Keycloak after monitoring so Grafana OAuth2 can be configured later.
			enabled: func(c *config.Config) bool { return c.Components.Keycloak == "enabled" },
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewKeycloak(c, e)
			},
			post: (*Provisioner).refreshCalicoAfterKeycloak,
		},
		{
			// Ollama before Karpor when AI is enabled with the ollama backend.
			enabled: func(c *config.Config) bool {
				return c.Components.Karpor == "enabled" && c.KarporAI.Enabled && c.KarporAI.Backend == "ollama"
			},
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewOllama(c, e)
			},
			fatal: true,
		},
		{
			enabled: func(c *config.Config) bool { return c.Components.Karpor == "enabled" },
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewKarpor(c, e)
			},
			fatal: true,
		},
	}, p.cicdSteps()...), p.securitySteps()...), p.backupSteps()...)
}

// cicdSteps install the GitOps + CI/CD stack (Argo CD, Gitea over HTTPS, the
// CI/CD secret and the Gitea Actions runner), split out so workloadSteps stays
// within the function-length limit. They run after the core workloads: Argo CD
// and Gitea TLS need cert-manager + Istio, and the runner needs Gitea on HTTPS
// with the registry credential already in Vault.
func (p *Provisioner) cicdSteps() []workloadStep {
	return []workloadStep{
		{
			// Argo CD (GitOps CD): needs cert-manager + Istio (both earlier and
			// fatal) to expose its UI. Not fatal — a failure skips GitOps delivery
			// rather than aborting the run.
			enabled: (*config.Config).ArgoCDEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewArgoCD(c, e)
			},
		},
		{
			// Gitea TLS: issue the storage-node Gitea a lab-CA certificate and
			// promote git + the OCI registry to HTTPS. Needs cert-manager (earlier,
			// fatal). Not fatal — a failure leaves Gitea on HTTP rather than
			// aborting the run.
			enabled: (*config.Config).GiteaEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewGiteaCert(c, e)
			},
		},
		{
			// CI/CD secrets: mint a scoped Gitea token, store it in Vault and have
			// VSO sync cicd/gitea-ci. Runs before the runner so the registry
			// credential exists. Not fatal.
			enabled: (*config.Config).CICDRunnerEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewCICDSecrets(c, e)
			},
		},
		{
			// CI/CD runner (Gitea Actions + Kaniko): needs Gitea wired for HTTPS
			// (the lab CA and registry). Not fatal — a failure skips in-cluster
			// builds rather than aborting the run.
			enabled: (*config.Config).CICDRunnerEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewCICDRunner(c, e)
			},
		},
	}
}

// securitySteps run after the core workloads (they rely on the monitoring stack
// and Loki being up to surface metrics and events), split out so workloadSteps
// stays within the function-length limit.
func (p *Provisioner) securitySteps() []workloadStep {
	return []workloadStep{
		{
			// Tetragon (eBPF runtime security): process/file/network observability
			// and in-kernel enforcement. Not fatal — a failure skips runtime
			// security rather than aborting the run.
			enabled: (*config.Config).TetragonEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewTetragon(c, e)
			},
		},
		{
			// trivy-operator (continuous CIS benchmark): keeps the CIS
			// ClusterComplianceReport reconciled and exports its pass/fail counts
			// to Prometheus for the lab dashboard. Not fatal — a failure skips the
			// compliance panel rather than aborting the run. Runs after the
			// monitoring stack so its ServiceMonitor CRD exists to be scraped.
			enabled: (*config.Config).TrivyOperatorEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewTrivyOperator(c, e)
			},
		},
	}
}

// backupSteps are the backup installers, split out so workloadSteps stays within
// the function-length limit. They run after the other workloads: Velero needs
// every namespace it backs up to already exist, and the etcd backup only needs
// the storage node and Vault. Order between the two does not matter — each
// resolves the shared SeaweedFS S3 credentials independently.
func (p *Provisioner) backupSteps() []workloadStep {
	return []workloadStep{
		{
			// etcd snapshot backup to the SeaweedFS S3 store on the storage node.
			// Not fatal — a failure skips scheduled backups rather than aborting.
			enabled: (*config.Config).EtcdBackupEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewEtcdBackup(c, e)
			},
		},
		{
			// Velero backs up cluster resources + PV data to the SeaweedFS S3 store.
			// Not fatal — a failure skips backups rather than aborting the run.
			enabled: (*config.Config).VeleroEnabled,
			build: func(c *config.Config, e executor.CommandExecutor) installer.Installer {
				return installer.NewVelero(c, e)
			},
		},
	}
}

// InstallWorkloads installs all cluster workloads on an already-running cluster
// where all worker nodes have joined. Called after InitCluster + JoinWorker.
func (p *Provisioner) InstallWorkloads() error {
	cfg := p.config

	if p.dryRun {
		return p.printWorkloadPlan()
	}

	// Every worker has joined by now. Their kubelets cannot serve logs, exec or
	// metrics until their serving certificates are approved (Metrics Server,
	// below, depends on it).
	fmt.Println("\n>>> Approving kubelet serving certificates...")
	if p.kubeletServingBootstrapEnabled() {
		var kubelets []string
		for name := range kubeletNodes(cfg) {
			kubelets = append(kubelets, name)
		}
		slices.Sort(kubelets)
		if err := p.approveKubeletServingCSRs(kubelets, kubeletServingTimeout); err != nil {
			return err
		}
	} else {
		fmt.Println("Warning: this cluster's kubelets serve self-signed certificates (it predates serverTLSBootstrap); " +
			"recreate it to get cluster-CA kubelet certificates. Metrics Server cannot verify them meanwhile.")
	}

	// Keep the Keycloak installer to configure Grafana OAuth2 after every other
	// component is up (Grafana must already exist).
	var keycloak *installer.Keycloak

	for _, step := range p.workloadSteps() {
		if step.enabled != nil && !step.enabled(cfg) {
			continue
		}

		inst := step.build(cfg, p.exec)
		fmt.Printf("\n>>> Installing %s...\n", inst.Name())
		if err := inst.Install(); err != nil {
			if step.fatal {
				return fmt.Errorf("%s installation failed: %w", inst.Name(), err)
			}
			fmt.Printf("Warning: %s installation failed: %v\n", inst.Name(), err)
		}

		if kc, ok := inst.(*installer.Keycloak); ok {
			keycloak = kc
		}

		if step.post != nil {
			if err := step.post(p); err != nil {
				if step.fatal {
					return fmt.Errorf("%s post-install failed: %w", inst.Name(), err)
				}
				fmt.Printf("Warning: %s post-install failed: %v\n", inst.Name(), err)
			}
		}
	}

	// Configure Grafana OAuth2 with Keycloak after all components are installed.
	if keycloak != nil {
		fmt.Println("\n>>> Configuring Grafana OAuth2 with Keycloak...")
		if err := keycloak.ConfigureGrafanaOAuth(); err != nil {
			fmt.Printf("Warning: Grafana OAuth2 configuration failed: %v\n", err)
		}
	}

	p.printSuccess()
	p.printHostSetup()
	return nil
}

// printWorkloadPlan lists the components that would be installed (respecting
// enablement) and their failure policy, without running any installer. Used by
// the dry-run path, where executing installers would block on readiness waits.
func (p *Provisioner) printWorkloadPlan() error {
	fmt.Println("\n[dry-run] Workload install plan:")
	for _, step := range p.workloadSteps() {
		if step.enabled != nil && !step.enabled(p.config) {
			continue
		}
		policy := "warn-on-failure"
		if step.fatal {
			policy = "fatal-on-failure"
		}
		fmt.Printf("  - %s (%s)\n", step.build(p.config, p.exec).Name(), policy)
	}
	if p.config.Components.Keycloak == "enabled" {
		fmt.Println("  - (post) configure Grafana OAuth2 with Keycloak")
	}
	return nil
}

// refreshCalicoAfterKeycloak restarts calico-node after Keycloak installs the
// AuthenticationConfiguration that restarts the API server. That restart
// invalidates the CNI kubeconfig token calico-node wrote at install time, so
// each node needs a fresh token before workers join. Failures are non-fatal.
func (p *Provisioner) refreshCalicoAfterKeycloak() error {
	fmt.Println("\n>>> Refreshing Calico CNI kubeconfig after API server restart...")
	if _, err := p.exec.RunShell("kubectl rollout restart daemonset/calico-node -n calico-system"); err != nil {
		fmt.Printf("Warning: calico-node restart failed: %v\n", err)
		return nil
	}
	if _, err := p.exec.RunShell("kubectl rollout status daemonset/calico-node -n calico-system --timeout=3m"); err != nil {
		fmt.Printf("Warning: calico-node rollout status: %v\n", err)
	}
	return nil
}

// InitControlPlane is kept for backward compatibility and runs InitCluster + InstallWorkloads.
func (p *Provisioner) InitControlPlane() error {
	if err := p.InitCluster(); err != nil {
		return err
	}
	return p.InstallWorkloads()
}

func (p *Provisioner) JoinWorker() error {
	cfg := p.config

	// Wait for join command file or API server
	fmt.Println("\n>>> Waiting for control plane...")
	if err := p.waitForAPIServer(cfg.Network.ControlPlaneIP, apiServerReadyTimeout); err != nil {
		return err
	}

	// The join command relayed from the controlplane (incus/cluster-up.sh).
	fmt.Printf("\n>>> Waiting for the join command (%s)...\n", joinCommandFile)
	if p.waitForFile(joinCommandFile, joinCommandTimeout) {
		fmt.Println("\n>>> Using the relayed join command...")
		return p.exec.RunShellWithOutput("bash " + joinCommandFile)
	}

	// Fallback: ask the controlplane over SSH (provisioning.* credentials).
	fmt.Println("\n>>> No relayed join command; getting one via SSH...")
	env, opts, user, usesPassword := installer.SSHConnFor(cfg)
	if usesPassword {
		if _, err := p.exec.RunShell("apt-get install -y sshpass"); err != nil {
			return err
		}
	}
	out, err := p.exec.RunShell(fmt.Sprintf("%sssh %s %s@%s 'sudo kubeadm token create --print-join-command'",
		env, opts, user, cfg.Network.ControlPlaneIP))
	if err != nil {
		return err
	}

	return p.exec.RunShellWithOutput(out)
}

// configureKubectl gives root and the lab user (provisioning.ssh_user, when it
// exists on this node) the admin kubeconfig.
func (p *Provisioner) configureKubectl() error {
	cmds := []string{
		"mkdir -p /root/.kube",
		"cp /etc/kubernetes/admin.conf /root/.kube/config",
	}
	user := p.config.SSHUser()
	if home, err := p.exec.RunShell(fmt.Sprintf("getent passwd %s | cut -d: -f6", user)); err == nil && strings.HasPrefix(home, "/") {
		cmds = append(cmds,
			fmt.Sprintf("mkdir -p %s/.kube", home),
			fmt.Sprintf("cp /etc/kubernetes/admin.conf %s/.kube/config", home),
			fmt.Sprintf("chown -R %[1]s:%[1]s %[2]s/.kube", user, home),
		)
	}
	for _, cmd := range cmds {
		if _, err := p.exec.RunShell(cmd); err != nil {
			return err
		}
	}
	return nil
}

// waitForFile reports whether path exists (non-empty) within timeout.
func (p *Provisioner) waitForFile(path string, timeout time.Duration) bool {
	if p.dryRun {
		fmt.Printf("[dry-run] skip waiting for %s\n", path)
		return true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(path); err == nil && info.Size() > 0 {
			return true
		}
		time.Sleep(defaultPollInterval)
	}
	return false
}

func (p *Provisioner) waitForNode(name string, timeout time.Duration) error {
	if p.dryRun {
		fmt.Printf("[dry-run] skip waiting for node %s\n", name)
		return nil
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := p.exec.RunShell(fmt.Sprintf("kubectl get node %s -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}'", name))
		if err == nil && out == "True" {
			return nil
		}
		time.Sleep(defaultPollInterval)
	}
	return fmt.Errorf("timeout waiting for node %s", name)
}

func (p *Provisioner) waitForAPIServer(ip string, timeout time.Duration) error {
	if p.dryRun {
		fmt.Printf("[dry-run] skip waiting for API server at %s:6443\n", ip)
		return nil
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_, err := p.exec.RunShell(fmt.Sprintf("nc -z %s 6443", ip))
		if err == nil {
			return nil
		}
		fmt.Printf("Waiting for API server at %s:6443...\n", ip)
		time.Sleep(defaultPollInterval)
	}
	return fmt.Errorf("timeout waiting for API server at %s:6443", ip)
}

func (p *Provisioner) patchCoreDNS() error {
	patch, err := json.Marshal([]map[string]string{{
		"op": "replace", "path": "/data/Corefile", "value": clusterCorefile(p.config),
	}})
	if err != nil {
		return err
	}
	_, err = p.exec.RunShellWithStdin("kubectl patch configmap coredns -n kube-system --type=json --patch-file=/dev/stdin", string(patch))
	return err
}

// clusterCorefile renders the in-cluster CoreDNS config: public upstreams for
// everything, plus a stub zone sending the lab domain to the storage node DNS
// so pods resolve the same <name>.<domain> hostnames as the nodes and the host.
func clusterCorefile(cfg *config.Config) string {
	corefile := `.:53 {
    errors
    health {
       lameduck 5s
    }
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {
       pods insecure
       fallthrough in-addr.arpa ip6.arpa
       ttl 30
    }
    prometheus :9153
    forward . 8.8.8.8 1.1.1.1
    cache 30
    loop
    reload
    loadbalance
}
`
	if dnsIP := cfg.StorageIP(); dnsIP != "" {
		// prometheus: without it, pod lookups of lab hosts go uncounted (metrics
		// are per server block; the listener is shared with the block above).
		corefile += fmt.Sprintf(`%s:53 {
    errors
    prometheus :9153
    cache 30
    forward . %s
}
`, cfg.Domain(), dnsIP)
	}
	return corefile
}

func (p *Provisioner) printSuccess() {
	cfg := p.config
	fmt.Println("\n" + strings.Repeat("=", 50))
	fmt.Println("   Control plane configured successfully!")
	fmt.Println(strings.Repeat("=", 50))
	fmt.Println("\nTo access the cluster from your machine:")
	fmt.Printf("\n  1. Copy kubeconfig (server is already https://%s:6443):\n", cfg.Network.ControlPlaneIP)
	fmt.Println("     incus exec controlplane -- cat /etc/kubernetes/admin.conf > ~/.kube/config-lab")
	fmt.Println("\n  2. Use the config:")
	fmt.Println("     export KUBECONFIG=~/.kube/config-lab")
	fmt.Println("\n  3. Test:")
	fmt.Println("     kubectl get nodes")
	fmt.Printf("\nMetalLB IP Range: %s\n", cfg.Network.MetalLBRange)
}
