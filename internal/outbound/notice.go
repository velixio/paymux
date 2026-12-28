package outbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/velixio/paymux/internal/jobs"
	"github.com/velixio/paymux/internal/notify"
	"github.com/velixio/paymux/internal/secrets"
	"github.com/velixio/paymux/internal/store"
)

// JobNotice sends one operator notice to one notification channel, so that a
// retry of one channel never repeats the other.
const JobNotice = "notification.notice"

type noticePayload struct {
	OrgID   string `json:"org_id"`
	Mode    string `json:"mode"`
	Channel string `json:"channel"` // Email or Telegram
	ID      string `json:"id"`
	Subject string `json:"subject"`
	Text    string `json:"text"`
}

// noticeConfig is where a notice about the install goes: the live channels, or
// the test ones when live has none on.
func noticeConfig(ctx context.Context, q store.Queryer, orgID string) (store.NotificationConfig, []string, error) {
	for _, mode := range []string{"live", "test"} {
		cfg, err := store.GetNotificationConfig(ctx, q, orgID, mode)
		if err != nil {
			return cfg, nil, err
		}
		if ch := channelsOf(cfg); len(ch) > 0 {
			return cfg, ch, nil
		}
	}
	return store.NotificationConfig{}, nil, nil
}

func channelsOf(cfg store.NotificationConfig) []string {
	var out []string
	if cfg.TelegramEnabled {
		out = append(out, "Telegram")
	}
	if cfg.EmailEnabled {
		out = append(out, "Email")
	}
	return out
}

// NoticeChannels names the channels a notice would go to now.
func (s *Service) NoticeChannels(ctx context.Context, orgID string) (channels []string, err error) {
	err = s.db.Read(ctx, func(q store.Querier) error {
		_, channels, err = noticeConfig(ctx, q, orgID)
		return err
	})
	return channels, err
}

// EnqueueNotice queues text for every channel that is on. id names the notice:
// one that is still queued is not queued twice.
func (s *Service) EnqueueNotice(ctx context.Context, tx store.Tx, orgID, id, subject, text string) error {
	cfg, channels, err := noticeConfig(ctx, tx, orgID)
	if err != nil {
		return err
	}
	for _, ch := range channels {
		if err := s.q.Enqueue(ctx, tx, jobs.Job{Kind: JobNotice, RunAt: s.now(), DedupeKey: JobNotice + ":" + orgID + ":" + ch + ":" + id,
			Payload: noticePayload{OrgID: orgID, Mode: cfg.Mode, Channel: ch, ID: id, Subject: subject, Text: text}}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) handleNotice(ctx context.Context, raw json.RawMessage) error {
	var p noticePayload
	if json.Unmarshal(raw, &p) != nil || p.OrgID == "" || p.Text == "" {
		return jobs.Permanent(errors.New("bad notice payload"))
	}
	var cfg store.NotificationConfig
	if err := s.db.Read(ctx, func(q store.Querier) (err error) {
		cfg, err = store.GetNotificationConfig(ctx, q, p.OrgID, p.Mode)
		return err
	}); err != nil {
		return err
	}
	switch {
	case p.Channel == "Email" && cfg.EmailEnabled:
		return s.mailer.Send(ctx, notify.Message{To: []string{cfg.Email}, Subject: "[Paymux] " + p.Subject, Text: p.Text + "\n"})
	case p.Channel == "Telegram" && cfg.TelegramEnabled:
		token, err := s.box.Open(cfg.TelegramTokenEnc, secrets.AADNotificationTelegram(p.OrgID, p.Mode))
		if err != nil {
			return jobs.Permanent(err)
		}
		status, response, err := s.telegramCall(ctx, string(token), "sendMessage", map[string]any{"chat_id": cfg.TelegramChatID, "text": "⚠️ " + p.Subject + "\n" + p.Text})
		if err != nil {
			return err
		}
		if status/100 != 2 {
			return fmt.Errorf("telegram http %d", status)
		}
		var sent struct {
			Result struct {
				MessageID int64 `json:"message_id"`
			} `json:"result"`
		}
		if cfg.TelegramDeleteAfterHours == 0 || json.Unmarshal(response, &sent) != nil || sent.Result.MessageID == 0 {
			return nil
		}
		ev := store.EventRow{ID: fmt.Sprintf("notice:%s:%s:%s:%d", p.OrgID, p.Mode, cfg.TelegramChatID, sent.Result.MessageID), OrgID: p.OrgID, Mode: p.Mode}
		if err := s.scheduleTelegramDelete(ctx, ev, cfg, sent.Result.MessageID, ""); err != nil {
			s.log.Warn("telegram notice will not be deleted automatically", "err", err) // it is out: a retry would repeat it
		}
	}
	return nil // the channel was turned off since
}
