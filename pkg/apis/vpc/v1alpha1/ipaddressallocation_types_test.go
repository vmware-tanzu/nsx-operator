package v1alpha1

import (
	"encoding/json"
	"testing"
)

func TestIPAddressAllocationUsedForJSON(t *testing.T) {
	var allocation IPAddressAllocation
	if err := json.Unmarshal([]byte(`{"spec":{"usedFor":"LB_FRONTEND"}}`), &allocation); err != nil {
		t.Fatal(err)
	}
	if allocation.Spec.UsedFor != UsedForLBFrontend {
		t.Fatalf("unexpected usedFor: %v", allocation.Spec.UsedFor)
	}
	encoded, err := json.Marshal(allocation.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"usedFor":"LB_FRONTEND"}` {
		t.Fatalf("unexpected spec JSON: %s", encoded)
	}
	if err := json.Unmarshal([]byte(`{"spec":{"usedFor":["LB_FRONTEND"]}}`), &allocation); err == nil {
		t.Fatal("array usedFor should be rejected")
	}
}
