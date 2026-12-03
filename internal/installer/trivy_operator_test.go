package installer

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/techiescamp/k8s-provisioner/internal/config"
)

// When the component is off, Install is a no-op: it must not shell out to Helm.
func TestTrivyOperator_Install_SkipsWhenDisabled(t *testing.T) {
	sh := &fakeShell{}
	cfg := &config.Config{}
	cfg.Components.CISScanner = "none"

	require.NoError(t, NewTrivyOperator(cfg, sh).Install())
	assert.Empty(t, sh.calls, "disabled trivy-operator must not run any command")
}

func TestTrivyOperator_HelmInstall_PinsChartAndNamespace(t *testing.T) {
	sh := &fakeShell{}
	cfg := &config.Config{}
	cfg.Components.CISScanner = "trivy-operator"
	cfg.Versions.TrivyOperator = "0.38.1"

	require.NoError(t, NewTrivyOperator(cfg, sh).helmInstall(true))

	joined := strings.Join(sh.calls, "\n")
	assert.Contains(t, joined, "helm upgrade --install trivy-operator aqua/trivy-operator")
	assert.Contains(t, joined, "-n "+trivyOperatorNamespace)
	assert.Contains(t, joined, "--version 0.38.1")
}

// The lab CA is published to the scan-job namespace from the shared cert-manager
// root, so trivy can trust the lab registry's TLS.
func TestTrivyOperator_EnsureLabCAConfigMap_PublishesRootToScanNamespace(t *testing.T) {
	sh := &fakeShell{outputs: map[string]string{"lab-ca-secret": "LAB-CA-PEM"}}
	require.NoError(t, NewTrivyOperator(&config.Config{}, sh).ensureLabCAConfigMap())

	joined := strings.Join(sh.calls, "\n")
	assert.Contains(t, joined, "kubectl get secret lab-ca-secret -n cert-manager")
	assert.Contains(t, joined, "create configmap "+trivyOperatorLabCAConfigMap+" -n "+trivyOperatorNamespace)
	assert.Equal(t, []string{"LAB-CA-PEM"}, sh.stdins, "the CA PEM is piped in, not placed on a command line")
}

// The scan-job CA mount is written to the values only when the CA is available,
// because a subPath mount of a missing ConfigMap wedges the scan pods.
func TestTrivyOperator_HelmInstall_MountsLabCAOnlyWhenAvailable(t *testing.T) {
	read := func(t *testing.T, caMounted bool) string {
		t.Helper()
		cfg := &config.Config{}
		cfg.Versions.TrivyOperator = "0.38.1"
		require.NoError(t, NewTrivyOperator(cfg, &fakeShell{}).helmInstall(caMounted))
		b, err := os.ReadFile("/tmp/trivy-operator-values.yaml")
		require.NoError(t, err)
		return string(b)
	}
	with := read(t, true)
	assert.Contains(t, with, "scanJobCustomVolumesMount")
	assert.Contains(t, with, "mountPath: /etc/ssl/certs/lab-ca.crt")
	assert.Contains(t, with, "subPath: ca.crt")
	assert.Equal(t, 1, strings.Count(with, "trivyOperator:"), "the CA mount adds a single trivyOperator block")

	without := read(t, false)
	assert.NotContains(t, without, "scanJobCustomVolumes", "no CA mount without the ConfigMap")
	assert.Equal(t, 0, strings.Count(without, "trivyOperator:"), "no trivyOperator block when there is no CA mount")

	// The concurrency cap is always applied (it is why the lab VM survives the
	// scan load) and MUST sit under operator:, whose scanJobsConcurrentLimit feeds
	// the operator's OPERATOR_CONCURRENT_SCAN_JOBS_LIMIT. The same key under
	// trivyOperator: is silently ignored by the chart (that regression shipped the
	// cluster running at the default 10 and defeated the VM-crash guard).
	for _, v := range []string{with, without} {
		assert.Contains(t, v, "scanJobsConcurrentLimit: 2")
		var parsed struct {
			Operator struct {
				ScanJobsConcurrentLimit int `yaml:"scanJobsConcurrentLimit"`
			} `yaml:"operator"`
			TrivyOperator struct {
				ScanJobsConcurrentLimit int `yaml:"scanJobsConcurrentLimit"`
			} `yaml:"trivyOperator"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(v), &parsed))
		assert.Equal(t, 2, parsed.Operator.ScanJobsConcurrentLimit, "the cap must be the operator's effective limit")
		assert.Zero(t, parsed.TrivyOperator.ScanJobsConcurrentLimit, "the cap under trivyOperator is ignored by the chart")
	}
}

// The values must turn on exactly what the CIS panel needs: the compliance
// scanner, the detailed per-control metric, the ServiceMonitor, and only the
// CIS spec.
func TestTrivyOperator_Values_EnableCISComplianceMetrics(t *testing.T) {
	for _, want := range []string{
		"clusterComplianceEnabled: true",
		"metricsClusterComplianceInfo: true",
		"serviceMonitor:\n  enabled: true",
		"- k8s-cis-1.23",
	} {
		assert.Contains(t, trivyOperatorValues, want)
	}
	// The per-control info metric (the table's source) is only emitted for
	// "summary" reports; the operator's collector skips "all" reports.
	assert.Contains(t, trivyOperatorValues, "reportType: summary")
	assert.NotContains(t, trivyOperatorValues, "reportType: all")
	assert.NotContains(t, trivyOperatorValues, "k8s-nsa", "only the CIS spec is enabled, to keep the panel focused")
}

// The dashboard section must be valid Grafana JSON, chart the compliance metrics
// off the Prometheus datasource, and keep third-party product names off screen.
func TestCISComplianceSection_IsValidAndUsesComplianceMetrics(t *testing.T) {
	var d struct {
		Panels []struct {
			ID    int    `json:"id"`
			Type  string `json:"type"`
			Title string `json:"title"`
		} `json:"panels"`
	}
	require.NoError(t, json.Unmarshal(cisComplianceSection, &d))
	require.NotEmpty(t, d.Panels)
	assert.Equal(t, "row", d.Panels[0].Type, "a section starts with its row panel")

	s := string(cisComplianceSection)
	assert.Contains(t, s, "trivy_cluster_compliance", "pass/fail totals come from the cluster-compliance metric")
	assert.Contains(t, s, "trivy_compliance_info", "the failing-controls table needs the detailed metric")
	assert.Contains(t, s, `"uid": "${datasource}"`, "metric panels use the Prometheus datasource variable")

	// Lab rule: no third-party product names in anything a viewer reads.
	for _, p := range d.Panels {
		for _, banned := range []string{"Trivy", "Aqua", "trivy", "aqua"} {
			assert.NotContains(t, p.Title, banned, "panel title must stay generic")
		}
	}
}

// The image-vulnerabilities section must be valid Grafana JSON, chart the image
// CVE metric off Prometheus, and keep product names off screen.
func TestImageVulnSection_IsValidAndUsesVulnMetric(t *testing.T) {
	var d struct {
		Panels []struct {
			Type  string `json:"type"`
			Title string `json:"title"`
		} `json:"panels"`
	}
	require.NoError(t, json.Unmarshal(imageVulnSection, &d))
	require.NotEmpty(t, d.Panels)
	assert.Equal(t, "row", d.Panels[0].Type, "a section starts with its row panel")

	s := string(imageVulnSection)
	assert.Contains(t, s, "trivy_image_vulnerabilities", "panels chart the per-image CVE metric")
	assert.Contains(t, s, `severity=\"Critical\"`, "severities are title-case as the operator emits them")
	assert.Contains(t, s, `"uid": "${datasource}"`, "metric panels use the Prometheus datasource variable")

	for _, p := range d.Panels {
		for _, banned := range []string{"Trivy", "Aqua", "trivy", "aqua"} {
			assert.NotContains(t, p.Title, banned, "panel title must stay generic")
		}
	}
}
