package mockprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/filimonovadm/donation-payments/internal/webhook"
)

// webhookAttempts is how many times one event is sent before giving up.
// With the delay doubling from 500 ms, the last try is about 1 min later.
const webhookAttempts = 8

// notify reports a new charge to WebhookURL in the background, like a real
// provider: the client's answer does not wait for it, a failed delivery is
// retried, and with WebhookDupRate the same event is sent twice.
func (s *Server) notify(key string, c Charge) {
	if s.cfg.WebhookURL == "" {
		return
	}
	ev := webhook.Event{
		// One event per charge, so every copy and retry has the same ID.
		ID:             "ev_" + strings.TrimPrefix(c.ID, "ch_"),
		Type:           webhook.TypeChargeSucceeded,
		IdempotencyKey: key,
		ChargeID:       c.ID,
	}
	if c.Status == StatusDeclined {
		ev.Type = webhook.TypeChargeDeclined
	}
	body, err := json.Marshal(ev)
	if err != nil {
		s.log.Error("webhook: marshal", "err", err)
		return
	}
	copies := 1
	if s.chance(s.cfg.WebhookDupRate) {
		copies = 2
	}
	for range copies {
		go s.deliver(ev.ID, body)
	}
}

// deliver sends one copy of an event until it gets a 2xx, or gives up.
func (s *Server) deliver(eventID string, body []byte) {
	log := s.log.With("event_id", eventID)
	time.Sleep(s.cfg.WebhookDelay)
	delay := s.webhookRetry
	for attempt := 1; attempt <= webhookAttempts; attempt++ {
		err := s.postWebhook(body)
		if err == nil {
			log.Info("webhook delivered", "attempt", attempt)
			return
		}
		log.Info("webhook failed, will retry", "attempt", attempt, "err", err)
		time.Sleep(delay)
		delay *= 2
	}
	log.Warn("webhook given up", "attempts", webhookAttempts)
}

func (s *Server) postWebhook(body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Signed on every attempt, so a retry carries a fresh time.
	req.Header.Set(webhook.Header, webhook.Sign(s.cfg.WebhookSecret, time.Now(), body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("answered %d", resp.StatusCode)
	}
	return nil
}
