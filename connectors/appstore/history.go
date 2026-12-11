package appstore

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

const (
	// historyMaxAge is how far back Apple's Notification History reaches (180
	// days); the window is kept just inside it.
	historyMaxAge = 180*24*time.Hour - time.Hour
	// historyMaxPages bounds one backfill, however long Apple keeps saying hasMore.
	historyMaxPages = 200
)

// BackfillEvents implements connector.EventBackfiller with Apple's Notification
// History: every notification sent in the window, as the body a live
// delivery carries. Each item is verified later, exactly like a live delivery.
func (c *Connector) BackfillEvents(ctx context.Context, since, until time.Time) ([]connector.WebhookRequest, error) {
	now := c.deps.Now()
	if oldest := now.Add(-historyMaxAge); since.Before(oldest) {
		since = oldest
	}
	window := map[string]int64{"startDate": since.UnixMilli(), "endDate": until.UnixMilli()}
	var out []connector.WebhookRequest
	token := ""
	for page := 0; page < historyMaxPages; page++ {
		path := "/inApps/v1/notifications/history"
		if token != "" {
			path += "?paginationToken=" + url.QueryEscape(token)
		}
		var resp struct {
			History []struct {
				SignedPayload string `json:"signedPayload"`
			} `json:"notificationHistory"`
			HasMore         bool   `json:"hasMore"`
			PaginationToken string `json:"paginationToken"`
		}
		if err := c.apiPost(ctx, path, window, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.History {
			body, err := json.Marshal(map[string]string{"signedPayload": item.SignedPayload})
			if err != nil {
				return nil, err
			}
			out = append(out, connector.WebhookRequest{Method: http.MethodPost, Body: body, ReceivedAt: now.UnixMilli()})
		}
		if !resp.HasMore {
			return out, nil
		}
		if resp.PaginationToken == "" || resp.PaginationToken == token {
			return nil, fmt.Errorf("%w: Apple's notification history did not advance", connector.ErrTemporary)
		}
		token = resp.PaginationToken
	}
	return nil, fmt.Errorf("%w: Apple's notification history has more than %d pages", connector.ErrTemporary, historyMaxPages)
}

var _ connector.EventBackfiller = (*Connector)(nil)
