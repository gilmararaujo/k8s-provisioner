# Threat Model — k8s-provisioner lab cluster

Status: living document · Scope: the Kubernetes lab cluster that `k8s-provisioner`
builds (control plane, workers, the out-of-cluster `storage` node, and the
CI/CD + observability + secrets stack it installs).

This document states what an attacker could try against the cluster, which
control in the stack addresses each threat, and where the gaps are. It is a
threat model, not a compliance report: compliance posture (CIS) lives in the
continuous `ClusterComplianceReport` and the lab dashboard. Keep this file in
sync with the installers — a control named here must exist in `internal/installer/`.

---

## 1. Methodology

Two complementary lenses:

- **STRIDE** per trust boundary — Spoofing, Tampering, Repudiation, Information
  disclosure, Denial of service, Elevation of privilege. Good for the design
  boundaries (who talks to whom, who can forge or read what).
- **MITRE ATT&CK for Containers / the Microsoft Kubernetes threat matrix** —
  tactic-by-tactic (Initial Access → Impact). Good for the runtime kill-chain
  and for mapping each deployed detection/enforcement control to a technique.

Each threat is rated by the control status it has in this project:

| Status | Meaning |
|---|---|
| **Prevented** | A control blocks the action before it takes effect. |
| **Detected** | The action is not blocked but is observed (audit/runtime/metric) and alertable. |
| **Partial** | A control reduces but does not fully address the threat. |
| **Gap** | No control, or a deliberate exposure accepted for the lab. |

---

## 2. System overview and assets

### Assets (what an attacker wants)

| Asset | Where it lives | Protection |
|---|---|---|
| etcd data (cluster state, Secrets) | control-plane `/var/lib/etcd` | Secrets encrypted at rest (KMS key in Vault, `vault-kms`); dir owned `etcd:etcd` |
| Workload Secrets | etcd + projected into pods | Encrypted at rest; never written to the audit log (audit policy caps Secrets at `Metadata`) |
| Vault root/unseal material | `storage` node, systemd Vault | Outside the cluster; `vault-init.json` on-host only; never printed |
| Signing key (cosign) | Vault (`k8s-provisioner/cosign`) | Synced to the runner by VSO; never on a command line |
| Registry / git credentials | Vault → VSO → K8s Secret | Scoped Gitea token; dockerconfigjson pull secret |
| Container images | Gitea registry (`gitea.lab.internal`) | HTTPS (lab CA), scanned (Trivy), signed (cosign) |
| Kubelet / API server | every node | OIDC authn, RBAC authz, mTLS between components |
| Backups | SeaweedFS S3 on `storage` | etcd snapshots + Velero, off the cluster so they survive a rebuild |

### Trust boundaries and entry points

```
                              Internet / lab LAN
                                     │
                    ┌────────────────┼───────────────────────┐
                    │ (B1) Istio ingress gateway (mTLS, lab CA)│
                    │  grafana / keycloak / argocd / kiali ... │
                    └────────────────┬───────────────────────┘
                                     │
  (B2) kubectl ──OIDC(Keycloak)──► kube-apiserver ──RBAC──► etcd (enc. at rest)
                                     │  audit → Alloy → Loki
                    ┌────────────────┼───────────────────────┐
                    │           Pod network (Calico)          │
                    │   east-west: Istio mTLS + NetworkPolicy │
                    │   runtime: Tetragon (eBPF, LSM)         │
                    └────────────────┬───────────────────────┘
                                     │
   (B3) in-cluster CI runner ──HTTPS(lab CA)──► Gitea git+registry   (storage node)
        Kaniko build → Trivy scan → cosign sign → ArgoCD deploy
                                     │
   (B4) cluster ──HTTPS(lab CA)/token──► Vault, SeaweedFS S3, CoreDNS (storage node, systemd)
```

Boundaries where trust changes hands: **B1** external client → mesh, **B2**
human/kubectl → API server, **B3** pipeline → registry/git, **B4** cluster →
out-of-cluster storage services. Each is called out below.

---

## 3. STRIDE analysis

| Category | Representative threat | Control(s) in this project | Status |
|---|---|---|---|
| **Spoofing** | Fake user hits the API server | Native apiserver OIDC via Keycloak; no anonymous-auth for real verbs | Prevented |
| | Pod impersonates another service east-west | Istio mTLS (SPIFFE identities), lab CA trust anchor | Prevented |
| | Rogue endpoint serves a lab hostname | cert-manager `lab-ca-issuer` signs every gateway cert; nodes + Mac trust only the lab CA | Prevented |
| **Tampering** | Malicious/altered image reaches a node | Trivy gate (fail on CRITICAL) + cosign **sign** in CI; immutable SHA tags | Partial — signed, but **not verified at admission** |
| | etcd data altered at rest | Secrets encrypted (KMS in Vault); etcd dir ownership `etcd:etcd` | Prevented (Secrets) |
| | Tampering with a running binary / sensitive file | Tetragon TracingPolicy (`lab-sensitive-file-access`, `lab-block-etc-shadow` Sigkill) | Detected / Prevented (gated) |
| **Repudiation** | "It wasn't me" on a cluster change | API server audit policy records every write + human reads → Loki; dashboard "who did what" | Detected |
| | Untraceable deploy | GitFlow + immutable SHA tag + GitOps write-back → commit-to-pod traceable | Detected |
| **Information disclosure** | Secret values leak into logs | Audit policy never records Secret bodies (`Metadata` max); dashboards link kubernetes.io only | Prevented |
| | Sniffing east-west traffic | Istio mTLS; Calico NetworkPolicy | Prevented |
| | Credentials on a command line / in CI | Vault + VSO; tokens piped via stdin; `.env`/secret files git-denied | Prevented |
| **Denial of service** | Noisy neighbour exhausts a node | VPA / KEDA; scan concurrency capped (`scanJobsConcurrentLimit: 2` after a VM-abort incident) | Partial |
| | Control-plane metrics endpoints exposed | cm/scheduler bind `0.0.0.0` **deliberately** for Prometheus scrape | Gap (accepted, lab) |
| **Elevation of privilege** | Pod → node → cluster-admin | CIS hardening (profiling off, token-extension off); Tetragon priv-esc detection; RBAC; CIS config-audit | Detected / Partial |
| | Privileged / root container admitted | trivy-operator config-audit flags it (CIS 5.2.x) | Detected — **not blocked at admission** |

---

## 4. MITRE ATT&CK for Kubernetes — tactic coverage

Technique → the control that prevents/detects it here → status. The recurring
gap is **admission-time prevention**: misconfig and unsigned images are
*detected* continuously but not *blocked* before they run (Kyverno / sigstore
policy-controller deferred).

### Initial Access
| Technique | Control | Status |
|---|---|---|
| Using cloud/kubeconfig credentials | OIDC (Keycloak) short-lived tokens; no static admin kubeconfig handed out | Partial |
| Exposed sensitive interface (dashboard/API) | Everything behind the Istio gateway with mTLS + OIDC; no public dashboards | Prevented |
| Compromised image in registry | Trivy scan + cosign sign in CI; registry is HTTPS + authenticated | Partial (no admission verify) |
| Application vulnerability | Continuous `trivy_image_vulnerabilities` per running image (incl. CI-built) | Detected |

### Execution
| Technique | Control | Status |
|---|---|---|
| Exec into container / `kubectl exec` | Audit policy records `pods/exec` (Request level) → Loki alert | Detected |
| New/unexpected process in a pod | Tetragon process-exec visibility (eBPF) | Detected |
| Malicious file access (e.g. `/etc/shadow`) | Tetragon `lab-block-etc-shadow` (Sigkill, podSelector-gated) | Prevented (gated) |

### Persistence
| Technique | Control | Status |
|---|---|---|
| Backdoor container / DaemonSet | Audit records create of workloads; trivy config-audit; ArgoCD drift (declared state) | Detected |
| Writable hostPath / mutating admission | config-audit (CIS) flags hostPath/privileged | Detected (not blocked) |

### Privilege Escalation
| Technique | Control | Status |
|---|---|---|
| Privileged container / `allowPrivilegeEscalation` | config-audit (CIS 5.2.x) continuous | Detected (not blocked) |
| Container escape via kernel/syscall abuse | gVisor (runsc) sandbox interposes a userspace kernel — opt-in per workload via `runtimeClassName: gvisor` | Prevented (opt-in) |
| Token-extension abuse | `service-account-extend-token-expiration=false` (projected tokens refresh) | Prevented |
| Control-plane pprof as a foothold | `profiling=false` on apiserver/cm/scheduler | Prevented |

### Defense Evasion
| Technique | Control | Status |
|---|---|---|
| Clearing / evading logs | Audit ships to Loki (off-node) via Alloy; stdout, not a rotatable local file | Partial |
| Running in an unmonitored namespace | Tetragon + trivy-operator are cluster-wide (AllNamespaces) | Prevented |

### Credential Access
| Technique | Control | Status |
|---|---|---|
| Read K8s Secrets | Encrypted at rest; audit flags Secret access; RBAC least-privilege | Detected |
| Steal the SA token from the pod | Tetragon watches `/run/secrets/.../token`; token-extension disabled | Detected |
| Secrets in the pipeline | All CI secrets in Vault via VSO; none in repo/CM | Prevented |

### Discovery
| Technique | Control | Status |
|---|---|---|
| API server enumeration / RBAC probing | Audit records 403 bursts; dashboard "denied requests by user" + alert | Detected |
| Network/service discovery | Calico NetworkPolicy limits reachability; Istio authz | Partial |

### Lateral Movement
| Technique | Control | Status |
|---|---|---|
| Pod-to-pod pivot | Istio mTLS + Calico NetworkPolicy (default-deny where set) | Partial |
| Access to the storage/Vault node | B4 is HTTPS (lab CA) + token; Vault outside the cluster, sealed state | Prevented |

### Impact
| Technique | Control | Status |
|---|---|---|
| Data destruction / ransomware | etcd snapshots + Velero to off-cluster SeaweedFS S3 (survive a rebuild) | Detected / Recoverable |
| Resource hijacking (cryptomining) | Tetragon process/network visibility; VPA/KEDA bounds; image CVE panel | Detected |
| Denial of service | see STRIDE/DoS | Partial |

---

## 5. Residual risks and recommendations

Prioritised by how much they move the needle for this lab.

1. **No admission-time enforcement (highest value).** Images are signed (cosign)
   and scanned (Trivy), and misconfigurations are flagged (config-audit), but
   nothing *blocks* an unsigned image, a privileged pod, or a CRITICAL image at
   admission. Closing this turns a whole column of the matrix from *Detected* to
   *Prevented*. → Add Kyverno or the sigstore `policy-controller`: verify the
   cosign signature (public key already in Vault) for `gitea.lab.internal` images,
   and enforce a Pod Security baseline. Start in `Audit`, then `Enforce`.
2. **Supply-chain provenance (SLSA).** We sign the image but do not attest build
   provenance. → `cosign attest` a provenance/SBOM statement in CI; verify it at
   admission alongside the signature.
3. **NetworkPolicy is not default-deny everywhere.** Calico is present and used,
   but lateral movement is only *Partial*. → Author default-deny baselines per
   namespace and allow-list the known flows.
4. **Deliberate, accepted exposures (document, do not "fix").** cm/scheduler bind
   `0.0.0.0` for Prometheus scraping; audit to stdout (so rotation flags are N/A);
   single control-plane node (no HA). These are lab trade-offs, recorded so a
   scanner flagging them is understood, not chased.
5. **Runtime enforcement is mostly detect-only.** Tetragon enforces just the one
   podSelector-gated policy (correctly, to avoid locking out host processes). →
   Grow the allow-list `TracingPolicy` set for specific workloads as needed.
6. **Sandboxing is opt-in, not default.** gVisor (runsc) is installed on every
   node and exposed as the `gvisor` RuntimeClass, but a workload only runs
   sandboxed when it sets `runtimeClassName: gvisor` — everything else uses runc.
   This is deliberate (not every workload is gVisor-compatible, and the systrap
   platform adds syscall overhead), and it is what makes the escape exercise in
   `docs/exercises/gvisor-escape.md` possible (same pod, with and without the
   RuntimeClass). → For a sensitive tenant, make `gvisor` the namespace default.

---

## 6. Assumptions and out of scope

- **Trusted:** the Vagrant/VirtualBox hypervisor and the host running it; the
  `storage` node's local disk; the operator running `k8s-provisioner`.
- **Out of scope:** physical security, the lab LAN itself, and organisation-level
  frameworks (PCI-DSS, SOC2, NIST 800-53) — those are not cluster-scoped.
- **Single-tenant lab:** not a multi-tenant or production hardening baseline;
  several controls are sized for a learning cluster, not an internet-facing one.

## 7. Keeping this current

Revisit when a security-relevant component is added or changed (anything under
`internal/installer/` touching auth, network, secrets, admission, runtime, or
supply chain). The control names here are the contract: if an installer removes
a control, update its row; if it adds one, move the matching threat from *Gap*
or *Detected* toward *Prevented*. The CIS posture it complements is tracked
continuously on the lab dashboard, not here.
