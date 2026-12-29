package invoice

import (
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
)

// An export invoice names the country of destination; a PDF is fixed once
// stored, so the code alone ("FR") could not be corrected later.
func TestRecipientSnapshotNamesTheCountry(t *testing.T) {
	for code, want := range map[string]string{
		"US": "United States", "fr": "France", "HK": "Hong Kong SAR China", "XX": "XX", "": "", "IN": "",
	} {
		r := recipientSnapshot(store.Customer{}, tax.Recipient{Country: code}, tax.Classification{})
		if r.CountryName != want {
			t.Errorf("country %q: name = %q, want %q", code, r.CountryName, want)
		}
	}
	r := recipientSnapshot(store.Customer{}, tax.Recipient{Country: "FR"}, tax.Classification{})
	if got, want := placeOfSupply(tax.PlaceOutsideIndia, r), "Outside India (France)"; got != want {
		t.Errorf("place of supply = %q, want %q", got, want)
	}
}
