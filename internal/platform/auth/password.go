package auth

import (
	"fmt"
	"sync"

	"golang.org/x/crypto/bcrypt"
)

const (
	// MinPasswordLength is enforced by request validation.
	MinPasswordLength = 8
	// MaxPasswordLength is bcrypt's hard input limit in bytes.
	MaxPasswordLength = 72
)

// HashPassword hashes a password with bcrypt at the configured cost.
func HashPassword(password string, cost int) (string, error) {
	if len(password) > MaxPasswordLength {
		return "", fmt.Errorf("password exceeds %d bytes", MaxPasswordLength)
	}
	if cost < bcrypt.MinCost || cost > bcrypt.MaxCost {
		return "", fmt.Errorf("bcrypt cost %d out of range", cost)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), cost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(hash), nil
}

// VerifyPassword compares a plaintext password with a stored bcrypt hash in
// constant time (bcrypt.CompareHashAndPassword).
func VerifyPassword(hash, password string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

var (
	dummyOnce sync.Once
	dummyHash []byte
)

// VerifyDummy burns roughly the same CPU time as a real password check so that
// "user not found" and "wrong password" are not trivially distinguishable by
// timing. The result is always ignored.
func VerifyDummy(password string) {
	dummyOnce.Do(func() {
		h, err := bcrypt.GenerateFromPassword([]byte("dummy-password-for-timing"), bcrypt.DefaultCost)
		if err == nil {
			dummyHash = h
		}
	})
	_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
}
