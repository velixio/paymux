package invoice

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/internal/tax"
)

// errSeriesFull means the next number of a series no longer fits in a document
// number. No number was taken and an alert is queued in the transaction.
var errSeriesFull = errors.New("invoice: the number series is full")

// nextNumber takes the next number of the entity's series and formats it. refs
// names what the document is for, in the alert of a full series.
func (s *Service) nextNumber(ctx context.Context, tx store.Tx, ent store.TaxEntity, kind, prefix, fy string, refs map[string]string) (string, int64, error) {
	year := ent.SeriesYear(fy)
	if err := store.LockDocumentSeries(ctx, tx, ent.ID, kind, prefix, year); err != nil {
		return "", 0, err
	}
	next, issued, err := store.DocumentSeriesState(ctx, tx, ent.ID, kind, prefix, year)
	if err != nil {
		return "", 0, err
	}
	top := seriesCapacity(ent, prefix)
	if next > top {
		if err := s.alertSeriesFull(ctx, tx, kind, prefix, refs); err != nil {
			return "", 0, err
		}
		return "", 0, errSeriesFull
	}
	var number string
	var seq int64
	for used := true; used; {
		if seq, err = store.NextDocumentNumber(ctx, tx, ent.ID, kind, prefix, year); err != nil {
			return "", 0, err
		}
		if seq > top { // passing over used numbers reached the end
			return "", 0, errSeriesFull
		}
		if number, err = documentNumber(ent, prefix, fy, seq); err != nil {
			return "", 0, fmt.Errorf("invoice: numbering (prefix %q): %w", prefix, err)
		}
		// A number the company already used in another tool is passed over.
		if used, err = store.OutsideNumberExists(ctx, tx, ent.ID, number); err != nil {
			return "", 0, err
		}
	}
	// Once per series: when the count crosses nine tenths of its room.
	if mark := top - top/10; seq >= mark && issued < mark {
		if err := s.alertSeriesNearlyFull(ctx, tx, ent, kind, number, top-seq); err != nil {
			return "", 0, err
		}
	}
	return number, seq, nil
}

func seriesCapacity(ent store.TaxEntity, prefix string) int64 {
	return tax.SeriesCapacity(firstNonEmpty(ent.NumberFormat, store.LegacyNumberFormat), prefix)
}

// Series is a live document series of a tax entity in the current year.
type Series struct {
	Kind, Prefix string
	Next         int64
	Number       string // the document number Next gives, "" when the series is full
	Capacity     int64
}

// ListSeries lists the live series of an entity: its own invoice and credit
// note series, then those of apps with a prefix of their own.
func (s *Service) ListSeries(ctx context.Context, entityID string) ([]Series, error) {
	var out []Series
	err := s.db.Read(ctx, func(q store.Querier) error {
		ent, err := store.GetTaxEntity(ctx, q, entityID)
		if err != nil {
			return err
		}
		out, err = s.listSeries(ctx, q, ent)
		return err
	})
	return out, err
}

func (s *Service) listSeries(ctx context.Context, q store.Queryer, ent store.TaxEntity) ([]Series, error) {
	appInv, appCN, err := store.AppPrefixesOfEntity(ctx, q, ent.ID)
	if err != nil {
		return nil, err
	}
	fy := tax.FiscalYear(s.now())
	var out []Series
	add := func(kind string, prefixes []string) error {
		slices.Sort(prefixes[1:])
		for _, p := range slices.Compact(prefixes) {
			if slices.ContainsFunc(out, func(x Series) bool { return x.Kind == kind && x.Prefix == p }) {
				continue
			}
			next, _, err := store.DocumentSeriesState(ctx, q, ent.ID, kind, p, ent.SeriesYear(fy))
			if err != nil {
				return err
			}
			number, _ := documentNumber(ent, p, fy, next)
			out = append(out, Series{Kind: kind, Prefix: p, Next: next, Number: number, Capacity: seriesCapacity(ent, p)})
		}
		return nil
	}
	if err := add(kindInvoice, append([]string{firstNonEmpty(ent.InvoicePrefix, "INV")}, appInv...)); err != nil {
		return nil, err
	}
	return out, add(kindCreditNote, append([]string{firstNonEmpty(ent.CreditNotePrefix, "CN")}, appCN...))
}

// SetNextNumber makes next the number a live series takes next in the current
// year, to continue a series already used elsewhere. It must be above every
// number the series has issued and fit in a document number; until a document
// is issued it can be corrected, up or down. The following year starts at 1.
func (s *Service) SetNextNumber(ctx context.Context, actor audit.Actor, entityID, kind, prefix string, next int64) error {
	if kind != kindInvoice && kind != kindCreditNote {
		return invalid("series kind %q must be %s or %s", kind, kindInvoice, kindCreditNote)
	}
	return s.db.Write(ctx, func(tx store.Tx) error {
		ent, err := store.GetTaxEntity(ctx, tx, entityID)
		if errors.Is(err, store.ErrNotFound) {
			return invalid("no tax entity %q", entityID)
		}
		if err != nil {
			return err
		}
		all, err := s.listSeries(ctx, tx, ent)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(all, func(x Series) bool { return x.Kind == kind && x.Prefix == prefix }) {
			return invalid("the entity has no %s series with prefix %q", kind, prefix)
		}
		year := ent.SeriesYear(tax.FiscalYear(s.now()))
		if err := store.LockDocumentSeries(ctx, tx, ent.ID, kind, prefix, year); err != nil {
			return err
		}
		cur, issued, err := store.DocumentSeriesState(ctx, tx, ent.ID, kind, prefix, year)
		if err != nil {
			return err
		}
		if next <= issued || next < 1 {
			return invalid("the next number must be above %d, the last one issued", issued)
		}
		if top := seriesCapacity(ent, prefix); next > top {
			return invalid("the next number can be at most %d in this number format", top)
		}
		if next == cur {
			return nil
		}
		if err := store.SetNextDocumentNumber(ctx, tx, ent.ID, kind, prefix, year, next); err != nil {
			return err
		}
		view := func(n int64) map[string]any {
			return map[string]any{"kind": kind, "prefix": prefix, "year": year, "next_number": n}
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: ent.OrgID, Actor: actor, Action: "tax_series.next_number", Target: ent.ID,
			Before: view(cur), After: view(next)})
	})
}
