# Claudie `v0.17`

!!! warning "Upgrading from `v0.16.x` is not a breaking change, but wait until all scheduled tasks have finished"
    Before upgrading, make sure every InputManifest is in the `DONE` state (`kubectl get inputmanifests -A`).
    A task scheduled by `v0.16.x` that is still pending during the upgrade can cause problems.

## Deployment

To deploy Claudie `v0.17.x`, please:

1. Download Claudie.yaml from [release page](https://github.com/berops/claudie/releases)

2. Verify the checksum with `sha256` (optional)

   We provide checksums in `claudie_checksum.txt` you can verify the downloaded yaml files against the provided checksums.

3. Install Claudie using `kubectl`

> We strongly recommend changing the default credentials for MongoDB, MinIO before you deploy it.

```
kubectl apply -f https://github.com/berops/claudie/releases/latest/download/Claudie.yaml
```

To further harden Claudie, you may want to deploy our pre-defined network policies:
   ```bash
   # for clusters using cilium as their CNI
   kubectl apply -f https://github.com/berops/claudie/releases/latest/download/network-policy-cilium.yaml
   ```
   ```bash
   # other
   kubectl apply -f https://github.com/berops/claudie/releases/latest/download/network-policy.yaml
   ```

## What's Changed
- `KubeOne` replaced by `kubeadm` run from `ansibler`, the `kube-eleven` service is removed [#2268](https://github.com/berops/claudie/pull/2268)

  This migration gives us faster cluster builds and more control over the provisioned clusters. After upgrading, the leftover service can be removed with
  `kubectl -n claudie delete deployment,service kube-eleven`.
- New optional `containerdConfigMap` nodepool field to customize the containerd configuration of its nodes [#2286](https://github.com/berops/claudie/pull/2286)

## Bug fixes
- Nodes register with the taints of their nodepool, so no pods are scheduled on them before they are tainted [#2287](https://github.com/berops/claudie/pull/2287)

## v0.17.1

## What's Changed
- Failed attempts to add nodes to a nodepool are counted in the cluster state [#2292](https://github.com/berops/claudie/pull/2292)

  Each failed attempt to add nodes to a Kubernetes or load balancer nodepool is counted, including
  a new nodepool that fails to build. The count is cleared once adding nodes succeeds, the nodepool
  is removed, or the cluster matches the InputManifest again. Tools that read the cluster state from
  Claudie can use it to detect a failed scale-up instead of waiting for a timeout.

  Upgrading needs no migration, and rolling back to `v0.17.0` is supported.

## v0.17.2

## What's Changed
- Nodes unreachable over SSH are detected by the health check and replaced [#2300](https://github.com/berops/claudie/pull/2300)

  Such a node stays `Ready` in Kubernetes, so Claudie never removed it and it blocked all other tasks of
  the cluster. A dynamic node is now deleted after `MANAGER_TIME_FOR_NODE_DELETION`, whose default is lowered
  from `10` to `7` minutes. Static nodes, the API endpoint node and control nodes needed for the etcd quorum are kept.
- Apt tasks fail fast on unresponsive mirrors [#2296](https://github.com/berops/claudie/pull/2296)

  A mirror that accepts connections but never replies fails the task after about a minute instead of blocking.
