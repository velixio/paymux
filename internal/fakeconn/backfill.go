package fakeconn

import (
	"context"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

// BackfillConn is the connector instance of RegisterBackfill: a Conn that also
// implements connector.EventBackfiller.
type BackfillConn struct{ *Conn }

// RegisterBackfill is Register for a connector that can replay missed events
// (connector.EventBackfiller); script it with State.BackfillFn.
func RegisterBackfill(prefix string) *State {
	return registerWith(prefix, func(st *State) { st.backfill = true })
}

// BackfillEvents implements connector.EventBackfiller.
func (c *BackfillConn) BackfillEvents(_ context.Context, since, until time.Time) ([]connector.WebhookRequest, error) {
	c.st.mu.Lock()
	c.st.BackfillSince = append(c.st.BackfillSince, since)
	c.st.BackfillUntil = append(c.st.BackfillUntil, until)
	fn := c.st.BackfillFn
	c.st.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn(since, until)
}
