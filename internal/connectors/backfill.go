package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/velixio/paymux/internal/inbound"
	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector"
)

const (
	// JobBackfillEvents is the hourly job that recovers webhooks a provider
	// sent but Paymux never received (connector.EventBackfiller).
	JobBackfillEvents = "connectors.backfill_events"

	backfillFirstWindow = 7 * 24 * time.Hour // the first run looks this far back
	backfillOverlap     = time.Hour          // each run re-reads this much of the last one
	backfillTimeout     = 10 * time.Minute   // for one account
	backfillAlertAfter  = 3                  // consecutive failed runs

	kvBackfillCursor   = "backfill_cursor"   // RFC 3339 start of the last successful run
	kvBackfillFailures = "backfill_failures" // consecutive failed runs
)

// Ingester stores one delivery like the webhook endpoint does (*inbound.Handler).
type Ingester interface {
	Ingest(ctx context.Context, account string, v inbound.Verifier, header http.Header, body []byte) (inbound.Ingested, error)
}

// RegisterBackfill registers the hourly backfill job; deliveries it finds go
// through ing, so they are verified, deduplicated and processed exactly like
// live ones.
func (s *Service) RegisterBackfill(q *jobs.Queue, ing Ingester) error {
	q.Register(JobBackfillEvents, func(ctx context.Context, _ json.RawMessage) error { return s.BackfillEvents(ctx, ing) })
	return q.AddSchedule(jobs.Schedule{Name: JobBackfillEvents, Kind: JobBackfillEvents, Every: time.Hour})
}

// BackfillEvents runs one backfill for every active account whose connector
// implements connector.EventBackfiller. One account's failure never stops the
// others: it is counted, and the third in a row raises provider.backfill_failed.
func (s *Service) BackfillEvents(ctx context.Context, ing Ingester) error {
	var accounts []store.ProviderAccount
	if err := s.o.DB.Read(ctx, func(q store.Querier) (err error) {
		accounts, err = store.ListActiveProviderAccounts(ctx, q)
		return err
	}); err != nil {
		return err
	}
	for _, pa := range accounts {
		live, err := s.Get(ctx, pa.ID)
		if err != nil {
			continue // refused or gone: reported where it happens
		}
		bf, ok := live.Connector.(connector.EventBackfiller)
		if !ok {
			continue
		}
		actx, cancel := context.WithTimeout(ctx, backfillTimeout)
		err = s.backfillAccount(actx, pa, bf, ing)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.noteBackfill(ctx, pa, err)
	}
	return nil
}

// backfillAccount runs one account's backfill and, when it all went through,
// moves the cursor to the time the run started.
func (s *Service) backfillAccount(ctx context.Context, pa store.ProviderAccount, bf connector.EventBackfiller, ing Ingester) error {
	kv := s.KV(pa.ID)
	started := s.o.Now()
	since := started.Add(-backfillFirstWindow)
	if raw, ok, err := kv.Get(ctx, kvBackfillCursor); err != nil {
		return err
	} else if ok {
		if t, err := time.Parse(time.RFC3339, string(raw)); err == nil {
			since = t.Add(-backfillOverlap)
		}
	}
	reqs, err := bf.BackfillEvents(ctx, since)
	if err != nil {
		return err
	}
	v, err := s.Verifiers()(ctx, pa.ID)
	if err != nil {
		return err
	}
	var storeErr error
	badSignatures := 0
	for _, req := range reqs {
		res, err := ing.Ingest(ctx, pa.ID, v, http.Header(req.Headers), req.Body)
		switch {
		case err != nil:
			storeErr = err // keep going: the others are still worth storing
		case res.VerifyErr != nil && !errors.Is(res.VerifyErr, inbound.ErrUnsigned):
			badSignatures++
		}
	}
	if badSignatures > 0 {
		s.o.Logger.Warn("connectors: notification history items failed verification", "provider_account", pa.ID, "count", badSignatures)
		s.raise(ctx, notify.Alert{Severity: notify.SeverityWarning, Kind: "provider.jws_failed",
			Message: fmt.Sprintf("%d notification(s) from %s's history failed signature verification and were not applied", badSignatures, pa.Name),
			Refs:    map[string]string{"provider_account": pa.ID}})
	}
	if storeErr != nil {
		return storeErr
	}
	return kv.Set(ctx, kvBackfillCursor, []byte(started.UTC().Format(time.RFC3339)), 0)
}

// noteBackfill counts consecutive failed runs and alerts from the third on.
func (s *Service) noteBackfill(ctx context.Context, pa store.ProviderAccount, runErr error) {
	kv := s.KV(pa.ID)
	n := 0
	if runErr != nil {
		if raw, ok, _ := kv.Get(ctx, kvBackfillFailures); ok {
			n, _ = strconv.Atoi(string(raw))
		}
		n++
		s.o.Logger.Warn("connectors: event backfill failed", "provider_account", pa.ID, "consecutive", n, "err", runErr)
	}
	if n == 0 {
		_ = kv.Delete(ctx, kvBackfillFailures)
		return
	}
	_ = kv.Set(ctx, kvBackfillFailures, []byte(strconv.Itoa(n)), 0)
	if n >= backfillAlertAfter {
		s.raise(ctx, notify.Alert{Severity: notify.SeverityWarning, Kind: "provider.backfill_failed",
			Message: fmt.Sprintf("Recovering missed events from %s failed %d runs in a row: %v", pa.Name, n, runErr),
			Refs:    map[string]string{"provider_account": pa.ID}})
	}
}

func (s *Service) raise(ctx context.Context, al notify.Alert) {
	s.mu.Lock()
	alerts := s.alerts
	s.mu.Unlock()
	if alerts != nil {
		_ = alerts.Raise(ctx, al)
	}
}

// KV is the account's connector key/value store, the one its connector sees.
func (s *Service) KV(accountID string) connector.KV { return &kvStore{s: s, account: accountID} }
