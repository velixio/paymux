package dashboard

import (
	"regexp"
	"time"

	"github.com/velixio/paymux/internal/core"
	"github.com/velixio/paymux/internal/core/state"
	"github.com/velixio/paymux/internal/store"
)

// mcpPaymentSummary is the payment shape the MCP tools return.
type mcpPaymentSummary struct {
	core.PaymentView
	AppID     string    `json:"app_id"`
	UpdatedAt time.Time `json:"updated_at"`
	// Held is true for a payment held for review with its money authorized
	// only; CaptureBy is when the provider captures or drops it on its own.
	Held      bool       `json:"held"`
	CaptureBy *time.Time `json:"capture_by,omitempty"`
}

func mcpSummary(p store.Payment) mcpPaymentSummary {
	s := mcpPaymentSummary{PaymentView: core.ViewPayment(p), AppID: p.AppID, UpdatedAt: p.UpdatedAt, Held: core.Held(p)}
	if p.CaptureBy > 0 {
		t := time.UnixMilli(p.CaptureBy).UTC()
		s.CaptureBy = &t
	}
	return s
}

// paymentStatuses are the payment statuses a list may filter on.
var paymentStatuses = []string{string(state.PaymentCreated), string(state.PaymentRequiresAction), string(state.PaymentProcessing),
	string(state.PaymentSucceeded), string(state.PaymentFailed), string(state.PaymentExpired), string(state.PaymentCanceled),
	string(state.PaymentNeedsReview)}

var paymentFlagPattern = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)
