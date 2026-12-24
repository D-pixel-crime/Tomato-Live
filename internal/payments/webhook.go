package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const DefaultTimestampTolerance = 5 * time.Minute

var (
	ErrInvalidSignature = errors.New("invalid webhook signature")
	ErrStaleTimestamp   = errors.New("webhook timestamp outside allowed tolerance")
)

func SignPayload(secret string, timestamp int64, body []byte) string {
	tStr := strconv.FormatInt(timestamp, 10)
	sig := computeHMAC(secret, tStr, body)
	return fmt.Sprintf("t=%s,v1=%s", tStr, hex.EncodeToString(sig))
}

func VerifySignature(header, secret string, body []byte, now time.Time, tolerance time.Duration) error {
	if secret == "" || header == "" {
		return ErrInvalidSignature
	}
	if tolerance <= 0 {
		tolerance = DefaultTimestampTolerance
	}

	tStr, v1Str, err := parseSignatureHeader(header)
	if err != nil {
		return ErrInvalidSignature
	}

	ts, err := strconv.ParseInt(tStr, 10, 64)
	if err != nil || ts <= 0 || strconv.FormatInt(ts, 10) != tStr {
		return ErrInvalidSignature
	}

	if len(v1Str) != sha256.Size*2 {
		return ErrInvalidSignature
	}
	providedSig, err := hex.DecodeString(v1Str)
	if err != nil || len(providedSig) != sha256.Size {
		return ErrInvalidSignature
	}

	expectedSig := computeHMAC(secret, tStr, body)
	if !hmac.Equal(expectedSig, providedSig) {
		return ErrInvalidSignature
	}

	maxSkew := int64(tolerance.Seconds())
	delta := now.Unix() - ts
	if delta > maxSkew || delta < -maxSkew {
		return ErrStaleTimestamp
	}
	return nil
}

func parseSignatureHeader(header string) (string, string, error) {
	parts := strings.Split(header, ",")
	if len(parts) != 2 {
		return "", "", ErrInvalidSignature
	}

	var tStr, v1Str string
	var hasT, hasV1 bool
	for _, part := range parts {
		key, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || val == "" {
			return "", "", ErrInvalidSignature
		}
		switch key {
		case "t":
			if hasT {
				return "", "", ErrInvalidSignature
			}
			tStr = val
			hasT = true
		case "v1":
			if hasV1 {
				return "", "", ErrInvalidSignature
			}
			v1Str = val
			hasV1 = true
		default:
			return "", "", ErrInvalidSignature
		}
	}

	if !hasT || !hasV1 {
		return "", "", ErrInvalidSignature
	}
	return tStr, v1Str, nil
}

func computeHMAC(secret, timestamp string, body []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return mac.Sum(nil)
}
