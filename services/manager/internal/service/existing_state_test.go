package service

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/berops/claudie/api/manifest"
	"github.com/berops/claudie/internal/hash"
	"github.com/berops/claudie/internal/nodepools"
	"github.com/berops/claudie/internal/spectesting"
	"github.com/berops/claudie/proto/pb/spec"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
)

func Test_transferExistingDns(t *testing.T) {
	type args struct {
		current *spec.LBcluster
		desired *spec.LBcluster
	}
	tests := []struct {
		name     string
		args     args
		validate func(t *testing.T, args args)
	}{
		{
			name:     "desired-nil",
			args:     args{current: &spec.LBcluster{}, desired: nil},
			validate: func(t *testing.T, args args) { assert.Nil(t, args.desired) },
		},
		{
			name: "generate-hostname-1",
			args: args{
				current: &spec.LBcluster{},
				desired: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns:         &spec.DNS{Hostname: ""},
				},
			},
			validate: func(t *testing.T, args args) {
				// Generation of DNS is not done at this function.
				assert.Empty(t, args.desired.Dns.Hostname)
			},
		},
		{
			name: "generate-hostname-2",
			args: args{
				current: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns:         &spec.DNS{Hostname: "test-hostname", Endpoint: "test-endpoint"},
				},
				desired: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns:         &spec.DNS{Hostname: ""},
				},
			},
			validate: func(t *testing.T, args args) {
				assert.NotEmpty(t, args.desired.Dns.Hostname)
				assert.Equal(t, "test-hostname", args.desired.Dns.Hostname)
				assert.Equal(t, "test-endpoint", args.desired.Dns.Endpoint)
			},
		},
		{
			name: "generate-hostname-2",
			args: args{
				current: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns:         &spec.DNS{Hostname: "test-hostname", Endpoint: "test-endpoint"},
				},
				desired: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns:         &spec.DNS{Hostname: "other-hostname"},
				},
			},
			validate: func(t *testing.T, args args) {
				assert.NotEmpty(t, args.desired.Dns.Hostname)
				assert.Equal(t, "other-hostname", args.desired.Dns.Hostname)
				assert.Empty(t, args.desired.Dns.Endpoint)
			},
		},
		{
			name: "alternative-names-1",
			args: args{
				current: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns: &spec.DNS{
						Hostname: "test-hostname",
						Endpoint: "test-endpoint",
						AlternativeNames: []*spec.AlternativeName{
							{
								Hostname: "app1",
								Endpoint: "app1.endpoint",
							},
							{
								Hostname: "app2",
								Endpoint: "app2.endpoint",
							},
							{
								Hostname: "app3",
								Endpoint: "app3.endpoint",
							},
						},
					},
				},
				desired: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns: &spec.DNS{
						AlternativeNames: []*spec.AlternativeName{
							{
								Hostname: "app1",
								Endpoint: "app1.endpoint",
							},
							{
								Hostname: "app2",
								Endpoint: "app2.endpoint",
							},
							{
								Hostname: "app3",
								Endpoint: "app3.endpoint",
							},
						},
					},
				},
			},
			validate: func(t *testing.T, args args) {
				assert.NotEmpty(t, args.desired.Dns.Hostname)
				assert.Equal(t, "test-hostname", args.desired.Dns.Hostname)
				assert.Equal(t, "test-endpoint", args.desired.Dns.Endpoint)
				assert.Equal(t, args.current.Dns.AlternativeNames, args.desired.Dns.AlternativeNames)
			},
		},
		{
			name: "alternative-names-2",
			args: args{
				current: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns: &spec.DNS{
						Hostname: "test-hostname",
						Endpoint: "test-endpoint",
						AlternativeNames: []*spec.AlternativeName{
							{
								Hostname: "app1",
								Endpoint: "app1.endpoint",
							},
							{
								Hostname: "app2",
								Endpoint: "app2.endpoint",
							},
							{
								Hostname: "app3",
								Endpoint: "app3.endpoint",
							},
						},
					},
				},
				desired: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns: &spec.DNS{
						AlternativeNames: []*spec.AlternativeName{
							{
								Hostname: "app1",
								Endpoint: "app1.endpoint",
							},
							{
								Hostname: "app3",
								Endpoint: "app3.endpoint",
							},
						},
					},
				},
			},
			validate: func(t *testing.T, args args) {
				assert.NotEmpty(t, args.desired.Dns.Hostname)
				assert.Equal(t, "test-hostname", args.desired.Dns.Hostname)
				assert.Equal(t, "test-endpoint", args.desired.Dns.Endpoint)
				assert.NotEqual(t, args.current.Dns.AlternativeNames, args.desired.Dns.AlternativeNames)
				assert.Equal(t, 2, len(args.desired.Dns.AlternativeNames))
				assert.False(t, slices.ContainsFunc(args.desired.Dns.AlternativeNames, func(n *spec.AlternativeName) bool { return n.Hostname == "app2" }))
				assert.True(t, slices.ContainsFunc(args.desired.Dns.AlternativeNames, func(n *spec.AlternativeName) bool { return n.Hostname == "app1" && n.Endpoint == "app1.endpoint" }))
				assert.True(t, slices.ContainsFunc(args.desired.Dns.AlternativeNames, func(n *spec.AlternativeName) bool { return n.Hostname == "app3" && n.Endpoint == "app3.endpoint" }))
			},
		},
		{
			name: "alternative-names-3",
			args: args{
				current: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns: &spec.DNS{
						Hostname: "test-hostname",
						Endpoint: "test-endpoint",
						AlternativeNames: []*spec.AlternativeName{
							{
								Hostname: "app1",
								Endpoint: "app1.endpoint",
							},
							{
								Hostname: "app2",
								Endpoint: "app2.endpoint",
							},
							{
								Hostname: "app3",
								Endpoint: "app3.endpoint",
							},
						},
					},
				},
				desired: &spec.LBcluster{
					ClusterInfo: &spec.ClusterInfo{Name: "cluster-1"},
					Dns:         &spec.DNS{AlternativeNames: nil},
				},
			},
			validate: func(t *testing.T, args args) {
				assert.NotEmpty(t, args.desired.Dns.Hostname)
				assert.Equal(t, "test-hostname", args.desired.Dns.Hostname)
				assert.Equal(t, "test-endpoint", args.desired.Dns.Endpoint)
				assert.Empty(t, args.desired.Dns.AlternativeNames)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			transferDns(tt.args.current, tt.args.desired)
			tt.validate(t, tt.args)
		})
	}
}

func Test_updateClusterInfo(t *testing.T) {
	type args struct {
		desired *spec.ClusterInfo
		current *spec.ClusterInfo
	}
	tests := []struct {
		name     string
		args     args
		wantErr  assert.ErrorAssertionFunc
		validate func(t *testing.T, args args)
	}{
		{
			name: "transfer-cluster-info-state-autoscaler",
			args: args{
				current: &spec.ClusterInfo{
					Name: "current",
					Hash: "current",
					NodePools: []*spec.NodePool{
						{
							Type: &spec.NodePool_DynamicNodePool{
								DynamicNodePool: &spec.DynamicNodePool{
									Provider:   &spec.Provider{},
									PublicKey:  "current-pk",
									PrivateKey: "current-sk",
									Cidr:       "current-cidr",
									Count:      3,
									AutoscalerConfig: &spec.AutoscalerConf{
										Min: 3,
										Max: 12,
									},
								},
							},
							Name: "np0",
							Nodes: []*spec.Node{
								{
									Name:     "node-0",
									Private:  "private",
									Public:   "public",
									NodeType: spec.NodeType_apiEndpoint,
									Username: "username",
								},
								{
									Name:     "node-1",
									Private:  "private",
									Public:   "public",
									NodeType: spec.NodeType_worker,
									Username: "username",
								},
								{
									Name:     "node-2",
									Private:  "private",
									Public:   "public",
									NodeType: spec.NodeType_worker,
									Username: "username",
								},
							},
							IsControl: true,
						},
					},
				},
				desired: &spec.ClusterInfo{
					Name: "current",
					Hash: "desired",
					NodePools: []*spec.NodePool{
						{
							Name: "np0",
							Type: &spec.NodePool_DynamicNodePool{
								DynamicNodePool: &spec.DynamicNodePool{
									Provider: &spec.Provider{},
									Count:    3,
									AutoscalerConfig: &spec.AutoscalerConf{
										Min: 3,
										Max: 12,
									},
								},
							},
						},
					},
				},
			},
			wantErr: func(t assert.TestingT, err error, i ...interface{}) bool { return assert.Nil(t, err) },
			validate: func(t *testing.T, args args) {
				assert.Equal(t, int32(3), args.desired.NodePools[0].GetDynamicNodePool().Count)
				assert.Equal(t, 1, len(args.desired.NodePools))
				assert.Equal(t, 3, len(args.desired.NodePools[0].Nodes))
				assert.Equal(t, "node-0", args.desired.NodePools[0].Nodes[0].Name)
				assert.Equal(t, "node-1", args.desired.NodePools[0].Nodes[1].Name)
				assert.Equal(t, "node-2", args.desired.NodePools[0].Nodes[2].Name)
				assert.Equal(t, "current-cidr", args.desired.NodePools[0].GetDynamicNodePool().Cidr)
				assert.Equal(t, "current-pk", args.desired.NodePools[0].GetDynamicNodePool().PublicKey)
				assert.Equal(t, "current-sk", args.desired.NodePools[0].GetDynamicNodePool().PrivateKey)
			},
		},
		{
			name: "transfer-cluster-info-state",
			args: args{
				current: &spec.ClusterInfo{
					Name: "current",
					Hash: "current",
					NodePools: []*spec.NodePool{
						{
							Type: &spec.NodePool_DynamicNodePool{
								DynamicNodePool: &spec.DynamicNodePool{
									Provider:   &spec.Provider{},
									PublicKey:  "current-pk",
									PrivateKey: "current-sk",
									Cidr:       "current-cidr",
									Count:      1,
								},
							},
							Name: "np0",
							Nodes: []*spec.Node{
								{
									Name:     "node-0",
									Private:  "private",
									Public:   "public",
									NodeType: spec.NodeType_apiEndpoint,
									Username: "username",
								},
							},
							IsControl: true,
						},
					},
				},
				desired: &spec.ClusterInfo{
					Name: "current",
					Hash: "desired",
					NodePools: []*spec.NodePool{
						{
							Name: "np0", Type: &spec.NodePool_DynamicNodePool{
								DynamicNodePool: &spec.DynamicNodePool{
									Provider: &spec.Provider{},
									Count:    2,
								},
							},
						},
					},
				},
			},
			wantErr: func(t assert.TestingT, err error, i ...interface{}) bool { return assert.Nil(t, err) },
			validate: func(t *testing.T, args args) {
				assert.Equal(t, 1, len(args.desired.NodePools))
				assert.Equal(t, 1, len(args.desired.NodePools[0].Nodes))
				assert.Equal(t, "node-0", args.desired.NodePools[0].Nodes[0].Name)
				assert.Equal(t, "current-cidr", args.desired.NodePools[0].GetDynamicNodePool().Cidr)
				assert.Equal(t, "current-pk", args.desired.NodePools[0].GetDynamicNodePool().PublicKey)
				assert.Equal(t, "current-sk", args.desired.NodePools[0].GetDynamicNodePool().PrivateKey)
			},
		},
		{
			name: "transfer-cluster-info-state-static-pool",
			args: args{
				current: &spec.ClusterInfo{
					Name: "current",
					Hash: "current",
					NodePools: []*spec.NodePool{
						{
							Type: &spec.NodePool_StaticNodePool{
								StaticNodePool: &spec.StaticNodePool{},
							},
							Name: "np0",
							Nodes: []*spec.Node{
								{
									Name:     "node-0",
									Private:  "private",
									Public:   "127.0.0.1",
									NodeType: spec.NodeType_apiEndpoint,
									Username: "username",
								},
							},
							IsControl: false,
						},
					},
				},
				desired: &spec.ClusterInfo{
					Name: "current",
					Hash: "desired",
					NodePools: []*spec.NodePool{
						{
							Name: "np0",
							Type: &spec.NodePool_StaticNodePool{StaticNodePool: &spec.StaticNodePool{}},
							Nodes: []*spec.Node{
								{Public: "127.0.0.1"},
								{Public: "127.0.0.2"},
								{Public: "127.0.0.3"},
							},
						},
					},
				},
			},
			wantErr: func(t assert.TestingT, err error, i ...interface{}) bool { return assert.Nil(t, err) },
			validate: func(t *testing.T, args args) {
				assert.Equal(t, 1, len(args.desired.NodePools))
				assert.Equal(t, 3, len(args.desired.NodePools[0].Nodes))
				assert.Equal(t, "node-0", args.desired.NodePools[0].Nodes[0].Name)
				assert.Equal(t, "private", args.desired.NodePools[0].Nodes[0].Private)
				assert.Equal(t, spec.NodeType_apiEndpoint, args.desired.NodePools[0].Nodes[0].NodeType)

				assert.Equal(t, "node-0", args.desired.NodePools[0].Nodes[0].Name)
				// Names are not generated, only matching state is transferred.
				assert.Equal(t, "", args.desired.NodePools[0].Nodes[1].Name)
				assert.Equal(t, "", args.desired.NodePools[0].Nodes[2].Name)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			transferClusterInfo(tt.args.current, tt.args.desired)
			tt.validate(t, tt.args)
		})
	}
}

func Test_copyK8sNodePoolsNamesFromCurrentState(t *testing.T) {
	type args struct {
		used     map[string]struct{}
		nodepool string
		current  *spec.K8Scluster
		desired  *spec.K8Scluster
	}
	tests := []struct {
		name     string
		args     args
		validate func(t *testing.T, args args)
	}{
		{
			name: "transfer-hashes",
			args: args{
				used: map[string]struct{}{
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
				},
				nodepool: "np0",
				current: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
					NodePools: []*spec.NodePool{
						{
							Type: &spec.NodePool_DynamicNodePool{
								DynamicNodePool: &spec.DynamicNodePool{},
							},
							Name: fmt.Sprintf("np0-%s", hash.Create(hash.Length)),
						},
					},
				}},
				desired: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
					NodePools: []*spec.NodePool{
						{
							Type: &spec.NodePool_DynamicNodePool{
								DynamicNodePool: &spec.DynamicNodePool{},
							},
							Name: "np0",
						},
					},
				}},
			},
			validate: func(t *testing.T, args args) {
				assert.Equal(t, args.current.ClusterInfo.NodePools[0].Name, args.desired.ClusterInfo.NodePools[0].Name)
				_, hash := nodepools.MatchNameAndHashWithTemplate("np0", args.current.ClusterInfo.NodePools[0].Name)
				_, ok := args.used[hash]
				assert.True(t, ok)
			},
		},
		{
			name: "no-transfer",
			args: args{
				used: map[string]struct{}{
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
				},
				nodepool: "np0",
				current: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
					NodePools: []*spec.NodePool{
						{
							Type: &spec.NodePool_DynamicNodePool{
								DynamicNodePool: &spec.DynamicNodePool{},
							},
							Name: fmt.Sprintf("np0-%s", hash.Create(hash.Length)),
						},
					},
				}},
				desired: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
					NodePools: []*spec.NodePool{
						{
							Type: &spec.NodePool_DynamicNodePool{
								DynamicNodePool: &spec.DynamicNodePool{},
							},
							Name: "np-0",
						},
					},
				}},
			},
			validate: func(t *testing.T, args args) {
				assert.NotEqual(t, args.current.ClusterInfo.NodePools[0].Name, args.desired.ClusterInfo.NodePools[0].Name)
				_, h := nodepools.MatchNameAndHashWithTemplate("np0", args.current.ClusterInfo.NodePools[0].Name)
				assert.Equal(t, hash.Length, len(h))
				_, ok := args.used[h]
				assert.True(t, ok)
				assert.Equal(t, args.desired.ClusterInfo.NodePools[0].Name, "np-0")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resolveK8sNodePoolReferences(tt.args.used, tt.args.nodepool, tt.args.current, tt.args.desired)
			tt.validate(t, tt.args)
		})
	}
}

func Test_copyLbNodePoolNamesFromCurrentState(t *testing.T) {
	type args struct {
		used     map[string]struct{}
		nodepool string
		current  []*spec.LBcluster
		desired  []*spec.LBcluster
	}
	tests := []struct {
		name     string
		args     args
		validate func(t *testing.T, args args)
	}{
		{
			name: "transfer-hash",
			args: args{
				used: map[string]struct{}{
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
				},
				nodepool: "np-0",
				current: []*spec.LBcluster{{
					ClusterInfo: &spec.ClusterInfo{
						NodePools: []*spec.NodePool{
							{
								Type: &spec.NodePool_DynamicNodePool{
									DynamicNodePool: &spec.DynamicNodePool{},
								},
								Name: fmt.Sprintf("np-0-%s", hash.Create(hash.Length)),
							},
						},
					},
				}},
				desired: []*spec.LBcluster{
					{
						ClusterInfo: &spec.ClusterInfo{
							NodePools: []*spec.NodePool{
								{
									Type: &spec.NodePool_DynamicNodePool{
										DynamicNodePool: &spec.DynamicNodePool{},
									},
									Name: "np-0",
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, args args) {
				assert.Equal(t, args.current[0].ClusterInfo.NodePools[0].Name, args.desired[0].ClusterInfo.NodePools[0].Name)
				_, h := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired[0].ClusterInfo.NodePools[0].Name)
				assert.Equal(t, hash.Length, len(h))
				_, ok := args.used[h]
				assert.True(t, ok)
			},
		},
		{
			name: "no-transfer",
			args: args{
				used: map[string]struct{}{
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
					hash.Create(hash.Length): {},
				},
				nodepool: "np-0",
				current: []*spec.LBcluster{{
					ClusterInfo: &spec.ClusterInfo{
						NodePools: []*spec.NodePool{
							{
								Type: &spec.NodePool_DynamicNodePool{
									DynamicNodePool: &spec.DynamicNodePool{},
								},
								Name: fmt.Sprintf("np-0-%s", hash.Create(hash.Length)),
							},
						},
					},
				}},
				desired: []*spec.LBcluster{
					{
						ClusterInfo: &spec.ClusterInfo{
							NodePools: []*spec.NodePool{
								{
									Type: &spec.NodePool_DynamicNodePool{
										DynamicNodePool: &spec.DynamicNodePool{},
									},
									Name: "np0",
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, args args) {
				assert.NotEqual(t, args.current[0].ClusterInfo.NodePools[0].Name, args.desired[0].ClusterInfo.NodePools[0].Name)
				_, hash := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired[0].ClusterInfo.NodePools[0].Name)
				assert.Empty(t, hash)
				_, ok := args.used[hash]
				assert.False(t, ok)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resolveLbNodePoolReferences(tt.args.used, tt.args.nodepool, tt.args.current, tt.args.desired)
			tt.validate(t, tt.args)
		})
	}
}

func Test_deduplicateNodepoolNames(t *testing.T) {
	type args struct {
		from    *manifest.Manifest
		state   *spec.ClusterState
		desired *spec.Clusters
	}
	tests := []struct {
		name     string
		args     args
		validate func(t *testing.T, args args)
	}{
		{
			name: "dedup-k8s",
			args: args{
				from: &manifest.Manifest{
					NodePools: manifest.NodePool{Dynamic: []manifest.DynamicNodePool{{Name: "np-0"}}},
				},
				state: &spec.ClusterState{},
				desired: &spec.Clusters{
					K8S: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
						Name: "desired",
						NodePools: []*spec.NodePool{
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
						},
					}},
				},
			},
			validate: func(t *testing.T, args args) {
				n, h := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.K8S.ClusterInfo.NodePools[0].Name)
				assert.Equal(t, hash.Length, len(h))
				assert.Equal(t, "np-0", n)

				n, h = nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.K8S.ClusterInfo.NodePools[1].Name)
				assert.Equal(t, hash.Length, len(h))
				assert.Equal(t, "np-0", n)
			},
		},
		{
			name: "dedup-k8s-multiple",
			args: args{
				from: &manifest.Manifest{
					NodePools: manifest.NodePool{Dynamic: []manifest.DynamicNodePool{{Name: "np-0"}}},
				},
				state: &spec.ClusterState{
					Current: &spec.Clusters{
						K8S: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
							Name: "desired",
							NodePools: []*spec.NodePool{
								{Name: "np-0-" + hash.Create(hash.Length), Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
								{Name: "np-0-" + hash.Create(hash.Length), Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
							},
						}},
					},
				},
				desired: &spec.Clusters{
					K8S: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
						Name: "desired",
						NodePools: []*spec.NodePool{
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
						},
					}},
				},
			},
			validate: func(t *testing.T, args args) {
				n, h := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.K8S.ClusterInfo.NodePools[0].Name)
				assert.Equal(t, hash.Length, len(h))
				assert.Equal(t, "np-0", n)

				o, oh := nodepools.MatchNameAndHashWithTemplate("np-0", args.state.Current.K8S.ClusterInfo.NodePools[0].Name)
				assert.Equal(t, oh, h)
				assert.Equal(t, o, n)

				n, h = nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.K8S.ClusterInfo.NodePools[1].Name)
				assert.Equal(t, hash.Length, len(h))
				assert.Equal(t, "np-0", n)

				o, oh = nodepools.MatchNameAndHashWithTemplate("np-0", args.state.Current.K8S.ClusterInfo.NodePools[1].Name)
				assert.Equal(t, oh, h)
				assert.Equal(t, o, n)
			},
		},
		{
			name: "dedup-k8s-with-lbs",
			args: args{
				from: &manifest.Manifest{
					NodePools: manifest.NodePool{Dynamic: []manifest.DynamicNodePool{{Name: "np-0"}}},
				},
				state: &spec.ClusterState{},
				desired: &spec.Clusters{
					K8S: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
						Name: "desired",
						NodePools: []*spec.NodePool{
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
						},
					}},
					LoadBalancers: &spec.LoadBalancers{Clusters: []*spec.LBcluster{{ClusterInfo: &spec.ClusterInfo{
						Name: "desired-lb",
						NodePools: []*spec.NodePool{
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
						},
					}}}},
				},
			},
			validate: func(t *testing.T, args args) {
				name, hash1 := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.K8S.ClusterInfo.NodePools[0].Name)
				assert.Equal(t, hash.Length, len(hash1))
				assert.Equal(t, "np-0", name)

				name, hash2 := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.K8S.ClusterInfo.NodePools[1].Name)
				assert.Equal(t, hash.Length, len(hash2))
				assert.Equal(t, "np-0", name)

				name, hash3 := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.LoadBalancers.Clusters[0].ClusterInfo.NodePools[0].Name)
				assert.Equal(t, hash.Length, len(hash3))
				assert.Equal(t, "np-0", name)

				assert.NotEqual(t, hash1, hash2)
				assert.NotEqual(t, hash1, hash3)
				assert.NotEqual(t, hash2, hash3)
			},
		},
		{
			name: "dedup-k8s-with-lbs-multiple",
			args: args{
				from: &manifest.Manifest{
					NodePools: manifest.NodePool{Dynamic: []manifest.DynamicNodePool{{Name: "np-0"}}},
				},
				state: &spec.ClusterState{
					Current: &spec.Clusters{
						K8S: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
							Name: "desired",
							NodePools: []*spec.NodePool{
								{Name: "np-0-" + hash.Create(hash.Length), Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
								{Name: "np-0-" + hash.Create(hash.Length), Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
							},
						}},
						LoadBalancers: &spec.LoadBalancers{
							Clusters: []*spec.LBcluster{
								{
									ClusterInfo: &spec.ClusterInfo{
										Name: "desired-lb",
										NodePools: []*spec.NodePool{
											{Name: "np-0-" + hash.Create(hash.Length), Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
											{Name: "np-0-" + hash.Create(hash.Length), Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
										},
									},
								},
							},
						},
					},
				},
				desired: &spec.Clusters{
					K8S: &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
						Name: "desired",
						NodePools: []*spec.NodePool{
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
						},
					}},
					LoadBalancers: &spec.LoadBalancers{Clusters: []*spec.LBcluster{{ClusterInfo: &spec.ClusterInfo{
						Name: "desired-lb",
						NodePools: []*spec.NodePool{
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
							{Name: "np-0", Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{}}},
						},
					}}}},
				},
			},
			validate: func(t *testing.T, args args) {
				name, hash1 := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.K8S.ClusterInfo.NodePools[0].Name)
				assert.Equal(t, hash.Length, len(hash1))
				assert.Equal(t, "np-0", name)

				o, oh1 := nodepools.MatchNameAndHashWithTemplate("np-0", args.state.Current.K8S.ClusterInfo.NodePools[0].Name)
				assert.Equal(t, oh1, hash1)
				assert.Equal(t, o, name)

				name, hash2 := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.K8S.ClusterInfo.NodePools[1].Name)
				assert.Equal(t, hash.Length, len(hash2))
				assert.Equal(t, "np-0", name)

				o, oh2 := nodepools.MatchNameAndHashWithTemplate("np-0", args.state.Current.K8S.ClusterInfo.NodePools[1].Name)
				assert.Equal(t, oh2, hash2)
				assert.Equal(t, o, name)

				name, hash3 := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.LoadBalancers.Clusters[0].ClusterInfo.NodePools[0].Name)
				assert.Equal(t, hash.Length, len(hash3))
				assert.Equal(t, "np-0", name)

				o, oh3 := nodepools.MatchNameAndHashWithTemplate("np-0", args.state.Current.LoadBalancers.Clusters[0].ClusterInfo.NodePools[0].Name)
				assert.Equal(t, oh3, hash3)
				assert.Equal(t, o, name)

				name, hash4 := nodepools.MatchNameAndHashWithTemplate("np-0", args.desired.LoadBalancers.Clusters[0].ClusterInfo.NodePools[1].Name)
				assert.Equal(t, hash.Length, len(hash4))
				assert.Equal(t, "np-0", name)

				o, oh4 := nodepools.MatchNameAndHashWithTemplate("np-0", args.state.Current.LoadBalancers.Clusters[0].ClusterInfo.NodePools[1].Name)
				assert.Equal(t, oh4, hash4)
				assert.Equal(t, o, name)

				assert.NotEqual(t, hash1, hash2)
				assert.NotEqual(t, hash1, hash3)
				assert.NotEqual(t, hash2, hash3)

				assert.NotEqual(t, hash1, hash4)
				assert.NotEqual(t, hash2, hash4)
				assert.NotEqual(t, hash3, hash4)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resolveDynamicNodePoolReferences(tt.args.from, tt.args.state.Current, tt.args.desired)
			tt.validate(t, tt.args)
		})
	}
}

func Test_transferStaticNodes(t *testing.T) {
	t.Parallel()

	current := spectesting.GenerateFakeK8SCluster(false)
	desired := proto.Clone(current).(*spec.K8Scluster)

	chosen := nodepools.Static(current.ClusterInfo.NodePools)[0]
	foundCurrent := chosen
	foundDesired := nodepools.FindByName(chosen.Name, desired.ClusterInfo.NodePools)

	prevCount := len(foundDesired.Nodes)
	prevNames := []string{foundDesired.Nodes[0].Name, foundDesired.Nodes[1].Name}
	// 1. delete some nodes from current state to simulate adding new nodes
	foundCurrent.Nodes = foundCurrent.Nodes[2:]

	deduplicateStaticNodeNames(&spec.Clusters{K8S: current}, &spec.Clusters{K8S: desired})

	newCount := len(foundDesired.Nodes)
	newNames := []string{foundDesired.Nodes[0].Name, foundDesired.Nodes[1].Name}

	assert.NotEqual(t, newNames[0], prevNames[0])
	assert.NotEqual(t, newNames[1], prevNames[1])
	assert.Equal(t, newCount, prevCount)
}

func Test_fillDynamicNodes(t *testing.T) {
	t.Parallel()

	k8s := spectesting.GenerateFakeK8SCluster(false)
	desired := slices.Collect(nodepools.Control(nodepools.Dynamic(k8s.ClusterInfo.NodePools)))[0]

	// 1. increase desired count to simulate adding nodes
	c := len(desired.Nodes)
	cd := desired.GetDynamicNodePool().Count

	desired.GetDynamicNodePool().Count += 2
	PopulateDynamicNodes("id1", desired, nil)

	assert.NotEqual(t, len(desired.Nodes), c)
	assert.Equal(t, len(desired.Nodes), c+2)
	assert.Equal(t, desired.GetDynamicNodePool().Count, cd+2)

	assert.Equal(t, spec.NodeType_master, desired.Nodes[len(desired.Nodes)-1].NodeType)
	assert.Equal(t, spec.NodeType_master, desired.Nodes[len(desired.Nodes)-2].NodeType)
	assert.True(t, strings.HasPrefix(desired.Nodes[len(desired.Nodes)-1].Name, "id1"))
	assert.True(t, strings.HasPrefix(desired.Nodes[len(desired.Nodes)-2].Name, "id1"))
	assert.False(t, strings.HasPrefix(desired.Nodes[len(desired.Nodes)-3].Name, "id1"))
}

func Test_transferExistingRole(t *testing.T) {
	t.Parallel()

	current := []*spec.Role{
		{
			Name:     "1",
			Settings: &spec.Role_Settings{EnvoyAdminPort: 2048},
		},
		{
			Name:     "2",
			Settings: &spec.Role_Settings{EnvoyAdminPort: 32100},
		},
		{
			Name:     "3",
			Settings: &spec.Role_Settings{EnvoyAdminPort: 45000},
		},
		{
			Name:     "4",
			Settings: &spec.Role_Settings{EnvoyAdminPort: 1024},
		},
	}

	desired := []*spec.Role{
		{
			Name:     "1",
			Settings: &spec.Role_Settings{EnvoyAdminPort: -1},
		},
		{
			Name:     "7",
			Settings: &spec.Role_Settings{EnvoyAdminPort: -1},
		},
		{
			Name:     "5",
			Settings: &spec.Role_Settings{EnvoyAdminPort: -1},
		},
		{
			Name:     "4",
			Settings: &spec.Role_Settings{EnvoyAdminPort: -1},
		},
	}

	transferRoles(current, desired)

	assert.Equal(t, int32(2048), desired[0].Settings.EnvoyAdminPort)
	assert.Equal(t, int32(1024), desired[3].Settings.EnvoyAdminPort)

	assert.Equal(t, int32(-1), desired[1].Settings.EnvoyAdminPort)
	assert.Equal(t, int32(-1), desired[2].Settings.EnvoyAdminPort)
}

func providerNodePool(name, providerSpecName string, isControl bool) *spec.NodePool {
	return &spec.NodePool{
		Name:      name,
		IsControl: isControl,
		Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{
			Provider: &spec.Provider{SpecName: providerSpecName, CloudProviderName: "aws"},
		}},
	}
}

func Test_resolveK8sNodePoolReferencesDifferentProvider(t *testing.T) {
	for _, isControl := range []bool{true, false} {
		current := &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
			NodePools: []*spec.NodePool{providerNodePool("np-abcdefg", "aws-a", isControl)},
		}}
		desired := &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
			NodePools: []*spec.NodePool{providerNodePool("np", "aws-b", isControl)},
		}}

		resolveK8sNodePoolReferences(map[string]struct{}{}, "np", current, desired)

		assert.Equal(t, "np", desired.ClusterInfo.NodePools[0].Name, "control=%v", isControl)
	}
}

func Test_resolveK8sNodePoolReferencesSameProvider(t *testing.T) {
	for _, isControl := range []bool{true, false} {
		current := &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
			NodePools: []*spec.NodePool{providerNodePool("np-abcdefg", "aws-a", isControl)},
		}}
		desired := &spec.K8Scluster{ClusterInfo: &spec.ClusterInfo{
			NodePools: []*spec.NodePool{providerNodePool("np", "aws-a", isControl)},
		}}

		resolveK8sNodePoolReferences(map[string]struct{}{}, "np", current, desired)

		assert.Equal(t, "np-abcdefg", desired.ClusterInfo.NodePools[0].Name, "control=%v", isControl)
	}
}

func Test_resolveLbNodePoolReferencesDifferentProvider(t *testing.T) {
	current := []*spec.LBcluster{{ClusterInfo: &spec.ClusterInfo{
		Name:      "lb",
		NodePools: []*spec.NodePool{providerNodePool("np-abcdefg", "aws-a", false)},
	}}}
	desired := []*spec.LBcluster{{ClusterInfo: &spec.ClusterInfo{
		Name:      "lb",
		NodePools: []*spec.NodePool{providerNodePool("np", "aws-b", false)},
	}}}

	resolveLbNodePoolReferences(map[string]struct{}{}, "np", current, desired)

	assert.Equal(t, "np", desired[0].ClusterInfo.NodePools[0].Name)
}
