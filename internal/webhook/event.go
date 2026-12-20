package webhook

// Event is the JSON body of a webhook request: the provider reports the
// result of the charge made under IdempotencyKey. It retries until it gets
// a 2xx, so the same event (same ID) can arrive more than once.
type Event struct {
	ID             string `json:"event_id"`
	Type           string `json:"type"`
	IdempotencyKey string `json:"idempotency_key"`
	ChargeID       string `json:"charge_id"`
}

const (
	TypeChargeSucceeded = "charge.succeeded"
	TypeChargeDeclined  = "charge.declined"
)
