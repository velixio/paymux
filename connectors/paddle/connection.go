package paddle

import (
	"context"
	"net/url"

	"github.com/velixio/paymux/pkg/connector"
)

// TestConnection implements connector.ConnectionTester: Paddle cannot look a
// transaction up by Paymux's reference, so the generic probe would fail before
// any request. This lists one transaction, a read-only call that needs the
// transaction.read permission the connector's key needs anyway.
func (p *paddle) TestConnection(ctx context.Context) error {
	var list struct {
		Data []transaction `json:"data"`
	}
	return p.do(ctx, "GET", "/transactions", url.Values{"per_page": {"1"}}, nil, &list)
}

var _ connector.ConnectionTester = (*paddle)(nil)
