package checkout_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/events"
	"github.com/velixio/paymux/internal/fakeconn"
	"github.com/velixio/paymux/internal/paylinks"
	"github.com/velixio/paymux/internal/store"
)

// A provider no rule mentions takes only the payments of links tied to it. One a
// rule does mention stays under the rules, limits and all.
func TestAProviderNoRuleMentionsIsUsedOnlyByItsPaymentLinks(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		extra := fakeconn.Register("extra")
		pa, err := e.conns.CreateAccount(ctx, audit.System, org, connectors.CreateAccountInput{Connector: extra.Name, Name: "extra", Mode: "test",
			Config: json.RawMessage(fakeconn.ValidConfig), AppID: "app_1"})
		if err != nil {
			t.Fatal(err)
		}
		links := paylinks.New(paylinks.Options{DB: e.db, Core: e.core, BaseURL: "https://pay.example.com", Now: e.clk.Now,
			Emitter: events.EmitterFunc(func(context.Context, store.Tx, events.Event) error { return nil })})
		link := func(connector string) store.PaymentLink {
			t.Helper()
			l, err := links.Create(ctx, audit.System, paylinks.CreateInput{Scope: e.scope, Amount: 50000, Currency: "INR", Connector: connector})
			if err != nil {
				t.Fatal(err)
			}
			return l
		}
		open := func(l store.PaymentLink) (string, error) {
			st, err := links.Start(ctx, l.Slug, paylinks.StartInput{Name: "Asha", Email: "asha@example.com"})
			if err != nil {
				return "", err
			}
			co, err := e.flow.StartCheckout(ctx, st.PaymentID)
			return co.AccountID, err
		}
		tied, plain := link(extra.Name), link("")
		if got, err := open(tied); err != nil || got != pa.ID {
			t.Errorf("the tied link went to %q: %v", got, err)
		}
		if got, err := open(plain); err != nil || got == pa.ID {
			t.Errorf("a plain link went to %q: %v", got, err)
		}
		if st, err := e.flow.StartCheckout(ctx, e.payment2().ID); err != nil || st.AccountID == pa.ID {
			t.Errorf("an ordinary payment went to %q: %v", st.AccountID, err)
		}
		// The API cannot do it by naming the provider, nor by naming the tied link.
		in := core.CreatePaymentInput{Scope: e.scope, Amount: 50000, Currency: "INR", AllowedConnectors: []string{extra.Name}}
		if _, err := e.core.CreatePayment(ctx, in); !errors.Is(err, core.ErrNoRoute) {
			t.Errorf("naming the provider: %v", err)
		}
		in.Metadata = map[string]string{paylinks.MetadataKey: tied.ID}
		if _, err := e.core.CreatePayment(ctx, in); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("naming the tied link: %v", err)
		}

		// A rule that mentions it, by name or by account, decides: here none matches.
		for _, target := range []string{`{"connector":"` + extra.Name + `"}`, `{"account_id":"` + pa.ID + `"}`} {
			e.routeFake(`{"name":"usd","when":{"currency":["USD"]},"action":{"kind":"route","targets":[` + target + `]}}`)
			if _, err := open(tied); !errors.Is(err, paylinks.ErrUnavailable) {
				t.Errorf("rule on %s: %v", target, err)
			}
			if _, err := links.Create(ctx, audit.System, paylinks.CreateInput{Scope: e.scope, Amount: 50000, Currency: "INR", Connector: extra.Name}); !errors.Is(err, paylinks.ErrInvalid) {
				t.Errorf("rule on %s: a link nobody can pay was made: %v", target, err)
			}
		}
		e.routeFake(`{"name":"no","when":{},"action":{"kind":"reject","message":"no"}}`)
		if _, err := open(tied); !errors.Is(err, paylinks.ErrUnavailable) {
			t.Errorf("a reject rule must stand: %v", err)
		}
		e.routeFake(`{"name":"all","when":{},"action":{"kind":"route","targets":[{"connector":"` + e.fake.Name + `"}]}}`)
		off := "disabled"
		if err := e.conns.UpdateAccount(ctx, audit.System, org, pa.ID, connectors.UpdateAccountInput{Status: &off}); err != nil {
			t.Fatal(err)
		}
		if _, err := open(tied); !errors.Is(err, paylinks.ErrUnavailable) {
			t.Errorf("a disabled account: %v", err)
		}
	})
}
