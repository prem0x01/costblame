package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters, following the OWASP minimum recommendation (19 MiB, 2
// iterations, 1 lane). Each hash costs that much memory while it runs, so the
// service bounds how many run at once.
const (
	argonTime    uint32 = 2
	argonMemory  uint32 = 19 * 1024 // KiB
	argonThreads uint8  = 1
	argonKeyLen  uint32 = 32
	argonSaltLen        = 16
)

// Password length limits. The maximum bounds the work an attacker can force.
const (
	MinPasswordLen = 12
	MaxPasswordLen = 128
)

// HashPassword returns a self-describing argon2id hash:
// $argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>.
func HashPassword(password string) (string, error) {
	if len(password) > MaxPasswordLen {
		return "", fmt.Errorf("password is longer than %d characters", MaxPasswordLen)
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generating salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword reports whether password matches encoded. needsRehash is true
// when the stored hash used weaker parameters than the current ones, so the
// caller can upgrade it after a successful login. A malformed hash never
// matches.
func VerifyPassword(encoded, password string) (ok, needsRehash bool) {
	if len(password) > MaxPasswordLen {
		return false, false
	}
	var version int
	var mem, iters uint32
	var threads uint8
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, false
	}
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, false
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &iters, &threads); err != nil {
		return false, false
	}
	// Refuse absurd parameters from a corrupted or hostile row instead of
	// allocating gigabytes.
	if mem == 0 || mem > 1<<20 || iters == 0 || iters > 10 || threads == 0 {
		return false, false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) == 0 {
		return false, false
	}
	got := argon2.IDKey([]byte(password), salt, iters, mem, threads, uint32(len(want)))
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return false, false
	}
	return true, mem < argonMemory || iters < argonTime
}

// dummyHash is verified against when a username does not exist, so that an
// unknown user costs the same time as a wrong password and the response does not
// reveal which usernames exist.
var dummyHash = func() string {
	h, err := HashPassword("costblame-dummy-password-for-timing")
	if err != nil {
		panic(err)
	}
	return h
}()

// ValidatePassword enforces the password policy for a new password.
func ValidatePassword(password, username string) error {
	switch {
	case len(password) < MinPasswordLen:
		return fmt.Errorf("password must be at least %d characters", MinPasswordLen)
	case len(password) > MaxPasswordLen:
		return fmt.Errorf("password must be at most %d characters", MaxPasswordLen)
	case strings.EqualFold(password, username):
		return errors.New("password must not be the same as the username")
	case strings.EqualFold(strings.TrimSpace(password), "") || allSameRune(password):
		return errors.New("password is too simple")
	case strings.Contains(strings.ToLower(password), "password") && len(password) < 16:
		return errors.New("password is too easy to guess")
	}
	return nil
}

func allSameRune(s string) bool {
	var first rune
	for i, r := range s {
		if i == 0 {
			first = r
			continue
		}
		if r != first {
			return false
		}
	}
	return true
}
