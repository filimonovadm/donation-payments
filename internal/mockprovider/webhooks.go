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

// Doubling from 500 ms, the last try is about 1 min later.
const webhookAttempts = 8

// notify sends the event in the background, with retries and duplicates.
func (s *Server) notify(key string, c Charge) {
	if s.cfg.WebhookURL == "" {
		return
	}
	ev := webhook.Event{
		// Every copy and retry has the same ID.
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
	// Signed per attempt: a retry carries a fresh time.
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
