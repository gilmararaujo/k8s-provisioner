# Exercise: unprivileged in-cluster image builds with Kaniko

The lab's CI/CD loop builds container images **inside the cluster**, in a pod with
**no privileges** — no `privileged`, no `CAP_SYS_ADMIN`, no Docker socket. This
exercise ships a runnable reference pipeline that does it with
**[Kaniko](https://github.com/GoogleContainerTools/kaniko)**.

## Why Kaniko — and why not Buildah/BuildKit/Podman/Docker

This was validated live on the lab (CRI-O 1.37.5, Debian 13). A "real" container
builder (Buildah, BuildKit, Podman, rootless Docker) builds by creating a **nested
user namespace** and mounting an **overlayfs** — and on this stack *both* are denied
to an unprivileged pod:

- `unshare(CLONE_NEWUSER)` is blocked by the default seccomp profile (needs
  `CAP_SYS_ADMIN`), and even with it the Debian kernel refuses an unprivileged
  `overlayfs` mount. Buildah only completes with `privileged: true`.
- `privileged: true` is exactly what this lab refuses: it would defeat Tetragon and
  trip the trivy-operator CIS audit (CIS 5.2.x). The in-cluster builder was designed
  "host mode, no Docker socket" precisely to stay unprivileged.

**Kaniko is the exception**: it unpacks the base image and runs each `RUN` step by
snapshotting the filesystem *in its own process* — it uses none of those kernel
primitives. Proven: Kaniko built **and** pushed with `runAsUser: 0`,
`allowPrivilegeEscalation: false`, `seccompProfile: RuntimeDefault`, and **no**
privileged / SYS_ADMIN / userns — the exact context where Buildah failed.

> **On "Kaniko is archived":** true — Google archived the upstream repo in June 2025.
> The lab points at the **maintained [Chainguard fork](https://github.com/chainguard-dev/kaniko)**
> (`cgr.dev/chainguard/kaniko`) for security patches. The upstream image
> `gcr.io/kaniko-project/executor` stays public as a no-auth fallback.

## Files

```
docs/exercises/cicd-kaniko/
├── .gitea/workflows/build.yml   # the pipeline — copy into YOUR app repo
├── Containerfile                # a trivial example image to build
└── hello.sh                     # its entrypoint
```

## Prerequisites

Created by the provisioner when `components.gitea`, `components.cicd_runner` and
`components.argocd` are `enabled`:

| Needs | Provided by |
|-------|-------------|
| `cicd` namespace + `act-runner` SA/RBAC (may create pods) | `cicd_runner.go` |
| `lab-ca` ConfigMap (`ca.crt`) in `cicd` | `cicd_runner.go` |
| `gitea-ci` Secret — keys `username`, `password`, `config.json` | `cicd_secrets.go` (VSO-synced from Vault) |
| `trivy` + `cosign` on the runner's PATH, trusting the lab CA | the act_runner init container |

### One extra step for the Chainguard image

`cgr.dev/chainguard/kaniko` is **not anonymously pullable** (`403 Forbidden`) — it
needs a free Chainguard login. Create a pull secret once:

```bash
kubectl create secret docker-registry cgr-pull -n cicd \
  --docker-server=cgr.dev \
  --docker-username='<your-cgr-user>' \
  --docker-password='<your-cgr-token>'
```

The workflow references it via `imagePullSecrets: [{name: cgr-pull}]`. **No-auth
alternative:** drop `imagePullSecrets` and set the image to
`gcr.io/kaniko-project/executor:latest` (public, but archived — no patches).

## How it works

```
git push ─▶ Gitea Actions ─▶ act_runner (host mode)
              │
              ├─ initContainer  git clone (lab CA) ─▶ /workspace (emptyDir)
              ├─ kaniko (unprivileged pod)  build + push ─▶ Gitea OCI registry
              ├─ trivy image --severity CRITICAL --exit-code 1   (fail on a critical CVE)
              └─ cosign sign --key <Vault key>                   (sign the pushed digest)
```

The runner launches a **Kaniko pod** in `cicd` (the RBAC is unchanged). An
initContainer clones the repo over HTTPS (lab CA) into an `emptyDir`; Kaniko builds
`dir:///workspace` and pushes to the in-cluster registry. Scan and sign then run as
ordinary runner steps.

### How the pieces wire up (all validated)

| Concern | How |
|---|---|
| registry auth | `gitea-ci` `config.json` mounted at `/kaniko/.docker/config.json` (`DOCKER_CONFIG`) |
| lab-CA trust (push) | `--registry-certificate=gitea.lab.internal:3000=/certs/ca.crt` |
| lab-CA trust (clone) | `git config http.sslCAInfo /certs/ca.crt` in the initContainer |
| build context | initContainer `git clone` into a shared `emptyDir` |
| unprivileged | `runAsUser: 0`, `allowPrivilegeEscalation: false`, `seccompProfile: RuntimeDefault`, default caps |

## Notes & things to adjust

- **Pin the images.** The example uses `:latest` for Kaniko and `alpine/git`; the lab
  pins every version. Set real tags.
- **Kaniko runs as root — that is expected and is not "privileged".** It writes the
  unpacked rootfs to its own container filesystem (single-use pod). It needs no
  privileged flag and no added capabilities.
- **git context alternative.** Kaniko can clone directly with
  `--context=git://gitea.lab.internal:3000/owner/repo.git#refs/heads/main` +
  `GIT_USERNAME`/`GIT_PASSWORD` env, dropping the initContainer — but trusting the lab
  CA for the clone is simpler with the initContainer shown here.
- **cosign key.** Step 3 assumes the signing key at `/cosign/cosign.key` (the
  `cosign-key` Secret, VSO-synced); set `COSIGN_PASSWORD` if the key is protected.
- **GitOps write-back.** To close the loop to Argo CD, add a final step that commits
  the new `image.tag=<sha>` to the chart repo Argo CD watches.
- **Validated scope:** the Kaniko pod's unprivileged build + push to the Gitea
  registry is proven on the lab; adapt `owner/repo`, branch and `Containerfile` path.

Related: [`gvisor-escape.md`](./gvisor-escape.md) · threat model
[`../threat-model.md`](../threat-model.md).
