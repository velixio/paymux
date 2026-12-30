package dashboard

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/invoice"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector/money"
)

// Page holds the page-specific data of the part-2 templates. It is embedded
// in view, so templates address its fields directly.
type Page struct {
	// quick date ranges of the payments, audit and logs lists
	DatePresets []revenuePreset

	// logs (the Logs page and a log entry)
	LogFilter    logFilter
	LogLevels    []string
	LogKinds     []string
	LogRows      []logRowView
	LogEntry     *logDetail
	LogExportURL string

	// payments list
	Rows     []payRow
	Filter   payFilter
	AppOpts  []appOpt
	Statuses []string
	Tags     []tagOption
	NextURL  string

	// payment detail
	Pay *payDetail

	// the Update page
	Update *updateView

	// apps
	Apps     []appRow
	App      *appView
	Webhooks []*webhookPanel // the Webhooks page: one panel per app
	Reveal   *secretReveal   // a secret shown once

	// settings (app tab and org page)
	Table           *settingsTable
	Routing         *routingView
	Route           *routeResult
	TestForm        testForm
	Notifications   *notificationView
	VPNCheck        *vpnCheckView
	SettingsSection string
	ShowAIConn      bool // the settings nav offers AI connections
	AIConn          *aiConnView

	// invoices and credit notes
	DocRows        []docRow
	DocMonths      []docMonth
	Outside        *outsideView
	CanAddOutside  bool
	DocFilter      docFilter
	DocFlags       []string
	Entities       []entityOpt
	FlaggedRefunds []flaggedRefund
	Doc            *docView

	// disputes
	DispRows        []dispRow
	DispFilter      dispFilter
	DisputeStatuses []string
	ProviderOpts    []string
	Disp            *dispView
	CreditCodes     []codeOpt

	// reconciliation
	ReconAccounts []reconAcct

	// alerts
	AlertRows   []alertRow
	AlertFilter alertFilter
	AlertKinds  []string

	// payment links
	LinkRows   []linkRow
	LinkFilter linkFilter
	LinkForm   linkFormValues
	// LinkProviders are the providers a new link can be tied to.
	LinkProviders []appOpt
	LinkBank      bool // the new link page offers a bank transfer too

	// recording a bank transfer

	// customers, new invoice, email senders and payout vouchers
	Clients *clientsView

	// appearance
	ThemeRows      []themeRow
	CurrentTheme   string
	Languages      []string
	AppearanceRows []appearanceRow
	PreviewTheme   themeRow
	ReconRuns      []reconRunRow
	ReconItems     []reconItemRow
	ReconFilter    reconFilter
	ReconKinds     []string

	// provider accounts
	Providers []provRow
	ConnOpts  []connOpt
	Prov      *provForm

	// reports, tax entities, fx
	Reports   *reportsView
	TaxEnts   []taxEntRow
	TaxForm   *taxEntForm
	Series    []invoice.Series // of the tax entity shown
	Warnings  []string
	FXRates   []fxRow
	FXMarket  []fxRow // indicative provider rates, latest of each currency
	FXPending []fxPendingRow
	FXDate    string

	// audit log and overview
	AuditRows   []auditRow
	AuditFilter auditFilter
	Revenue     revenueView
	Analytics   *analyticsView
}

type appOpt struct{ ID, Name string }

// routesPages registers the part-2 pages.
func (d *Dashboard) routesPages() {
	m := d.mux
	d.routesLive()
	m.HandleFunc("GET "+prefix+"/api", d.authed(authz.PaymentRead, d.apiPage))
	m.HandleFunc("GET "+prefix+"/payments", d.authed(authz.PaymentRead, d.paymentsPage))
	d.routesBankTransfer()
	m.HandleFunc("GET "+prefix+"/payments/{id}", d.authed(authz.PaymentRead, d.paymentPage))
	m.HandleFunc("POST "+prefix+"/payments/{id}/sync", d.authed(authz.PaymentCancel, d.paymentSyncSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/approve", d.authed(authz.PaymentCancel, d.paymentApproveSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/reject", d.authed(authz.PaymentCancel, d.paymentRejectSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/customer-block", d.authed(authz.PaymentCancel, d.paymentCustomerBlockSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/fraud", d.authed(authz.PaymentCancel, d.paymentFraudSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/allow", d.authed(authz.PaymentCancel, d.paymentAllowSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/webhook", d.authed(authz.WebhookReplay, d.paymentWebhookSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/refund", d.authed(authz.RefundCreate, d.refundSubmit))
	m.HandleFunc("POST "+prefix+"/payments/{id}/simulate-dispute", d.authed(authz.DisputeManage, d.simulateDispute))
	m.HandleFunc("POST "+prefix+"/payments/{id}/simulate-refund", d.authed(authz.DisputeManage, d.simulateProviderRefund))
	m.HandleFunc("POST "+prefix+"/payments/{id}/webhooks/replay", d.authed(authz.WebhookReplay, d.webhookResendSubmit))
	m.HandleFunc("POST "+prefix+"/deliveries/{id}/replay", d.authed(authz.WebhookReplay, d.replaySubmit))
	d.routesApps()
	d.routesSettings()
	d.routesAuditOverview()
	d.routesAnalytics()
	d.routesFees()
	d.routesLogs()
	d.routesInvoices()
	d.routesClients()
	d.routesTax()
	d.routesProviders()
	d.routesDomains()
	d.routesDisputes()
	d.routesRecon()
	d.routesAlerts()
	d.routesEInvoice()
	d.routesPaymentLinks()
	d.routesAppearance()
}

// orgID returns the single org's id (cached once found).
func (d *Dashboard) orgID(ctx context.Context) (string, error) {
	d.orgMu.Lock()
	defer d.orgMu.Unlock()
	if d.org != "" {
		return d.org, nil
	}
	id, err := d.o.DB.FirstOrgID(ctx)
	if err != nil {
		return "", err
	}
	d.org = id
	return id, nil
}

// sessionOrg is the org a signed-in user belongs to; "" when it cannot be read,
// which authz treats as no org check (the handlers' own inOrg checks still run).
func (d *Dashboard) sessionOrg(ctx context.Context) string {
	org, _ := d.orgID(ctx)
	return org
}

// inOrg reports whether an object belongs to the dashboard's org. Handlers
// answer 404 for anything else, so ids of another org reveal nothing.
func (d *Dashboard) inOrg(ctx context.Context, objectOrg string) bool {
	org, err := d.orgID(ctx)
	return err == nil && org != "" && org == objectOrg
}

func (s *session) auditActor() audit.Actor {
	return audit.Actor{Type: audit.ActorUser, ID: s.User.ID}
}

// record audits one action in its own transaction.
func (d *Dashboard) record(ctx context.Context, r *http.Request, s *session, action, target string, before, after any) error {
	org, err := d.orgID(ctx)
	if err != nil {
		return err
	}
	return d.o.DB.Write(ctx, func(tx store.Tx) error {
		return audit.Record(ctx, tx, audit.Entry{OrgID: org, Actor: s.auditActor(), Action: action, Target: target,
			Before: before, After: after, IP: d.clientIP(r)})
	})
}

func (d *Dashboard) fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(d.location()).Format("2006-01-02 15:04:05")
}

// fmtTimeShort is fmtTime for places read at a glance, without year or seconds.
func (d *Dashboard) fmtTimeShort(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(d.location()).Format("Jan 2, 15:04")
}

// fmtMoney renders minor units as "100.00 INR".
func fmtMoney(minor int64, currency string) string {
	if minor < 0 {
		return "-" + fmtMoney(-minor, currency)
	}
	s, err := money.FormatDecimal(minor, currency)
	if err != nil {
		return fmt.Sprintf("%d %s", minor, currency)
	}
	return s + " " + currency
}

func badRequest(w http.ResponseWriter, msg string) { http.Error(w, msg, http.StatusBadRequest) }
