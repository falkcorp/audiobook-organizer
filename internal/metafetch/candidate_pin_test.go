// file: internal/metafetch/candidate_pin_test.go
// guid: 2a9c4e71-5b3d-4f08-8e16-d7c0b3a91f54

package metafetch

import (
	"encoding/json"
	"testing"
)

// The review list serves CandidateHash of the candidate it decoded from the
// cache row, and the apply recomputes it (via PinOf in Matches) from its own
// decode of the same row. If the two ever disagreed, every row pin would be
// refused as stale_candidate and a reviewed Apply would apply nothing. The
// raw row below carries the shapes most likely to break a re-marshal: a
// float written as 2.0, a field the struct does not know, key order unlike
// the struct's, and explicit empty values.
func TestCandidateHash_AgreesAcrossIndependentDecodes(t *testing.T) {
	raw := json.RawMessage(`{"unknown_provider_field":"x","score":2.0,"title":"Big Cats",` +
		`"source":"Google Books","author":"Ann Author","asin":"","duration_sec":36000,"duration_score":0.1,"description":"Book one."}`)

	var served, applied MetadataCandidate
	if err := json.Unmarshal(raw, &served); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &applied); err != nil {
		t.Fatal(err)
	}
	servedHash := CandidateHash(served)
	if servedHash == "" || servedHash != CandidateHash(applied) {
		t.Fatalf("hash differs across two decodes of one row: %q vs %q", servedHash, CandidateHash(applied))
	}

	// The UI receives the served candidate as JSON and echoes its identity
	// fields with the served hash; that pin must match the apply's decode.
	wire, err := json.Marshal(served)
	if err != nil {
		t.Fatal(err)
	}
	var echoed MetadataCandidate
	if err := json.Unmarshal(wire, &echoed); err != nil {
		t.Fatal(err)
	}
	pin := PinOf(echoed)
	pin.ContentHash = servedHash
	pin.Origin = PinOriginRow
	if !pin.Matches(applied) {
		t.Fatalf("a pin built from the served candidate and hash does not match the apply's decode: %+v", pin)
	}
	if CandidateHash(echoed) != servedHash {
		t.Fatal("hash is not stable across a serve round-trip")
	}
}

// A forced refetch rewrites the cached row (score, description, cover URL), so
// the reviewed hash no longer matches, but it is the same provider record. The
// owner's 2026-12-16 apply refused 90 of 99 rows this way.
func TestCandidatePin_MatchesSameRecordAfterRefetch(t *testing.T) {
	seen := MetadataCandidate{Source: "Audible", Title: "Dark Whispers", Author: "A", ASIN: "B0ABC", Description: "old"}
	pin := PinOf(seen)
	refetched := seen
	refetched.Description = "new"
	refetched.CoverURL = "https://x/y.jpg"
	if !pin.Matches(refetched) {
		t.Fatal("same source + ASIN after a refetch must match")
	}
	other := refetched
	other.ASIN = "B0XYZ"
	if pin.Matches(other) {
		t.Fatal("another ASIN is another record")
	}
	otherSource := refetched
	otherSource.Source = "Google Books"
	if pin.Matches(otherSource) {
		t.Fatal("another source is another record")
	}
	noID := MetadataCandidate{Source: "Open Library", Title: "T", Author: "A", Description: "old"}
	noIDPin := PinOf(noID)
	noIDRefetched := noID
	noIDRefetched.Description = "new"
	if noIDPin.Matches(noIDRefetched) {
		t.Fatal("without an identifier the hash stays required")
	}
	if (CandidatePin{Source: "Audible", ASIN: "B0ABC"}).Matches(seen) {
		t.Fatal("a pin without a hash never matches")
	}
}
