// Package clients invoices the customers an operator keeps: their bank account
// and terms, invoices issued before payment, monthly invoices, the addresses
// they are emailed from, and vouchers for provider payouts.
package clients

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	"github.com/velixio/paymux/internal/audit"
	"github.com/velixio/paymux/internal/ids"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/store"
)

// Senders finds the address an app's documents are emailed from.
type Senders struct {
	DB  *store.DB
	Box *secrets.Box
	// Default is the server's own mailer, and HasDefault whether it sends.
	Default    notify.Mailer
	HasDefault bool
	// AllowPrivate lets a sender's server be at a private address
	// (PAYMUX_ALLOW_PRIVATE_WEBHOOKS).
	AllowPrivate bool
	// New builds the mailer of a stored sender (nil: notify.NewSMTPMailer).
	New func(notify.SMTPConfig) notify.Mailer
}

// For implements invoice.Senders.
func (s *Senders) For(ctx context.Context, appID string) (notify.Mailer, bool, error) {
	var m store.MailSender
	err := s.DB.Read(ctx, func(q store.Querier) (err error) { m, err = store.AppMailSender(ctx, q, appID); return })
	if errors.Is(err, store.ErrNotFound) {
		return s.Default, s.HasDefault, nil
	}
	if err != nil {
		return nil, false, err
	}
	mailer, err := s.mailer(m)
	return mailer, err == nil, err
}

func (s *Senders) mailer(m store.MailSender) (notify.Mailer, error) {
	cfg := notify.SMTPConfig{Host: m.Host, Port: m.Port, Username: m.Username, From: m.From, PublicOnly: !s.AllowPrivate}
	if len(m.PasswordEnc) > 0 {
		pw, err := s.Box.Open(m.PasswordEnc, secrets.AADMailSender(m.ID))
		if err != nil {
			return nil, fmt.Errorf("the password of sender %s cannot be read: enter it again", m.From)
		}
		cfg.Password = string(pw)
	}
	if s.New != nil {
		return s.New(cfg), nil
	}
	return notify.NewSMTPMailer(cfg), nil
}

// SenderInput is a sender as entered. A blank password keeps the stored one.
type SenderInput struct {
	ID, From, Host, Username, Password string
	Port                               int
}

// SaveSender adds a sender (ID "") or changes one.
func (s *Service) SaveSender(ctx context.Context, actor audit.Actor, in SenderInput) (string, error) {
	in.From, in.Host, in.Username = strings.TrimSpace(in.From), strings.TrimSpace(in.Host), strings.TrimSpace(in.Username)
	if a, err := mail.ParseAddress(in.From); err != nil || strings.ContainsAny(in.From, "\r\n") || !strings.Contains(a.Address, "@") {
		return "", invalid("enter the address to send from, such as Accounts <accounts@example.com>")
	}
	if in.Host == "" || strings.ContainsAny(in.Host, " /:") {
		return "", invalid("enter the SMTP server's name, such as smtp.example.com")
	}
	if in.Port == 465 {
		return "", invalid("port 465 is not supported: use the server's STARTTLS port, usually 587")
	}
	if in.Port < 1 || in.Port > 65535 {
		return "", invalid("enter the SMTP port, usually 587")
	}
	m := store.MailSender{ID: in.ID, OrgID: store.DefaultOrgID, From: in.From, Host: in.Host, Port: in.Port, Username: in.Username}
	action := "mail_sender.update"
	if m.ID == "" {
		m.ID, action = ids.New("snr"), "mail_sender.create"
	}
	err := s.db.Write(ctx, func(tx store.Tx) error {
		m.PasswordEnc = nil
		if in.ID != "" {
			old, err := store.GetMailSender(ctx, tx, in.ID)
			if errors.Is(err, store.ErrNotFound) {
				return invalid("no such sender")
			}
			if err != nil {
				return err
			}
			// A stored password never goes to a server it was not entered for.
			if in.Password == "" && len(old.PasswordEnc) > 0 && (old.Host != m.Host || old.Port != m.Port || old.Username != m.Username) {
				return invalid("enter the password again: the server or user name changed")
			}
			m.PasswordEnc = old.PasswordEnc
		}
		if in.Password != "" {
			enc, err := s.senders.Box.Seal([]byte(in.Password), secrets.AADMailSender(m.ID))
			if err != nil {
				return err
			}
			m.PasswordEnc = enc
		}
		if m.Username != "" && len(m.PasswordEnc) == 0 {
			return invalid("enter the password of %s", m.Username)
		}
		if err := store.SaveMailSender(ctx, tx, m, s.now()); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: m.OrgID, Actor: actor, Action: action, Target: m.ID,
			After: map[string]any{"from": m.From, "host": m.Host, "port": m.Port, "username": m.Username, "password_changed": in.Password != ""}})
	})
	return m.ID, err
}

// SetAppSender picks an app's sender; "" returns it to the server's own.
func (s *Service) SetAppSender(ctx context.Context, actor audit.Actor, appID, senderID string) error {
	return s.db.Write(ctx, func(tx store.Tx) error {
		app, err := store.GetApp(ctx, tx, appID)
		if err != nil {
			return invalid("no such app")
		}
		if senderID != "" {
			if _, err := store.GetMailSender(ctx, tx, senderID); err != nil {
				return invalid("no such sender")
			}
		}
		if err := store.SetAppMailSender(ctx, tx, appID, senderID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrgID: app.OrgID, Actor: actor, Action: "app.mail_sender", Target: appID, After: map[string]string{"sender": senderID}})
	})
}

// TestSender sends a test message from a sender to one address.
func (s *Service) TestSender(ctx context.Context, senderID, to string) error {
	if _, err := mail.ParseAddress(to); err != nil {
		return invalid("enter the address to send the test to")
	}
	var m store.MailSender
	if err := s.db.Read(ctx, func(q store.Querier) (err error) { m, err = store.GetMailSender(ctx, q, senderID); return }); err != nil {
		return invalid("no such sender")
	}
	mailer, err := s.senders.mailer(m)
	if err != nil {
		return invalid("%v", err)
	}
	if err := mailer.Send(ctx, notify.Message{To: []string{to}, Subject: "Paymux test email",
		Text: "This is a test. Invoices of the apps that use this sender will come from this address.\n"}); err != nil {
		return invalid("the test was not sent: %v", err)
	}
	return nil
}

// HasDefaultSender reports whether apps without a sender can email at all.
func (s *Service) HasDefaultSender() bool { return s.senders.HasDefault }
