package provisioner

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// hostCAExportDir is where the lab CAs are written on the controlplane;
// incus/cluster-up.sh copies them to the repo's incus/certs/ on the host.
const hostCAExportDir = "/etc/k8s-provisioner/certs"

// labBridge is the default Incus bridge of the lab (network.name in
// incus/settings.yaml): the host interface that reaches the lab network.
const labBridge = "k8slab0"

// hostCA is a CA the user's machine must trust to open the lab over HTTPS.
type hostCA struct {
	file  string // file name under the export dir
	label string // what it covers
	pem   string
}

// printHostSetup exports the lab CAs where the host can read them and prints the
// one-time commands that make the host resolve the lab domain and trust the CAs.
// Both CAs are regenerated when the lab is recreated, so this runs after every
// install and the trust commands must be re-run after a rebuild.
func (p *Provisioner) printHostSetup() {
	cfg := p.config
	cas := p.collectHostCAs()

	if err := os.MkdirAll(hostCAExportDir, 0o755); err != nil { // #nosec G301 -- public CA certificates
		fmt.Printf("Warning: could not create %s: %v\n", hostCAExportDir, err)
	}
	for _, ca := range cas {
		if err := p.writeFile(filepath.Join(hostCAExportDir, ca.file), ca.pem); err != nil {
			fmt.Printf("Warning: could not export %s: %v\n", ca.file, err)
		}
	}

	dnsIP, domain := cfg.StorageIP(), cfg.Domain()
	fmt.Println("\n" + strings.Repeat("=", 70))
	fmt.Println("   Host setup — run once on your machine, from the incus/ directory")
	fmt.Println(strings.Repeat("=", 70))
	fmt.Printf("\nCA certificates exported to %s/ (cluster-up.sh copies them to incus/certs/):\n", hostCAExportDir)
	for _, ca := range cas {
		fmt.Printf("  %-22s SHA-256 %s\n                         %s\n", ca.file, fingerprint(ca.pem), ca.label)
	}

	fmt.Printf("\nLinux host (systemd-resolved; %s = the lab's Incus bridge, network.name in incus/settings.yaml):\n", labBridge)
	if dnsIP != "" {
		fmt.Printf("  sudo resolvectl dns %s %s && sudo resolvectl domain %s '~%s'\n", labBridge, dnsIP, labBridge, domain)
	}
	fmt.Println("  sudo cp certs/*.crt /usr/local/share/ca-certificates/ && sudo update-ca-certificates")
	fmt.Println("  Firefox/Chromium keep their own store (NSS): import certs/*.crt there too, or enable enterprise roots")

	fmt.Printf("\nThen restart the browser and open https://%s\n", cfg.Host("grafana"))
	fmt.Println("Recreated the lab? Both CAs are new: run these commands again (they replace the old CAs)")
	fmt.Println("and fetch your kubeconfigs again, they embed the old CAs (README \"After recreating the lab\").")
}

// collectHostCAs returns the lab CA (cert-manager, signs every Gateway) and the
// Vault CA (storage node), skipping any that is not available.
func (p *Provisioner) collectHostCAs() []hostCA {
	var cas []hostCA
	out, err := p.exec.RunShell("kubectl get secret lab-ca-secret -n cert-manager -o jsonpath='{.data.tls\\.crt}' | base64 -d")
	if err == nil && strings.Contains(out, "BEGIN CERTIFICATE") {
		cas = append(cas, hostCA{"k8s-lab-ca.crt", "lab CA: Grafana, Keycloak, Kiali, ... (*." + p.config.Domain() + ")", strings.TrimSpace(out) + "\n"})
	} else {
		fmt.Printf("Warning: could not read the lab CA from cert-manager: %v\n", err)
	}
	if p.config.Vault.Enabled {
		if data, err := os.ReadFile(p.config.VaultCACert()); err == nil { // #nosec G304 -- configured CA path
			cas = append(cas, hostCA{"k8s-lab-vault-ca.crt", "Vault CA: https://" + p.config.Host("vault") + ":8200", string(data)})
		}
	}
	return cas
}

// fingerprint returns the colon-separated SHA-256 of the first certificate in
// pemData, the form `security`, browsers and openssl display.
func fingerprint(pemData string) string {
	block, _ := pem.Decode([]byte(pemData))
	if block == nil {
		return "(invalid PEM)"
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return "(invalid certificate)"
	}
	sum := sha256.Sum256(block.Bytes)
	hexPairs := make([]string, len(sum))
	for i, b := range sum {
		hexPairs[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(hexPairs, ":")
}
