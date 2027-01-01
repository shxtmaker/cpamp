package upgrade

import (
	"slices"
	"testing"
)

func TestSourceSchemaClassifiesWave3TablesAsV2Only(t *testing.T) {
	schema := sourceSchema{
		tables: map[string]bool{
			"settings":                true,
			"usage_events":            true,
			"ext_cpa_fence_ops":       true,
			"ext_cpa_evidence_heads":  true,
			"ext_cpa_delivery_guards": true,
		},
	}
	v2Tables := schema.v2OnlyTables()
	want := []string{
		"ext_cpa_delivery_guards",
		"ext_cpa_evidence_heads",
		"ext_cpa_fence_ops",
	}
	if !slices.Equal(v2Tables, want) {
		t.Fatalf("v2OnlyTables() = %v, want %v", v2Tables, want)
	}
	if got := schema.sourceKind(); got != SourceKindNativeV2 {
		t.Fatalf("sourceKind() = %q, want %q", got, SourceKindNativeV2)
	}
}
