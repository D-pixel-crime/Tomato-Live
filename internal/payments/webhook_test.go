package payments

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestVerifySignature(t *testing.T) {
	secret := "test-webhook-secret-at-least-32-bytes"
	body := []byte(`{"id":"evt_123","type":"payment.succeeded","data":{"order_id":"11111111-1111-1111-1111-111111111111","amount":450}}`)
	now := time.Unix(1700000000, 0)

	validHeader := SignPayload(secret, now.Unix(), body)

	t.Run("valid signature succeeds", func(t *testing.T) {
		if err := VerifySignature(validHeader, secret, body, now, DefaultTimestampTolerance); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
	})

	t.Run("exact tolerance boundary succeeds", func(t *testing.T) {
		boundaryHeader := SignPayload(secret, now.Add(-DefaultTimestampTolerance).Unix(), body)
		if err := VerifySignature(boundaryHeader, secret, body, now, DefaultTimestampTolerance); err != nil {
			t.Fatalf("expected nil error at boundary, got %v", err)
		}
	})

	t.Run("stale past timestamp fails", func(t *testing.T) {
		staleHeader := SignPayload(secret, now.Add(-DefaultTimestampTolerance-time.Second).Unix(), body)
		err := VerifySignature(staleHeader, secret, body, now, DefaultTimestampTolerance)
		if !errors.Is(err, ErrStaleTimestamp) {
			t.Fatalf("expected ErrStaleTimestamp, got %v", err)
		}
	})

	t.Run("future timestamp outside tolerance fails", func(t *testing.T) {
		futureHeader := SignPayload(secret, now.Add(DefaultTimestampTolerance+time.Second).Unix(), body)
		err := VerifySignature(futureHeader, secret, body, now, DefaultTimestampTolerance)
		if !errors.Is(err, ErrStaleTimestamp) {
			t.Fatalf("expected ErrStaleTimestamp, got %v", err)
		}
	})

	t.Run("wrong secret fails", func(t *testing.T) {
		err := VerifySignature(validHeader, "different-webhook-secret-at-least-32-b", body, now, DefaultTimestampTolerance)
		if !errors.Is(err, ErrInvalidSignature) {
			t.Fatalf("expected ErrInvalidSignature, got %v", err)
		}
	})

	t.Run("tampered body fails", func(t *testing.T) {
		tampered := append([]byte(nil), body...)
		tampered[len(tampered)-2] = '1'
		err := VerifySignature(validHeader, secret, tampered, now, DefaultTimestampTolerance)
		if !errors.Is(err, ErrInvalidSignature) {
			t.Fatalf("expected ErrInvalidSignature, got %v", err)
		}
	})

	t.Run("malformed headers fail", func(t *testing.T) {
		headers := []string{
			"",
			"t=1700000000",
			"v1=" + strings.Repeat("a", 64),
			"t=abc,v1=" + strings.Repeat("a", 64),
			"t=+1700000000,v1=" + strings.Repeat("a", 64),
			"t=1700000000,v1=not-hex",
			"t=1700000000,v1=abcd",
			"t=1700000000,v1=" + strings.Repeat("a", 64) + ",extra=1",
			"t=1700000000,t=1700000001",
		}
		for _, hdr := range headers {
			err := VerifySignature(hdr, secret, body, now, DefaultTimestampTolerance)
			if !errors.Is(err, ErrInvalidSignature) {
				t.Fatalf("header %q: expected ErrInvalidSignature, got %v", hdr, err)
			}
		}
	})
}
