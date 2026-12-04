package spec

// InfraCommandBufferKey returns the key of the infra command buffer entry
// for the nodepool of the kubernetes or loadbalancer cluster with the passed in id.
func InfraCommandBufferKey(clusterID, nodepool string) string {
	return clusterID + "/" + nodepool
}
