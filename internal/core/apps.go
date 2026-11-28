package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/authz"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/settings"
	"github.com/velixio/paymux/internal/store"
	"github.com/velixio/paymux/pkg/connector/money"
)

// ErrConflict means the request collides with existing data (a duplicate slug).
var ErrConflict = errors.New("conflict")

// ErrUnauthenticated means an API key is malformed, unknown or revoked.
var ErrUnauthenticated = errors.New("unauthenticated")

// Bootstrap seeds the single org and its settings on first start. It is safe
// to run on every start and never overwrites edited values. It returns the
// org id.
func Bootstrap(ctx context.Context, db *store.DB, set *settings.Service) (string, error) {
	err := db.Write(ctx, func(tx store.Tx) error {
		return store.SeedOrg(ctx, tx, "Paymux", time.Now())
	})
	if err != nil {
		return "", err
	}
	if err := set.SeedOrg(ctx, store.DefaultOrgID); err != nil {
		return "", err
	}
	// List the built-in roles in the roles table (their actions come from code).
	var builtin []store.RoleRow
	for _, name := range store.BuiltinRoleNames {
		row := store.RoleRow{Name: name}
		for _, a := range authz.BuiltinRoles()[authz.Role(name)] {
			row.Actions = append(row.Actions, string(a))
		}
		builtin = append(builtin, row)
	}
	if err := db.SeedBuiltinRoles(ctx, builtin, time.Now()); err != nil {
		return "", err
	}
	if err := SplitAppModes(ctx, db, time.Now().UTC()); err != nil {
		return "", err
	}
	return store.DefaultOrgID, nil
}

// OrgScope is the org a management call acts for. Every app, API key, domain
// and provider account mutation takes one and refuses objects of other orgs.
type OrgScope struct{ OrgID string }

func (sc OrgScope) validate() error {
	if sc.OrgID == "" {
		return newErr(ErrInvalid, "an org scope is required")
	}
	return nil
}

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// CreateAppInput is the input of CreateApp.
type CreateAppInput struct {
	Name, Slug, DefaultReturnURL string
	AcceptedCurrencies           []string
	// Mode is the mode of the app returned ("live" when empty); its twin of
	// the other mode is made with it.
	Mode string
}

// TestSlug is the slug of the test twin of the live app with slug slug.
func TestSlug(slug string) string {
	const suffix = "-test"
	if len(slug)+len(suffix) > 40 {
		slug = strings.TrimRight(slug[:40-len(suffix)], "-")
	}
	return slug + suffix
}

// CreateApp creates an app in the org as a pair, a live app and its test
// twin (slug + "-test"), each with its own id, and audits both. Nothing done
// to one ever touches the other. It returns the app of in.Mode.
func (s *Service) CreateApp(ctx context.Context, actor audit.Actor, sc OrgScope, in CreateAppInput) (store.App, error) {
	if err := sc.validate(); err != nil {
		return store.App{}, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 200 {
		return store.App{}, newErr(ErrInvalid, "name is required (max 200 chars)")
	}
	if !slugRE.MatchString(in.Slug) {
		return store.App{}, newErr(ErrInvalid, "slug must be 1-40 chars of a-z, 0-9 and '-', starting with a letter or digit")
	}
	if in.DefaultReturnURL != "" && !validURL(in.DefaultReturnURL) {
		return store.App{}, newErr(ErrInvalid, "default_return_url must be an absolute http(s) URL")
	}
	seenCurrencies := map[string]bool{}
	currencies := make([]string, 0, len(in.AcceptedCurrencies))
	for _, currency := range in.AcceptedCurrencies {
		currency = strings.ToUpper(strings.TrimSpace(currency))
		if _, err := money.Exponent(currency); err != nil {
			return store.App{}, newErr(ErrInvalid, "accepted currency %q is not a supported ISO-4217 code", currency)
		}
		if !seenCurrencies[currency] {
			seenCurrencies[currency] = true
			currencies = append(currencies, currency)
		}
	}
	in.AcceptedCurrencies = currencies
	switch in.Mode {
	case "":
		in.Mode = "live"
	case "live", "test":
	default:
		return store.App{}, newErr(ErrInvalid, "mode must be test or live")
	}
	var live, test store.App
	err := s.db.Write(ctx, func(tx store.Tx) error {
		org := sc.OrgID
		now := s.nowUTC()
		live = store.App{ID: ids.New("app"), OrgID: org, Name: in.Name, Slug: in.Slug, DefaultReturnURL: in.DefaultReturnURL,
			AcceptedCurrencies: in.AcceptedCurrencies, Mode: "live", CreatedAt: now}
		test = live
		test.ID, test.Slug, test.Mode = ids.New("app"), TestSlug(in.Slug), "test"
		live.TwinID, test.TwinID = test.ID, live.ID
		for _, app := range []store.App{live, test} {
			if err := store.InsertApp(ctx, tx, app); err != nil {
				if errors.Is(err, store.ErrConflict) {
					return newErr(ErrConflict, "an app with slug %q already exists", app.Slug)
				}
				return err
			}
			if err := audit.Record(ctx, tx, audit.Entry{OrgID: org, Actor: actor, Action: "app.create", Target: app.ID,
				After: map[string]string{"name": app.Name, "slug": app.Slug, "mode": app.Mode, "twin_id": app.TwinID}}); err != nil {
				return err
			}
		}
		return nil
	})
	if in.Mode == "test" {
		return test, err
	}
	return live, err
}

// SplitAppModes gives every app made before apps had a mode (twin_id NULL; all
// of them live) a test twin, and moves the app's test-mode keys, webhook
// endpoints, provider account links and records to it. Live rows stay where
// they are, under the same app id; nothing is deleted. The app's settings and
// tax profile are copied to the twin. Each app is split in its own
// transaction, so a restart after a failure carries on. It runs on start.
func SplitAppModes(ctx context.Context, db *store.DB, now time.Time) error {
	var apps []store.App
	if err := db.Read(ctx, func(q store.Querier) (err error) { apps, err = store.ListUnsplitApps(ctx, q); return }); err != nil {
		return err
	}
	for _, app := range apps {
		if app.Mode != "live" {
			// Not made by this split: a test app with no twin keeps its rows.
			if err := db.Write(ctx, func(tx store.Tx) error { return store.SetAppTwin(ctx, tx, app.ID, "") }); err != nil {
				return err
			}
			continue
		}
		twin := app
		twin.ID, twin.Slug, twin.Mode, twin.TwinID, twin.CreatedAt = ids.New("app"), TestSlug(app.Slug), "test", app.ID, now
		var moved map[string]int64
		err := db.Write(ctx, func(tx store.Tx) error {
			if err := store.InsertApp(ctx, tx, twin); err != nil {
				if errors.Is(err, store.ErrConflict) {
					return fmt.Errorf("core: the test app of %s needs slug %q, which another app has; rename that app", app.ID, twin.Slug)
				}
				return err
			}
			if err := store.CopyAppConfig(ctx, tx, app.ID, twin.ID); err != nil {
				return err
			}
			var err error
			if moved, err = store.MoveModeRows(ctx, tx, app.ID, twin.ID, "test"); err != nil {
				return err
			}
			if err := store.SetAppTwin(ctx, tx, app.ID, twin.ID); err != nil {
				return err
			}
			return audit.Record(ctx, tx, audit.Entry{OrgID: app.OrgID, Actor: audit.System, Action: "app.split_modes", Target: app.ID,
				After: map[string]any{"test_app_id": twin.ID, "test_slug": twin.Slug, "moved": moved}})
		})
		if err != nil {
			return fmt.Errorf("core: split app %s into live and test: %w", app.ID, err)
		}
		slog.Info("core: app split into a live app and a test app", "live_app", app.ID, "test_app", twin.ID, "moved_test_rows", moved)
	}
	return nil
}

// AppByID returns the app of the scope's org with the given id.
func (s *Service) AppByID(ctx context.Context, sc OrgScope, id string) (store.App, error) {
	if err := sc.validate(); err != nil {
		return store.App{}, err
	}
	var app store.App
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		app, err = store.GetAppInOrg(ctx, q, sc.OrgID, id)
		return
	})
	return app, mapStoreErr(err, "app")
}

// AppBySlug returns the app with the given slug.
func (s *Service) AppBySlug(ctx context.Context, sc OrgScope, slug string) (store.App, error) {
	if err := sc.validate(); err != nil {
		return store.App{}, err
	}
	var app store.App
	err := s.db.Read(ctx, func(q store.Querier) (err error) {
		app, err = store.GetAppBySlug(ctx, q, sc.OrgID, slug)
		return
	})
	return app, mapStoreErr(err, "app")
}

const (
	keyBodyLen   = 43 // 32 random bytes in base62
	keyPrefixLen = 8  // random characters kept in the lookup prefix
	touchEvery   = time.Minute
)

var keyRE = regexp.MustCompile(`^pmx_(test|live)_sk_[0-9A-Za-z]{43}$`)

func keyHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newKeyToken(mode string) string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("core: entropy source failed: " + err.Error())
	}
	body := new(big.Int).SetBytes(b[:]).Text(62)
	body = strings.Repeat("0", keyBodyLen-len(body)) + body
	return "pmx_" + mode + "_sk_" + body
}

func keyPrefix(token string) string {
	return token[:len("pmx_test_sk_")+keyPrefixLen]
}

// CreateAPIKey creates a key for the app in the given mode and returns the
// plaintext token. It is shown once: only its SHA-256 is stored.
func (s *Service) CreateAPIKey(ctx context.Context, actor audit.Actor, sc OrgScope, appID, mode string) (string, store.APIKey, error) {
	return s.CreateAPIKeyWith(ctx, actor, sc, appID, mode, KeyOptions{})
}

// KeyOptions are the optional properties of a new API key.
type KeyOptions struct {
	// Scopes limits the key (see authz.AllScopes). Nil means every scope.
	Scopes []string
	// Authorize, when set, is asked about the scopes the new key will really
	// have (those inherited on a rotation included) before it is made; an error
	// refuses the key. The dashboard uses it to stop a role handing out power it
	// does not hold.
	Authorize func(scopes []string) error
}

// ValidateScopes checks a scope list: nil is fine (all scopes); otherwise it
// must be non-empty, known and free of duplicates. The result is sorted in the
// canonical order of authz.AllScopes.
func ValidateScopes(scopes []string) ([]string, error) {
	if scopes == nil {
		return nil, nil
	}
	if len(scopes) == 0 {
		return nil, newErr(ErrInvalid, "a scoped key needs at least one scope; omit scopes for a full-access key")
	}
	var out []string
	for _, want := range authz.AllScopes {
		if slices.Contains(scopes, want) {
			out = append(out, want)
		}
	}
	for _, sc := range scopes {
		if !authz.ValidScope(sc) {
			return nil, newErr(ErrInvalid, "unknown scope %q (valid: %s)", sc, strings.Join(authz.AllScopes, ", "))
		}
	}
	return out, nil
}

// CreateAPIKeyWith is CreateAPIKey with options.
func (s *Service) CreateAPIKeyWith(ctx context.Context, actor audit.Actor, sc OrgScope, appID, mode string, opts KeyOptions) (string, store.APIKey, error) {
	if err := sc.validate(); err != nil {
		return "", store.APIKey{}, err
	}
	if mode != "test" && mode != "live" {
		return "", store.APIKey{}, newErr(ErrInvalid, "mode must be test or live")
	}
	scopes, err := ValidateScopes(opts.Scopes)
	if err != nil {
		return "", store.APIKey{}, err
	}
	token := newKeyToken(mode)
	var key store.APIKey
	err = s.db.Write(ctx, func(tx store.Tx) error {
		app, err := store.GetAppInOrg(ctx, tx, sc.OrgID, appID)
		if err != nil {
			return mapStoreErr(err, "app")
		}
		if app.Mode != mode {
			return appModeErr(app, mode)
		}
		key = store.APIKey{ID: ids.New("key"), OrgID: app.OrgID, AppID: app.ID, Mode: mode, Prefix: keyPrefix(token),
			Hash: keyHash(token), CreatedAt: s.nowUTC(), Scopes: scopes}
		if opts.Authorize != nil {
			if err := opts.Authorize(key.Scopes); err != nil {
				return err
			}
		}
		if err := store.InsertAPIKey(ctx, tx, key); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: app.OrgID, Actor: actor, Action: "api_key.create", Target: key.ID,
			After: map[string]any{"app_id": app.ID, "mode": mode, "prefix": key.Prefix, "scopes": scopeLabel(scopes)}})
	})
	if err != nil {
		return "", store.APIKey{}, err
	}
	return token, key, nil
}

// scopeLabel renders scopes for the audit log: "all" for a full-access key.
func scopeLabel(scopes []string) string {
	if scopes == nil {
		return "all"
	}
	return strings.Join(scopes, ",")
}

// RotateAPIKey creates a new key for the app and mode and makes the keys that
// are live now stop working after grace; both work meanwhile. The new key takes
// the scopes of the newest key it replaces (all scopes when there is none)
// unless opts.Scopes is set. It returns the new token, the new key and the
// keys that were given an expiry.
func (s *Service) RotateAPIKey(ctx context.Context, actor audit.Actor, sc OrgScope, appID, mode string, grace time.Duration, opts KeyOptions) (string, store.APIKey, []store.APIKey, error) {
	if err := sc.validate(); err != nil {
		return "", store.APIKey{}, nil, err
	}
	if mode != "test" && mode != "live" {
		return "", store.APIKey{}, nil, newErr(ErrInvalid, "mode must be test or live")
	}
	if grace <= 0 {
		return "", store.APIKey{}, nil, newErr(ErrInvalid, "the grace period must be positive")
	}
	scopes, err := ValidateScopes(opts.Scopes)
	if err != nil {
		return "", store.APIKey{}, nil, err
	}
	token := newKeyToken(mode)
	var key store.APIKey
	var expired []store.APIKey
	err = s.db.Write(ctx, func(tx store.Tx) error {
		app, err := store.GetAppInOrg(ctx, tx, sc.OrgID, appID)
		if err != nil {
			return mapStoreErr(err, "app")
		}
		if app.Mode != mode {
			return appModeErr(app, mode)
		}
		now := s.nowUTC()
		key = store.APIKey{ID: ids.New("key"), OrgID: app.OrgID, AppID: app.ID, Mode: mode, Prefix: keyPrefix(token),
			Hash: keyHash(token), CreatedAt: now, Scopes: scopes}
		if expired, err = store.ExpireAPIKeys(ctx, tx, app.ID, mode, key.ID, now.Add(grace)); err != nil {
			return err
		}
		if opts.Scopes == nil && len(expired) > 0 {
			key.Scopes = expired[len(expired)-1].Scopes // the newest old key
		}
		if opts.Authorize != nil {
			if err := opts.Authorize(key.Scopes); err != nil {
				return err // the transaction rolls back: no key, no expiry
			}
		}
		if err := store.InsertAPIKey(ctx, tx, key); err != nil {
			return err
		}
		expiring := make([]string, len(expired))
		for i, k := range expired {
			expiring[i] = k.ID
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: app.OrgID, Actor: actor, Action: "api_key.rotate", Target: key.ID,
			After: map[string]any{"app_id": app.ID, "mode": mode, "prefix": key.Prefix, "scopes": scopeLabel(key.Scopes),
				"expiring": expiring, "expires_at": now.Add(grace).Format(time.RFC3339)}})
	})
	if err != nil {
		return "", store.APIKey{}, nil, err
	}
	return token, key, expired, nil
}

// Principal is the identity behind an authenticated API key.
type Principal struct {
	KeyID, OrgID, AppID, Mode string
	// Scopes limits what the key may do; nil means every scope.
	Scopes []string
}

// dummyHash makes lookups of unknown prefixes cost the same comparison.
var dummyHash = keyHash("pmx-dummy")

// Authenticate resolves a bearer token to the app and mode of its key. The
// key is looked up by prefix and its SHA-256 compared in constant time.
func (s *Service) Authenticate(ctx context.Context, token string) (Principal, error) {
	if !keyRE.MatchString(token) {
		return Principal{}, ErrUnauthenticated
	}
	var key store.APIKey
	var lookupErr error
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		key, err = store.GetAPIKeyByPrefix(ctx, q, keyPrefix(token))
		return
	}); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return Principal{}, err
		}
		lookupErr = err
		key.Hash = dummyHash
	}
	match := subtle.ConstantTimeCompare([]byte(keyHash(token)), []byte(key.Hash)) == 1
	now := s.nowUTC()
	expired := !key.ExpiresAt.IsZero() && !now.Before(key.ExpiresAt) // a rotated-out key past its grace period
	if lookupErr != nil || !match || !key.RevokedAt.IsZero() || expired || !strings.HasPrefix(token, "pmx_"+key.Mode+"_sk_") {
		return Principal{}, ErrUnauthenticated
	}
	if key.LastUsedAt.IsZero() || now.Sub(key.LastUsedAt) > touchEvery {
		// Best effort: a failed touch must not fail the request.
		_ = s.db.Write(ctx, func(tx store.Tx) error { return store.TouchAPIKey(ctx, tx, key.ID, now, touchEvery) })
	}
	return Principal{KeyID: key.ID, OrgID: key.OrgID, AppID: key.AppID, Mode: key.Mode, Scopes: key.Scopes}, nil
}

// appModeErr refuses to give app something of the other mode.
func appModeErr(app store.App, mode string) error {
	twin := ""
	if app.TwinID != "" {
		twin = " (" + app.TwinID + ")"
	}
	return newErr(ErrInvalid, "app %s is a %s app: %s keys, endpoints and accounts belong to its %s app%s", app.ID, app.Mode, mode, mode, twin)
}
