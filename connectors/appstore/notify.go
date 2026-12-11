package appstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/velixio/paymux/pkg/connector"
	"github.com/velixio/paymux/pkg/connector/money"
)

// notificationPayload is the decoded signedPayload of an App Store Server
// Notification V2.
type notificationPayload struct {
	NotificationType string `json:"notificationType"`
	Subtype          string `json:"subtype"`
	NotificationUUID string `json:"notificationUUID"`
	SignedDate       int64  `json:"signedDate"`
	// Summary and ExternalPurchaseToken stand in for Data in the notifications
	// that are not about one subscription (RENEWAL_EXTENSION/SUMMARY,
	// EXTERNAL_PURCHASE_TOKEN).
	Summary *struct {
		Environment string `json:"environment"`
		BundleID    string `json:"bundleId"`
		AppAppleID  int64  `json:"appAppleId"`
	} `json:"summary"`
	ExternalPurchaseToken *struct {
		Environment string `json:"environment"`
		BundleID    string `json:"bundleId"`
		AppAppleID  int64  `json:"appAppleId"`
	} `json:"externalPurchaseToken"`
	Data *struct {
		Environment           string `json:"environment"`
		AppAppleID            int64  `json:"appAppleId"`
		BundleID              string `json:"bundleId"`
		Status                int    `json:"status"`
		SignedTransactionInfo string `json:"signedTransactionInfo"`
		SignedRenewalInfo     string `json:"signedRenewalInfo"`
	} `json:"data"`
}

// txInfo is a decoded signedTransactionInfo.
type txInfo struct {
	TransactionID         string `json:"transactionId"`
	OriginalTransactionID string `json:"originalTransactionId"`
	BundleID              string `json:"bundleId"`
	ProductID             string `json:"productId"`
	Type                  string `json:"type"`
	PurchaseDate          int64  `json:"purchaseDate"`
	ExpiresDate           int64  `json:"expiresDate"`
	RevocationDate        int64  `json:"revocationDate"`
	// RevocationReason is present on a refund; a revoke (Family Sharing) has none.
	RevocationReason  *int   `json:"revocationReason"`
	Price             int64  `json:"price"` // milliunits of Currency
	Currency          string `json:"currency"`
	OfferType         int    `json:"offerType"`
	OfferDiscountType string `json:"offerDiscountType"`
	Environment       string `json:"environment"`
	AppAccountToken   string `json:"appAccountToken"`
}

// renewalInfo is a decoded signedRenewalInfo.
type renewalInfo struct {
	AutoRenewStatus        *int  `json:"autoRenewStatus"`
	ExpirationIntent       int   `json:"expirationIntent"`
	GracePeriodExpiresDate int64 `json:"gracePeriodExpiresDate"`
}

// verified is a notification whose outer and nested JWS all checked out.
type verified struct {
	p   notificationPayload
	tx  *txInfo
	ren *renewalInfo
}

// invalid wraps a verification failure so errors.Is(err, ErrInvalidSignature).
func invalid(err error) error {
	return fmt.Errorf("%w: %v", connector.ErrInvalidSignature, err)
}

func (c *Connector) verifyNotification(body []byte) (*verified, error) {
	var env struct {
		SignedPayload string `json:"signedPayload"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.SignedPayload == "" {
		return nil, invalid(errors.New("body has no signedPayload"))
	}
	v := &verified{}
	if err := c.verifier.verify(env.SignedPayload, &v.p); err != nil {
		return nil, invalid(err)
	}
	d := v.p.Data
	if d == nil {
		// Summaries and external purchase tokens have no data: they are checked
		// against the config and then ignored.
		other := v.p.Summary
		if other == nil {
			other = v.p.ExternalPurchaseToken
		}
		if other == nil || v.p.NotificationType == "TEST" {
			return nil, invalid(errors.New("notification has no data"))
		}
		if other.BundleID != c.cfg.BundleID {
			return nil, invalid(errors.New("notification is for another app (bundle id)"))
		}
		if c.cfg.Environment == "Production" && c.cfg.AppAppleID != 0 && other.AppAppleID != 0 && other.AppAppleID != c.cfg.AppAppleID {
			return nil, invalid(errors.New("notification is for another app (app apple id)"))
		}
		if other.Environment != "" && other.Environment != c.cfg.Environment {
			return nil, invalid(errors.New("notification is for another environment"))
		}
		return v, nil
	}
	if d.BundleID != c.cfg.BundleID {
		return nil, invalid(errors.New("notification is for another app (bundle id)"))
	}
	// Apple leaves appAppleId out of Sandbox notifications, so it is checked in
	// Production only (as Apple's own verifier does).
	if c.cfg.Environment == "Production" && c.cfg.AppAppleID != 0 && d.AppAppleID != c.cfg.AppAppleID {
		return nil, invalid(errors.New("notification is for another app (app apple id)"))
	}
	if d.Environment != c.cfg.Environment {
		return nil, invalid(errors.New("notification is for another environment"))
	}
	if d.SignedTransactionInfo != "" {
		if v.tx = new(txInfo); c.verifier.verify(d.SignedTransactionInfo, v.tx) != nil {
			return nil, invalid(errors.New("signedTransactionInfo is not genuine"))
		}
		if v.tx.BundleID != c.cfg.BundleID {
			return nil, invalid(errors.New("transaction is for another app"))
		}
	}
	if d.SignedRenewalInfo != "" {
		if v.ren = new(renewalInfo); c.verifier.verify(d.SignedRenewalInfo, v.ren) != nil {
			return nil, invalid(errors.New("signedRenewalInfo is not genuine"))
		}
	}
	return v, nil
}

// VerifyWebhook implements connector.Connector.
func (c *Connector) VerifyWebhook(_ context.Context, req connector.WebhookRequest) error {
	_, err := c.verifyNotification(req.Body)
	return err
}

// WebhookEventID implements connector.WebhookEventIDer. It reads the payload
// without checking its signature and so is only meaningful after VerifyWebhook
// succeeded, which is when internal/connectors calls it.
func (c *Connector) WebhookEventID(req connector.WebhookRequest) (string, bool) {
	var env struct {
		SignedPayload string `json:"signedPayload"`
	}
	if json.Unmarshal(req.Body, &env) != nil {
		return "", false
	}
	parts := strings.Split(env.SignedPayload, ".")
	if len(parts) != 3 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var p struct {
		NotificationUUID string `json:"notificationUUID"`
	}
	if json.Unmarshal(raw, &p) != nil || p.NotificationUUID == "" {
		return "", false
	}
	return p.NotificationUUID, true
}

// ParseWebhook implements connector.Connector. It verifies the notification
// again, so it is safe to call on any body.
func (c *Connector) ParseWebhook(_ context.Context, req connector.WebhookRequest) ([]connector.Notification, error) {
	v, err := c.verifyNotification(req.Body)
	if err != nil {
		return nil, err
	}
	p := v.p
	// Types outside the design's table, summaries, tokens and purchases that
	// are not auto-renewable subscriptions are stored by the hub and ignored.
	if p.Data == nil || !handledTypes[p.NotificationType] || p.NotificationType == "TEST" {
		return nil, nil
	}
	if v.tx == nil {
		return nil, errors.New("appstore: notification carries no transaction")
	}
	if v.tx.Type != subscriptionType {
		return nil, nil
	}
	raw := p.NotificationType
	if p.Subtype != "" {
		raw += "/" + p.Subtype
	}
	status, reason := statusForNotification(p, v.ren)
	snap, err := snapshot(v.tx, v.ren, p.Data.Environment, status, raw, reason)
	if err != nil {
		return nil, err
	}
	if p.NotificationType == "DID_CHANGE_RENEWAL_STATUS" {
		// The subtype is the fact; the renewal info is normally the same.
		switch p.Subtype {
		case "AUTO_RENEW_DISABLED":
			setAutoRenew(&snap, false)
		case "AUTO_RENEW_ENABLED":
			setAutoRenew(&snap, true)
		}
	}
	n := connector.Notification{Kind: connector.NotifySubscription, EventID: p.NotificationUUID, EventType: raw,
		OccurredAt: p.SignedDate, Subscription: &snap}
	if (p.NotificationType == "SUBSCRIBED" || p.NotificationType == "DID_RENEW") && snap.Amount > 0 {
		n.Payment = &connector.PaymentSnapshot{
			ProviderPaymentID: v.tx.TransactionID, SubscriptionID: v.tx.OriginalTransactionID,
			Status: connector.PaymentSucceeded, RawStatus: raw, Amount: snap.Amount, Currency: snap.Currency,
			CreatedAt: v.tx.PurchaseDate,
		}
	}
	out := []connector.Notification{n}
	if p.NotificationType == "REFUND" || p.NotificationType == "REVOKE" {
		rs, err := refundSnapshot(v.tx)
		if err != nil {
			return nil, err
		}
		out = append(out, connector.Notification{Kind: connector.NotifyRefund, EventID: p.NotificationUUID, EventType: raw,
			OccurredAt: p.SignedDate, Refund: &rs})
	}
	return out, nil
}

// refundSnapshot is the refund of a revoked transaction. Apple refunds a
// purchase whole, so the amount is the transaction's price.
func refundSnapshot(tx *txInfo) (connector.RefundSnapshot, error) {
	amount, err := toMinor(tx.Price, tx.Currency)
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	return connector.RefundSnapshot{ProviderRefundID: refundID(tx.TransactionID), ProviderPaymentID: tx.TransactionID,
		Status: connector.RefundSucceeded, RawStatus: "refunded", Amount: amount, Currency: tx.Currency, CreatedAt: tx.RevocationDate}, nil
}

func refundID(transactionID string) string { return "refund:" + transactionID }

const subscriptionType = "Auto-Renewable Subscription"

// handledTypes are the notification types of the design's table (section 6)
// that carry a subscription change.
var handledTypes = map[string]bool{
	"SUBSCRIBED": true, "DID_RENEW": true, "DID_FAIL_TO_RENEW": true, "GRACE_PERIOD_EXPIRED": true,
	"EXPIRED": true, "DID_CHANGE_RENEWAL_STATUS": true, "DID_CHANGE_RENEWAL_PREF": true, "REFUND": true,
	"REFUND_REVERSED": true, "REVOKE": true, "OFFER_REDEEMED": true, "PRICE_INCREASE": true,
	"RENEWAL_EXTENDED": true, "TEST": true,
}

// checkSignedTx checks a transaction Apple signed against the config.
func (c *Connector) checkSignedTx(tx *txInfo) error {
	if tx.BundleID != c.cfg.BundleID {
		return errors.New("appstore: transaction is for another app")
	}
	if tx.Environment != c.cfg.Environment {
		return errors.New("appstore: transaction is for another environment")
	}
	return nil
}

// statusForNotification applies the table of the design (section 6). A
// notification the table leaves unchanged has no status; one it says to
// refresh takes the status Apple put in data.status, when it did.
func statusForNotification(p notificationPayload, ren *renewalInfo) (status, endReason string) {
	switch p.NotificationType {
	case "SUBSCRIBED", "DID_RENEW":
		return "active", ""
	case "DID_FAIL_TO_RENEW", "GRACE_PERIOD_EXPIRED":
		return "past_due", ""
	case "EXPIRED":
		return "ended", expiredReason(p.Subtype, ren)
	case "REFUND":
		return "ended", "refunded"
	case "REVOKE":
		return "ended", "revoked"
	case "DID_CHANGE_RENEWAL_STATUS":
		return "", ""
	}
	if p.Data != nil {
		if s, ok := statusFromAPI(p.Data.Status); ok {
			return s, ""
		}
	}
	return "", ""
}

func expiredReason(subtype string, ren *renewalInfo) string {
	switch subtype {
	case "VOLUNTARY":
		return "voluntary"
	case "BILLING_RETRY":
		return "billing_error"
	case "PRICE_INCREASE":
		return "price_increase"
	case "PRODUCT_NOT_FOR_SALE":
		return "product_unavailable"
	}
	if ren != nil {
		return intentReason(ren.ExpirationIntent)
	}
	return ""
}

// intentReason maps renewalInfo.expirationIntent.
func intentReason(n int) string {
	switch n {
	case 1:
		return "voluntary"
	case 2:
		return "billing_error"
	case 3:
		return "price_increase"
	case 4:
		return "product_unavailable"
	}
	return ""
}

// statusFromAPI maps Apple's subscription status number to Paymux's status.
func statusFromAPI(n int) (string, bool) {
	switch n {
	case 1:
		return "active", true
	case 2, 5:
		return "ended", true
	case 3, 4:
		return "past_due", true
	}
	return "", false
}

func setAutoRenew(s *connector.SubscriptionSnapshot, on bool) {
	off := !on
	s.CancelAtPeriodEnd = &off
	if s.Details != nil {
		s.Details["auto_renew"] = strconv.FormatBool(on)
	}
}

// snapshot builds the subscription view shared by notifications and the status
// API.
func snapshot(tx *txInfo, ren *renewalInfo, env, status, raw, endReason string) (connector.SubscriptionSnapshot, error) {
	amount, err := toMinor(tx.Price, tx.Currency)
	if err != nil {
		return connector.SubscriptionSnapshot{}, err
	}
	if tx.Environment != "" {
		env = tx.Environment
	}
	d := map[string]string{
		"original_transaction_id": tx.OriginalTransactionID,
		"transaction_id":          tx.TransactionID,
		"product_id":              tx.ProductID,
		"environment":             env,
	}
	s := connector.SubscriptionSnapshot{
		ProviderSubscriptionID: tx.OriginalTransactionID, Status: status, RawStatus: raw,
		Amount: amount, Currency: tx.Currency,
		CurrentPeriodStart: tx.PurchaseDate, CurrentPeriodEnd: tx.ExpiresDate, Details: d,
	}
	if ren != nil {
		if ren.AutoRenewStatus != nil {
			setAutoRenew(&s, *ren.AutoRenewStatus == 1)
		}
		if ren.GracePeriodExpiresDate > 0 {
			d["grace_until"] = strconv.FormatInt(ren.GracePeriodExpiresDate, 10)
		}
	}
	if status == "ended" && endReason != "" {
		d["end_reason"] = endReason
	}
	if tx.AppAccountToken != "" {
		d["app_account_token"] = tx.AppAccountToken
	}
	if tx.OfferType == 1 && tx.OfferDiscountType == "FREE_TRIAL" {
		d["offer"] = "free_trial"
	}
	return s, nil
}

// toMinor converts Apple's price, in milliunits of the currency, to minor
// units: price * 10^exponent / 1000, half up.
func toMinor(milli int64, currency string) (int64, error) {
	if currency == "" && milli == 0 {
		return 0, nil
	}
	exp, err := money.Exponent(currency)
	if err != nil {
		return 0, fmt.Errorf("appstore: currency %q: %w", currency, err)
	}
	if exp >= 3 {
		out := milli
		for i := 3; i < exp; i++ {
			out *= 10
		}
		return out, nil
	}
	div := int64(1)
	for i := exp; i < 3; i++ {
		div *= 10
	}
	return (milli + div/2) / div, nil
}

// FetchSubscription implements connector.SubscriptionManager: it asks Apple's
// status API and takes the entry for ref's original transaction.
func (c *Connector) FetchSubscription(ctx context.Context, ref connector.SubscriptionRef) (connector.SubscriptionSnapshot, error) {
	var resp struct {
		Environment string `json:"environment"`
		Data        []struct {
			LastTransactions []struct {
				Status                int    `json:"status"`
				OriginalTransactionID string `json:"originalTransactionId"`
				SignedTransactionInfo string `json:"signedTransactionInfo"`
				SignedRenewalInfo     string `json:"signedRenewalInfo"`
			} `json:"lastTransactions"`
		} `json:"data"`
	}
	if err := c.apiGet(ctx, "/inApps/v1/subscriptions/"+url.PathEscape(ref.ProviderSubscriptionID), &resp); err != nil {
		return connector.SubscriptionSnapshot{}, err
	}
	// Entries are chosen by the signed original transaction id; one that does
	// not verify is skipped, and reported only if nothing else matches.
	var failed error
	for _, g := range resp.Data {
		for _, e := range g.LastTransactions {
			tx := new(txInfo)
			if err := c.verifier.verify(e.SignedTransactionInfo, tx); err != nil {
				failed = invalid(err)
				continue
			}
			if tx.OriginalTransactionID != ref.ProviderSubscriptionID {
				continue
			}
			if err := c.checkSignedTx(tx); err != nil {
				return connector.SubscriptionSnapshot{}, err
			}
			var ren *renewalInfo
			if e.SignedRenewalInfo != "" {
				ren = new(renewalInfo)
				if err := c.verifier.verify(e.SignedRenewalInfo, ren); err != nil {
					return connector.SubscriptionSnapshot{}, invalid(err)
				}
			}
			status, ok := statusFromAPI(e.Status)
			if !ok {
				return connector.SubscriptionSnapshot{}, fmt.Errorf("appstore: unknown subscription status %d", e.Status)
			}
			reason := ""
			switch e.Status {
			case 2:
				if ren != nil {
					reason = intentReason(ren.ExpirationIntent)
				}
			case 5:
				// A refund names its reason; a Family Sharing revoke does not.
				reason = "revoked"
				if tx.RevocationReason != nil {
					reason = "refunded"
				}
			}
			return snapshot(tx, ren, resp.Environment, status, strconv.Itoa(e.Status), reason)
		}
	}
	if failed != nil {
		return connector.SubscriptionSnapshot{}, failed
	}
	return connector.SubscriptionSnapshot{}, fmt.Errorf("%w: no subscription %s", connector.ErrNotFound, ref.ProviderSubscriptionID)
}

// FetchPayment implements connector.Connector: it reads one transaction.
func (c *Connector) FetchPayment(ctx context.Context, ref connector.PaymentRef) (connector.PaymentSnapshot, error) {
	if ref.ProviderPaymentID == "" {
		return connector.PaymentSnapshot{}, fmt.Errorf("%w: a transaction id is required", connector.ErrNotFound)
	}
	var resp struct {
		SignedTransactionInfo string `json:"signedTransactionInfo"`
	}
	if err := c.apiGet(ctx, "/inApps/v1/transactions/"+url.PathEscape(ref.ProviderPaymentID), &resp); err != nil {
		return connector.PaymentSnapshot{}, err
	}
	tx := new(txInfo)
	if err := c.verifier.verify(resp.SignedTransactionInfo, tx); err != nil {
		return connector.PaymentSnapshot{}, invalid(err)
	}
	if tx.TransactionID != ref.ProviderPaymentID {
		return connector.PaymentSnapshot{}, errors.New("appstore: Apple answered with another transaction")
	}
	if err := c.checkSignedTx(tx); err != nil {
		return connector.PaymentSnapshot{}, err
	}
	amount, err := toMinor(tx.Price, tx.Currency)
	if err != nil {
		return connector.PaymentSnapshot{}, err
	}
	p := connector.PaymentSnapshot{
		ProviderPaymentID: tx.TransactionID, SubscriptionID: tx.OriginalTransactionID,
		Status: connector.PaymentSucceeded, RawStatus: "succeeded", Amount: amount, Currency: tx.Currency,
		CreatedAt: tx.PurchaseDate,
	}
	if tx.RevocationDate > 0 {
		p.RawStatus, p.AmountRefunded = "refunded", amount
	}
	return p, nil
}

// FetchRefund implements connector.Refunder: the refund of a transaction is
// the revocation Apple recorded on it. A transaction that was not revoked has
// no refund.
func (c *Connector) FetchRefund(ctx context.Context, ref connector.RefundRef) (connector.RefundSnapshot, error) {
	id := ref.ProviderPaymentID
	if id == "" {
		id = strings.TrimPrefix(ref.ProviderRefundID, "refund:")
	}
	if id == "" || (ref.ProviderRefundID != "" && ref.ProviderRefundID != refundID(id)) {
		return connector.RefundSnapshot{}, fmt.Errorf("%w: not an App Store refund id", connector.ErrNotFound)
	}
	p, err := c.FetchPayment(ctx, connector.PaymentRef{ProviderPaymentID: id})
	if err != nil {
		return connector.RefundSnapshot{}, err
	}
	if p.AmountRefunded == 0 {
		return connector.RefundSnapshot{}, fmt.Errorf("%w: transaction %s was not refunded", connector.ErrNotFound, id)
	}
	return connector.RefundSnapshot{ProviderRefundID: refundID(id), ProviderPaymentID: id, Status: connector.RefundSucceeded,
		RawStatus: p.RawStatus, Amount: p.AmountRefunded, Currency: p.Currency, CreatedAt: p.CreatedAt}, nil
}

// Refund implements connector.Refunder, which FetchRefund needs. Apple decides
// refunds, so a request is refused for good (ErrNotRefundable fails the refund;
// ErrUnsupported would make its job retry); the capability is not advertised.
func (c *Connector) Refund(context.Context, connector.RefundRequest) (connector.RefundSnapshot, error) {
	return connector.RefundSnapshot{}, connector.ErrNotRefundable{Reason: "App Store purchases are refunded by Apple, not by the merchant"}
}

// The App Store starts every purchase on the device, so Paymux has nothing to
// create, cancel or change here.

// CreateCheckout implements connector.Connector.
func (c *Connector) CreateCheckout(context.Context, connector.CheckoutRequest) (connector.CheckoutResult, error) {
	return connector.CheckoutResult{}, connector.ErrUnsupported
}

// HandleReturn implements connector.Connector.
func (c *Connector) HandleReturn(context.Context, connector.ReturnRequest) (connector.ReturnResult, error) {
	return connector.ReturnResult{}, connector.ErrUnsupported
}

// CreateSubscriptionCheckout implements connector.SubscriptionManager.
func (c *Connector) CreateSubscriptionCheckout(context.Context, connector.SubscriptionRequest) (connector.CheckoutResult, error) {
	return connector.CheckoutResult{}, connector.ErrUnsupported
}

// CancelSubscription implements connector.SubscriptionManager.
func (c *Connector) CancelSubscription(context.Context, connector.SubscriptionRef, bool) error {
	return connector.ErrUnsupported
}

// UpdateSubscriptionAmount implements connector.SubscriptionManager.
func (c *Connector) UpdateSubscriptionAmount(context.Context, connector.SubscriptionRef, int64) error {
	return connector.ErrUnsupported
}
