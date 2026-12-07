package tofu

import (
	"slices"
	"testing"
)

// planReplacingADeposedResource is the resource_changes OpenTofu plans for a create_before_destroy
// resource that needs replacement while a deposed object of an interrupted replacement remains.
const planReplacingADeposedResource = `{"resource_changes": [
	{"address": "terraform_data.net", "change": {"actions": ["create", "delete"]}},
	{"address": "terraform_data.net", "deposed": "00000001", "change": {"actions": ["delete"]}}
]}`

func TestPlannedActionsOfADeposedObjectKeepTheReplacementOfTheCurrentOne(t *testing.T) {
	if got, want := actionsOf(t, planReplacingADeposedResource, "terraform_data.net"), []string{"create", "delete"}; !slices.Equal(got, want) {
		t.Fatalf("actions of the current object of terraform_data.net = %v, want %v", got, want)
	}
	if got, want := actionsOf(t, planReplacingADeposedResource, "terraform_data.net (deposed 00000001)"), []string{"delete"}; !slices.Equal(got, want) {
		t.Fatalf("actions of the deposed object of terraform_data.net = %v, want %v", got, want)
	}
}

// actionsOf returns the actions the JSON plan has for the object.
func actionsOf(t *testing.T, jsonPlan, object string) []string {
	t.Helper()
	changes, err := plannedActions([]byte(jsonPlan))
	if err != nil {
		t.Fatalf("planned actions: %v", err)
	}
	return changes[object]
}
