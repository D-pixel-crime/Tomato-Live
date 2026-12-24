package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const testSecret = "test-secret-key-that-is-at-least-32-bytes"

func TestTokenGenerateAndParse(t *testing.T) {
	tm, err := NewTokenManager(testSecret, time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}

	roles := []Role{RoleCustomer, RoleRestaurant, RoleRider, RoleAdmin}
	for _, role := range roles {
		uid := uuid.New()
		tok, err := tm.Generate(uid, role)
		if err != nil {
			t.Fatalf("Generate(%s): %v", role, err)
		}

		claims, err := tm.Parse(tok)
		if err != nil {
			t.Fatalf("Parse(%s): %v", role, err)
		}
		if claims.Subject != uid.String() {
			t.Fatalf("expected subject %s, got %s", uid, claims.Subject)
		}
		if claims.Role != role {
			t.Fatalf("expected role %s, got %s", role, claims.Role)
		}
		if claims.ExpiresAt == nil || !claims.ExpiresAt.After(time.Now()) {
			t.Fatalf("expected future expiry")
		}
	}
}

func TestTokenValidationFailures(t *testing.T) {
	tm, err := NewTokenManager(testSecret, time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	otherTM, err := NewTokenManager("other-secret-key-that-is-at-least-32-bytes", time.Hour)
	if err != nil {
		t.Fatalf("NewTokenManager(other): %v", err)
	}

	uid := uuid.New()
	validToken, err := tm.Generate(uid, RoleRider)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	t.Run("wrong signing secret", func(t *testing.T) {
		if _, err := otherTM.Parse(validToken); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken, got %v", err)
		}
	})

	t.Run("expired token", func(t *testing.T) {
		expired := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
			Role: RoleCustomer,
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   uid.String(),
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			},
		})
		signed, err := expired.SignedString([]byte(testSecret))
		if err != nil {
			t.Fatalf("SignedString: %v", err)
		}
		if _, err := tm.Parse(signed); !errors.Is(err, ErrExpiredToken) {
			t.Fatalf("expected ErrExpiredToken, got %v", err)
		}
	})

	t.Run("missing expiry", func(t *testing.T) {
		noExp := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
			Role: RoleCustomer,
			RegisteredClaims: jwt.RegisteredClaims{
				Subject: uid.String(),
			},
		})
		signed, err := noExp.SignedString([]byte(testSecret))
		if err != nil {
			t.Fatalf("SignedString: %v", err)
		}
		if _, err := tm.Parse(signed); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken, got %v", err)
		}
	})

	t.Run("unexpected signing algorithm", func(t *testing.T) {
		wrongAlg := jwt.NewWithClaims(jwt.SigningMethodHS384, Claims{
			Role: RoleAdmin,
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   uid.String(),
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			},
		})
		signed, err := wrongAlg.SignedString([]byte(testSecret))
		if err != nil {
			t.Fatalf("SignedString: %v", err)
		}
		if _, err := tm.Parse(signed); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken, got %v", err)
		}
	})

	t.Run("invalid role claim", func(t *testing.T) {
		badRole := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
			Role: Role("superadmin"),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   uid.String(),
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			},
		})
		signed, err := badRole.SignedString([]byte(testSecret))
		if err != nil {
			t.Fatalf("SignedString: %v", err)
		}
		if _, err := tm.Parse(signed); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken, got %v", err)
		}
	})

	t.Run("non-uuid subject", func(t *testing.T) {
		badSub := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
			Role: RoleRider,
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   "not-a-uuid",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			},
		})
		signed, err := badSub.SignedString([]byte(testSecret))
		if err != nil {
			t.Fatalf("SignedString: %v", err)
		}
		if _, err := tm.Parse(signed); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("expected ErrInvalidToken, got %v", err)
		}
	})
}

func TestNewTokenManagerValidation(t *testing.T) {
	if _, err := NewTokenManager("short", time.Hour); err == nil {
		t.Fatalf("expected error for short secret")
	}
	if _, err := NewTokenManager(testSecret, 0); err == nil {
		t.Fatalf("expected error for zero ttl")
	}
}
