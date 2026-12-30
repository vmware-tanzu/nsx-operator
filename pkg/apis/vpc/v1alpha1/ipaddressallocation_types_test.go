package v1alpha1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIPAddressAllocationUsedForJSON(t *testing.T) {
	var allocation IPAddressAllocation
	const raw = `{"usedFor":"LB_FRONTEND"}`
	require.NoError(t, json.Unmarshal([]byte(raw), &allocation.Spec))
	require.Equal(t, UsedForLBFrontend, allocation.Spec.UsedFor)
	encoded, err := json.Marshal(allocation.Spec)
	require.NoError(t, err)
	require.JSONEq(t, raw, string(encoded))
	require.Error(t, json.Unmarshal([]byte(`{"usedFor":["LB_FRONTEND"]}`), &allocation.Spec))
}
