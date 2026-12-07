package spec

// WarmNodePoolBufferKey returns the key of the warm nodepool buffer entry
// for the nodepool of the kubernetes or loadbalancer cluster with the passed in id.
func WarmNodePoolBufferKey(clusterID, nodepool string) string {
	return clusterID + "/" + nodepool
}
