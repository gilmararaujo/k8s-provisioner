package config

import (
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Cluster      ClusterConfig      `yaml:"cluster"`
	Versions     VersionsConfig     `yaml:"versions"`
	Network      NetworkConfig      `yaml:"network"`
	Storage      StorageConfig      `yaml:"storage"`
	Nodes        []NodeConfig       `yaml:"nodes"`
	Components   ComponentsConfig   `yaml:"components"`
	KarporAI     KarporAIConfig     `yaml:"karpor_ai"`
	Ollama       OllamaConfig       `yaml:"ollama"`
	Vault        VaultConfig        `yaml:"vault"`
	DNS          DNSConfig          `yaml:"dns"`
	Provisioning ProvisioningConfig `yaml:"provisioning"`
	Backup       BackupConfig       `yaml:"backup"`
}

// BackupConfig configures the SeaweedFS S3 backup substrate on the storage node
// (provisioned by vagrant/scripts/storage-seaweedfs.sh) and its consumers. The S3
// endpoint is derived as http://<storage-node-ip>:<s3_port>.
type BackupConfig struct {
	S3Port  int                `yaml:"s3_port"` // SeaweedFS S3 API port (default 8333)
	Buckets BackupBuckets      `yaml:"buckets"`
	Etcd    EtcdBackupConfig   `yaml:"etcd"`
	Vault   VaultBackupConfig  `yaml:"vault"`
	Velero  VeleroBackupConfig `yaml:"velero"`
}

type BackupBuckets struct {
	Etcd   string `yaml:"etcd"`   // bucket for etcd snapshots (default etcd-backups)
	Vault  string `yaml:"vault"`  // bucket for Vault snapshots (default vault-backups)
	Velero string `yaml:"velero"` // bucket for Velero backups (default velero)
}

// EtcdBackupConfig toggles the control-plane etcd snapshot timer and its schedule.
type EtcdBackupConfig struct {
	Enabled       bool   `yaml:"enabled"`
	Schedule      string `yaml:"schedule"`       // systemd OnCalendar (default daily 02:00)
	RetentionDays int    `yaml:"retention_days"` // snapshots older than this are pruned locally and in S3
}

// VaultBackupConfig toggles the control-plane Vault snapshot timer. Vault holds
// the Transit key that encrypts etcd's Secrets at rest, so its file-backend store
// must be recoverable within the same RTO as the etcd snapshot — and off the
// storage node, where both Vault and the S3 store live. See the DR drill in
// docs/exercises/dr-storage-node.md.
type VaultBackupConfig struct {
	Enabled       bool   `yaml:"enabled"`
	Schedule      string `yaml:"schedule"`       // systemd OnCalendar (default daily 02:30)
	RetentionDays int    `yaml:"retention_days"` // snapshots older than this are pruned locally and in S3
}

// VeleroBackupConfig toggles Velero and its default backup schedule.
type VeleroBackupConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Schedule string `yaml:"schedule"` // cron (Velero uses cron, not OnCalendar); default daily 03:00
	TTL      string `yaml:"ttl"`      // how long each backup is kept (Go duration); default 168h
}

// DNSConfig configures the lab DNS served from the storage node (CoreDNS backed
// by etcd, fed by ExternalDNS).
type DNSConfig struct {
	Domain string `yaml:"domain"` // base domain for lab hostnames; empty = DefaultDomain
}

// DefaultDomain is the lab base domain when dns.domain is not set. .internal is
// reserved for private use (ICANN, 2024) and, unlike .local, is not captured by
// mDNS on macOS.
const DefaultDomain = "lab.internal"

type VaultConfig struct {
	Enabled bool   `yaml:"enabled"` // toggles Vault; addr is derived when empty
	Addr    string `yaml:"addr"`    // optional override; empty = derive from storage node
	Token   string `yaml:"token"`
	CACert  string `yaml:"ca_cert"` // CA bundle trusted for Vault TLS; empty = DefaultVaultCACert
}

// DefaultVaultCACert is where the Vault CA (fetched from the storage node during
// provisioning) is kept on the controlplane when vault.ca_cert is not set.
const DefaultVaultCACert = "/etc/k8s-provisioner/vault-ca.crt"

// ProvisioningConfig controls node-to-node SSH used to transport Vault init data
// from the controlplane to the storage node. Defaults target the Vagrant lab box;
// override ssh_key_path (preferred) or ssh_password for non-lab environments
// instead of relying on the hard-coded Vagrant credentials.
type ProvisioningConfig struct {
	SSHUser     string `yaml:"ssh_user"`     // default: vagrant
	SSHPassword string `yaml:"ssh_password"` // password auth; ignored when ssh_key_path is set
	SSHKeyPath  string `yaml:"ssh_key_path"` // private key for key-based auth (preferred)
}

// SSHUser returns the configured SSH user, defaulting to the Vagrant box user.
func (c *Config) SSHUser() string {
	if c.Provisioning.SSHUser != "" {
		return c.Provisioning.SSHUser
	}
	return "vagrant"
}

type OllamaConfig struct {
	APIKey string `yaml:"api_key"` // Ollama cloud API key (from https://ollama.com/settings/keys)
}

type ClusterConfig struct {
	Name        string `yaml:"name"`
	PodCIDR     string `yaml:"pod_cidr"`
	ServiceCIDR string `yaml:"service_cidr"`
	// Timezone (IANA name) of every lab node and of Grafana; empty means UTC.
	Timezone string `yaml:"timezone"`
}

type VersionsConfig struct {
	Kubernetes         string `yaml:"kubernetes"`
	CriO               string `yaml:"crio"`
	Calico             string `yaml:"calico"`
	MetalLB            string `yaml:"metallb"`
	Istio              string `yaml:"istio"`
	Karpor             string `yaml:"karpor"`
	Grafana            string `yaml:"grafana"`
	Loki               string `yaml:"loki"`
	Alloy              string `yaml:"alloy"`
	Tempo              string `yaml:"tempo"`
	OtelCollector      string `yaml:"otel_collector"`
	Keycloak           string `yaml:"keycloak"`
	Postgres           string `yaml:"postgres"`
	Kiali              string `yaml:"kiali"`
	ArgoCD             string `yaml:"argocd"` // Argo CD install manifest tag (GitOps CD)
	NodeExporter       string `yaml:"node_exporter"`
	KubeStateMetrics   string `yaml:"kube_state_metrics"`
	MetricsServer      string `yaml:"metrics_server"`
	PrometheusOperator string `yaml:"prometheus_operator"`
	CertManager        string `yaml:"cert_manager"`
	Prometheus         string `yaml:"prometheus"`
	Alertmanager       string `yaml:"alertmanager"`
	VPA                string `yaml:"vpa"`                // Helm chart version (kubernetes/autoscaler)
	CoreDNS            string `yaml:"coredns"`            // lab DNS on the storage node
	Etcd               string `yaml:"etcd"`               // ExternalDNS record store on the storage node
	ExternalDNS        string `yaml:"external_dns"`       // ExternalDNS image tag
	ResourceDashboard  string `yaml:"resource_dashboard"` // upstream commit of the workload resources dashboard + rules (no release tags)
	BlackboxExporter   string `yaml:"blackbox_exporter"`  // TLS certificate expiry probes
	VaultKMS           string `yaml:"vault_kms"`          // vault-kubernetes-kms plugin (etcd encryption at rest)
	Seaweedfs          string `yaml:"seaweedfs"`          // SeaweedFS S3 backup store on the storage node (read by vagrant/Vagrantfile)
	Velero             string `yaml:"velero"`             // Velero Helm chart version
	VeleroPluginAWS    string `yaml:"velero_plugin_aws"`  // velero-plugin-for-aws image tag (S3/SeaweedFS object store)
	Tetragon           string `yaml:"tetragon"`           // Tetragon Helm chart (eBPF runtime security)
	ActRunner          string `yaml:"act_runner"`         // gitea/runner (act_runner) image tag for the in-cluster CI runner
	Trivy              string `yaml:"trivy"`              // Trivy CLI version fetched into the runner (image vulnerability scan)
	Cosign             string `yaml:"cosign"`             // cosign CLI version fetched into the runner (sign/attest)
	TrivyOperator      string `yaml:"trivy_operator"`      // trivy-operator Helm chart (continuous CIS compliance scanning)
	GVisor             string `yaml:"gvisor"`              // gVisor dated release (runsc sandbox runtime), e.g. "20260622.0"
}

type NetworkConfig struct {
	Interface      string `yaml:"interface"`
	ControlPlaneIP string `yaml:"controlplane_ip"`
	MetalLBRange   string `yaml:"metallb_range"`
}

type StorageConfig struct {
	NFSServer      string `yaml:"nfs_server"`
	NFSPath        string `yaml:"nfs_path"`
	DefaultDynamic bool   `yaml:"default_dynamic"` // If true, nfs-dynamic is the default StorageClass
}

type NodeConfig struct {
	Name string `yaml:"name"`
	IP   string `yaml:"ip"`
	Role string `yaml:"role"`
}

type ComponentsConfig struct {
	CNI          string `yaml:"cni"`
	LoadBalancer string `yaml:"load_balancer"`
	ServiceMesh  string `yaml:"service_mesh"`
	Monitoring   string `yaml:"monitoring"`
	Logging      string `yaml:"logging"`
	Tracing      string `yaml:"tracing"` // Options: otel-tempo, none
	Karpor       string `yaml:"karpor"`
	Keycloak     string `yaml:"keycloak"`
	VPA          string `yaml:"vpa"`          // Options: enabled, disabled
	KEDA         string `yaml:"keda"`         // Options: enabled, disabled
	ExternalDNS  string `yaml:"external_dns"` // Options: enabled, none

	// EtcdEncryption: "vault-kms" turns on API server encryption at rest backed
	// by Vault's Transit engine; "none" (or empty) leaves Secrets unencrypted in
	// etcd. Requires vault.enabled.
	EtcdEncryption string `yaml:"etcd_encryption"`

	// RuntimeSecurity: "tetragon" installs Tetragon (eBPF runtime security) for
	// process/file/network observability and in-kernel enforcement; "none" (or
	// empty) skips it. Complements the API server audit log.
	RuntimeSecurity string `yaml:"runtime_security"`

	// ArgoCD: "enabled" installs Argo CD (GitOps continuous delivery) and exposes
	// its UI through the Istio gateway; "none" (or empty) skips it.
	ArgoCD string `yaml:"argocd"`

	// Gitea: "enabled" wires the storage-node Gitea into the cluster — issues its
	// TLS certificate from the lab CA so it serves HTTPS (git + OCI registry) and
	// trusts that cert on the nodes; "none" (or empty) leaves Gitea on plain HTTP.
	// The Gitea binary itself is always provisioned on the storage node by Vagrant.
	Gitea string `yaml:"gitea"`

	// CICDRunner: "enabled" deploys the in-cluster Gitea Actions runner
	// (act_runner) that builds images with Kaniko and pushes them to the Gitea
	// registry; "none" (or empty) skips it. Requires gitea: "enabled".
	CICDRunner string `yaml:"cicd_runner"`

	// CISScanner: "trivy-operator" installs the trivy-operator, which runs the
	// CIS Kubernetes Benchmark continuously (ClusterComplianceReport) and exports
	// the pass/fail counts to Prometheus for the lab dashboard; "none" (or empty)
	// skips it. Independent of the kube-bench one-shot audit.
	CISScanner string `yaml:"cis_scanner"`

	// Sandbox: "gvisor" installs the gVisor (runsc) sandbox runtime on every node
	// and creates a RuntimeClass named "gvisor"; workloads opt in with
	// runtimeClassName: gvisor to run inside a userspace kernel sandbox (defense
	// against container escape, tenant isolation practice). Uses the systrap
	// platform, so no nested KVM is required. "none" (or empty) skips it. Pods that
	// do not request the RuntimeClass keep running under the default runc runtime.
	Sandbox string `yaml:"sandbox"`
}

type KarporAIConfig struct {
	Enabled   bool   `yaml:"enabled"`
	Backend   string `yaml:"backend"`
	AuthToken string `yaml:"auth_token"`
	BaseURL   string `yaml:"base_url"`
	Model     string `yaml:"model"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}

	// Secrets may be supplied via environment so real values never need to live in
	// the tracked config.yaml (which carries only empty placeholders). Env wins.
	applyEnvSecrets(&cfg)

	// Node IPs in `nodes:` are the single source of truth. Derive the control
	// plane IP from the controlplane node when network.controlplane_ip is unset,
	// so the address is not duplicated in config.yaml.
	if cfg.Network.ControlPlaneIP == "" {
		if cp := cfg.ControlPlaneNode(); cp != nil {
			cfg.Network.ControlPlaneIP = cp.IP
		}
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}

	return &cfg, nil
}

// applyEnvSecrets overrides secret-bearing fields from the environment so real
// secrets never have to be written into the tracked config.yaml. An empty env
// var leaves the configured (or placeholder) value untouched.
func applyEnvSecrets(cfg *Config) {
	if v := os.Getenv("K8S_PROV_VAULT_TOKEN"); v != "" {
		cfg.Vault.Token = v
	}
	if v := os.Getenv("VAULT_CACERT"); v != "" {
		cfg.Vault.CACert = v
	}
	if v := os.Getenv("K8S_PROV_SSH_PASSWORD"); v != "" {
		cfg.Provisioning.SSHPassword = v
	}
	if v := os.Getenv("OLLAMA_API_KEY"); v != "" {
		cfg.Ollama.APIKey = v
	}
	if v := os.Getenv("KARPOR_AUTH_TOKEN"); v != "" {
		cfg.KarporAI.AuthToken = v
	}
}

// validateLabDNS checks the lab domain, the timezone and the lab DNS host.
func (c *Config) validateLabDNS() []string {
	var errors []string
	// The timezone is passed to timedatectl and Grafana: accept IANA names only.
	if c.Cluster.Timezone != "" && !ianaTimezone.MatchString(c.Cluster.Timezone) {
		errors = append(errors, fmt.Sprintf("cluster.timezone '%s' is not an IANA timezone name (e.g. America/Sao_Paulo)", c.Cluster.Timezone))
	}
	// The domain ends up in certificates, Istio Gateways and the Keycloak issuer
	// URL, so reject anything that is not a plain DNS name.
	if c.DNS.Domain != "" && !isValidDomain(c.DNS.Domain) {
		errors = append(errors, fmt.Sprintf("dns.domain '%s' is not a valid domain name", c.DNS.Domain))
	}
	if c.Components.ExternalDNS == "enabled" && c.StorageIP() == "" {
		errors = append(errors, "components.external_dns is enabled but no storage node with an ip hosts the lab DNS")
	}
	return errors
}

// Validate checks all required fields and formats
func (c *Config) Validate() error {
	var errors []string

	// Cluster validation
	if c.Cluster.Name == "" {
		errors = append(errors, "cluster.name is required")
	}
	if c.Cluster.PodCIDR == "" {
		errors = append(errors, "cluster.pod_cidr is required")
	} else if !isValidCIDR(c.Cluster.PodCIDR) {
		errors = append(errors, fmt.Sprintf("cluster.pod_cidr '%s' is not a valid CIDR", c.Cluster.PodCIDR))
	}
	if c.Cluster.ServiceCIDR == "" {
		errors = append(errors, "cluster.service_cidr is required")
	} else if !isValidCIDR(c.Cluster.ServiceCIDR) {
		errors = append(errors, fmt.Sprintf("cluster.service_cidr '%s' is not a valid CIDR", c.Cluster.ServiceCIDR))
	}

	// Versions validation
	if c.Versions.Kubernetes == "" {
		errors = append(errors, "versions.kubernetes is required")
	}
	if c.Versions.CriO == "" {
		errors = append(errors, "versions.crio is required")
	}

	// Network validation
	if c.Network.Interface == "" {
		errors = append(errors, "network.interface is required")
	}
	if c.Network.ControlPlaneIP == "" {
		errors = append(errors, "network.controlplane_ip is required")
	} else if !isValidIP(c.Network.ControlPlaneIP) {
		errors = append(errors, fmt.Sprintf("network.controlplane_ip '%s' is not a valid IP address", c.Network.ControlPlaneIP))
	}
	if c.Network.MetalLBRange != "" {
		if err := validateIPRange(c.Network.MetalLBRange); err != nil {
			errors = append(errors, fmt.Sprintf("network.metallb_range: %v", err))
		}
	}

	// Storage validation
	if c.Storage.NFSPath == "" {
		errors = append(errors, "storage.nfs_path is required")
	}

	// Vault validation: when enabled, an address must be resolvable (explicit
	// vault.addr, or a storage node with an ip to derive it from).
	if c.Vault.Enabled && c.VaultAddress() == "" {
		errors = append(errors, "vault.enabled is true but no address could be resolved (set vault.addr or define a storage node with an ip)")
	}

	// etcd encryption at rest is backed by Vault's KMS, so Vault must be enabled.
	if c.EtcdEncryptionEnabled() && !c.Vault.Enabled {
		errors = append(errors, "components.etcd_encryption is \"vault-kms\" but vault.enabled is false (the KMS key lives in Vault)")
	}

	// The gVisor runtime is pinned to a dated release downloaded onto the nodes.
	if c.GVisorEnabled() && c.Versions.GVisor == "" {
		errors = append(errors, "components.sandbox is \"gvisor\" but versions.gvisor is empty (pin a dated release, e.g. \"20260622.0\")")
	}

	errors = append(errors, c.validateLabDNS()...)

	// Provisioning validation
	if err := validateSSHPassword(c.Provisioning.SSHPassword); err != nil {
		errors = append(errors, fmt.Sprintf("provisioning.ssh_password: %v", err))
	}

	// Nodes validation
	errors = append(errors, validateNodes(c.Nodes)...)

	if !hasControlPlaneNode(c.Nodes) {
		errors = append(errors, "at least one node with role 'controlplane' is required")
	}

	// Component toggles are matched by string equality at use sites, so a typo
	// (e.g. "prometheus_stack") silently skips the component instead of erroring.
	// Validate against the documented option sets. Empty = explicitly unset/skip.
	enumChecks := []struct {
		name    string
		value   string
		allowed []string
	}{
		{"components.service_mesh", c.Components.ServiceMesh, []string{"istio", "none"}},
		{"components.monitoring", c.Components.Monitoring, []string{"prometheus-stack", "none"}},
		{"components.logging", c.Components.Logging, []string{"loki", "none"}},
		{"components.tracing", c.Components.Tracing, []string{"otel-tempo", "none"}},
		{"components.karpor", c.Components.Karpor, []string{"enabled", "disabled", "none"}},
		{"components.keycloak", c.Components.Keycloak, []string{"enabled", "disabled", "none"}},
		{"components.vpa", c.Components.VPA, []string{"enabled", "disabled", "none"}},
		{"components.keda", c.Components.KEDA, []string{"enabled", "disabled", "none"}},
		{"components.external_dns", c.Components.ExternalDNS, []string{"enabled", "disabled", "none"}},
		{"components.sandbox", c.Components.Sandbox, []string{"gvisor", "none"}},
	}
	for _, e := range enumChecks {
		if e.value == "" {
			continue
		}
		if !slices.Contains(e.allowed, e.value) {
			errors = append(errors, fmt.Sprintf("%s '%s' is invalid (allowed: %s)",
				e.name, e.value, strings.Join(e.allowed, ", ")))
		}
	}

	if len(errors) > 0 {
		return fmt.Errorf("%s", strings.Join(errors, "; "))
	}

	return nil
}

// validateNodes checks each node's name, role and (when set) IP format.
func validateNodes(nodes []NodeConfig) []string {
	var errs []string
	if len(nodes) == 0 {
		errs = append(errs, "at least one node must be defined")
	}
	validRoles := map[string]bool{"storage": true, "controlplane": true, "worker": true}
	for i, node := range nodes {
		if node.Name == "" {
			errs = append(errs, fmt.Sprintf("nodes[%d].name is required", i))
		}
		if node.Role == "" {
			errs = append(errs, fmt.Sprintf("nodes[%d].role is required", i))
		} else if !validRoles[node.Role] {
			errs = append(errs, fmt.Sprintf("nodes[%d].role '%s' is invalid (must be: storage, controlplane, or worker)", i, node.Role))
		}
		if node.IP != "" && !isValidIP(node.IP) {
			errs = append(errs, fmt.Sprintf("nodes[%d].ip '%s' is not a valid IP address", i, node.IP))
		}
	}
	return errs
}

func hasControlPlaneNode(nodes []NodeConfig) bool {
	for _, node := range nodes {
		if node.Role == "controlplane" {
			return true
		}
	}
	return false
}

// validateSSHPassword rejects shell-dangerous characters in the SSH password.
// The password is interpolated into `sshpass -p '<pw>'` and handed to `sh -c`
// (internal/installer/vault.go), so a single quote breaks out of the quoting and
// allows command injection; the other characters are rejected as defense in depth
// and because they also defeat the credential scrubbing applied to log output.
// Empty is allowed (key-based auth, or the Vagrant default, is used instead).
func validateSSHPassword(pw string) error {
	if strings.ContainsAny(pw, "'`$;\n\r") {
		return fmt.Errorf("must not contain any of ' ` $ ; or newlines " +
			"(use ssh_key_path for credentials with special characters)")
	}
	return nil
}

// isValidIP checks if the string is a valid IPv4 or IPv6 address
// isValidDomain accepts lowercase DNS names with at least two labels
// (e.g. lab.internal), each 1-63 chars of [a-z0-9-] not starting/ending with '-'.
func isValidDomain(d string) bool {
	labels := strings.Split(d, ".")
	if len(d) > 253 || len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, r := range l {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

func isValidIP(ip string) bool {
	return net.ParseIP(ip) != nil
}

// isValidCIDR checks if the string is a valid CIDR notation
func isValidCIDR(cidr string) bool {
	_, _, err := net.ParseCIDR(cidr)
	return err == nil
}

// validateIPRange validates a MetalLB IP range format (e.g., "192.168.56.200-192.168.56.250")
func validateIPRange(ipRange string) error {
	parts := strings.Split(ipRange, "-")
	if len(parts) != 2 {
		return fmt.Errorf("'%s' must be in format 'startIP-endIP'", ipRange)
	}

	startIP := net.ParseIP(strings.TrimSpace(parts[0]))
	endIP := net.ParseIP(strings.TrimSpace(parts[1]))

	if startIP == nil {
		return fmt.Errorf("start IP '%s' is invalid", parts[0])
	}
	if endIP == nil {
		return fmt.Errorf("end IP '%s' is invalid", parts[1])
	}

	// Check that both are the same IP version
	startV4 := startIP.To4()
	endV4 := endIP.To4()
	if (startV4 == nil) != (endV4 == nil) {
		return fmt.Errorf("start and end IPs must be the same version (IPv4 or IPv6)")
	}

	return nil
}

func (c *Config) ControlPlaneNode() *NodeConfig {
	for _, node := range c.Nodes {
		if node.Role == "controlplane" {
			return &node
		}
	}
	return nil
}

func (c *Config) StorageNode() *NodeConfig {
	for _, node := range c.Nodes {
		if node.Role == "storage" {
			return &node
		}
	}
	return nil
}

// StorageIP returns the storage node IP from config (nodes:), or "" if no
// storage node is defined. No hardcoded fallback — node IPs are authoritative.
func (c *Config) StorageIP() string {
	if n := c.StorageNode(); n != nil {
		return n.IP
	}
	return ""
}

// VaultAddress returns the configured Vault address. vault.addr (which also acts
// as the Vault enable switch, see VaultConfig.Enabled) takes precedence; when
// unset it is derived from the storage node IP so no address is hardcoded in Go.
func (c *Config) VaultAddress() string {
	if c.Vault.Addr != "" {
		return c.Vault.Addr
	}
	if ip := c.StorageIP(); ip != "" {
		return fmt.Sprintf("https://%s:8200", ip)
	}
	return ""
}

// VaultCACert returns the path of the CA bundle used to verify Vault's TLS
// certificate: vault.ca_cert (or the VAULT_CACERT env var), else the default.
func (c *Config) VaultCACert() string {
	if c.Vault.CACert != "" {
		return c.Vault.CACert
	}
	return DefaultVaultCACert
}

// EtcdEncryptionEnabled reports whether API server encryption at rest, backed by
// Vault's KMS, should be configured.
func (c *Config) EtcdEncryptionEnabled() bool {
	return c.Components.EtcdEncryption == "vault-kms"
}

// TetragonEnabled reports whether Tetragon runtime security should be installed.
func (c *Config) TetragonEnabled() bool {
	return c.Components.RuntimeSecurity == "tetragon"
}

// TrivyOperatorEnabled reports whether the trivy-operator (continuous CIS
// compliance scanning) should be installed.
func (c *Config) TrivyOperatorEnabled() bool {
	return c.Components.CISScanner == "trivy-operator"
}

// GVisorEnabled reports whether the gVisor (runsc) sandbox runtime should be
// installed on the nodes and exposed as the "gvisor" RuntimeClass.
func (c *Config) GVisorEnabled() bool {
	return c.Components.Sandbox == "gvisor"
}

// EtcdBackupEnabled reports whether the control-plane etcd snapshot timer should
// be installed. It needs a storage node (which runs the SeaweedFS S3 target) and
// Vault (which holds the S3 credentials).
func (c *Config) EtcdBackupEnabled() bool {
	return c.Backup.Etcd.Enabled && c.StorageIP() != "" && c.Vault.Enabled
}

// BackupS3Port returns the SeaweedFS S3 API port, defaulting to 8333.
func (c *Config) BackupS3Port() int {
	if c.Backup.S3Port != 0 {
		return c.Backup.S3Port
	}
	return 8333
}

// BackupS3Endpoint derives the S3 endpoint from the storage node IP and port.
func (c *Config) BackupS3Endpoint() string {
	if ip := c.StorageIP(); ip != "" {
		return fmt.Sprintf("http://%s:%d", ip, c.BackupS3Port())
	}
	return ""
}

// BackupEtcdBucket returns the bucket for etcd snapshots (default etcd-backups).
func (c *Config) BackupEtcdBucket() string {
	if c.Backup.Buckets.Etcd != "" {
		return c.Backup.Buckets.Etcd
	}
	return "etcd-backups"
}

// BackupVaultBucket returns the bucket for Vault snapshots (default vault-backups).
func (c *Config) BackupVaultBucket() string {
	if c.Backup.Buckets.Vault != "" {
		return c.Backup.Buckets.Vault
	}
	return "vault-backups"
}

// BackupVeleroBucket returns the bucket for Velero backups (default velero).
func (c *Config) BackupVeleroBucket() string {
	if c.Backup.Buckets.Velero != "" {
		return c.Backup.Buckets.Velero
	}
	return "velero"
}

// EtcdBackupSchedule returns the systemd OnCalendar expression (default daily 02:00).
func (c *Config) EtcdBackupSchedule() string {
	if c.Backup.Etcd.Schedule != "" {
		return c.Backup.Etcd.Schedule
	}
	return "*-*-* 02:00:00"
}

// EtcdBackupRetentionDays returns how many days of snapshots to keep (default 7).
func (c *Config) EtcdBackupRetentionDays() int {
	if c.Backup.Etcd.RetentionDays > 0 {
		return c.Backup.Etcd.RetentionDays
	}
	return 7
}

// VaultBackupEnabled reports whether the control-plane Vault snapshot timer should
// be installed. Like the etcd backup it needs the storage node (which both hosts
// Vault and runs the SeaweedFS S3 target) and Vault itself.
func (c *Config) VaultBackupEnabled() bool {
	return c.Backup.Vault.Enabled && c.StorageIP() != "" && c.Vault.Enabled
}

// VaultBackupSchedule returns the systemd OnCalendar expression (default daily
// 02:30 — offset from the etcd timer so the two do not hit the storage node at once).
func (c *Config) VaultBackupSchedule() string {
	if c.Backup.Vault.Schedule != "" {
		return c.Backup.Vault.Schedule
	}
	return "*-*-* 02:30:00"
}

// VaultBackupRetentionDays returns how many days of Vault snapshots to keep (default 7).
func (c *Config) VaultBackupRetentionDays() int {
	if c.Backup.Vault.RetentionDays > 0 {
		return c.Backup.Vault.RetentionDays
	}
	return 7
}

// VeleroEnabled reports whether Velero should be installed. Like the etcd backup
// it needs the storage node (SeaweedFS S3 target) and Vault (S3 credentials).
func (c *Config) VeleroEnabled() bool {
	return c.Backup.Velero.Enabled && c.StorageIP() != "" && c.Vault.Enabled
}

// BackupVeleroSchedule returns the Velero backup cron (default daily 03:00).
func (c *Config) BackupVeleroSchedule() string {
	if c.Backup.Velero.Schedule != "" {
		return c.Backup.Velero.Schedule
	}
	return "0 3 * * *"
}

// BackupVeleroTTL returns how long each Velero backup is kept (default 168h = 7d).
func (c *Config) BackupVeleroTTL() string {
	if c.Backup.Velero.TTL != "" {
		return c.Backup.Velero.TTL
	}
	return "168h0m0s"
}

// Domain returns the lab base domain (dns.domain, else DefaultDomain).
func (c *Config) Domain() string {
	if c.DNS.Domain != "" {
		return c.DNS.Domain
	}
	return DefaultDomain
}

// ianaTimezone matches IANA zone names such as UTC, America/Sao_Paulo or
// America/Argentina/Buenos_Aires.
var ianaTimezone = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+){0,2}$`)

// Timezone returns the lab timezone (cluster.timezone, else UTC).
func (c *Config) Timezone() string {
	if c.Cluster.Timezone != "" {
		return c.Cluster.Timezone
	}
	return "UTC"
}

// Host returns the lab FQDN for a service, e.g. Host("grafana") → grafana.lab.internal.
func (c *Config) Host(name string) string {
	return name + "." + c.Domain()
}

// ExternalDNSEnabled reports whether ExternalDNS publishes the lab hostnames.
func (c *Config) ExternalDNSEnabled() bool {
	return c.Components.ExternalDNS == "enabled"
}

// ArgoCDEnabled reports whether Argo CD (GitOps CD) should be installed.
func (c *Config) ArgoCDEnabled() bool {
	return c.Components.ArgoCD == "enabled"
}

// GiteaEnabled reports whether the storage-node Gitea should be wired into the
// cluster: issued a lab-CA TLS certificate (HTTPS for git + the OCI registry)
// and trusted on the nodes. The Gitea binary is always provisioned by Vagrant.
func (c *Config) GiteaEnabled() bool {
	return c.Components.Gitea == "enabled"
}

// KeycloakEnabled reports whether the Keycloak OIDC provider is deployed, which
// gates single sign-on wiring for the lab UIs (Grafana, ArgoCD, Gitea, …).
func (c *Config) KeycloakEnabled() bool {
	return c.Components.Keycloak == "enabled"
}

// CICDRunnerEnabled reports whether the in-cluster Gitea Actions runner
// (act_runner + Kaniko) should be deployed.
func (c *Config) CICDRunnerEnabled() bool {
	return c.Components.CICDRunner == "enabled"
}

func (c *Config) Workers() []NodeConfig {
	var workers []NodeConfig
	for _, node := range c.Nodes {
		if node.Role == "worker" {
			workers = append(workers, node)
		}
	}
	return workers
}
