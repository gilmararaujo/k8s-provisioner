package installer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/techiescamp/k8s-provisioner/internal/config"
)

// When the sandbox is off, Install is a no-op: it must not shell out to kubectl.
func TestGVisor_Install_SkipsWhenDisabled(t *testing.T) {
	sh := &fakeShell{}
	cfg := &config.Config{}
	cfg.Components.Sandbox = "none"

	require.NoError(t, NewGVisor(cfg, sh).Install())
	assert.Empty(t, sh.calls, "disabled gVisor must not run any command")
}

// When enabled, Install applies a RuntimeClass named gvisor whose handler is the
// CRI-O runtime registered per node (runsc).
func TestGVisor_Install_AppliesRuntimeClass(t *testing.T) {
	sh := &fakeShell{}
	cfg := &config.Config{}
	cfg.Components.Sandbox = "gvisor"

	require.NoError(t, NewGVisor(cfg, sh).Install())

	require.Len(t, sh.calls, 1, "enabled gVisor applies exactly one manifest")
	assert.Contains(t, sh.calls[0], "kubectl apply -f -")
	require.Len(t, sh.stdins, 1)
	manifest := sh.stdins[0]
	assert.Contains(t, manifest, "kind: RuntimeClass")
	assert.Contains(t, manifest, "name: gvisor")
	assert.Contains(t, manifest, "handler: runsc")
}

// The RuntimeClass manifest must be valid-looking YAML on the v1 API.
func TestGVisor_RuntimeClass_UsesStableAPI(t *testing.T) {
	assert.True(t, strings.HasPrefix(gvisorRuntimeClass, "apiVersion: node.k8s.io/v1\n"),
		"RuntimeClass must use the GA node.k8s.io/v1 API")
}
