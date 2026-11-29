package invoice_test

import (
	"errors"
	"testing"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestConvertMinor(t *testing.T) {
	for name, c := range map[string]struct {
		minor          int64
		from, fromRate string
		to, toRate     string
		want           int64
	}{
		"same currency needs no rate": {1234, "USD", "", "USD", "", 1234},
		"foreign to INR":              {10000, "USD", "80", "INR", "", 800000},
		"INR to foreign":              {800000, "INR", "", "USD", "80", 10000},
		"cross rate through INR":      {2000, "EUR", "90", "USD", "80", 2250},
		"zero-decimal source":         {1000, "JPY", "0.5", "USD", "80", 625},
		"zero-decimal target":         {100, "USD", "80", "JPY", "0.5", 160},
		"three-decimal target":        {100, "USD", "80", "KWD", "270", 296},
		"cent to paise":               {1, "USD", "50", "INR", "", 50},
		"half a cent rounds up":       {25, "INR", "", "USD", "50", 1},
		"negative rounds symmetric":   {-25, "INR", "", "USD", "50", -1},
	} {
		got, err := invoice.ConvertMinor(c.minor, c.from, c.fromRate, c.to, c.toRate)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: got %d want %d", name, got, c.want)
		}
	}
}

func TestConvertMinorRejectsBadInput(t *testing.T) {
	for name, c := range map[string]struct {
		from, fromRate, to, toRate string
	}{
		"missing source rate": {"USD", "", "INR", ""},
		"missing target rate": {"INR", "", "USD", ""},
		"zero rate":           {"USD", "0", "INR", ""},
		"unknown source":      {"QQQ", "80", "INR", ""},
		"unknown target":      {"INR", "", "QQQ", "80"},
	} {
		if _, err := invoice.ConvertMinor(100, c.from, c.fromRate, c.to, c.toRate); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestHolidayUsesLastEarlierRate(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setNow(time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC)) // Sunday, 13:30 IST
		p, _ := e.pay(5000, "USD", usBuyer, "pa_1")
		if inv := e.invoices(p.ID)[0]; !inv.HasFlag("fx_pending") {
			t.Fatalf("want fx_pending before any rate: %+v", inv)
		}
		fbil := func(date, rate string) {
			t.Helper()
			if err := e.inv.SetFXRate(ctx, audit.System, "USD", date, rate, "fbil"); err != nil {
				t.Fatal(err)
			}
		}
		fbil("2026-11-20", "92.9699")
		// Monday is not published yet: Sunday could still get its own rate, so it waits.
		if inv := e.invoices(p.ID)[0]; !inv.HasFlag("fx_pending") {
			t.Fatalf("cleared before any later publication: %+v", inv)
		}
		fbil("2026-11-23", "93.1000")
		inv := e.invoices(p.ID)[0]
		if inv.HasFlag("fx_pending") || inv.FXRate != "92.9699" || inv.FXSource != "fbil:2026-11-20" {
			t.Errorf("holiday invoice: rate %q source %q flags %v", inv.FXRate, inv.FXSource, inv.Flags)
		}
	})
}

func TestHolidayRateAppliesAtIssueOnceLaterRatesExist(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		for date, rate := range map[string]string{"2026-11-20": "92.9699", "2026-11-23": "93.1000"} {
			if err := e.inv.SetFXRate(ctx, audit.System, "USD", date, rate, "fbil"); err != nil {
				t.Fatal(err)
			}
		}
		e.setNow(time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC))
		p, _ := e.pay(5000, "USD", usBuyer, "pa_1") // a backfilled Sunday payment
		inv := e.invoices(p.ID)[0]
		if inv.HasFlag("fx_pending") || inv.FXRate != "92.9699" || inv.FXSource != "fbil:2026-11-20" {
			t.Errorf("backfilled holiday invoice: rate %q source %q flags %v", inv.FXRate, inv.FXSource, inv.Flags)
		}
		e.setNow(time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC))
		p2, _ := e.pay(5000, "USD", usBuyer, "pa_1")
		if inv := e.invoices(p2.ID)[0]; inv.FXRate != "93.1000" || inv.FXSource != "fbil" {
			t.Errorf("published day: rate %q source %q", inv.FXRate, inv.FXSource)
		}
	})
}

func TestSetFXRateFBILNeverOverwritesManual(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setFX("USD", "2026-11-20", "90.0000")
		err := e.inv.SetFXRate(ctx, audit.System, "USD", "2026-11-20", "92.9699", "fbil")
		if !errors.Is(err, invoice.ErrManualRateKept) {
			t.Fatalf("err = %v, want ErrManualRateKept", err)
		}
		var r store.FXRate
		if err := db.Read(ctx, func(q store.Querier) (err error) {
			r, err = store.GetFXRate(ctx, q, store.DefaultOrgID, "USD", "2026-11-20")
			return
		}); err != nil {
			t.Fatal(err)
		}
		if r.Rate != "90.0000" || r.Source != "manual" {
			t.Errorf("stored %+v", r)
		}
	})
}

func TestHolidayLookbackIsCapped(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.setNow(time.Date(2026, 10, 15, 8, 0, 0, 0, time.UTC))
		far, _ := e.pay(5000, "USD", usBuyer, "pa_1")
		e.setNow(time.Date(2026, 10, 8, 8, 0, 0, 0, time.UTC))
		near, _ := e.pay(5000, "USD", usBuyer, "pa_1")
		for date, rate := range map[string]string{"2026-10-01": "88.0000", "2026-11-19": "93.0000"} {
			if err := e.inv.SetFXRate(ctx, audit.System, "USD", date, rate, "fbil"); err != nil {
				t.Fatal(err)
			}
		}
		if inv := e.invoices(far.ID)[0]; !inv.HasFlag("fx_pending") || inv.FXRate != "" {
			t.Errorf("14 days after the last rate must stay pending: %+v", inv)
		}
		if inv := e.invoices(near.ID)[0]; inv.HasFlag("fx_pending") || inv.FXSource != "fbil:2026-10-01" {
			t.Errorf("7 days after the last rate resolves: %q %v", inv.FXSource, inv.Flags)
		}
	})
}

func TestMultiDayHolidayClearsThroughSetFXRate(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		fbil := func(date, rate string) {
			t.Helper()
			if err := e.inv.SetFXRate(ctx, audit.System, "USD", date, rate, "fbil"); err != nil {
				t.Fatal(err)
			}
		}
		fbil("2026-11-20", "92.9699") // Friday
		var ids []string
		for _, day := range []int{21, 22} { // Saturday, Sunday
			e.setNow(time.Date(2026, 11, day, 8, 0, 0, 0, time.UTC))
			p, _ := e.pay(5000, "USD", usBuyer, "pa_1")
			ids = append(ids, p.ID)
			if inv := e.invoices(p.ID)[0]; !inv.HasFlag("fx_pending") {
				t.Fatalf("day %d not pending: %+v", day, inv)
			}
		}
		fbil("2026-11-23", "93.1000") // Monday
		for _, id := range ids {
			if inv := e.invoices(id)[0]; inv.HasFlag("fx_pending") || inv.FXRate != "92.9699" || inv.FXSource != "fbil:2026-11-20" {
				t.Errorf("weekend invoice: rate %q source %q flags %v", inv.FXRate, inv.FXSource, inv.Flags)
			}
		}
	})
}
