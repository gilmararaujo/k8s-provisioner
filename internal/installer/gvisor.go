package installer

import (
	"fmt"

	"github.com/techiescamp/k8s-provisioner/internal/config"
	"github.com/techiescamp/k8s-provisioner/internal/executor"
)

// GVisor registers the cluster-wide RuntimeClass that lets workloads opt into
// the gVisor (runsc) sandbox runtime. The runsc binary and the matching CRI-O
// runtime handler ("runsc") are installed on each node by InstallCommon; this
// installer only applies the RuntimeClass object that points at that handler.
//
// Pods opt in with `runtimeClassName: gvisor`; everything else keeps running
// under the default runc runtime, so enabling this has no effect on existing
// workloads. See docs/exercises/gvisor-escape.md for the practice walkthrough.
type GVisor struct {
	config *config.Config
	exec   executor.ShellExecutor
}

func NewGVisor(cfg *config.Config, exec executor.ShellExecutor) *GVisor {
	return &GVisor{config: cfg, exec: exec}
}

func (g *GVisor) Install() error {
	if !g.config.GVisorEnabled() {
		fmt.Println("gVisor disabled (components.sandbox != gvisor); skipping RuntimeClass")
		return nil
	}
	fmt.Println("Registering the gvisor RuntimeClass (handler: runsc)...")
	if _, err := g.exec.RunShellWithStdin("kubectl apply -f -", gvisorRuntimeClass); err != nil {
		return fmt.Errorf("apply gvisor RuntimeClass: %w", err)
	}
	fmt.Println("gVisor RuntimeClass ready: set runtimeClassName: gvisor on a pod to sandbox it.")
	return nil
}

// gvisorRuntimeClass maps the "gvisor" RuntimeClass to the CRI-O "runsc" handler
// configured per node in /etc/crio/crio.conf.d/99-gvisor.conf.
const gvisorRuntimeClass = `apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: gvisor
handler: runsc
`
