package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/velixio/paymux/internal/core"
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
	backfillTimeout     = 2 * time.Minute    // for one account
	backfillJobTimeout  = 4 * time.Minute    // for the whole job: under the job lease (jobs.DefaultLease); the cursor resumes the rest next hour
	backfillSkipAfter   = 24                 // an item failing this many runs in a row is given up
	backfillSkippedKeep = 48 * time.Hour     // how long a given-up item is remembered (the overlap is an hour)
	backfillAlertAfter  = 3                  // consecutive failed runs

	backfillSlice = 24 * time.Hour // the most one call to the provider covers

	// The "hub:" prefix keeps these apart from the keys of the connector's own KV.
	kvBackfillCursor        = "hub:backfill_cursor"         // RFC 3339 end of the last slice that went through
	kvBackfillFailures      = "hub:backfill_failures"       // consecutive failed runs
	kvBackfillFailedAlerted = "hub:backfill_failed_alerted" // backfill_failed was raised in this outage
	kvBackfillJWSAlerted    = "hub:backfill_jws_alerted"    // jws_failed was raised in this outage
	kvBackfillItems         = "hub:backfill_items"          // JSON: items that failed verification, by digest of their body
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
// implements connector.EventBackfiller. One account's failure (even a panic)
// never stops the others: it is counted, and the third in a row raises
// provider.backfill_failed once.
func (s *Service) BackfillEvents(ctx context.Context, ing Ingester) error {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, backfillJobTimeout)
	defer cancel()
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
			if errors.Is(err, ErrSandboxOnLive) || errors.Is(err, core.ErrNotFound) {
				continue // reported where it happens, or gone
			}
			s.noteBackfill(ctx, pa, fmt.Errorf("connector unavailable: %w", err), 0)
			continue
		}
		bf, ok := live.Connector.(connector.EventBackfiller)
		if !ok {
			continue
		}
		actx, cancel := context.WithTimeout(ctx, backfillTimeout)
		bad, err := s.backfillSafely(actx, pa, bf, ing)
		cancel()
		if parent.Err() != nil {
			return parent.Err()
		}
		if ctx.Err() != nil {
			s.o.Logger.Warn("connectors: backfill ran out of time; the rest resumes at the next run", "provider_account", pa.ID)
			return nil // the cursor kept what went through
		}
		s.noteBackfill(ctx, pa, err, bad)
	}
	return nil
}

// backfillItem is what is remembered of an item that failed verification. Only
// a digest of its body is kept as the key, never the body.
type backfillItem struct {
	Runs      int       `json:"runs"`                // consecutive runs it failed
	SkippedAt time.Time `json:"skipped_at,omitzero"` // set once it is given up
}

func itemDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:8])
}

// backfillSafely turns a panic in one account's backfill into its failure.
func (s *Service) backfillSafely(ctx context.Context, pa store.ProviderAccount, bf connector.EventBackfiller, ing Ingester) (bad int, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return s.backfillAccount(ctx, pa, bf, ing)
}

// backfillAccount reads the window since the cursor in slices of at most a day,
// oldest first, and moves the cursor to the end of each slice that went through
// whole. A slice with an item that failed verification (or could not be stored)
// stops the run and keeps the cursor before it: history has no retry, and the
// next run re-reads the slice (deduplicated on the event id). bad counts the
// items that failed verification.
func (s *Service) backfillAccount(ctx context.Context, pa store.ProviderAccount, bf connector.EventBackfiller, ing Ingester) (bad int, err error) {
	kv := s.KV(pa.ID)
	started := s.o.Now()
	since := started.Add(-backfillFirstWindow)
	if raw, ok, err := kv.Get(ctx, kvBackfillCursor); err != nil {
		return 0, err
	} else if ok {
		if t, err := time.Parse(time.RFC3339, string(raw)); err == nil {
			since = t.Add(-backfillOverlap)
		} else {
			s.o.Logger.Warn("connectors: unreadable backfill cursor, starting over", "provider_account", pa.ID)
		}
	}
	v, err := s.Verifiers()(ctx, pa.ID)
	if err != nil {
		return 0, err
	}
	known, err := s.loadBackfillItems(ctx, kv)
	if err != nil {
		return 0, err
	}
	failed := map[string]bool{} // digests that failed in this run
	defer func() { s.saveBackfillItems(ctx, pa, kv, known, failed, started) }()
	for from := since; from.Before(started); {
		to := from.Add(backfillSlice)
		if to.After(started) {
			to = started
		}
		reqs, err := bf.BackfillEvents(ctx, from, to)
		if err != nil {
			return bad, err
		}
		var sliceErr error
		sliceBad := 0
		for _, req := range reqs {
			res, err := ing.Ingest(ctx, pa.ID, v, http.Header(req.Headers), req.Body)
			switch {
			case err != nil:
				sliceErr = err // keep going: the others are still worth storing
			case res.Dropped, res.VerifyErr != nil && !errors.Is(res.VerifyErr, inbound.ErrUnsigned):
				if !s.giveUpOn(ctx, pa, kv, known, failed, itemDigest(req.Body), started) {
					sliceBad++
				}
			}
		}
		bad += sliceBad
		if sliceErr == nil && sliceBad > 0 {
			sliceErr = fmt.Errorf("%d notification(s) failed verification or were not kept", sliceBad)
		}
		if sliceErr != nil {
			return bad, sliceErr
		}
		if err := kv.Set(ctx, kvBackfillCursor, []byte(to.UTC().Format(time.RFC3339)), 0); err != nil {
			return bad, err
		}
		from = to
	}
	return bad, nil
}

// giveUpOn counts a failure of the item (once per run) and says whether it has
// failed backfillSkipAfter runs in a row, so that the cursor may pass it. The
// item stays in the log as the evidence it already is; provider.backfill_item_skipped
// is raised once, when it is given up.
func (s *Service) giveUpOn(ctx context.Context, pa store.ProviderAccount, kv connector.KV, known map[string]backfillItem, failed map[string]bool, digest string, now time.Time) bool {
	it := known[digest]
	if !failed[digest] {
		failed[digest] = true
		it.Runs++
	}
	if it.Runs >= backfillSkipAfter && it.SkippedAt.IsZero() {
		it.SkippedAt = now
		s.o.Logger.Warn("connectors: giving up on a notification that never verifies", "provider_account", pa.ID, "item", digest, "runs", it.Runs)
		s.raise(ctx, notify.Alert{Severity: notify.SeverityWarning, Kind: "provider.backfill_item_skipped",
			Message: fmt.Sprintf("A notification in %s's history never passes verification and was skipped", pa.Name),
			Refs:    map[string]string{"provider_account": pa.ID, "item": digest}})
	}
	known[digest] = it
	return !it.SkippedAt.IsZero()
}

func (s *Service) loadBackfillItems(ctx context.Context, kv connector.KV) (map[string]backfillItem, error) {
	items := map[string]backfillItem{}
	raw, ok, err := kv.Get(ctx, kvBackfillItems)
	if err != nil || !ok {
		return items, err
	}
	if json.Unmarshal(raw, &items) != nil || items == nil {
		items = map[string]backfillItem{} // unreadable: start counting again
	}
	return items, nil
}

// saveBackfillItems keeps the items that failed in this run (their count is
// consecutive) and the ones given up recently, which the overlap may read again.
func (s *Service) saveBackfillItems(ctx context.Context, pa store.ProviderAccount, kv connector.KV, known map[string]backfillItem, failed map[string]bool, now time.Time) {
	keep := map[string]backfillItem{}
	for d, it := range known {
		if failed[d] || (!it.SkippedAt.IsZero() && now.Sub(it.SkippedAt) < backfillSkippedKeep) {
			keep[d] = it
		}
	}
	var err error
	if len(keep) == 0 {
		err = kv.Delete(ctx, kvBackfillItems)
	} else {
		raw, _ := json.Marshal(keep)
		err = kv.Set(ctx, kvBackfillItems, raw, 0)
	}
	if err != nil {
		s.o.Logger.Warn("connectors: backfill state", "provider_account", pa.ID, "err", err)
	}
}

// noteBackfill records the outcome of one account's run. Failures are counted;
// the third in a row raises provider.backfill_failed once, and items that failed
// verification raise provider.jws_failed once, each not again until a
// successful run ends the outage. The alerts carry no counts or error text (the
// alert center keys on the message); the details are logged.
func (s *Service) noteBackfill(ctx context.Context, pa store.ProviderAccount, runErr error, bad int) {
	kv := s.KV(pa.ID)
	if runErr == nil {
		for _, k := range []string{kvBackfillFailures, kvBackfillFailedAlerted, kvBackfillJWSAlerted} {
			if err := kv.Delete(ctx, k); err != nil {
				s.o.Logger.Warn("connectors: backfill state", "provider_account", pa.ID, "err", err)
			}
		}
		return
	}
	n := 0
	if raw, ok, err := kv.Get(ctx, kvBackfillFailures); err != nil {
		s.o.Logger.Warn("connectors: backfill state", "provider_account", pa.ID, "err", err)
	} else if ok {
		n, _ = strconv.Atoi(string(raw))
	}
	n++
	if err := kv.Set(ctx, kvBackfillFailures, []byte(strconv.Itoa(n)), 0); err != nil {
		s.o.Logger.Warn("connectors: backfill state", "provider_account", pa.ID, "err", err)
	}
	s.o.Logger.Warn("connectors: event backfill failed", "provider_account", pa.ID, "consecutive", n, "failed_verification", bad, "err", runErr)
	if bad > 0 {
		s.alertOnce(ctx, kv, kvBackfillJWSAlerted, notify.Alert{Severity: notify.SeverityWarning, Kind: "provider.jws_failed",
			Message: fmt.Sprintf("Notifications in %s's history fail signature verification and are not applied", pa.Name),
			Refs:    map[string]string{"provider_account": pa.ID}})
	}
	if n >= backfillAlertAfter {
		s.alertOnce(ctx, kv, kvBackfillFailedAlerted, notify.Alert{Severity: notify.SeverityWarning, Kind: "provider.backfill_failed",
			Message: fmt.Sprintf("Recovering missed events from %s keeps failing", pa.Name),
			Refs:    map[string]string{"provider_account": pa.ID}})
	}
}

// alertOnce raises al unless the flag says it already was in this outage.
func (s *Service) alertOnce(ctx context.Context, kv connector.KV, flag string, al notify.Alert) {
	if _, ok, err := kv.Get(ctx, flag); err != nil || ok {
		return
	}
	s.raise(ctx, al)
	if err := kv.Set(ctx, flag, []byte("1"), 0); err != nil {
		s.o.Logger.Warn("connectors: backfill state", "err", err)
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
