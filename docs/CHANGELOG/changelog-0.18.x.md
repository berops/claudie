# Claudie `v0.18`

!!! warning "Upgrading from `v0.17.x` is not a breaking change, but wait until all scheduled tasks have finished. Rolling back to `v0.17.x` is not supported"
    Before upgrading, make sure every InputManifest is in the `DONE` state (`kubectl get inputmanifests -A`), then scale the manager down to 0 replicas.
    The format of the tasks Claudie stores changed, so a task scheduled by `v0.17.x` that is still pending during the upgrade can fail.

## Readme Before Deploying

### Upgrading from `v0.17.x`

No migration is needed. The `InputManifest` and the other CRDs are unchanged, and the OpenTofu state files of existing clusters
keep their location in the state store. The cluster state in the database gains a new field, which starts empty for existing clusters.

1. Wait until every InputManifest is in the `DONE` state.
2. Scale the manager down, so no new task is scheduled during the upgrade:
   ```bash
   kubectl scale deploy/manager -n claudie --replicas=0
   ```
3. Apply the new `claudie.yaml` as described in [Deployment](#deployment). It scales the manager back up. All Claudie services must run the same version,
   as the manager uses new task stages that older workers do not know.

### Rolling back to `v0.17.x`

Not supported. `v0.17.x` does not know the warm nodepool buffer described below. Nodes the buffer has built but not yet joined to the cluster
would be left running and no longer managed by Claudie, and tasks scheduled by `v0.18.x` use stages the `v0.17.x` services cannot run.

### Tools that read the cluster state

The gRPC API of the manager stays wire-compatible. A nodepool being added is no longer part of the state of the task in flight;
it is in the new `warmNodePoolBuffer` field of the cluster state until it joins the cluster.

## Deployment

To deploy Claudie `v0.18.x`, please:

1. Download `claudie.yaml` and its checksums from the [`v0.18.0` release](https://github.com/berops/claudie/releases/tag/v0.18.0)
   ```bash
   curl -LO https://github.com/berops/claudie/releases/download/v0.18.0/claudie.yaml
   curl -LO https://github.com/berops/claudie/releases/download/v0.18.0/claudie_checksum.txt
   ```

2. Verify the checksum (optional)
   ```bash
   sha256sum --ignore-missing -c claudie_checksum.txt
   ```

3. Install Claudie using `kubectl`

   > We strongly recommend changing the default credentials for MongoDB, MinIO in the downloaded `claudie.yaml` before you deploy it.

   ```bash
   kubectl apply -f claudie.yaml
   ```

To further harden Claudie, you may want to deploy our pre-defined network policies:
   ```bash
   # for clusters using cilium as their CNI
   kubectl apply -f https://github.com/berops/claudie/releases/download/v0.18.0/network-policy-cilium.yaml
   ```
   ```bash
   # other
   kubectl apply -f https://github.com/berops/claudie/releases/download/v0.18.0/network-policy.yaml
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
