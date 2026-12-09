package store_test

import (
	"strings"
	"testing"

	"github.com/berops/claudie/proto/pb/spec"
	"github.com/berops/claudie/services/manager/internal/store"
	"github.com/google/go-cmp/cmp"
	"go.mongodb.org/mongo-driver/v2/bson"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/testing/protocmp"
)

func TestWarmNodePoolBufferSurvivesTheDatabase(t *testing.T) {
	buffer := warmNodePoolBuffer(t)

	if diff := cmp.Diff(buffer, throughTheDatabase(t, buffer), protocmp.Transform()); diff != "" {
		t.Fatalf("warm nodepool buffer after storing and loading it differs (-want +got):\n%s", diff)
	}
}

func TestWarmNodePoolBufferIsReadableInTheDatabase(t *testing.T) {
	doc := storedDocument(t, warmNodePoolBuffer(t))

	for path, want := range map[string]string{
		"clusterId":        "cluster-abcdefg",
		"nodepool":         "work",
		"phase":            "COVERED",
		"building.0.name":  "name",
		"task.status":      "IN_PROGRESS",
		"task.description": "building work",
	} {
		if got := storedString(t, doc, path); got != want {
			t.Fatalf("stored %s = %q, want %q", path, got, want)
		}
	}
}

func warmNodePoolBuffer(t *testing.T) map[string]*spec.InfraNodePool {
	t.Helper()
	node := nodeWithEveryField(t)
	entry := &spec.InfraNodePool{
		ClusterId: "cluster-abcdefg",
		Nodepool: &spec.NodePool{
			Name: "work",
			Type: &spec.NodePool_DynamicNodePool{DynamicNodePool: &spec.DynamicNodePool{
				ServerType: "small",
				PrivateKey: "private-key",
			}},
		},
		Phase:       spec.InfraNodePool_COVERED,
		Building:    []*spec.Node{node},
		Built:       []*spec.Node{node},
		Leaving:     []*spec.Node{node},
		Destroyable: []*spec.Node{node},
		Preparation: &spec.Preparation{KubernetesVersion: "v1.33.0", Proxy: true, ContainerdConfig: "config"},
		Task: &spec.InfraTask{
			Id:          "task-id",
			Status:      spec.Workflow_IN_PROGRESS,
			Description: "building work",
			Preparation: &spec.Preparation{KubernetesVersion: "v1.34.0", Proxy: true, ContainerdConfig: "other config"},
			Task:        &spec.Task{Do: &spec.Task_Update{Update: &spec.Update{}}},
		},
	}
	return map[string]*spec.InfraNodePool{spec.WarmNodePoolBufferKey(entry.ClusterId, entry.Nodepool.Name): entry}
}

// nodeWithEveryField returns a node with every field set, so that a field added to nodes later
// fails the round trip until the database representation stores it.
func nodeWithEveryField(t *testing.T) *spec.Node {
	t.Helper()
	node := new(spec.Node)
	m := node.ProtoReflect()
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		f := fields.Get(i)
		switch f.Kind() {
		case protoreflect.StringKind:
			m.Set(f, protoreflect.ValueOfString(string(f.Name())))
		case protoreflect.Int32Kind:
			m.Set(f, protoreflect.ValueOfInt32(int32(i+1)))
		case protoreflect.EnumKind:
			values := f.Enum().Values()
			m.Set(f, protoreflect.ValueOfEnum(values.Get(values.Len()-1).Number()))
		default:
			t.Fatalf("node field %s of kind %s is not set by the test", f.Name(), f.Kind())
		}
	}
	return node
}

func throughTheDatabase(t *testing.T, buffer map[string]*spec.InfraNodePool) map[string]*spec.InfraNodePool {
	t.Helper()
	var loaded store.ClusterState
	if err := bson.Unmarshal(storedDocument(t, buffer), &loaded); err != nil {
		t.Fatalf("unmarshal stored cluster state: %v", err)
	}
	out, err := store.ConvertToGRPCWarmNodePoolBuffer(loaded.WarmNodePoolBuffer)
	if err != nil {
		t.Fatalf("convert stored warm nodepool buffer: %v", err)
	}
	return out
}

func storedDocument(t *testing.T, buffer map[string]*spec.InfraNodePool) bson.Raw {
	t.Helper()
	db, err := store.ConvertFromGRPCWarmNodePoolBuffer(buffer)
	if err != nil {
		t.Fatalf("convert warm nodepool buffer: %v", err)
	}
	b, err := bson.Marshal(store.ClusterState{WarmNodePoolBuffer: db})
	if err != nil {
		t.Fatalf("marshal cluster state: %v", err)
	}
	return b
}

// storedString returns the string at the dotted path inside the first stored buffer entry.
func storedString(t *testing.T, doc bson.Raw, path string) string {
	t.Helper()
	v, err := doc.LookupErr(append([]string{"warmNodePoolBuffer", "0"}, strings.Split(path, ".")...)...)
	if err != nil {
		t.Fatalf("stored document has no %s: %v", path, err)
	}
	s, ok := v.StringValueOK()
	if !ok {
		t.Fatalf("stored %s is %s, want a string", path, v.Type)
	}
	return s
}
