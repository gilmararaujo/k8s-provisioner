package installer

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

	require.NoError(t, NewTrivyOperator(cfg, sh).helmInstall())

	joined := strings.Join(sh.calls, "\n")
	assert.Contains(t, joined, "helm upgrade --install trivy-operator aqua/trivy-operator")
	assert.Contains(t, joined, "-n "+trivyOperatorNamespace)
	assert.Contains(t, joined, "--version 0.38.1")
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
