package dashboard

import (
	"strings"
	"testing"

	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/store/storetest"
)

func (e *env) seedAppStoreAccount(id string) {
	e.t.Helper()
	err := e.db.Write(ctx, func(tx store.Tx) error {
		return store.InsertProviderAccount(ctx, tx, store.ProviderAccount{ID: id, OrgID: store.DefaultOrgID, Mode: "live", Connector: "appstore",
			Name: "Apple", Status: "active", MerchantOfRecord: true, CreatedAt: e.clk.Now()})
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestAppStoreProviderPageShowsNotificationURL(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.seedAppStoreAccount("pa_apple")
		admin := e.roleClient("admin")
		body := e.pageOK(admin, "/dashboard/providers/pa_apple")
		has(t, body, "/hooks/pa_apple", "App Store Server Notifications URL (Version 2)",
			"Use the Production URL from the live account and the Sandbox URL from the test account.")
		// Other connectors keep the plain heading.
		e.seedAccounts()
		lacks(t, e.pageOK(admin, "/dashboard/providers/pa_inr"), "App Store Server Notifications URL")
	})
}

func TestAppStoreSubscriptionPageHidesUnsupportedActions(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.enableSubscriptions()
		e.seedAppStoreAccount("pa_apple")
		a := e.seedApp("shop")
		e.seedCustomer("cus_as", a.ID, "live", "as@example.com")
		e.seedSub("sub_as", a.ID, "cus_as", "live", "active", func(s *store.Subscription) {
			s.BillingMode, s.ProviderAccountID, s.ProviderSubscriptionID = "provider_managed", "pa_apple", "2000000111"
			s.ProviderInfo = map[string]string{"original_transaction_id": "2000000111", "product_id": "pro.monthly", "environment": "Production",
				"auto_renew": "true", "grace_until": "1796990400000", "app_account_token": "11111111-2222-3333-4444-555555555555"}
		})
		body := e.pageOK(e.roleClient("operator"), "/dashboard/subscriptions/sub_as")
		has(t, body, "App Store", "original_transaction_id", "2000000111", "auto_renew", "grace_until", "2026-12-", "Managed in the App Store")
		lacks(t, body, "1796990400000", "11111111-2222-3333-4444", "app_account_token",
			`action="/dashboard/subscriptions/sub_as/cancel"`, `action="/dashboard/subscriptions/sub_as/amount"`, `name="amount"`)
	})
}

func TestAppStorePaymentPageLabelsCustomerPrice(t *testing.T) {
	storetest.EachMigrated(t, func(t *testing.T, db *store.DB) {
		e := newEnv(t, db)
		e.seedAppStoreAccount("pa_apple")
		app := e.seedApp("shop")
		p := e.seedPayment("pay_as", app.ID, "live", "succeeded", "ORD", 4999, e.clk.Now())
		e.seedAttempt(store.Attempt{ID: "att_as", Mode: "live", PaymentID: p.ID, ProviderAccountID: "pa_apple", ProviderRef: "pr_as",
			Status: "captured", Method: "app_store", AmountReceived: 4999, CurrencyReceived: "INR"})
		body := e.pageOK(e.roleClient("operator"), "/dashboard/payments/pay_as")
		has(t, body, "Customer price; Apple&#39;s commission not shown")
		lacks(t, body, "Fee not reported yet")
		if strings.Contains(body, "refundable via") {
			t.Error("refund offered")
		}
	})
}
