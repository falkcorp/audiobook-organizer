// file: internal/plugins/dedup/auto_resolve_head_test.go
// guid: 773b302b-b19b-46c2-9ecc-a0817b749d1d

package dedup

// autoResolveParams are the JSON params for dedup.auto-resolve.
//
// apply defaults to false (dry-run report only). max_merges / sample_cap default
// to 0, which the engine coerces to 200 / 50 respectively.
type autoResolveParams struct {
	Apply     bool `json:"apply"`
	MaxMerges int  `json:"max_merges"`
	SampleCap int  `json:"sample_cap"`
}
