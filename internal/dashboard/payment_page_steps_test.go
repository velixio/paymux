package dashboard

import (
	"testing"
	"time"

	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/outbound"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func TestReviewRowSaysWhyAndWho(t *testing.T) {
	in := tlData()
	in.Events = []store.EventRow{{ID: "ev_r", Type: "payment.needs_review", ObjectType: "payment", ObjectID: "pay_1", Data: []byte(`{"reason":"vpn"}`), CreatedAt: tlAt(2)}}
	in.Audit = []store.AuditRow{{ActorType: "user", ActorID: "usr_1", Action: "payment.approve", Target: "pay_1", At: tlAt(9)}}
	in.Users = map[string]string{"usr_1": "ops@example.com"}
	items := buildTimeline(in)
	if len(items) != 3 {
		t.Fatalf("items = %+v", items)
	}
	if r := items[1]; r.Title != "Under review" || r.By != "system" || r.Meta != reviewWhy("vpn") || r.Tone != toneWarn || r.System {
		t.Errorf("review row = %+v", r)
	}
	if a := items[2]; a.Kind != "action" || a.Title != "Approved" || a.By != "ops@example.com" {
		t.Errorf("approve row = %+v", a)
	}
	// A viewer who may not read the audit log is not told who it was.
	in.Users = nil
	if a := buildTimeline(in)[2]; a.By != "a team member" {
		t.Errorf("approve row without audit access = %+v", a)
	}
}

func TestWebhooksListApartFromSteps(t *testing.T) {
	in := tlData()
	in.Refunds = []store.Refund{{ID: "rf_1", Amount: 100, Currency: "USD", Status: "succeeded", InitiatedBy: "provider", CreatedAt: tlAt(5)}}
	in.Events = []store.EventRow{
		{ID: "ev_c", Type: "payment.created", ObjectType: "payment", ObjectID: "pay_1", CreatedAt: tlAt(0)},
		{ID: "ev_r1", Type: "refund.created", ObjectType: "refund", ObjectID: "rf_1", CreatedAt: tlAt(5)},
		{ID: "ev_r2", Type: "refund.succeeded", ObjectType: "refund", ObjectID: "rf_1", CreatedAt: tlAt(6)},
	}
	hook := func(id string) []outbound.ResendTarget {
		return []outbound.ResendTarget{{EndpointID: "ep", URL: "https://h.example.com", DeliveryID: "d_" + id, Status: "delivered", LastStatus: 200}}
	}
	in.Targets = map[string][]outbound.ResendTarget{"ev_c": hook("c"), "ev_r1": hook("r1"), "ev_r2": hook("r2")}
	// The events behind the Created and refund rows add no rows of their own.
	items := buildTimeline(in)
	if got := kinds(items); len(got) != 2 || got[0] != "created" || got[1] != "refund" {
		t.Fatalf("kinds = %v", got)
	}
	if r := items[1]; r.By != "the provider's dashboard" || r.Meta != "Succeeded" {
		t.Errorf("refund row = %+v", r)
	}
	hooks := buildWebhooks(in)
	if len(hooks) != 3 || hooks[0].EventType != "payment.created" || hooks[2].EventType != "refund.succeeded" {
		t.Errorf("webhooks = %+v", hooks)
	}
}

func TestAddressLines(t *testing.T) {
	got := addressLines(store.Billing{Line1: "Flat 74", Line2: " ", City: "Watford", StateCode: "England", PostalCode: "WD18 7ER", Country: "GB"})
	if len(got) != 2 || got[0] != "Flat 74" || got[1] != "Watford, England WD18 7ER, United Kingdom" {
		t.Errorf("addressLines = %q", got)
	}
	if got := addressLines(store.Billing{Country: "IN"}); len(got) != 1 || got[0] != "India" {
		t.Errorf("country only = %q", got)
	}
	// a country that is no ISO code is shown as given
	if got := addressLines(store.Billing{City: "Pune", Country: "Bharat"}); len(got) != 1 || got[0] != "Pune, Bharat" {
		t.Errorf("free-text country = %q", got)
	}
}

func TestCountryName(t *testing.T) {
	for code, want := range map[string]string{"US": "United States", "us": "United States", "AR": "Argentina", "": "", "XX": "XX", "Bharat": "Bharat"} {
		if got := countryName(code); got != want {
			t.Errorf("countryName(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestPaymentPageShowsFeesOthersAndWho(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		f := e.detailFixture()
		approver, _ := e.seedUser("approver@example.com", "operator", true)
		older := e.seedPayment("pay_d0", f.app.ID, "live", "failed", "ORD-D0", 4200, e.clk.Now().Add(-time.Hour))
		other := e.seedPayment("pay_x9", f.app.ID, "live", "succeeded", "ORD-X9", 999, e.clk.Now())
		err := e.db.Write(ctx, func(tx store.Tx) error {
			if err := store.SetPaymentCustomer(ctx, tx, older.ID, "cus_detail", e.clk.Now()); err != nil {
				return err
			}
			if _, err := store.UpsertSettlement(ctx, tx, store.Settlement{ID: "set_1", OrgID: store.DefaultOrgID, Mode: "live", ProviderAccountID: "pa_rzp",
				ProviderSettlementID: "setl_1", Amount: 9722, Fees: 236, FeeTax: 42, Currency: "INR", Status: "processed", SettledAt: e.clk.Now()}, e.clk.Now()); err != nil {
				return err
			}
			if _, err := store.AttachSettlementFees(ctx, tx, "att_ok", "set_1", 236, 42, 9722); err != nil {
				return err
			}
			if err := store.InsertAudit(ctx, tx, store.AuditRow{ID: "aud_1", OrgID: store.DefaultOrgID, ActorType: "user", ActorID: approver,
				Action: "payment.approve", Target: f.pay.ID, At: e.clk.Now()}); err != nil {
				return err
			}
			return e.out.Emit(ctx, tx, events.Event{OrgID: store.DefaultOrgID, AppID: f.app.ID, Mode: "live", Type: "payment.needs_review",
				ObjectType: "payment", ObjectID: f.pay.ID, ObjectVersion: 3, Data: map[string]any{"id": f.pay.ID, "reason": "ip_mismatch"}})
		})
		if err != nil {
			t.Fatal(err)
		}

		viewer := e.pageOK(e.roleClient("viewer"), "/dashboard/payments/"+f.pay.ID)
		has(t, viewer, "Other payments", `href="/dashboard/payments/pay_d0"`, "42.00 INR",
			"Provider fee", "Tax on fee", "Settled ", "2.36 INR", "0.42 INR", "97.22 INR",
			"Under review", "Paid from an IP that never opened checkout", "by system",
			"Approved", "by a team member")
		lacks(t, viewer, other.ID, "Not settled yet", "approver@example.com")

		admin := e.pageOK(e.roleClient("admin"), "/dashboard/payments/"+f.pay.ID)
		has(t, admin, "by approver@example.com")
	})
}
