package auth

import (
	"fmt"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

// Password policy. bcrypt only uses the first 72 bytes of its input, so longer
// passwords are rejected rather than silently truncated (two passwords that
// share a 72-byte prefix would otherwise be interchangeable).
const (
	MinPasswordLen   = 12
	maxPasswordBytes = 72
	// DefaultBcryptCost is about 250ms per hash on current hardware: cheap
	// for one login, expensive for an attacker trying billions of guesses.
	DefaultBcryptCost = 12
)

// ValidatePassword checks the password policy. It returns a client-safe
// message, or "" if the password is acceptable.
func ValidatePassword(pw string) string {
	switch {
	case utf8.RuneCountInString(pw) < MinPasswordLen:
		return fmt.Sprintf("must be at least %d characters", MinPasswordLen)
	case len(pw) > maxPasswordBytes:
		return fmt.Sprintf("must be at most %d bytes", maxPasswordBytes)
	}
	return ""
}

func hashPassword(pw string, cost int) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), cost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(h), nil
}

func checkPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}
