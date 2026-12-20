package webhook

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	secret = []byte("test-secret")
	body   = []byte(`{"event_id":"ev_1","type":"charge.succeeded"}`)
	sentAt = time.Unix(1_800_000_000, 0)
)

func TestVerify(t *testing.T) {
	good := Sign(secret, sentAt, body)
	_, mac, _ := strings.Cut(good, ",")

	cases := []struct {
		name   string
		secret []byte
		header string
		body   []byte
		now    time.Time
		want   error
	}{
		{"valid", secret, good, body, sentAt.Add(time.Minute), nil},
		{"body changed", secret, good, []byte(`{"event_id":"ev_1","type":"charge.declined"}`), sentAt, ErrBadSignature},
		{"other secret", []byte("other"), good, body, sentAt, ErrBadSignature},
		{"empty secret", nil, Sign(nil, sentAt, body), body, sentAt, ErrBadSignature},
		// Moving the time to make an old request look fresh breaks the MAC.
		{"time changed", secret, "t=1800000600," + mac, body, sentAt.Add(10 * time.Minute), ErrBadSignature},
		{"too old: replayed later", secret, good, body, sentAt.Add(6 * time.Minute), ErrExpired},
		{"too far in the future", secret, good, body, sentAt.Add(-6 * time.Minute), ErrExpired},
		{"no header", secret, "", body, sentAt, ErrBadSignature},
		{"not hex", secret, "t=1800000000,v1=zz", body, sentAt, ErrBadSignature},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Verify(tc.secret, tc.header, tc.body, tc.now, 5*time.Minute)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}
