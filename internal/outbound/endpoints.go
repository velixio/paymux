package outbound

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/outbound/stdwebhooks"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/store"
)

// Endpoint is a webhook endpoint as shown to operators (no secret).
type Endpoint struct {
	ID, OrgID, AppID, URL string
	EventTypes            []string // empty means all event types
	Enabled               bool
	Mode                  string // "test" or "live": only that mode's events are sent
}

// EndpointUpdate carries the fields to change; nil fields are left alone.
type EndpointUpdate = store.EndpointUpdate

// CreateEndpointInput describes a new endpoint. An empty OrgID means the
// only org.
type CreateEndpointInput struct {
	OrgID, AppID, URL string
	EventTypes        []string
	// Mode is "test" or "live" (default live): the endpoint receives only the
	// events of that mode.
	Mode string
	// Secret is the signing secret to use; empty generates one.
	Secret string
}

func secretAAD(endpointID string) []byte {
	return secrets.AADEndpointSecret(endpointID)
}

func toEndpoint(r store.EndpointRow) Endpoint {
	return Endpoint{ID: r.ID, OrgID: r.OrgID, AppID: r.AppID, URL: r.URL, EventTypes: r.EventTypes, Enabled: r.Enabled, Mode: r.Mode}
}

func validateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("endpoint url %q must be an absolute http(s) URL", raw)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("endpoint url %q must use https:// or http://", raw)
	}
	return nil
}

// CreateEndpoint creates an enabled endpoint with the given signing secret, or
// a fresh one. The returned secret ("whsec_...") is shown once; only its
// ciphertext is kept.
// The app must exist; the endpoint belongs to the app's org (OrgID may be left
// empty, and must match when given).
func (s *Service) CreateEndpoint(ctx context.Context, in CreateEndpointInput) (Endpoint, string, error) {
	if strings.TrimSpace(in.AppID) == "" {
		return Endpoint{}, "", errors.New("endpoint needs an app id")
	}
	if err := validateURL(in.URL); err != nil {
		return Endpoint{}, "", err
	}
	switch in.Mode {
	case "", "test", "live": // empty: the app's mode
	default:
		return Endpoint{}, "", fmt.Errorf("endpoint mode %q must be test or live", in.Mode)
	}
	var app store.App
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		app, err = store.GetApp(ctx, q, in.AppID)
		return
	})
	if errors.Is(err, store.ErrNotFound) {
		return Endpoint{}, "", fmt.Errorf("outbound: no app %q", in.AppID)
	}
	if err != nil {
		return Endpoint{}, "", err
	}
	if in.OrgID != "" && in.OrgID != app.OrgID {
		return Endpoint{}, "", fmt.Errorf("outbound: app %q does not belong to org %q", in.AppID, in.OrgID)
	}
	in.OrgID = app.OrgID
	if in.Mode == "" {
		in.Mode = app.Mode
	}
	if in.Mode != app.Mode {
		return Endpoint{}, "", fmt.Errorf("outbound: app %s is a %s app; %s endpoints belong to its %s app %s", app.ID, app.Mode, in.Mode, in.Mode, app.TwinID)
	}
	secret := in.Secret
	if secret == "" {
		if secret, err = stdwebhooks.GenerateSecret(); err != nil {
			return Endpoint{}, "", err
		}
	} else if err := stdwebhooks.ValidateSecret(secret); err != nil {
		return Endpoint{}, "", err
	}
	id := ids.New("whe")
	enc, err := s.box.Seal([]byte(secret), secretAAD(id))
	if err != nil {
		return Endpoint{}, "", err
	}
	now := s.now()
	row := store.EndpointRow{ID: id, OrgID: in.OrgID, AppID: in.AppID, URL: in.URL, SigningSecretEnc: enc,
		EventTypes: in.EventTypes, Enabled: true, Mode: in.Mode, CreatedAt: now, UpdatedAt: now}
	if err := s.db.Write(ctx, func(tx store.Tx) error { return s.db.InsertEndpoint(ctx, tx, row) }); err != nil {
		return Endpoint{}, "", err
	}
	return toEndpoint(row), secret, nil
}

// ListEndpoints lists an app's endpoints (all apps when appID is empty).
func (s *Service) ListEndpoints(ctx context.Context, appID string) ([]Endpoint, error) {
	rows, err := s.db.ListEndpoints(ctx, appID)
	if err != nil {
		return nil, err
	}
	out := make([]Endpoint, len(rows))
	for i, r := range rows {
		out[i] = toEndpoint(r)
	}
	return out, nil
}

// UpdateEndpoint changes an endpoint's URL, event types or enabled flag.
func (s *Service) UpdateEndpoint(ctx context.Context, id string, u EndpointUpdate) error {
	if u.URL != nil {
		if err := validateURL(*u.URL); err != nil {
			return err
		}
	}
	return s.db.UpdateEndpoint(ctx, id, u, s.now())
}

// DisableEndpoint stops new deliveries to the endpoint. Pending deliveries
// fail without sending.
func (s *Service) DisableEndpoint(ctx context.Context, id string) error {
	off := false
	return s.UpdateEndpoint(ctx, id, EndpointUpdate{Enabled: &off})
}

// RotateEndpointSecret replaces an endpoint's signing secret and returns the
// new value exactly once. Existing delivery history remains attached.
func (s *Service) RotateEndpointSecret(ctx context.Context, id string) (string, error) {
	secret, err := stdwebhooks.GenerateSecret()
	if err != nil {
		return "", err
	}
	if err := s.storeSecret(ctx, id, secret); err != nil {
		return "", err
	}
	return secret, nil
}

// DeleteEndpoint stops deliveries and removes the endpoint from configuration.
func (s *Service) DeleteEndpoint(ctx context.Context, id string) error {
	return s.db.DeleteEndpoint(ctx, id, s.now())
}

// SetEndpointSecret replaces an endpoint's signing secret with a chosen one,
// which must be in the Standard Webhooks format.
func (s *Service) SetEndpointSecret(ctx context.Context, id, secret string) error {
	if err := stdwebhooks.ValidateSecret(secret); err != nil {
		return err
	}
	return s.storeSecret(ctx, id, secret)
}

func (s *Service) storeSecret(ctx context.Context, id, secret string) error {
	enc, err := s.box.Seal([]byte(secret), secretAAD(id))
	if err != nil {
		return err
	}
	return s.UpdateEndpoint(ctx, id, EndpointUpdate{SigningSecretEnc: &enc})
}
