package web

import "testing"

func TestChoices(t *testing.T) {
	cur := currencyChoices("usd, XBT")
	if cur[0].Value != "INR" || cur[0].Selected || cur[1].Value != "USD" || !cur[1].Selected {
		t.Errorf("first currencies %+v", cur[:2])
	}
	// A code stored before is kept, or saving the form would change it.
	if last := cur[len(cur)-1]; last.Value != "XBT" || !last.Selected {
		t.Errorf("last %+v", last)
	}
	seen := map[string]string{}
	for _, c := range countryChoices("in") {
		if seen[c.Value] != "" || c.Selected != (c.Value == "IN") {
			t.Errorf("%+v", c)
		}
		seen[c.Value] = c.Label
	}
	if len(seen) < 230 || len(seen) > 260 || seen["IN"] != "India" || seen["US"] != "United States" || seen["SU"] != "" || seen["EU"] != "" {
		t.Errorf("%d countries, IN %q, US %q, SU %q, EU %q", len(seen), seen["IN"], seen["US"], seen["SU"], seen["EU"])
	}
}
