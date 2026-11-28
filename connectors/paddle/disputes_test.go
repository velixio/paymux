package paddle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

func cbAdj(id, action, txn, created string) adjustment {
	a := adjustment{ID: id, Action: action, TransactionID: txn, Status: "approved", CurrencyCode: "usd", CreatedAt: created, Reason: "fraudulent"}
	a.Totals.Total = "499"
	return a
}

func TestDisputeOf(t *testing.T) {
	now := time.Unix(nowUnix, 0)
	recent, old := "2025-10-10T00:00:00Z", "2025-05-01T00:00:00Z"
	refund := adjustment{ID: "adj_r", Action: "refund", TransactionID: testTxn}
	for name, c := range map[string]struct {
		adjs        []adjustment
		status      connector.DisputeStatus
		phase, raw  string
		wantMissing bool
	}{
		"warning only":         {[]adjustment{cbAdj("adj_w", "chargeback_warning", testTxn, recent)}, connector.DisputeUnderReview, "inquiry", "chargeback_warning", false},
		"chargeback":           {[]adjustment{cbAdj("adj_w", "chargeback_warning", testTxn, recent), cbAdj("adj_c", "chargeback", testTxn, recent)}, connector.DisputeUnderReview, "chargeback", "chargeback", false},
		"reversed":             {[]adjustment{cbAdj("adj_c", "chargeback", testTxn, old), cbAdj("adj_v", "chargeback_reverse", testTxn, recent)}, connector.DisputeWon, "chargeback", "chargeback_reverse", false},
		"old and not reversed": {[]adjustment{cbAdj("adj_c", "chargeback", testTxn, old)}, connector.DisputeLost, "chargeback", "chargeback", false},
		"refunds only":         {[]adjustment{refund}, "", "", "", true},
		"another transaction":  {[]adjustment{cbAdj("adj_c", "chargeback", "txn_other", recent)}, "", "", "", true},
	} {
		d, ok, err := disputeOf(testTxn, c.adjs, now)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ok == c.wantMissing {
			t.Errorf("%s: ok = %v", name, ok)
			continue
		}
		if !ok {
			continue
		}
		if d.ProviderDisputeID != "cb_"+testTxn || d.ProviderPaymentID != testTxn || d.Status != c.status || d.Phase != c.phase || d.RawStatus != c.raw ||
			d.Amount != 499 || d.Currency != "USD" || d.Reason != "fraudulent" {
			t.Errorf("%s: %+v", name, d)
		}
	}
}

func adjMap(a adjustment) map[string]any {
	return map[string]any{"id": a.ID, "action": a.Action, "transaction_id": a.TransactionID, "status": a.Status, "currency_code": a.CurrencyCode,
		"created_at": a.CreatedAt, "reason": a.Reason, "totals": map[string]any{"total": a.Totals.Total}}
}

func TestFetchAndListDisputes(t *testing.T) {
	all := []adjustment{ // newest first, as order_by=id[DESC] returns them
		cbAdj("adj_5", "chargeback_reverse", testTxn, "2026-10-16T00:00:00Z"),
		{ID: "adj_4", Action: "refund", TransactionID: "txn_refunded", CurrencyCode: "USD", CreatedAt: "2026-10-15T00:00:00Z"},
		cbAdj("adj_3", "chargeback", "txn_02", "2026-10-14T00:00:00Z"),
		cbAdj("adj_2", "chargeback", testTxn, "2026-10-13T00:00:00Z"),
		cbAdj("adj_1", "chargeback", "txn_01_old", "2026-09-01T00:00:00Z"),
	}
	rt := newRoutes()
	rt.h["GET /adjustments"] = func(q map[string][]string, _ map[string]any) (int, any) {
		var out []any
		if txn := q["transaction_id"]; len(txn) > 0 {
			for _, a := range all {
				if a.TransactionID == txn[0] {
					out = append(out, adjMap(a))
				}
			}
			return 200, map[string]any{"data": out, "meta": map[string]any{"pagination": map[string]any{"has_more": false}}}
		}
		if q["order_by"][0] != "id[DESC]" {
			return 400, errBody("invalid_field", "order")
		}
		start := 0
		if after := q["after"]; len(after) > 0 {
			for i, a := range all {
				if a.ID == after[0] {
					start = i + 1
				}
			}
		}
		end := min(start+3, len(all)) // pages of three
		for _, a := range all[start:end] {
			out = append(out, adjMap(a))
		}
		return 200, map[string]any{"data": out, "meta": map[string]any{"pagination": map[string]any{"has_more": end < len(all)}}}
	}
	c := connWith(t, rt)
	ctx := context.Background()

	d, err := c.FetchDispute(ctx, connector.DisputeRef{ProviderDisputeID: "cb_" + testTxn})
	if err != nil || d.Status != connector.DisputeWon || d.ProviderPaymentID != testTxn {
		t.Errorf("fetch: %+v %v", d, err)
	}
	for _, id := range []string{testTxn, "cb_nope", "cb_txn_refunded", ""} {
		if _, err := c.FetchDispute(ctx, connector.DisputeRef{ProviderDisputeID: id}); !errors.Is(err, connector.ErrNotFound) {
			t.Errorf("%q: %v", id, err)
		}
	}

	tr := connector.TimeRange{From: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), To: time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC).UnixMilli()}
	var got []string
	var cur connector.Cursor
	for range 5 {
		pg, err := c.ListDisputes(ctx, tr, cur)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range pg.Items {
			got = append(got, d.ProviderDisputeID+"="+string(d.Status))
		}
		if pg.Next == "" {
			break
		}
		cur = pg.Next
	}
	// testTxn shows on both pages (its reversal and its chargeback); the old
	// one is outside the range and stops the listing.
	want := []string{"cb_" + testTxn + "=won", "cb_txn_02=under_review", "cb_" + testTxn + "=won"}
	if len(got) != len(want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("listed %v, want %v", got, want)
			break
		}
	}
}
