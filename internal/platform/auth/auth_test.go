package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
)

func TestTokenIssueAndVerify(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef"
	m := NewTokenManager(secret, "issuer-a", "aud-a", 15*time.Minute)
	uid := uuid.New()
	roles := []string{"user", "admin"}

	token, expires, err := m.Issue(uid, roles)
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}
	if !expires.After(time.Now().Add(14 * time.Minute)) {
		t.Errorf("expires = %v, want ~15m from now", expires)
	}

	p, err := m.Verify(token)
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if p.UserID != uid {
		t.Errorf("UserID = %v, want %v", p.UserID, uid)
	}
	if strings.Join(p.Roles, ",") != "user,admin" {
		t.Errorf("Roles = %v", p.Roles)
	}

	// Mutating the role payload must invalidate the signature.
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("unexpected token format")
	}
	tampered := parts[0] + "." + parts[1] + "x." + parts[2]
	if _, err := m.Verify(tampered); err == nil {
		t.Error("Verify(tampered) succeeded, want error")
	}
}

func TestTokenVerifyRejects(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef"
	uid := uuid.New()
	good := NewTokenManager(secret, "issuer-a", "aud-a", 15*time.Minute)

	cases := []struct {
		name    string
		token   func(t *testing.T) string
		checker *TokenManager
	}{
		{
			name: "wrong secret",
			token: func(t *testing.T) string {
				tok, _, _ := NewTokenManager("another-secret-another-secret-xx", "issuer-a", "aud-a", 15*time.Minute).Issue(uid, nil)
				return tok
			},
			checker: good,
		},
		{
			name: "wrong issuer",
			token: func(t *testing.T) string {
				tok, _, _ := NewTokenManager(secret, "issuer-b", "aud-a", 15*time.Minute).Issue(uid, nil)
				return tok
			},
			checker: good,
		},
		{
			name: "wrong audience",
			token: func(t *testing.T) string {
				tok, _, _ := NewTokenManager(secret, "issuer-a", "aud-b", 15*time.Minute).Issue(uid, nil)
				return tok
			},
			checker: good,
		},
		{
			name: "expired",
			token: func(t *testing.T) string {
				base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
				old := NewTokenManager(secret, "issuer-a", "aud-a", 15*time.Minute).WithClock(func() time.Time { return base })
				tok, _, _ := old.Issue(uid, nil)
				return tok
			},
			checker: good.WithClock(func() time.Time { return time.Date(2026, 1, 1, 12, 16, 0, 0, time.UTC) }),
		},
		{
			name: "unsigned alg none",
			token: func(t *testing.T) string {
				claims := Claims{RegisteredClaims: jwt.RegisteredClaims{
					Issuer: "issuer-a", Subject: uid.String(), Audience: jwt.ClaimStrings{"aud-a"},
					ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
				}}
				tok, err := jwt.NewWithClaims(jwt.SigningMethodNone, claims).SignedString(jwt.UnsafeAllowNoneSignatureType)
				if err != nil {
					t.Fatalf("sign none: %v", err)
				}
				return tok
			},
			checker: good,
		},
		{
			name:    "garbage",
			token:   func(t *testing.T) string { return "not-a-jwt" },
			checker: good,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.checker.Verify(tc.token(t))
			if err == nil {
				t.Fatal("Verify() succeeded, want error")
			}
			var appErr *apperr.Error
			if !errors.As(err, &appErr) || appErr.Code != "unauthorized" || appErr.Status != 401 {
				t.Errorf("Verify() error = %v, want a 401 unauthorized app error", err)
			}
		})
	}
}

func TestPasswordHashing(t *testing.T) {
	hash, err := HashPassword("correct horse battery", 4)
	if err != nil {
		t.Fatalf("HashPassword() error = %v", err)
	}
	if strings.Contains(hash, "correct horse") || !strings.HasPrefix(hash, "$2") {
		t.Errorf("hash does not look like bcrypt: %q", hash)
	}
	if !VerifyPassword(hash, "correct horse battery") {
		t.Error("VerifyPassword() = false for the right password")
	}
	if VerifyPassword(hash, "wrong password") {
		t.Error("VerifyPassword() = true for a wrong password")
	}
	if _, err := HashPassword(strings.Repeat("a", 73), 4); err == nil {
		t.Error("HashPassword() accepted a password longer than 72 bytes")
	}
	if _, err := HashPassword("valid-password", 3); err == nil {
		t.Error("HashPassword() accepted a cost below bcrypt.MinCost")
	}
	// Must not panic and must not be verifiable against a real hash.
	VerifyDummy("anything")
}

func TestRefreshToken(t *testing.T) {
	raw, hash, err := NewRefreshToken()
	if err != nil {
		t.Fatalf("NewRefreshToken() error = %v", err)
	}
	if len(raw) < 40 {
		t.Errorf("raw token too short: %d chars", len(raw))
	}
	if hash != HashToken(raw) {
		t.Error("returned hash does not match HashToken(raw)")
	}
	if strings.Contains(hash, raw) {
		t.Error("hash must not contain the raw token")
	}
	raw2, _, _ := NewRefreshToken()
	if raw == raw2 {
		t.Error("two generated refresh tokens are identical")
	}
}
