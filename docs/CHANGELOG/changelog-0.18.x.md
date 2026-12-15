# Claudie `v0.18`

!!! warning "Upgrading from `v0.17.x` is not a breaking change, but wait until all scheduled tasks have finished. Rolling back to `v0.17.x` is not supported"
    Before upgrading, make sure every InputManifest is in the `DONE` state (`kubectl get inputmanifests -A`).
    The format of the tasks Claudie stores changed, so a task scheduled by `v0.17.x` that is still pending during the upgrade can fail.

## Readme Before Deploying

### Upgrading from `v0.17.x`

No migration is needed. The `InputManifest` and the other CRDs are unchanged, and the OpenTofu state files of existing clusters
keep their location in the state store. The cluster state in the database gains a new field, which starts empty for existing clusters.

1. Wait until every InputManifest is in the `DONE` state.
2. Apply the new `Claudie.yaml`. All Claudie services must run the same version, as the manager uses new task stages that older workers do not know.

### Rolling back to `v0.17.x`

Not supported. `v0.17.x` does not know the warm nodepool buffer described below. Nodes the buffer has built but not yet joined to the cluster
would be left running and no longer managed by Claudie, and tasks scheduled by `v0.18.x` use stages the `v0.17.x` services cannot run.

### Tools that read the cluster state

The gRPC API of the manager stays wire-compatible. A nodepool being added is no longer part of the state of the task in flight;
it is in the new `warmNodePoolBuffer` field of the cluster state until it joins the cluster.

## Deployment

To deploy Claudie `v0.18.x`, please:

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
- Nodepools are built concurrently in a warm nodepool buffer before they join the cluster [#2297](https://github.com/berops/claudie/pull/2297)

  Adding nodes to Kubernetes and load balancer nodepools no longer blocks the other tasks of the cluster. Each nodepool has
  its own OpenTofu state, so the VMs of several nodepools are built at the same time, separately from the networking shared
  by the nodepools of a provider and region and from the DNS. Built nodes are prepared (packages, proxy settings, containerd
  configuration, Docker on load balancer nodes) before a short task joins them to the cluster. Built nodes that are no
  longer needed, for example after a scale-down, are reused or destroyed after the cluster is updated.

  A task that changes the cluster pauses the buffer, and changes to a pending InputManifest are picked up without waiting for the next scheduled check.

## Bug fixes
- Rollbacks of a failed node addition undo the join before closing the API port, and correctly update the load balancer endpoints [#2297](https://github.com/berops/claudie/pull/2297)
- Removed static nodes are handled correctly, and concurrent template downloads no longer interfere with each other [#2297](https://github.com/berops/claudie/pull/2297)
- A repeated request to delete a node already marked for deletion no longer lowers the target size of its autoscaled nodepool [#2307](https://github.com/berops/claudie/pull/2307)

  The cluster-autoscaler can send the same node twice. Each request lowered the target size again, which could bring it to the
  minimum while a node that was not marked stayed in the cluster.

## Known issues
- A nodepool whose VMs the provider keeps refusing to create, for example over quota, is retried without limit and blocks deletions of nodes in the meantime [#2308](https://github.com/berops/claudie/issues/2308)
