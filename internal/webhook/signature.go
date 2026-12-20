// Package webhook signs and verifies the provider's webhook requests.
//
// The header is "t=<unix seconds>,v1=<hex HMAC-SHA256>", where the HMAC is
// over "<t>.<body>" with a secret shared by the provider and us. Signing
// the time as well as the body lets the receiver refuse an old request
// replayed by someone who captured it.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Header is the HTTP header that carries the signature.
const Header = "Provider-Signature"

var (
	ErrBadSignature = errors.New("bad webhook signature")
	ErrExpired      = errors.New("webhook signature outside the allowed time window")
)

// Sign returns the header value for body sent at t.
func Sign(secret []byte, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac(secret, ts, body))
}

// Verify checks that header is a valid signature of body made with secret,
// no more than tolerance away from now.
func Verify(secret []byte, header string, body []byte, now time.Time, tolerance time.Duration) error {
	if len(secret) == 0 {
		return ErrBadSignature // an empty secret would let anyone sign
	}
	var ts, sig string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sig = v
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrBadSignature
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return ErrBadSignature
	}
	// hmac.Equal takes the same time whatever the bytes, so the answer
	// time does not tell an attacker how much of a forged MAC was right.
	if !hmac.Equal(got, mac(secret, ts, body)) {
		return ErrBadSignature
	}
	if age := now.Sub(time.Unix(sec, 0)); age > tolerance || age < -tolerance {
		return ErrExpired
	}
	return nil
}

func mac(secret []byte, ts string, body []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts))
	m.Write([]byte("."))
	m.Write(body)
	return m.Sum(nil)
}
