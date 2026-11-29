// Package fees reads, from providers that itemize them, every fee charged for
// a captured payment (processing, refund and dispute fees) into payment_fees.
// It reads each payment once after capture, again after a refund or dispute
// changes it, and works through older payments a batch at a time, so turning
// it on backfills the history without a separate step.
package fees

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/velixio/paymux/internal/connectors"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

// JobSync is the kind of the fee sync job.
const JobSync = "fees.sync"

const (
	// batch is how many payments one run reads.
	batch = 40
	// settleWait is how long a payment that shows no fees yet is read again:
	// a provider books the fees shortly after capture.
	settleWait = 24 * time.Hour
	// authBackoff is how long an account whose key may not read fees is
	// skipped.
	authBackoff = 6 * time.Hour
)

// Options configures the Service.
type Options struct {
	DB     *store.DB
	Conns  Conns
	Logger *slog.Logger
	Now    func() time.Time
}

// Conns gives an account's live connector (connectors.Service).
type Conns interface {
	Get(ctx context.Context, accountID string) (connectors.Live, error)
}

// Service syncs provider fees.
type Service struct {
	o       Options
	mu      sync.Mutex
	skipped map[string]time.Time // account id -> skip until
}

// New builds a Service.
func New(o Options) *Service {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Service{o: o, skipped: map[string]time.Time{}}
}

// Register installs the sync job, every 10 minutes.
func (s *Service) Register(q *jobs.Queue) error {
	q.Register(JobSync, func(ctx context.Context, _ json.RawMessage) error { _, err := s.Sync(ctx); return err })
	return q.AddSchedule(jobs.Schedule{Name: JobSync, Kind: JobSync, Every: 10 * time.Minute})
}

// Sync reads the fees of one batch of payments that are due and returns how
// many it stored.
func (s *Service) Sync(ctx context.Context) (int, error) {
	listers, err := s.listers(ctx)
	if err != nil || len(listers) == 0 {
		return 0, err
	}
	ids := make([]string, 0, len(listers))
	for id := range listers {
		ids = append(ids, id)
	}
	var due []store.FeeDue
	if err := s.o.DB.Read(ctx, func(q store.Querier) (err error) { due, err = store.ListFeesDue(ctx, q, ids, batch); return }); err != nil {
		return 0, err
	}
	stored := 0
	for _, d := range due {
		if s.skip(d.ProviderAccountID) {
			continue
		}
		ok, err := s.syncOne(ctx, listers[d.ProviderAccountID], d)
		if errors.Is(err, connector.ErrInvalidCredentials) {
			s.o.Logger.Warn("fees: the account's key may not read fees; skipping it for a while", "account", d.ProviderAccountID, "err", err)
			s.backoff(d.ProviderAccountID)
			continue
		}
		if err != nil {
			s.o.Logger.Warn("fees: reading a payment's fees failed", "payment", d.PaymentID, "attempt", d.AttemptID, "err", err)
			continue
		}
		if ok {
			stored++
		}
	}
	return stored, nil
}

// SyncPayment reads the fees of one payment's captured attempts now (the
// dashboard's "Sync from provider").
func (s *Service) SyncPayment(ctx context.Context, paymentID string) error {
	listers, err := s.listers(ctx)
	if err != nil || len(listers) == 0 {
		return err
	}
	var due []store.FeeDue
	if err := s.o.DB.Read(ctx, func(q store.Querier) (err error) { due, err = store.PaymentFeesDue(ctx, q, paymentID); return }); err != nil {
		return err
	}
	for _, d := range due {
		if l, ok := listers[d.ProviderAccountID]; ok {
			if _, err := s.syncOne(ctx, l, d); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) syncOne(ctx context.Context, l connector.FeeLister, d store.FeeDue) (bool, error) {
	var rows []store.PaymentFee
	for _, pid := range d.ProviderPaymentIDs {
		lines, err := l.ListPaymentFees(ctx, connector.PaymentRef{ProviderPaymentID: pid})
		if err != nil {
			return false, err
		}
		for _, f := range lines {
			at := time.Time{}
			if f.At > 0 {
				at = time.UnixMilli(f.At).UTC()
			}
			rows = append(rows, store.PaymentFee{AttemptID: d.AttemptID, PaymentID: d.PaymentID, Kind: string(f.Kind), Code: f.Code,
				Label: f.Label, Amount: f.Amount, Currency: f.Currency, SourceID: f.SourceID, At: at})
		}
	}
	now := s.o.Now().UTC()
	if len(rows) == 0 && len(d.ProviderPaymentIDs) > 0 && now.Sub(d.UpdatedAt) < settleWait {
		return false, nil // not booked yet: read again next run
	}
	return true, s.o.DB.Write(ctx, func(tx store.Tx) error { return store.ReplaceAttemptFees(ctx, tx, d.AttemptID, d.PaymentID, rows, now) })
}

// listers are the active accounts whose connector itemizes fees.
func (s *Service) listers(ctx context.Context) (map[string]connector.FeeLister, error) {
	var accounts []store.ProviderAccount
	if err := s.o.DB.Read(ctx, func(q store.Querier) (err error) { accounts, err = store.ListActiveProviderAccounts(ctx, q); return }); err != nil {
		return nil, err
	}
	out := map[string]connector.FeeLister{}
	for _, pa := range accounts {
		live, err := s.o.Conns.Get(ctx, pa.ID)
		if err != nil {
			continue
		}
		if l, ok := live.Connector.(connector.FeeLister); ok {
			out[pa.ID] = l
		}
	}
	return out, nil
}

func (s *Service) skip(account string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.skipped[account]
	return ok && s.o.Now().Before(until)
}

func (s *Service) backoff(account string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skipped[account] = s.o.Now().Add(authBackoff)
}
