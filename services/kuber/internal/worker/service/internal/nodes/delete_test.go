package nodes

import (
	"encoding/json"
	"testing"
)

// Output of `etcdctl member list -w json --hex=true` with a started member and
// a learner whose etcd never started (no name, no client URLs).
const memberListJSON = `{
  "header": {"cluster_id": "a1", "member_id": "b2", "raft_term": 4},
  "members": [
    {"ID": "1a2b3c", "name": "cp-1", "peerURLs": ["https://10.0.0.1:2380"], "clientURLs": ["https://10.0.0.1:2379"]},
    {"ID": "4d5e6f", "name": "cp-2", "peerURLs": ["https://10.0.0.2:2380"], "clientURLs": ["https://10.0.0.2:2379"]},
    {"ID": "7a8b9c", "peerURLs": ["https://10.0.0.3:2380"], "isLearner": true}
  ]
}`

func TestFindEtcdMember(t *testing.T) {
	var list etcdMemberList
	if err := json.Unmarshal([]byte(memberListJSON), &list); err != nil {
		t.Fatalf("failed to unmarshal member list: %v", err)
	}

	tests := []struct {
		name   string
		node   NodeInfo
		wantID string
		found  bool
	}{
		{"named member by name", NodeInfo{K8sName: "cp-2", Private: "10.0.0.2"}, "4d5e6f", true},
		{"named member by name without private ip", NodeInfo{K8sName: "cp-1"}, "1a2b3c", true},
		{"unnamed learner by peer url", NodeInfo{K8sName: "cp-3", Private: "10.0.0.3"}, "7a8b9c", true},
		{"unnamed learner, node has no private ip", NodeInfo{K8sName: "cp-3"}, "", false},
		{"unknown node", NodeInfo{K8sName: "cp-9", Private: "10.0.0.9"}, "", false},
		{"ip is not matched as a prefix", NodeInfo{K8sName: "cp-9", Private: "10.0.0.30"}, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := findEtcdMember(list, tt.node)
			if found != tt.found || got.Id != tt.wantID {
				t.Fatalf("findEtcdMember() = (%q, %v), want (%q, %v)", got.Id, found, tt.wantID, tt.found)
			}
		})
	}
}
