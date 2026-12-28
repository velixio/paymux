// Package vpncheck asks vpnapi.io whether a buyer's IP is a VPN, proxy or Tor
// exit, with the key, switch and daily limit set in the dashboard. It counts
// its lookups, because the service reports no balance, and warns the operator
// when the limit is near, the key is refused or lookups keep failing.
package vpncheck

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/iprep"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/store"
)

const (
	// failuresToWarn is how many lookups in a row fail before the operator is
	// told: one timeout is no news.
	failuresToWarn = 3
	// maxDailyLimit bounds what may be typed as the plan's limit.
	maxDailyLimit = 100_000_000
	// testIP is what the Test button looks up: a public address of no buyer.
	testIP = "8.8.8.8"
)

// Notifier sends an operator notice to the channels set under Notifications.
type Notifier interface {
	EnqueueNotice(ctx context.Context, tx store.Tx, orgID, id, subject, text string) error
	NoticeChannels(ctx context.Context, orgID string) ([]string, error)
}

// Alerter keeps a warning for the Alerts page.
type Alerter interface {
	Raise(ctx context.Context, al notify.Alert) error
}

// Options configures a Service. DB and Box are required.
type Options struct {
	DB  *store.DB
	Box *secrets.Box
	// EnvKey is PAYMUX_VPNAPI_KEY, saved by ImportEnvKey when the check was never
	// set up, and used while no key is saved.
	EnvKey string
	// Fallback answers with the country only, when the check is off or fails. Optional.
	Fallback iprep.Looker
	Notify   Notifier // optional
	Alerts   Alerter  // optional
	BaseURL  string   // tests; default vpnapi.io
	Client   *http.Client
	Now      func() time.Time
	Logger   *slog.Logger
}

// Service is the configured IP lookup (an iprep.Looker).
type Service struct{ o Options }

// New builds a Service.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Service{o}
}

func today(now time.Time) string { return now.UTC().Format(time.DateOnly) }

func (s *Service) load(ctx context.Context) (store.VPNCheck, error) {
	var c store.VPNCheck
	err := s.o.DB.Read(ctx, func(q store.Querier) error {
		org, err := store.FirstOrgID(ctx, q)
		if err != nil {
			return err
		}
		c, err = store.GetVPNCheck(ctx, q, org)
		return err
	})
	return c, err
}

func (s *Service) hasKey(c store.VPNCheck) bool { return len(c.APIKeyEnc) > 0 || s.o.EnvKey != "" }

// on reports whether lookups are made: as saved, or by the environment's key
// until something is saved.
func (s *Service) on(c store.VPNCheck) bool {
	return s.hasKey(c) && (c.Enabled == nil || *c.Enabled)
}

func (s *Service) key(c store.VPNCheck) (string, error) {
	if len(c.APIKeyEnc) == 0 {
		return s.o.EnvKey, nil
	}
	k, err := s.o.Box.Open(c.APIKeyEnc, secrets.AADVPNCheck(c.OrgID))
	return string(k), err
}

// LookupState reports whether IPs are checked for VPNs, and whether anything is
// known of an IP at all (its country, from the fallback).
func (s *Service) LookupState(ctx context.Context) (vpn, known bool) {
	c, err := s.load(ctx)
	if err != nil {
		s.o.Logger.Warn("vpncheck: settings could not be read", "err", err)
		return false, s.o.Fallback != nil
	}
	vpn = s.on(c)
	return vpn, vpn || s.o.Fallback != nil
}

// Lookup asks vpnapi.io when the check is on, then the fallback.
func (s *Service) Lookup(ctx context.Context, ip string) (iprep.Info, error) {
	if !iprep.Public(ip) {
		return iprep.Info{}, iprep.ErrNotPublic
	}
	c, err := s.load(ctx)
	if err != nil {
		return iprep.Info{}, err
	}
	err = errors.New("vpncheck: the VPN check is off")
	if s.on(c) {
		var info iprep.Info
		if info, err = s.ask(ctx, c, ip); err == nil {
			return info, nil
		}
	}
	if s.o.Fallback == nil {
		return iprep.Info{}, err
	}
	return s.o.Fallback.Lookup(ctx, ip)
}

// Test looks up one known address with the saved key, even while the check is
// off, so that a key can be tried first. It uses one lookup of the daily limit.
func (s *Service) Test(ctx context.Context) error {
	c, err := s.load(ctx)
	if err != nil {
		return err
	}
	if !s.hasKey(c) {
		return errors.New("save an API key before testing it")
	}
	_, err = s.ask(ctx, c, testIP)
	return err
}

func (s *Service) ask(ctx context.Context, c store.VPNCheck, ip string) (iprep.Info, error) {
	key, err := s.key(c)
	if err != nil {
		return iprep.Info{}, errors.New("vpncheck: the saved API key cannot be read; save it again")
	}
	info, err := (&iprep.VPNAPI{Key: key, BaseURL: s.o.BaseURL, Client: s.o.Client}).Lookup(ctx, ip)
	info.VPNChecked = err == nil
	if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
		return info, err // the buyer left: nothing to learn about the service
	}
	// The lookup's own deadline may have passed; what it cost still counts.
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if nerr := s.note(nctx, c.OrgID, err); nerr != nil {
		s.o.Logger.Warn("vpncheck: a lookup could not be counted", "err", nerr)
	}
	return info, err
}

// note counts a lookup and its outcome, and warns of a problem once a day.
func (s *Service) note(ctx context.Context, orgID string, lookupErr error) error {
	now := s.o.Now()
	day := today(now)
	var alert *notify.Alert
	err := s.o.DB.Write(ctx, func(tx store.Tx) error {
		alert = nil
		c, err := store.LockVPNCheck(ctx, tx, orgID)
		if err != nil {
			return err
		}
		if c.UsedDay != day {
			c.UsedDay, c.UsedCount = day, 0
		}
		warn := func(warned *string, kind, message string) {
			if *warned == day {
				return
			}
			*warned = day
			alert = &notify.Alert{Severity: notify.SeverityWarning, Kind: "vpn_check." + kind, Message: message}
		}
		if lookupErr == nil {
			c.UsedCount++
			c.Failures, c.LastError, c.LastOKAt, c.LimitDay = 0, "", now, ""
			if left := c.DailyLimit - c.UsedCount; left*10 < c.DailyLimit {
				warn(&c.WarnedLow, "low", fmt.Sprintf("The VPN check has used %d of its %d vpnapi.io lookups today. When they run out, buyer IPs are not checked for VPNs until 00:00 UTC.",
					c.UsedCount, c.DailyLimit))
			}
		} else {
			c.Failures++
			c.LastError, c.LastErrorAt = strings.TrimPrefix(lookupErr.Error(), "iprep: "), now
			switch {
			case errors.Is(lookupErr, iprep.ErrLimit):
				c.LimitDay = day
				warn(&c.WarnedLimit, "limit", "vpnapi.io says the daily lookup limit is reached. Buyer IPs are not checked for VPNs until 00:00 UTC.")
			case errors.Is(lookupErr, iprep.ErrBadKey):
				warn(&c.WarnedKey, "key_refused", "vpnapi.io refused the API key of the VPN check, so buyer IPs are not checked for VPNs. Save a working key under Settings, VPN check.")
			case c.Failures >= failuresToWarn:
				warn(&c.WarnedFails, "failing", fmt.Sprintf("The last %d VPN lookups failed, so those buyer IPs were not checked for VPNs: %s.", c.Failures, c.LastError))
			}
		}
		if err := store.PutVPNCheck(ctx, tx, c, now); err != nil {
			return err
		}
		if alert == nil || s.o.Notify == nil {
			return nil
		}
		return s.o.Notify.EnqueueNotice(ctx, tx, orgID, alert.Kind+":"+day, "VPN check needs attention", alert.Message)
	})
	if err != nil || alert == nil || s.o.Alerts == nil {
		return err
	}
	return s.o.Alerts.Raise(ctx, *alert)
}

// ImportEnvKey saves the environment's key, with the check on, when nothing was
// ever set up, so that an install that had only PAYMUX_VPNAPI_KEY needs no
// setting up. Settings that were saved, even as off, are left alone. It reports
// whether it saved the key.
func (s *Service) ImportEnvKey(ctx context.Context) (saved bool, err error) {
	if s.o.EnvKey == "" {
		return false, nil
	}
	err = s.o.DB.Write(ctx, func(tx store.Tx) error {
		saved = false
		org, err := store.FirstOrgID(ctx, tx)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		c, err := store.LockVPNCheck(ctx, tx, org)
		if err != nil || c.Enabled != nil || len(c.APIKeyEnc) > 0 {
			return err
		}
		if c.APIKeyEnc, err = s.o.Box.Seal([]byte(s.o.EnvKey), secrets.AADVPNCheck(org)); err != nil {
			return err
		}
		on := true
		c.Enabled = &on
		if err := store.PutVPNCheck(ctx, tx, c, s.o.Now()); err != nil {
			return err
		}
		saved = true
		return audit.Record(ctx, tx, audit.Entry{OrgID: org, Actor: audit.System, Action: "vpn_check.import", Target: org,
			After: map[string]any{"enabled": true, "daily_limit": c.DailyLimit, "key_from": "PAYMUX_VPNAPI_KEY"}})
	})
	return saved && err == nil, err
}

// Status is what the settings page shows. It never holds the key.
type Status struct {
	On, HasKey, KeySaved  bool
	DailyLimit, Used      int
	Left                  int
	LimitReached          bool // the service said so today
	LastError             string
	LastErrorAt, LastOKAt time.Time
	CountryFallback       bool
	WarnBy                []string // the notification channels that are on
}

// Status returns the check's settings and today's use.
func (s *Service) Status(ctx context.Context) (Status, error) {
	c, err := s.load(ctx)
	if err != nil {
		return Status{}, err
	}
	st := Status{On: s.on(c), HasKey: s.hasKey(c), KeySaved: len(c.APIKeyEnc) > 0, DailyLimit: c.DailyLimit, LastError: c.LastError,
		LastErrorAt: c.LastErrorAt, LastOKAt: c.LastOKAt, CountryFallback: s.o.Fallback != nil}
	day := today(s.o.Now())
	if c.UsedDay == day {
		st.Used = c.UsedCount
	}
	st.LimitReached = c.LimitDay == day
	if st.Left = max(0, st.DailyLimit-st.Used); st.LimitReached {
		st.Left = 0
	}
	if s.o.Notify != nil {
		st.WarnBy, err = s.o.Notify.NoticeChannels(ctx, c.OrgID)
	}
	return st, err
}

// Save stores the settings. A blank key keeps the one in use. What was reported
// today may be reported again, since the change may not have helped.
func (s *Service) Save(ctx context.Context, actor audit.Actor, on bool, key string, dailyLimit int) error {
	key = strings.TrimSpace(key)
	if len(key) > 200 || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return ErrInvalid("the API key is not valid: copy it again from vpnapi.io")
	}
	if dailyLimit < 1 || dailyLimit > maxDailyLimit {
		return ErrInvalid(fmt.Sprintf("the daily limit must be between 1 and %d", maxDailyLimit))
	}
	return s.o.DB.Write(ctx, func(tx store.Tx) error {
		org, err := store.FirstOrgID(ctx, tx)
		if err != nil {
			return err
		}
		c, err := store.LockVPNCheck(ctx, tx, org)
		if err != nil {
			return err
		}
		before := map[string]any{"enabled": s.on(c), "daily_limit": c.DailyLimit}
		if key != "" {
			if c.APIKeyEnc, err = s.o.Box.Seal([]byte(key), secrets.AADVPNCheck(org)); err != nil {
				return err
			}
			c.UsedDay, c.UsedCount, c.Failures, c.LastError = "", 0, 0, "" // another key has its own count
		}
		if on && !s.hasKey(c) {
			return ErrInvalid("enter an API key before turning the VPN check on")
		}
		c.Enabled, c.DailyLimit = &on, dailyLimit
		c.LimitDay, c.WarnedLow, c.WarnedLimit, c.WarnedKey, c.WarnedFails = "", "", "", "", ""
		if err := store.PutVPNCheck(ctx, tx, c, s.o.Now()); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: org, Actor: actor, Action: "vpn_check.update", Target: org, Before: before,
			After: map[string]any{"enabled": on, "daily_limit": dailyLimit, "key_changed": key != ""}})
	})
}

// ErrInvalid is a setting that cannot be saved; its text is for the operator.
type ErrInvalid string

func (e ErrInvalid) Error() string { return string(e) }
