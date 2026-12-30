// file: internal/metafetch/hand_apply_test.go
// guid: 802fbec0-0181-4628-9a30-d6e1a48d6ba0

package metafetch

// ApplyMetadataCandidate is the single-book dialog's apply: a person picking
// this candidate for this book, even a retired one.
func (mfs *Service) ApplyMetadataCandidate(id string, candidate MetadataCandidate, fields []string) (*FetchMetadataResponse, error) {
	return mfs.ApplyMetadataCandidateWithOptions(id, candidate, fields, ApplyOptions{AllowRetired: true})
}
