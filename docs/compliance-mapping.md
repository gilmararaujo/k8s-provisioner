# Compliance Framework Mapping — k8s-provisioner lab cluster

Status: living reference · Companion to [`threat-model.md`](./threat-model.md).

This document is for **consultation**. It explains PCI-DSS, SOC 2 and NIST
SP 800-53 — what each is and how it is assessed — and then maps the **technical
controls this cluster actually provides** to the requirements of each, with the
evidence location. It is an *evidence aid*, not a certification.

> **Read this first.** You do **not** "install" PCI-DSS, SOC 2 or NIST 800-53. They
> are organizational programs. A Kubernetes cluster can only satisfy a **subset of
> the technical controls** each framework calls for; the majority — policies,
> training, risk assessments, vendor management, incident response, physical
> security, personnel — live outside the cluster. So this cluster is **not**
> "PCI/SOC2/NIST compliant". It provides specific technical controls and the
> evidence an assessor needs, under a **shared-responsibility** split (§4).

---

## 1. The frameworks, explained

### NIST SP 800-53 (Rev. 5)
A **catalog of security and privacy controls** published by NIST, organized into
~20 families (two-letter prefixes): **AC** access control, **AU** audit &
accountability, **SC** system & communications protection, **SI** system &
information integrity, **CM** configuration management, **IA** identification &
authentication, **CP** contingency planning, **RA** risk assessment, **SR**
supply-chain risk, and so on. It is the most directly *mappable* framework here
because it is a technical control catalog. It underpins FedRAMP and NIST
800-171. "Compliance" means selecting a baseline (Low/Moderate/High), documenting
each control's implementation, and being assessed against it — most controls
being organizational.

### PCI-DSS (v4.0)
The **Payment Card Industry Data Security Standard** — 12 requirements that apply
**only if the system stores, processes or transmits cardholder data** (the CDE —
Cardholder Data Environment). **If this cluster does not handle card data, PCI
simply does not apply to it.** When it does apply, scope and **segmentation** are
everything (keep the CDE small and isolated). Assessment is by a QSA (or SAQ for
smaller merchants) and includes **quarterly ASV vulnerability scans** and
**annual penetration tests** — activities outside the cluster itself. The 12
requirements: (1) network security controls, (2) secure configuration, (3)
protect stored account data, (4) encrypt transmission, (5) anti-malware, (6)
secure systems & software, (7) restrict access by need-to-know, (8) identify &
authenticate, (9) physical access, (10) log & monitor, (11) test security, (12)
security policy.

### SOC 2
**Not a checklist** — a **report** produced by an independent CPA firm attesting
that an organization's controls meet the **Trust Services Criteria (TSC)**:
**Security** (the mandatory Common Criteria CC1–CC9), and optionally Availability,
Confidentiality, Processing Integrity and Privacy. **Type I** attests the control
*design* at a point in time; **Type II** attests *operating effectiveness over a
period* (typically 3–12 months), which requires continuous evidence. The relevant
Common Criteria for a cluster: **CC6** logical & physical access, **CC7** system
operations & monitoring, **CC8** change management, **CC9** risk mitigation.

### A note on CIS Kubernetes Benchmark
The CIS Benchmark is **not** one of the three above — it is a Kubernetes-specific
hardening standard. It matters here because it is the control this cluster
implements **continuously** (trivy-operator `ClusterComplianceReport`), and its
checks are the concrete technical evidence that satisfies many of the
*configuration* and *hardening* requirements the three frameworks ask for
(NIST CM-6, PCI Req 2, SOC 2 CC7.1). See `threat-model.md` and the lab dashboard.

---

## 2. Scope of this mapping

- **In scope:** the technical controls the `k8s-provisioner` stack installs and
  the evidence they produce.
- **Out of scope:** organizational programs (§5), the application code running on
  the cluster, and the lab's non-production trade-offs (documented in
  `threat-model.md` §5 — e.g. single control-plane node, metrics endpoints bound
  broadly for Prometheus).
- Framework references are **representative, not exhaustive**: one cluster control
  usually supports several requirements, and a full assessment maps at a finer
  grain.

---

## 3. Crosswalk — cluster controls to framework requirements

Status legend: **✅ Cluster-provided** (the technical control is implemented here)
· **🔶 Partial** (supports the requirement but does not fully satisfy it) ·
**🏢 Shared** (cluster provides evidence; the requirement also needs organizational
work).

### Access control & authentication
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| OIDC via Keycloak (native apiserver OIDC) + kubelogin | Keycloak realm; apiserver OIDC flags | IA-2, IA-5, AC-2 | 8.2, 8.3 | CC6.1 | ✅ |
| RBAC least-privilege | RBAC manifests in installers | AC-3, AC-6 | 7.2, 7.3 | CC6.1, CC6.3 | ✅ |
| Grafana/Kiali SSO via Keycloak | keycloak_grafana installer | IA-2 | 8.2 | CC6.1 | ✅ |
| Identity lifecycle / access reviews | — (IdP + process) | AC-2, PS-* | 7.1, 8.1 | CC6.2, CC6.3 | 🏢 |

### Audit, logging & monitoring
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| API server audit policy → Alloy → Loki | audit policy; "who did what" dashboard | AU-2, AU-3, AU-12 | 10.2, 10.3 | CC7.2, CC7.3 | ✅ |
| Denied-request (403) + exec/secret-access panels + alerts | lab dashboard "Security" row | AU-6, SI-4 | 10.4, 10.7 | CC7.2 | ✅ |
| Runtime process/file/network events (Tetragon) → Loki | Tetragon DaemonSet; TracingPolicies | AU-12, SI-4 | 10.7, 11.5 | CC7.2 | ✅ |
| Metrics (Prometheus) + tracing (Tempo) | monitoring stack | AU-6, SI-4 | 10.6 | CC7.2 | ✅ |
| Log retention policy & review cadence | — (process) | AU-11, AU-6 | 10.5, 10.7 | CC7.3 | 🏢 |

### Cryptography — in transit & at rest
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| Istio mTLS east-west (SPIFFE, lab CA) | Istio PeerAuthentication | SC-8, SC-13 | 4.2 | CC6.7 | ✅ |
| TLS on every gateway & storage service (lab CA) | cert-manager `lab-ca-issuer` | SC-8 | 4.2 | CC6.7 | ✅ |
| Secrets encrypted at rest in etcd (vault-kms) | `etcd_encryption: vault-kms`; KMS key in Vault | SC-28 | 3.5 | CC6.1, C1.1 | ✅ |
| Key management (Vault) | Vault on storage; VSO | SC-12, SC-28 | 3.6, 3.7 | CC6.1 | ✅ |

### Secrets management
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| Vault + VSO; no secrets in repo/CM/CLI | VaultStaticSecrets; `.env`/secret git-deny | IA-5, SC-12 | 8.6, 3.6 | CC6.1 | ✅ |
| CI credentials scoped & Vault-sourced | cicd_secrets installer | IA-5, AC-6 | 8.6 | CC6.1 | ✅ |

### Vulnerability management & supply chain
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| Build-time image scan, fail on CRITICAL (Trivy) | pipeline gate | RA-5, SI-2 | 6.3.1, 11.3 | CC7.1 | ✅ |
| Continuous image CVE scanning (trivy-operator) | `VulnerabilityReports`; image-vuln dashboard | RA-5, SI-2 | 6.3.1, 11.3 | CC7.1 | ✅ |
| SBOM per image | `SbomReports` (SPDX/CycloneDX) | SR-3, SR-4 | 6.3.2 | CC7.1 | ✅ |
| Image signing (cosign, key in Vault) | cosign sign/verify in CI | SR-4, SI-7 | 6.3 | CC8.1 | 🔶 signed, not verified at admission |
| Immutable SHA tags + GitOps write-back | ArgoCD; chart values | CM-3, SI-7 | 6.5 | CC8.1 | ✅ |
| Admission enforcement (block unsigned/CRITICAL) | — (Kyverno/sigstore deferred) | SI-7, CM-7 | 6.4, 6.3 | CC8.1 | 🔶 gap — see threat-model §5 |

### Configuration & hardening
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| Continuous CIS Benchmark (trivy-operator) | `ClusterComplianceReport`; CIS dashboard | CM-6, CM-2 | 2.2 | CC7.1 | ✅ |
| Control-plane hardening (profiling/token/etcd ownership) | provisioner kubeadm config | CM-6, CM-7 | 2.2 | CC7.1 | ✅ |
| Config/infra/RBAC misconfig audit | config/infra/rbac AssessmentReports | CM-6, CA-7 | 2.2, 6.3 | CC7.1 | ✅ |
| Declarative, reviewed change management | Git + ArgoCD; PR flow | CM-3, CM-4 | 6.5 | CC8.1 | 🔶 |

### Network segmentation & boundary protection
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| Calico NetworkPolicy | NetworkPolicy manifests | SC-7 | 1.2, 1.3 | CC6.6 | 🔶 not default-deny everywhere |
| Istio L7 authz + ingress boundary | Istio gateway/authz | SC-7, AC-4 | 1.3 | CC6.6 | ✅ |
| Default-deny baselines + segmentation validation | — (policy + process) | SC-7 | 1.2, 11.4 | CC6.6 | 🏢 |

### Runtime threat detection & response
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| Tetragon runtime detection + gated enforcement | TracingPolicies; events in Loki | SI-4, SI-3 | 11.5, 5.2 | CC7.2 | ✅ |
| Workload sandboxing (gVisor/runsc, opt-in RuntimeClass) | `gvisor` RuntimeClass; `runtimeClassName: gvisor` | SC-39, SC-7, SI-16 | 2.2 | CC6.6, CC6.8 | 🔶 opt-in (per-workload) |
| Threat model mapped to ATT&CK | `threat-model.md` | RA-3, CA-8 | 12.10 | CC3.2 | ✅ (doc) |
| Incident response plan & drills | — (process) | IR-1, IR-4, IR-8 | 12.10 | CC7.4, CC7.5 | 🏢 |

### Resilience & backup
| Cluster control | Evidence | NIST 800-53 | PCI-DSS v4 | SOC 2 | Status |
|---|---|---|---|---|---|
| etcd snapshots + Velero → off-cluster SeaweedFS S3 | etcd_backup, velero installers | CP-9, CP-10 | 12.10.1 | A1.2, A1.3 | ✅ |
| Restore testing & RTO/RPO targets | — (process) | CP-4 | 12.10 | A1.3 | 🏢 |

---

## 4. Shared-responsibility model

| Layer | Owner | Examples |
|---|---|---|
| Technical controls on the cluster | **This stack** | authn/z, mTLS, encryption at rest, audit, CVE/SBOM, CIS, backups, runtime detection |
| Application running on the cluster | App team | app-level authz, input validation, data handling |
| Program & process | Organization | §5 below |
| Assessment / attestation | External assessor | QSA (PCI), CPA firm (SOC 2), authorizing official (NIST/FedRAMP) |

---

## 5. What the cluster does NOT provide (organizational responsibility)

Installing this stack does not produce any of the following — all are required
for an actual PCI/SOC 2/NIST posture and are **out of cluster scope**:

- Written policies & standards (every NIST `-1` control; PCI Req 12; SOC 2 CC1–CC5).
- Risk assessment process and risk register (RA family; SOC 2 CC3).
- Security awareness training (AT family; PCI 12.6).
- Formal access provisioning & periodic **access reviews** (AC-2; PCI 7.1/8.1; SOC 2 CC6.2).
- Incident response plan, on-call, and tabletop **drills** (IR family; PCI 12.10; SOC 2 CC7.4/7.5).
- Vendor / third-party risk management (SR, SA families; PCI 12.8; SOC 2 CC9.2).
- Physical & environmental security (PE family; PCI Req 9).
- Personnel security / background checks (PS family).
- **PCI-specific external activities:** CDE scoping, **quarterly ASV scans**,
  **annual penetration tests**, SAQ/ROC (PCI Req 11, 12).
- The **SOC 2 audit itself** and its continuous evidence collection over the
  Type II period.

---

## 6. Producing evidence for an assessor

| Evidence | Where to get it |
|---|---|
| CIS benchmark pass/fail, per control | `kubectl get clustercompliancereport k8s-cis-1.23 -o yaml`; CIS dashboard section |
| Who did what on the API (audit trail) | Loki — `{namespace="kube-system", container="kube-apiserver"}`; "Security" dashboard row |
| Image vulnerabilities (running images) | `kubectl get vulnerabilityreports -A`; image-vulnerabilities dashboard |
| SBOM per image | `kubectl get sbomreports -A -o yaml` |
| Encryption at rest | EncryptionConfiguration + Vault KMS provider status |
| Backups taken & location | etcd snapshot timer logs; Velero backups in SeaweedFS S3 |
| Config/RBAC misconfigurations | `kubectl get configauditreports,rbacassessmentreports -A` |

---

## 7. Keeping this current

Update a row when the installer that provides its control changes. Treat the
status honestly: move a control to **✅** only when it is actually enforced in the
cluster (e.g. the image-signing row becomes ✅ only once admission verification is
added). This document never asserts certification — it records which technical
controls exist and where their evidence lives, so an assessment can build on it.
