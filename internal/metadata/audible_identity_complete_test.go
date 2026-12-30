// file: internal/metadata/audible_identity_complete_test.go
// guid: 4d89fdd9-f673-4dd6-a9e0-a81c05311628

package metadata

import (
	"reflect"
	"testing"
)

// productNotInIdentity is what a catalog product carries that AudibleIdentity
// leaves out, with why.
var productNotInIdentity = map[string]string{
	"ContentDeliveryType": "tells a podcast from a book, not a detail of the book",
	"Rating":              "Audible listeners' score, which a book has no field for",
}

// Every value of a catalog product reaches AudibleIdentity, whose own values
// audible-fill must fill or list (TestFillFields_CoverEverythingAudibleSends).
// A value dropped here would be missing from every book without a sign.
func TestProductToIdentity_DropsNothing(t *testing.T) {
	person, adult, minutes := []audiblePerson{{Name: "Jane Doe"}}, true, 600
	full := audibleProduct{
		ASIN: "C001", Title: "T", Subtitle: "S", Authors: person, Narrators: person, PublisherName: "P", Language: "english",
		IssueDate: "2019-01-02", ReleaseDate: "2020-01-02", FormatType: "unabridged", IsAdultProduct: &adult,
		PublisherSummary: "Long.", MerchandisingSummary: "Short.", ProductImages: map[string]string{"500": "https://img/a.jpg"},
		Series: []audibleSeries{{Title: "Cycle", Sequence: "1"}}, ContentDeliveryType: "SinglePartBook", RuntimeLengthMin: &minutes,
		Rating:          &audibleRating{NumReviews: 1},
		CategoryLadders: []audibleCategoryLadder{{Ladder: []audibleCategoryNode{{Name: "Fantasy"}}}}, ISBN: "9781234567897",
	}
	empty := productToIdentity(&audibleProduct{})
	for f := range reflect.TypeFor[audibleProduct]().Fields() {
		v := reflect.ValueOf(full).FieldByIndex(f.Index)
		if v.IsZero() {
			t.Fatalf("the test product has no %s", f.Name)
		}
		var only audibleProduct
		reflect.ValueOf(&only).Elem().FieldByIndex(f.Index).Set(v)
		reaches := !reflect.DeepEqual(empty, productToIdentity(&only))
		if _, listed := productNotInIdentity[f.Name]; reaches == listed {
			t.Errorf("%s: reaches AudibleIdentity %t, listed as left out %t; want exactly one", f.Name, reaches, listed)
		}
	}
}
