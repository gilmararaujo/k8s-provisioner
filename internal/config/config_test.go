package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoad_DerivesIPsFromNodes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := `cluster: {name: t, pod_cidr: "10.244.0.0/16", service_cidr: "10.96.0.0/12"}
versions: {kubernetes: "1.32", crio: "v1.32"}
network: {interface: eth1}
storage: {nfs_path: /exports}
nodes:
  - {name: cp, ip: "192.168.56.10", role: controlplane}
  - {name: st, ip: "192.168.56.20", role: storage}
vault: {enabled: true, addr: ""}
`
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))

	cfg, err := Load(path)
	require.NoError(t, err)

	// controlplane_ip is unset in the file → derived from the controlplane node.
	assert.Equal(t, "192.168.56.10", cfg.Network.ControlPlaneIP)
	// storage IP comes from the storage node, no hardcoded fallback.
	assert.Equal(t, "192.168.56.20", cfg.StorageIP())
	// vault.addr unset but enabled → derived from the storage node IP.
	assert.Equal(t, "https://192.168.56.20:8200", cfg.VaultAddress())
}

func TestValidate_VaultEnabledWithoutResolvableAddress(t *testing.T) {
	cfg := &Config{
		Cluster:  ClusterConfig{Name: "t", PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes:    []NodeConfig{{Name: "cp", Role: "controlplane"}}, // no storage node, no ip
		Vault:    VaultConfig{Enabled: true},                       // enabled but addr empty
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "vault.enabled")
}

func TestValidateSSHPassword(t *testing.T) {
	assert.NoError(t, validateSSHPassword(""))
	assert.NoError(t, validateSSHPassword("vagrant"))
	assert.NoError(t, validateSSHPassword("S3cr3t-Pass_word.123"))

	assert.Error(t, validateSSHPassword("x'; touch /tmp/pwned; echo '"))
	assert.Error(t, validateSSHPassword("with'quote"))
	assert.Error(t, validateSSHPassword("with`backtick"))
	assert.Error(t, validateSSHPassword("with$var"))
	assert.Error(t, validateSSHPassword("with;semicolon"))
	assert.Error(t, validateSSHPassword("with\nnewline"))
}

func TestValidate_RejectsDangerousSSHPassword(t *testing.T) {
	cfg := &Config{
		Cluster:      ClusterConfig{Name: "t", PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		Versions:     VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:      NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:      StorageConfig{NFSPath: "/exports"},
		Nodes:        []NodeConfig{{Name: "cp", Role: "controlplane", IP: "192.168.56.10"}},
		Provisioning: ProvisioningConfig{SSHPassword: "x'; rm -rf / #"},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "provisioning.ssh_password")
}

func TestApplyEnvSecrets(t *testing.T) {
	t.Setenv("K8S_PROV_VAULT_TOKEN", "tok-from-env")
	t.Setenv("OLLAMA_API_KEY", "key-from-env")

	cfg := &Config{}
	applyEnvSecrets(cfg)
	assert.Equal(t, "tok-from-env", cfg.Vault.Token, "env must override Vault token")
	assert.Equal(t, "key-from-env", cfg.Ollama.APIKey, "env must override Ollama key")

	// An unset env var must leave the existing value untouched.
	cfg2 := &Config{Provisioning: ProvisioningConfig{SSHPassword: "keep-me"}}
	applyEnvSecrets(cfg2)
	assert.Equal(t, "keep-me", cfg2.Provisioning.SSHPassword, "unset env must not clear value")
}

func TestLoad_ValidFile(t *testing.T) {
	cfg, err := Load("../../testdata/config_valid.yaml")

	require.NoError(t, err, "Load should not return error for valid file")
	require.NotNil(t, cfg, "Config should not be nil")

	// Verify cluster config
	assert.Equal(t, "test-cluster", cfg.Cluster.Name)
	assert.Equal(t, "10.244.0.0/16", cfg.Cluster.PodCIDR)
	assert.Equal(t, "10.96.0.0/12", cfg.Cluster.ServiceCIDR)

	// Verify versions
	assert.Equal(t, "v1.31.0", cfg.Versions.Kubernetes)
	assert.Equal(t, "v1.31.0", cfg.Versions.CriO)
	assert.Equal(t, "v3.28.0", cfg.Versions.Calico)

	// Verify network
	assert.Equal(t, "eth0", cfg.Network.Interface)
	assert.Equal(t, "192.168.56.10", cfg.Network.ControlPlaneIP)

	// Verify nodes count
	assert.Len(t, cfg.Nodes, 3, "Should have 3 nodes")

	// Verify components
	assert.Equal(t, "calico", cfg.Components.CNI)
	assert.Equal(t, "metallb", cfg.Components.LoadBalancer)
	assert.Equal(t, "istio", cfg.Components.ServiceMesh)
}

func TestLoad_InvalidFile(t *testing.T) {
	cfg, err := Load("../../testdata/config_invalid.yaml")

	assert.Error(t, err, "Load should return error for invalid YAML")
	assert.Nil(t, cfg, "Config should be nil on error")
}

func TestLoad_FileNotFound(t *testing.T) {
	cfg, err := Load("../../testdata/nonexistent.yaml")

	assert.Error(t, err, "Load should return error for nonexistent file")
	assert.Nil(t, cfg, "Config should be nil on error")
}

func TestControlPlaneNode_Found(t *testing.T) {
	cfg := &Config{
		Nodes: []NodeConfig{
			{Name: "worker01", IP: "192.168.1.11", Role: "worker"},
			{Name: "master01", IP: "192.168.1.10", Role: "controlplane"},
			{Name: "worker02", IP: "192.168.1.12", Role: "worker"},
		},
	}

	cp := cfg.ControlPlaneNode()

	require.NotNil(t, cp, "ControlPlaneNode should return a node")
	assert.Equal(t, "master01", cp.Name)
	assert.Equal(t, "192.168.1.10", cp.IP)
	assert.Equal(t, "controlplane", cp.Role)
}

func TestControlPlaneNode_NotFound(t *testing.T) {
	cfg := &Config{
		Nodes: []NodeConfig{
			{Name: "worker01", IP: "192.168.1.11", Role: "worker"},
			{Name: "worker02", IP: "192.168.1.12", Role: "worker"},
		},
	}

	cp := cfg.ControlPlaneNode()

	assert.Nil(t, cp, "ControlPlaneNode should return nil when no controlplane exists")
}

func TestWorkers_Multiple(t *testing.T) {
	cfg := &Config{
		Nodes: []NodeConfig{
			{Name: "master01", IP: "192.168.1.10", Role: "controlplane"},
			{Name: "worker01", IP: "192.168.1.11", Role: "worker"},
			{Name: "worker02", IP: "192.168.1.12", Role: "worker"},
			{Name: "worker03", IP: "192.168.1.13", Role: "worker"},
		},
	}

	workers := cfg.Workers()

	assert.Len(t, workers, 3, "Should return 3 workers")

	workerNames := make([]string, len(workers))
	for i, w := range workers {
		workerNames[i] = w.Name
		assert.Equal(t, "worker", w.Role)
	}
	assert.Contains(t, workerNames, "worker01")
	assert.Contains(t, workerNames, "worker02")
	assert.Contains(t, workerNames, "worker03")
}

func TestWorkers_Empty(t *testing.T) {
	cfg := &Config{
		Nodes: []NodeConfig{
			{Name: "master01", IP: "192.168.1.10", Role: "controlplane"},
		},
	}

	workers := cfg.Workers()

	assert.Empty(t, workers, "Should return empty slice when no workers")
}

func TestWorkers_NoNodes(t *testing.T) {
	cfg := &Config{
		Nodes: []NodeConfig{},
	}

	workers := cfg.Workers()

	assert.Empty(t, workers, "Should return empty slice when no nodes")
}

// Validation tests

func TestValidate_ValidConfig(t *testing.T) {
	cfg := &Config{
		Cluster: ClusterConfig{
			Name:        "test-cluster",
			PodCIDR:     "10.244.0.0/16",
			ServiceCIDR: "10.96.0.0/12",
		},
		Versions: VersionsConfig{
			Kubernetes: "1.32",
			CriO:       "v1.32",
		},
		Network: NetworkConfig{
			Interface:      "eth1",
			ControlPlaneIP: "192.168.56.10",
			MetalLBRange:   "192.168.56.200-192.168.56.250",
		},
		Storage: StorageConfig{
			NFSServer: "storage",
			NFSPath:   "/exports/k8s-volumes",
		},
		Nodes: []NodeConfig{
			{Name: "controlplane", Role: "controlplane"},
			{Name: "worker01", Role: "worker"},
		},
	}

	err := cfg.Validate()
	assert.NoError(t, err)
}

func TestValidate_ValidComponentEnums(t *testing.T) {
	cfg := &Config{
		Cluster:  ClusterConfig{Name: "t", PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes:    []NodeConfig{{Name: "cp", Role: "controlplane"}},
		Components: ComponentsConfig{
			ServiceMesh: "istio", Monitoring: "prometheus-stack", Logging: "loki",
			Tracing: "otel-tempo", Karpor: "none", Keycloak: "enabled",
			VPA: "enabled", KEDA: "none",
		},
	}

	assert.NoError(t, cfg.Validate())
}

func TestValidate_InvalidComponentEnum(t *testing.T) {
	cfg := &Config{
		Cluster:    ClusterConfig{Name: "t", PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		Versions:   VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:    NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:    StorageConfig{NFSPath: "/exports"},
		Nodes:      []NodeConfig{{Name: "cp", Role: "controlplane"}},
		Components: ComponentsConfig{Monitoring: "prometheus_stack"}, // typo: underscore
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "components.monitoring 'prometheus_stack' is invalid")
}

func TestValidate_MissingClusterName(t *testing.T) {
	cfg := &Config{
		Cluster: ClusterConfig{
			PodCIDR:     "10.244.0.0/16",
			ServiceCIDR: "10.96.0.0/12",
		},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes:    []NodeConfig{{Name: "cp", Role: "controlplane"}},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cluster.name is required")
}

func TestValidate_InvalidPodCIDR(t *testing.T) {
	cfg := &Config{
		Cluster: ClusterConfig{
			Name:        "test",
			PodCIDR:     "invalid-cidr",
			ServiceCIDR: "10.96.0.0/12",
		},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes:    []NodeConfig{{Name: "cp", Role: "controlplane"}},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "pod_cidr")
	assert.Contains(t, err.Error(), "not a valid CIDR")
}

func TestValidate_InvalidControlPlaneIP(t *testing.T) {
	cfg := &Config{
		Cluster: ClusterConfig{
			Name:        "test",
			PodCIDR:     "10.244.0.0/16",
			ServiceCIDR: "10.96.0.0/12",
		},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "not-an-ip"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes:    []NodeConfig{{Name: "cp", Role: "controlplane"}},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "controlplane_ip")
	assert.Contains(t, err.Error(), "not a valid IP")
}

func TestValidate_InvalidMetalLBRange(t *testing.T) {
	cfg := &Config{
		Cluster: ClusterConfig{
			Name:        "test",
			PodCIDR:     "10.244.0.0/16",
			ServiceCIDR: "10.96.0.0/12",
		},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network: NetworkConfig{
			Interface:      "eth1",
			ControlPlaneIP: "192.168.56.10",
			MetalLBRange:   "invalid-range",
		},
		Storage: StorageConfig{NFSPath: "/exports"},
		Nodes:   []NodeConfig{{Name: "cp", Role: "controlplane"}},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "metallb_range")
}

func TestValidate_NoControlPlane(t *testing.T) {
	cfg := &Config{
		Cluster: ClusterConfig{
			Name:        "test",
			PodCIDR:     "10.244.0.0/16",
			ServiceCIDR: "10.96.0.0/12",
		},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes:    []NodeConfig{{Name: "worker01", Role: "worker"}},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "controlplane")
}

func TestValidate_InvalidNodeRole(t *testing.T) {
	cfg := &Config{
		Cluster: ClusterConfig{
			Name:        "test",
			PodCIDR:     "10.244.0.0/16",
			ServiceCIDR: "10.96.0.0/12",
		},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes: []NodeConfig{
			{Name: "cp", Role: "controlplane"},
			{Name: "node", Role: "invalid-role"},
		},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid-role")
	assert.Contains(t, err.Error(), "invalid")
}

func TestValidate_InvalidNodeIP(t *testing.T) {
	cfg := &Config{
		Cluster: ClusterConfig{
			Name:        "test",
			PodCIDR:     "10.244.0.0/16",
			ServiceCIDR: "10.96.0.0/12",
		},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes: []NodeConfig{
			{Name: "cp", IP: "bad-ip", Role: "controlplane"},
		},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "nodes[0].ip")
	assert.Contains(t, err.Error(), "not a valid IP")
}

func TestValidate_MultipleErrors(t *testing.T) {
	cfg := &Config{
		Cluster:  ClusterConfig{}, // missing all fields
		Versions: VersionsConfig{},
		Network:  NetworkConfig{},
		Storage:  StorageConfig{},
		Nodes:    []NodeConfig{},
	}

	err := cfg.Validate()
	assert.Error(t, err)
	// Should contain multiple errors
	assert.Contains(t, err.Error(), "cluster.name")
	assert.Contains(t, err.Error(), "versions.kubernetes")
	assert.Contains(t, err.Error(), "network.interface")
}

// Helper function tests

func TestIsValidIP(t *testing.T) {
	tests := []struct {
		ip    string
		valid bool
	}{
		{"192.168.56.10", true},
		{"10.0.0.1", true},
		{"255.255.255.255", true},
		{"0.0.0.0", true},
		{"::1", true},         // IPv6 localhost
		{"2001:db8::1", true}, // IPv6
		{"invalid", false},
		{"192.168.56", false},
		{"192.168.56.256", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.ip, func(t *testing.T) {
			result := isValidIP(tt.ip)
			assert.Equal(t, tt.valid, result, "IP: %s", tt.ip)
		})
	}
}

func TestIsValidCIDR(t *testing.T) {
	tests := []struct {
		cidr  string
		valid bool
	}{
		{"10.244.0.0/16", true},
		{"192.168.0.0/24", true},
		{"10.0.0.0/8", true},
		{"0.0.0.0/0", true},
		{"2001:db8::/32", true}, // IPv6 CIDR
		{"invalid", false},
		{"192.168.56.10", false}, // IP without mask
		{"192.168.56.0/33", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.cidr, func(t *testing.T) {
			result := isValidCIDR(tt.cidr)
			assert.Equal(t, tt.valid, result, "CIDR: %s", tt.cidr)
		})
	}
}

func TestValidateIPRange(t *testing.T) {
	tests := []struct {
		name    string
		ipRange string
		wantErr bool
	}{
		{"valid range", "192.168.56.200-192.168.56.250", false},
		{"single IP range", "10.0.0.1-10.0.0.1", false},
		{"missing dash", "192.168.56.200", true},
		{"invalid start IP", "invalid-192.168.56.250", true},
		{"invalid end IP", "192.168.56.200-invalid", true},
		{"empty string", "", true},
		{"too many dashes", "192.168.56.200-192.168.56.250-extra", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateIPRange(tt.ipRange)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestVaultCACert_DefaultAndOverrides(t *testing.T) {
	cfg := &Config{}
	assert.Equal(t, DefaultVaultCACert, cfg.VaultCACert(), "empty ca_cert falls back to the default path")

	cfg.Vault.CACert = "/custom/ca.crt"
	assert.Equal(t, "/custom/ca.crt", cfg.VaultCACert())

	t.Setenv("VAULT_CACERT", "/from/env.crt")
	applyEnvSecrets(cfg)
	assert.Equal(t, "/from/env.crt", cfg.VaultCACert(), "VAULT_CACERT overrides config")
}

func TestDomainAndHost(t *testing.T) {
	cfg := &Config{}
	assert.Equal(t, DefaultDomain, cfg.Domain(), "empty dns.domain falls back to the default")
	assert.Equal(t, "grafana.lab.internal", cfg.Host("grafana"))

	cfg.DNS.Domain = "k8s.example.test"
	assert.Equal(t, "keycloak.k8s.example.test", cfg.Host("keycloak"))
}

func TestIsValidDomain(t *testing.T) {
	for _, d := range []string{"lab.internal", "k8s-lab.example.test", "a.b"} {
		assert.True(t, isValidDomain(d), d)
	}
	for _, d := range []string{"internal", "Lab.Internal", "-lab.internal", "lab..internal", "lab.internal.", "lab internal", "lab.internal'; rm"} {
		assert.False(t, isValidDomain(d), d)
	}
}

func dnsTestConfig() *Config {
	return &Config{
		Cluster:  ClusterConfig{Name: "t", PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		Versions: VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:  NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:  StorageConfig{NFSPath: "/exports"},
		Nodes: []NodeConfig{
			{Name: "cp", Role: "controlplane"},
			{Name: "storage", Role: "storage", IP: "192.168.56.20"},
		},
		Components: ComponentsConfig{ExternalDNS: "enabled"},
	}
}

func TestValidate_DNS(t *testing.T) {
	cfg := dnsTestConfig()
	assert.NoError(t, cfg.Validate())

	cfg.DNS.Domain = "Not A Domain"
	assert.ErrorContains(t, cfg.Validate(), "dns.domain 'Not A Domain' is not a valid domain name")

	cfg = dnsTestConfig()
	cfg.Nodes = cfg.Nodes[:1] // no storage node to host the lab DNS
	assert.ErrorContains(t, cfg.Validate(), "components.external_dns is enabled but no storage node")
}

func TestTimezone(t *testing.T) {
	assert.Equal(t, "UTC", (&Config{}).Timezone(), "empty means UTC")

	cfg := dnsTestConfig()
	for _, tz := range []string{"America/Sao_Paulo", "UTC", "America/Argentina/Buenos_Aires", "Etc/GMT+3"} {
		cfg.Cluster.Timezone = tz
		assert.NoError(t, cfg.Validate(), tz)
	}
	for _, tz := range []string{"America/Sao Paulo", "UTC; reboot", "../etc/passwd", "$(id)"} {
		cfg.Cluster.Timezone = tz
		assert.ErrorContains(t, cfg.Validate(), "is not an IANA timezone name", tz)
	}
}

func TestEtcdEncryptionEnabled(t *testing.T) {
	assert.True(t, (&Config{Components: ComponentsConfig{EtcdEncryption: "vault-kms"}}).EtcdEncryptionEnabled())
	assert.False(t, (&Config{Components: ComponentsConfig{EtcdEncryption: "none"}}).EtcdEncryptionEnabled())
	assert.False(t, (&Config{}).EtcdEncryptionEnabled(), "empty is off")
}

func TestValidate_EtcdEncryptionRequiresVault(t *testing.T) {
	cfg := &Config{
		Cluster:    ClusterConfig{Name: "t", PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		Versions:   VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:    NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:    StorageConfig{NFSPath: "/exports"},
		Nodes:      []NodeConfig{{Name: "cp", Role: "controlplane"}},
		Vault:      VaultConfig{Enabled: false}, // KMS needs Vault
		Components: ComponentsConfig{EtcdEncryption: "vault-kms"},
	}
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "etcd_encryption")

	// With Vault enabled and resolvable, the KMS complaint is gone.
	cfg.Vault = VaultConfig{Enabled: true, Addr: "https://192.168.56.20:8200"}
	if err := cfg.Validate(); err != nil {
		assert.NotContains(t, err.Error(), "etcd_encryption")
	}
}

func TestGVisorEnabled(t *testing.T) {
	cfg := &Config{}
	assert.False(t, cfg.GVisorEnabled(), "empty sandbox is off")
	cfg.Components.Sandbox = "none"
	assert.False(t, cfg.GVisorEnabled())
	cfg.Components.Sandbox = "gvisor"
	assert.True(t, cfg.GVisorEnabled())
}

func TestValidate_SandboxGVisorRequiresVersion(t *testing.T) {
	cfg := &Config{
		Cluster:    ClusterConfig{Name: "t", PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		Versions:   VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"}, // gvisor version missing
		Network:    NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:    StorageConfig{NFSPath: "/exports"},
		Nodes:      []NodeConfig{{Name: "cp", Role: "controlplane"}},
		Components: ComponentsConfig{Sandbox: "gvisor"},
	}
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "versions.gvisor is empty")

	// Pinning a version clears the complaint.
	cfg.Versions.GVisor = "20260622.0"
	if err := cfg.Validate(); err != nil {
		assert.NotContains(t, err.Error(), "versions.gvisor")
	}
}

func TestValidate_InvalidSandboxEnum(t *testing.T) {
	cfg := &Config{
		Cluster:    ClusterConfig{Name: "t", PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		Versions:   VersionsConfig{Kubernetes: "1.32", CriO: "v1.32"},
		Network:    NetworkConfig{Interface: "eth1", ControlPlaneIP: "192.168.56.10"},
		Storage:    StorageConfig{NFSPath: "/exports"},
		Nodes:      []NodeConfig{{Name: "cp", Role: "controlplane"}},
		Components: ComponentsConfig{Sandbox: "gViSoR"}, // wrong case
	}
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "components.sandbox 'gViSoR' is invalid")
}
