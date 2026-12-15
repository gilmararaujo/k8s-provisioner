# Exercise: container escape, with and without gVisor

This lab ships the **gVisor (runsc)** sandbox runtime on every node, exposed as a
Kubernetes `RuntimeClass` named `gvisor`. A workload runs sandboxed only when it
opts in with `runtimeClassName: gvisor`; otherwise it uses the default `runc`
runtime and shares the node's real Linux kernel.

This exercise shows the difference from inside a pod: the same image sees the
**host kernel under runc**, but a **synthetic gVisor kernel under the sandbox**,
so syscall-level escape techniques never reach the node.

> Requires `components.sandbox: gvisor` in `config.yaml` (the default). Confirm
> the runtime is registered first:
>
> ```bash
> kubectl get runtimeclass gvisor
> ```

## 1. Baseline — a normal (runc) pod sees the host kernel

```bash
kubectl run escape-runc --image=busybox:1.37 --restart=Never -- sleep 3600
kubectl wait --for=condition=Ready pod/escape-runc --timeout=60s

# The REAL node kernel (matches `uname -r` on the Debian VM):
kubectl exec escape-runc -- uname -r

# Host-level kernel surface is visible:
kubectl exec escape-runc -- sh -c 'ls /proc/sys/kernel/ | head; cat /proc/version'
```

Note the kernel version — it is the node's actual kernel. Anything that exploits
a kernel/syscall bug here is attacking the host directly.

## 2. Sandboxed — the same image under gVisor

```bash
cat <<'EOF' | kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: escape-gvisor
spec:
  runtimeClassName: gvisor      # <-- the only difference
  restartPolicy: Never
  containers:
  - name: shell
    image: busybox:1.37
    command: ["sleep", "3600"]
EOF
kubectl wait --for=condition=Ready pod/escape-gvisor --timeout=90s

# gVisor reports its OWN synthetic kernel version (e.g. 4.4.0) — NOT the node's:
kubectl exec escape-gvisor -- uname -r

# /proc is emulated by the gVisor Sentry, not the host kernel:
kubectl exec escape-gvisor -- cat /proc/version
```

The reported kernel is gVisor's, not the node's. Syscalls are serviced by the
**Sentry** (a userspace kernel), so the container never issues real syscalls to
the host kernel — the surface a container-escape exploit needs is gone.

## 3. Prove the isolation

Try a syscall gVisor intentionally does not implement — it fails cleanly inside
the sandbox instead of reaching the host:

```bash
# Under runc this hits the real kernel; under gVisor it is handled/denied by the Sentry.
kubectl exec escape-gvisor -- sh -c 'dmesg 2>&1 | head' ; echo "exit=$?"
```

You can also compare mounts and capabilities between the two pods:

```bash
kubectl exec escape-runc    -- sh -c 'cat /proc/self/status | grep Cap'
kubectl exec escape-gvisor  -- sh -c 'cat /proc/self/status | grep Cap'
```

## 4. Clean up

```bash
kubectl delete pod escape-runc escape-gvisor --ignore-not-found
```

## How it works in this lab

| Piece | Where | Installed by |
|---|---|---|
| `runsc` + `containerd-shim-runsc-v1` binaries | each node, `/usr/local/bin` | `InstallCommon` (`installGVisor` in `internal/provisioner/hostprep.go`) |
| CRI-O runtime handler `runsc` (systrap platform) | each node, `/etc/crio/crio.conf.d/99-gvisor.conf` + `/etc/containerd/runsc.toml` | same |
| `RuntimeClass gvisor` → handler `runsc` | cluster-wide | `internal/installer/gvisor.go` (`NewGVisor`) |

The **systrap** platform runs the sandbox entirely in userspace, so it works
inside the lab VMs without nested KVM. It adds syscall overhead — expected, and
part of the trade-off you are demonstrating.

## Notes & limitations

- **Opt-in by design.** Pods without `runtimeClassName: gvisor` keep using runc.
  To sandbox a whole tenant, set `gvisor` as the namespace's default runtime.
- **Not every workload is gVisor-compatible.** Some programs use kernel features
  the Sentry does not emulate and will fail to start — that is why it is opt-in.
- **CRI-O + gVisor is community-supported.** It is not covered by gVisor's own
  integration tests; this lab pins a dated release in `config.yaml`
  (`versions.gvisor`).
- If a `gvisor` pod is stuck in `ContainerCreating` with a CNI error, add
  `[crio.network] plugin_dirs = ["/opt/cni/bin/"]` to the CRI-O config on the
  node and restart CRI-O.
