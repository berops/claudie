package nodepools

import (
	"errors"
	"fmt"
	"iter"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/berops/claudie/internal/fileutils"
	"github.com/berops/claudie/internal/hash"
	"github.com/berops/claudie/proto/pb/spec"

	"google.golang.org/protobuf/proto"
)

const (
	// DefaultSSHPort is the standard SSH port used by existing/legacy nodepools.
	DefaultSSHPort = int32(22)
)

// SSHPort returns the effective SSH port for a nodepool, if the SSH
// port is not set, the [DefaultSSHPort] value is returned as a default.
func SSHPort(np *spec.NodePool) int32 {
	if np.SshPort == 0 {
		return DefaultSSHPort
	}
	return np.SshPort
}

// NodeSSHPort returns the effective SSH port for a single node. A non-zero
// Node.SshPort (set for shared-IP / NAT nodes where each VM gets its own mapped
// port) overrides the node pool's port; otherwise the node pool's SSHPort is used.
func NodeSSHPort(np *spec.NodePool, n *spec.Node) int32 {
	if n.SshPort > 0 {
		return n.SshPort
	}
	return SSHPort(np)
}

// NodeSSHUsername returns the Username to be used when establishing an SSH
// connection to the node. Defaults to 'root', if not set.
func NodeSSHUsername(n *spec.Node) string {
	u := "root"
	if n.Username != "" {
		u = n.Username
	}
	return u
}

type RegionNetwork struct {
	Region          string
	ExternalNetwork string
}

func DeleteByName(nodepools []*spec.NodePool, name string) []*spec.NodePool {
	for i, np := range nodepools {
		if np.Name == name {
			return slices.Delete(nodepools, i, i+1)
		}
	}
	return nodepools
}

// DeleteNodeByName goes through each nodepool until it finds the node with the specified name.
// If the nodepool reaches 0 nodes the keepNodePools map is checked whether the nodepool should
// be removed or not.
func DeleteNodeByName(
	nodepools []*spec.NodePool,
	nodeName string,
	keepNodePools map[string]struct{},
) []*spec.NodePool {
	for n, np := range nodepools {
		j := slices.IndexFunc(np.Nodes, func(n *spec.Node) bool { return n.Name == nodeName })
		if j < 0 {
			continue
		}
		if s := np.GetStaticNodePool(); s != nil {
			delete(s.NodeKeys, np.Nodes[j].Public)
		}
		if d := np.GetDynamicNodePool(); d != nil {
			d.Count -= 1
		}
		np.Nodes = slices.Delete(np.Nodes, j, j+1)

		if len(np.Nodes) == 0 {
			if _, ok := keepNodePools[np.Name]; !ok {
				return slices.Delete(nodepools, n, n+1)
			}
		}
		break
	}

	return nodepools
}

func NodeCount(nodepools []*spec.NodePool) int {
	var out int

	for _, np := range nodepools {
		switch i := np.Type.(type) {
		case *spec.NodePool_DynamicNodePool:
			out += int(i.DynamicNodePool.Count)
		case *spec.NodePool_StaticNodePool:
			out += len(i.StaticNodePool.NodeKeys)
		}
	}

	return out
}

// Adds the passed in `nodes` into `dst` by also correctly increasing
// the count of the nodes within the nodepool. The nodes are not cloned
// but simply shallow copied into the nodepool. If the nodepool is not
// dynamic this is a noop function.
func AppendDynamicNodes(dst *spec.NodePool, nodes []*spec.Node) {
	dyn := dst.GetDynamicNodePool()
	if dyn == nil {
		return
	}

	dst.Nodes = append(dst.Nodes, nodes...)
	dyn.Count += int32(len(nodes))
}

// Behaves exactly the same as [PartialCopyWithNodeFilter] just that the
// passed in nodes are excluded from ones in the nodepool if present.
func PartialCopyWithNodeExclusion(np *spec.NodePool, nodes []string) *spec.NodePool {
	cp := &spec.NodePool{
		Type:             nil,
		Name:             np.Name,
		Nodes:            []*spec.Node{},
		IsControl:        np.IsControl,
		Labels:           np.Labels,
		Taints:           np.Taints,
		Annotations:      np.Annotations,
		SshPort:          np.SshPort,
		ContainerdConfig: np.ContainerdConfig,
	}

	for _, n := range np.Nodes {
		if !slices.Contains(nodes, n.Name) {
			cp.Nodes = append(cp.Nodes, n)
		}
	}

	// To avoid issues with possible node counts, deep clone the node type itself.
	switch typ := np.Type.(type) {
	case *spec.NodePool_DynamicNodePool:
		d := proto.Clone(typ.DynamicNodePool).(*spec.DynamicNodePool)
		d.Count = int32(len(cp.Nodes))
		cp.Type = &spec.NodePool_DynamicNodePool{
			DynamicNodePool: d,
		}
	case *spec.NodePool_StaticNodePool:
		s := proto.Clone(typ.StaticNodePool).(*spec.StaticNodePool)
		if s.NodeKeys == nil {
			s.NodeKeys = make(map[string]string)
		} else {
			clear(s.NodeKeys)
		}
		for _, n := range cp.Nodes {
			s.NodeKeys[n.Public] = np.GetStaticNodePool().NodeKeys[n.Public]
		}
		cp.Type = &spec.NodePool_StaticNodePool{
			StaticNodePool: s,
		}
	}

	return cp
}

// For each node in the nodepool that is found inside the passed in
// nodes slice, returns a shallow copy of the nodepool, meaning that
// all of the memory is still shared among the original and returned
// nodepool, but will only have the filtered nodes.
//
// **Caution** the Node Type itself is deep cloned as the node counts
// need to change to reflect the filered nodes.
func PartialCopyWithNodeFilter(np *spec.NodePool, nodes []string) *spec.NodePool {
	cp := &spec.NodePool{
		Type:             nil,
		Name:             np.Name,
		Nodes:            []*spec.Node{},
		IsControl:        np.IsControl,
		Labels:           np.Labels,
		Taints:           np.Taints,
		Annotations:      np.Annotations,
		SshPort:          np.SshPort,
		ContainerdConfig: np.ContainerdConfig,
	}

	for _, n := range np.Nodes {
		if slices.Contains(nodes, n.Name) {
			cp.Nodes = append(cp.Nodes, n)
		}
	}

	// To avoid issues with possible node counts, deep clone the node type itself.
	switch typ := np.Type.(type) {
	case *spec.NodePool_DynamicNodePool:
		d := proto.Clone(typ.DynamicNodePool).(*spec.DynamicNodePool)
		d.Count = int32(len(cp.Nodes))
		cp.Type = &spec.NodePool_DynamicNodePool{
			DynamicNodePool: d,
		}
	case *spec.NodePool_StaticNodePool:
		s := proto.Clone(typ.StaticNodePool).(*spec.StaticNodePool)
		if s.NodeKeys == nil {
			s.NodeKeys = make(map[string]string)
		} else {
			clear(s.NodeKeys)
		}
		for _, n := range cp.Nodes {
			s.NodeKeys[n.Public] = np.GetStaticNodePool().NodeKeys[n.Public]
		}
		cp.Type = &spec.NodePool_StaticNodePool{
			StaticNodePool: s,
		}
	}

	return cp
}

// All of the nodes in the nodepool are replaced with the passed in nodes slice.
// The function will create a shallow copy of the nodepool, meaning that all of
// the memory is still shared among the original and returned nodepool, but will
// only have the replaced nodes. If the nodes are static nodes it is expected that
// the passed in nodeKeys map will be filled with the required data.
//
// **Caution** the node Type itself is deep cloned as the node counts need
// to change to reflect the filtered nodes.
func PartialCopyWithReplacedNodes(np *spec.NodePool, nodes []*spec.Node, nodeKeys map[string]string) *spec.NodePool {
	cp := &spec.NodePool{
		Type:             nil,
		Name:             np.Name,
		Nodes:            nodes,
		IsControl:        np.IsControl,
		Labels:           np.Labels,
		Taints:           np.Taints,
		Annotations:      np.Annotations,
		SshPort:          np.SshPort,
		ContainerdConfig: np.ContainerdConfig,
	}

	// To avoid issues with possible node counts, deep clone the node type itself.
	switch typ := np.Type.(type) {
	case *spec.NodePool_DynamicNodePool:
		d := proto.Clone(typ.DynamicNodePool).(*spec.DynamicNodePool)
		d.Count = int32(len(cp.Nodes))
		cp.Type = &spec.NodePool_DynamicNodePool{
			DynamicNodePool: d,
		}
	case *spec.NodePool_StaticNodePool:
		s := proto.Clone(typ.StaticNodePool).(*spec.StaticNodePool)
		if s.NodeKeys == nil {
			s.NodeKeys = make(map[string]string)
		} else {
			clear(s.NodeKeys)
		}
		maps.Copy(s.NodeKeys, nodeKeys)

		cp.Type = &spec.NodePool_StaticNodePool{
			StaticNodePool: s,
		}
	}

	return cp
}

// Copies the nodes from `src` into `dst` cloning the invidivual
// nodes, such that they do not keep any pointers or shared
// memory with the original. The type of the nodepool of the
// `src` and `dst` must be the same, otherwise no copying is done.
//
// The affected src [NodePool] is modified with adjusted counts from
// the newly copied over nodes.
func CopyNodes(dst, src *spec.NodePool, nodes []string) {
	noop := src.GetDynamicNodePool() != nil && dst.GetDynamicNodePool() == nil
	noop = noop || (src.GetStaticNodePool() != nil && dst.GetStaticNodePool() == nil)
	if noop {
		return
	}

	for _, n := range src.Nodes {
		if !slices.Contains(nodes, n.Name) {
			continue
		}

		n := proto.Clone(n).(*spec.Node)
		dst.Nodes = append(dst.Nodes, n)

		switch src := src.GetType().(type) {
		case *spec.NodePool_DynamicNodePool:
			dst.GetDynamicNodePool().Count += 1
		case *spec.NodePool_StaticNodePool:
			dst.GetStaticNodePool().NodeKeys[n.Public] = src.StaticNodePool.NodeKeys[n.Public]
		}
	}
}

// Clones all of the nodes from [spec.NodePool] which have a
// matching name in the passed in nodes slice.
func CloneTargetNodes(n *spec.NodePool, nodes []string) []*spec.Node {
	var out []*spec.Node

	if n == nil {
		return out
	}

	for _, n := range n.Nodes {
		if !slices.Contains(nodes, n.Name) {
			continue
		}

		n := proto.Clone(n).(*spec.Node)
		out = append(out, n)
	}

	return out
}

// Deletes any matching `nodes` in the passed in `nodepool`
// If the passed in `nodes` contain all of the nodes of the
// `nodepool` then the nodepool will be modified to contain
// no nodes at all.
func DeleteNodes(nodepool *spec.NodePool, nodes []string) {
	if nodepool == nil {
		return
	}

	var deleted []*spec.Node
	nodepool.Nodes = slices.DeleteFunc(nodepool.Nodes, func(n *spec.Node) bool {
		if slices.Contains(nodes, n.Name) {
			deleted = append(deleted, n)
			return true
		}
		return false
	})

	switch np := nodepool.GetType().(type) {
	case *spec.NodePool_DynamicNodePool:
		np.DynamicNodePool.Count -= int32(len(deleted))
	case *spec.NodePool_StaticNodePool:
		for _, deleted := range deleted {
			delete(np.StaticNodePool.NodeKeys, deleted.Public)
		}
	}

	clear(deleted)
}

// Returns true if the node is within one of the provided nodepools.
func ContainsNode(nodepools []*spec.NodePool, nodeName string) bool {
	for _, np := range nodepools {
		for _, node := range np.Nodes {
			if node.Name == nodeName {
				return true
			}
		}
	}

	return false
}

func FindNode(nodepools []*spec.NodePool, nodeName string) (nodepool *spec.NodePool, node *spec.Node) {
	for _, np := range nodepools {
		i := slices.IndexFunc(np.Nodes, func(n *spec.Node) bool { return n.Name == nodeName })
		if i < 0 {
			continue
		}
		nodepool = np
		node = np.Nodes[i]
		return
	}
	return
}

// IndexByName returns the position of the nodepool within the slice, if not found -1 is returned.
func IndexByName(nodePoolName string, nodepools []*spec.NodePool) int {
	for i, np := range nodepools {
		if np.Name == nodePoolName {
			return i
		}
	}

	return -1
}

// FindByName returns the first Nodepool that will have same name as specified in parameters, nil otherwise.
func FindByName(nodePoolName string, nodePools []*spec.NodePool) *spec.NodePool {
	for _, np := range nodePools {
		if np.Name == nodePoolName {
			return np
		}
	}
	return nil
}

// ExtractRegions will return a list of all regions used in list of nodepools
func ExtractRegions(nodepools []*spec.DynamicNodePool) []string {
	// create a set of region
	set := make(map[string]struct{})
	for _, nodepool := range nodepools {
		set[nodepool.Region] = struct{}{}
	}
	return slices.Collect(maps.Keys(set))
}

// ExtractRegionNetwork will return a unique list of all regions with networks used in list of nodepools
func ExtractRegionNetwork(nodepools []*spec.DynamicNodePool) []RegionNetwork {
	set := make(map[RegionNetwork]struct{})
	for _, nodepool := range nodepools {
		key := RegionNetwork{
			Region:          nodepool.Region,
			ExternalNetwork: nodepool.ExternalNetworkName,
		}
		set[key] = struct{}{}
	}
	return slices.Collect(maps.Keys(set))
}

// ExtractDynamic returns slice of dynamic node pools.
func ExtractDynamic(nodepools []*spec.NodePool) []*spec.DynamicNodePool {
	dnps := make([]*spec.DynamicNodePool, 0, len(nodepools))
	for _, np := range nodepools {
		if n := np.GetDynamicNodePool(); n != nil {
			dnps = append(dnps, n)
		}
	}
	return dnps
}

// Autoscaled returns all autoscaled nodepools.
func Autoscaled(nodepools []*spec.NodePool) []*spec.NodePool {
	var autoscaled []*spec.NodePool

	for _, np := range nodepools {
		if n := np.GetDynamicNodePool(); n != nil {
			if n.AutoscalerConfig != nil {
				autoscaled = append(autoscaled, np)
			}
		}
	}

	return autoscaled
}

// Returns true if the nodepool is autoscaled.
func IsAutoscaled(np *spec.NodePool) bool {
	if n := np.GetDynamicNodePool(); n != nil {
		if n.AutoscalerConfig != nil {
			return true
		}
	}
	return false
}

// Dynamic returns every dynamic nodepool.
func Dynamic(nodepools []*spec.NodePool) []*spec.NodePool {
	dynamic := make([]*spec.NodePool, 0, len(nodepools))
	for _, n := range nodepools {
		if n.GetDynamicNodePool() != nil {
			dynamic = append(dynamic, n)
		}
	}
	return dynamic
}

// WithRetained returns the nodepools with the nodes of the retained nodepools of the same name
// added, followed by the retained nodepools of no such name, for rendering them. The returned
// nodepools share their own nodes with the passed in ones.
func WithRetained(nodepools, retained []*spec.NodePool) []*spec.NodePool {
	if len(retained) == 0 {
		return nodepools
	}
	out := make([]*spec.NodePool, 0, len(nodepools))
	for _, np := range nodepools {
		var extra []*spec.Node
		for _, r := range retained {
			if r.Name != np.Name {
				continue
			}
			for _, n := range r.Nodes {
				if !slices.ContainsFunc(np.Nodes, func(o *spec.Node) bool { return o.Name == n.Name }) {
					extra = append(extra, n)
				}
			}
		}
		if len(extra) == 0 {
			out = append(out, np)
			continue
		}
		merged := cloneWithoutNodes(np)
		merged.Nodes = append(slices.Clone(np.Nodes), extra...)
		out = append(out, merged)
	}
	for _, r := range retained {
		if FindByName(r.Name, nodepools) == nil {
			out = append(out, r)
		}
	}
	return out
}

// Static returns every static nodepool.
func Static(nodepools []*spec.NodePool) []*spec.NodePool {
	static := make([]*spec.NodePool, 0, len(nodepools))
	for _, n := range nodepools {
		if n.GetStaticNodePool() != nil {
			static = append(static, n)
		}
	}
	return static
}

func MatchNameAndHashWithTemplate(nodepoolType, nodepoolName string) (t, h string) {
	if len(nodepoolName) != len(nodepoolType)+hash.Length+1 {
		return
	}

	idx := strings.LastIndex(nodepoolName, "-")
	if idx < 0 {
		return
	}

	if nodepoolName[:idx] != nodepoolType {
		return
	}

	t = nodepoolName[:idx]
	h = nodepoolName[idx+1:]

	return
}

func HasNodePoolTypeOf(nodepoolType, nodepoolName string) bool {
	typ, _ := MatchNameAndHashWithTemplate(nodepoolType, nodepoolName)
	return nodepoolType == typ
}

func MustExtractNameAndHash(pool string) (name, hash string) {
	idx := strings.LastIndex(pool, "-")
	if idx < 0 {
		panic("this function expect that the nodepool name contains a appended hash delimited by '-'")
	}

	name = pool[:idx]
	hash = pool[idx+1:]

	return name, hash
}

// FirstControlNode returns the first control node encountered.
func FirstControlNode(nodepools []*spec.NodePool) *spec.Node {
	for _, np := range nodepools {
		if np.IsControl && len(np.Nodes) > 0 {
			return np.Nodes[0]
		}
	}
	return nil
}

// Returns a random dynamic node. Nil if there is none.
func RandomDynamicNode(nodepools iter.Seq[*spec.NodePool]) *spec.Node {
	var nodes []*spec.Node

	for np := range nodepools {
		if np.GetDynamicNodePool() != nil {
			nodes = append(nodes, np.Nodes...)
		}
	}

	if len(nodes) == 0 {
		return nil
	}

	idx := rand.IntN(len(nodes))
	return nodes[idx]
}

// Returns a random node public Endpoint, SSH key, and SSH port to connect to it. Empty strings if there is none.
func RandomNodePublicEndpoint(nps []*spec.NodePool) (username, endpoint, key, sshPort string) {
	if len(nps) == 0 {
		return "", "", "", ""
	}

	idx := rand.IntN(len(nps))
	np := nps[idx]

	if len(np.Nodes) == 0 {
		return "", "", "", ""
	}

	idx = rand.IntN(len(np.Nodes))
	node := np.Nodes[idx]

	endpoint = node.Public
	username = NodeSSHUsername(node)
	port := fmt.Sprint(NodeSSHPort(np, node))

	switch t := np.Type.(type) {
	case *spec.NodePool_DynamicNodePool:
		return username, endpoint, t.DynamicNodePool.PrivateKey, port
	case *spec.NodePool_StaticNodePool:
		return username, endpoint, t.StaticNodePool.NodeKeys[node.Public], port
	default:
		return "", "", "", ""
	}
}

// DynamicGenerateKeys creates private keys files for all nodes in the provided dynamic node pools in form
// of <node name>.pem.
func DynamicGenerateKeys(nodepools []*spec.NodePool, outputDir string) error {
	errs := make([]error, 0, len(nodepools))
	for _, dnp := range nodepools {
		pk := dnp.GetDynamicNodePool().PrivateKey
		if err := fileutils.CreateKey(pk, outputDir, fmt.Sprintf("%s.pem", dnp.Name)); err != nil {
			errs = append(errs, fmt.Errorf("%q failed to create key file: %w", dnp.Name, err))
		}
	}
	return errors.Join(errs...)
}

// StaticGenerateKeys creates private keys files for all nodes in the provided static node pools in form
// of <node name>.pem.
func StaticGenerateKeys(nodepools []*spec.NodePool, outputDir string) error {
	errs := make([]error, 0, len(nodepools))
	for _, staticNp := range nodepools {
		sp := staticNp.GetStaticNodePool()
		for _, node := range staticNp.Nodes {
			if key, ok := sp.NodeKeys[node.Public]; ok {
				if err := fileutils.CreateKey(key, outputDir, fmt.Sprintf("%s.pem", node.Name)); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	// If empty, returns nil
	return errors.Join(errs...)
}

// FindReferences return all nodepools that share the given name.
func FindReferences(name string, nodePools []*spec.NodePool) []*spec.NodePool {
	var references []*spec.NodePool
	for _, np := range nodePools {
		if np.Name == name {
			references = append(references, np)
		}
	}
	return references
}

// Returns all Public Endpoints, for all of the nodes for the passed in nodepools.
func PublicEndpoints(nodepools []*spec.NodePool) []string {
	var ips []string

	for _, nodepool := range nodepools {
		for _, node := range nodepool.Nodes {
			ips = append(ips, node.Public)
		}
	}

	return ips
}

// WithoutNodes returns a copy of the nodepool without its nodes, with the count of a dynamic
// nodepool set to 0.
func WithoutNodes(np *spec.NodePool) *spec.NodePool {
	out := cloneWithoutNodes(np)
	if dyn := out.GetDynamicNodePool(); dyn != nil {
		dyn.Count = 0
	}
	return out
}

// cloneWithoutNodes returns a deep copy of the nodepool with no nodes, so its nodes are never copied.
func cloneWithoutNodes(np *spec.NodePool) *spec.NodePool {
	nodes := np.Nodes
	np.Nodes = nil
	out := proto.Clone(np).(*spec.NodePool)
	np.Nodes = nodes
	return out
}

// NodesNamed returns the nodes of the nodepool with a name in names, without copying them.
func NodesNamed(np *spec.NodePool, names []string) []*spec.Node {
	var out []*spec.Node
	for _, n := range np.GetNodes() {
		if slices.Contains(names, n.Name) {
			out = append(out, n)
		}
	}
	return out
}

// NodeNames returns the names of the nodes.
func NodeNames(nodes []*spec.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.Name)
	}
	return out
}

// CloneNodes returns a deep copy of the nodes.
func CloneNodes(nodes []*spec.Node) []*spec.Node {
	out := make([]*spec.Node, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, proto.Clone(n).(*spec.Node))
	}
	return out
}

// KeepNodes keeps only the nodes of the nodepool with a name in names, and sets the count of a
// dynamic nodepool to the number of nodes kept.
func KeepNodes(np *spec.NodePool, names []string) {
	np.Nodes = slices.DeleteFunc(np.Nodes, func(n *spec.Node) bool { return !slices.Contains(names, n.Name) })
	if dyn := np.GetDynamicNodePool(); dyn != nil {
		dyn.Count = int32(len(np.Nodes))
	}
}

// BuiltNodeNames returns the names in names of the nodes of the nodepool that were built, which
// have a public endpoint.
func BuiltNodeNames(np *spec.NodePool, names []string) []string {
	var out []string
	for _, n := range np.GetNodes() {
		if slices.Contains(names, n.Name) && n.Public != "" {
			out = append(out, n.Name)
		}
	}
	return out
}
