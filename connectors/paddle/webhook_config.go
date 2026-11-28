package paddle

import (
	"context"
	"errors"
	"net/url"

	"github.com/velixio/paymux/pkg/connector"
)

type notificationSetting struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	Destination       string `json:"destination"`
	EndpointSecretKey string `json:"endpoint_secret_key"`
	Active            bool   `json:"active"`
}

// ConfigureWebhook creates the notification destination (type url) for cfg.URL
// once and updates its events on later clicks. Unlike most providers Paddle
// returns the destination's secret key on every read, so an existing endpoint
// is configured too, and its key is handed back when the account has none.
func (p *paddle) ConfigureWebhook(ctx context.Context, cfg connector.ProviderWebhookConfig) (connector.ProviderWebhookResult, error) {
	if cfg.URL == "" {
		return connector.ProviderWebhookResult{}, errors.New("paddle: webhook URL is required")
	}
	query := url.Values{"per_page": {"200"}}
	for {
		var list struct {
			Data []notificationSetting `json:"data"`
			Meta struct {
				Pagination struct {
					HasMore bool `json:"has_more"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		if err := p.do(ctx, "GET", "/notification-settings", query, nil, &list); err != nil {
			return connector.ProviderWebhookResult{}, err
		}
		for _, s := range list.Data {
			if s.Type != "url" || s.Destination != cfg.URL {
				continue
			}
			body := map[string]any{"active": true, "subscribed_events": paddleWebhookEvents}
			var out struct {
				Data notificationSetting `json:"data"`
			}
			if err := p.do(ctx, "PATCH", "/notification-settings/"+url.PathEscape(s.ID), nil, body, &out); err != nil {
				return connector.ProviderWebhookResult{}, err
			}
			key := firstNonEmpty(out.Data.EndpointSecretKey, s.EndpointSecretKey)
			if p.cfg.WebhookSecret != "" || key == "" {
				return connector.ProviderWebhookResult{}, nil
			}
			return connector.ProviderWebhookResult{Secret: key}, nil
		}
		if !list.Meta.Pagination.HasMore || len(list.Data) == 0 {
			break
		}
		query.Set("after", list.Data[len(list.Data)-1].ID)
	}
	body := map[string]any{
		"description": "Paymux", "type": "url", "destination": cfg.URL, "api_version": 1,
		"include_sensitive_fields": false, "subscribed_events": paddleWebhookEvents,
	}
	var out struct {
		Data notificationSetting `json:"data"`
	}
	if err := p.do(ctx, "POST", "/notification-settings", nil, body, &out); err != nil {
		return connector.ProviderWebhookResult{}, err
	}
	if out.Data.ID == "" || out.Data.EndpointSecretKey == "" {
		return connector.ProviderWebhookResult{}, errors.New("paddle: created notification setting lacks id or secret key")
	}
	if out.Data.Destination != "" && out.Data.Destination != cfg.URL {
		return connector.ProviderWebhookResult{}, errors.New("paddle: created notification setting has the wrong destination")
	}
	return connector.ProviderWebhookResult{Secret: out.Data.EndpointSecretKey, Created: true}, nil
}

var _ connector.WebhookConfigurator = (*paddle)(nil)
