package dashboard

import (
	"maps"
	"net/url"
	"time"
)

// datePresetRanges are the quick ranges of the list pages. "all" clears both dates.
var datePresetRanges = []string{"today", "yesterday", "7d", "30d", "month", "lastmonth", "all"}

// datePresets links a list page's quick date ranges, resolved to from and to
// dates in loc by the same rules as the revenue ranges. The other filters are
// kept. At most one preset is current: on the 1st, Today rather than This month.
func datePresets(path string, filters url.Values, now time.Time, loc *time.Location) []revenuePreset {
	labels := map[string]string{}
	for _, r := range revenueRanges {
		labels[r.ID] = r.Label
	}
	var out []revenuePreset
	marked := false
	for _, id := range datePresetRanges {
		var from, to string
		if id != "all" {
			rq, err := parseRevenueQuery(url.Values{"range": {id}}, now, loc, time.Time{}, false)
			if err != nil {
				continue // not reached: the ids are fixed and tested
			}
			from, to = rq.From.Format("2006-01-02"), rq.To.AddDate(0, 0, -1).Format("2006-01-02")
		}
		qv := maps.Clone(filters)
		qv.Del("from")
		qv.Del("to")
		if from != "" {
			qv.Set("from", from)
			qv.Set("to", to)
		}
		p := revenuePreset{ID: id, Label: labels[id], Href: path}
		if q := qv.Encode(); q != "" {
			p.Href += "?" + q
		}
		if !marked && filters.Get("from") == from && filters.Get("to") == to {
			p.Current, marked = true, true
		}
		out = append(out, p)
	}
	return out
}
