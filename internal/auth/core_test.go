package auth

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
)

func TestHashAndVerify(t *testing.T) {
	h, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Errorf("unexpected format %q", h)
	}
	if ok, rehash := VerifyPassword(h, "correct horse battery staple"); !ok || rehash {
		t.Errorf("correct password: ok=%v rehash=%v", ok, rehash)
	}
	if ok, _ := VerifyPassword(h, "correct horse battery stapl"); ok {
		t.Error("a wrong password verified")
	}
	h2, _ := HashPassword("correct horse battery staple")
	if h == h2 {
		t.Error("two hashes of one password are identical: the salt is not random")
	}
}

func TestVerifyRejectsMalformedAndHostileHashes(t *testing.T) {
	for name, enc := range map[string]string{
		"empty":            "",
		"not argon":        "$2a$10$abcdefghijklmnopqrstuuabcdefghijklmnopqrstuvwxyz0123",
		"truncated":        "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA",
		"bad version":      "$argon2id$v=18$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g",
		"memory bomb":      "$argon2id$v=19$m=4000000,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g",
		"zero iterations":  "$argon2id$v=19$m=19456,t=0,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g",
		"bad base64 salt":  "$argon2id$v=19$m=19456,t=2,p=1$***$aGFzaA",
		"empty hash bytes": "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$",
	} {
		if ok, _ := VerifyPassword(enc, "anything at all here"); ok {
			t.Errorf("%s: a malformed hash verified", name)
		}
	}
}

func TestVerifyFlagsWeakerParametersForRehash(t *testing.T) {
	// A hash made with fewer iterations than today's: still valid, but upgradeable.
	weak := hashWith(t, "a long enough password", 1, 19456)
	if ok, rehash := VerifyPassword(weak, "a long enough password"); !ok || !rehash {
		t.Errorf("weaker params: ok=%v rehash=%v, want true/true", ok, rehash)
	}
}

func TestPasswordLengthCapBoundsWork(t *testing.T) {
	long := strings.Repeat("x", MaxPasswordLen+1)
	if _, err := HashPassword(long); err == nil {
		t.Error("an over-long password was hashed")
	}
	h, _ := HashPassword("a long enough password")
	if ok, _ := VerifyPassword(h, long); ok {
		t.Error("an over-long password verified (and cost an argon2 run)")
	}
}

func TestValidatePassword(t *testing.T) {
	for pw, ok := range map[string]bool{
		"correct horse battery":               true,
		"short":                               false,
		"elevenchars":                         false,
		strings.Repeat("a", 20):               false, // one repeated character
		"alice-the-admin-1":                   true,
		"Password1234":                        false, // contains "password" and is short
		"my password is quite long":           true,
		strings.Repeat("x", MaxPasswordLen+1): false,
	} {
		err := ValidatePassword(pw, "bob")
		if (err == nil) != ok {
			t.Errorf("ValidatePassword(%q) = %v, want ok=%v", pw, err, ok)
		}
	}
	if ValidatePassword("Alice.Smith.Admin", "alice.smith.admin") == nil {
		t.Error("a password equal to the username (ignoring case) must be rejected")
	}
}

func TestNormalizeUsername(t *testing.T) {
	for in, ok := range map[string]bool{
		"alice": true, "  bob.smith  ": true, "a.b@example.com": true, "x_y-z+1": true,
		"ab": false, "": false, ".alice": false, "has space": false, "semi;colon": false, strings.Repeat("a", 65): false,
	} {
		if _, err := NormalizeUsername(in); (err == nil) != ok {
			t.Errorf("NormalizeUsername(%q) = %v, want ok=%v", in, err, ok)
		}
	}
}

func TestTokens(t *testing.T) {
	tok, hash, err := NewToken()
	if err != nil || len(tok) < 40 || HashToken(tok) != hash {
		t.Fatalf("token=%q hash=%q err=%v", tok, hash, err)
	}
	if tok2, _, _ := NewToken(); tok2 == tok {
		t.Error("tokens repeat")
	}
	if hash == tok || strings.Contains(hash, tok) {
		t.Error("the stored hash must not reveal the token")
	}
	if !ConstantTimeEqual("same", "same") || ConstantTimeEqual("same", "other") || ConstantTimeEqual("a", "") {
		t.Error("ConstantTimeEqual wrong")
	}
}

func TestThrottle_LocksAfterRepeatedFailuresAndExpires(t *testing.T) {
	now := time.Now()
	th := NewThrottle(3, time.Minute, 10*time.Minute, 100)
	th.now = func() time.Time { return now }

	for i := 0; i < 2; i++ {
		if th.Fail("k") {
			t.Fatalf("locked after %d failures", i+1)
		}
	}
	if ok, _ := th.Check("k"); !ok {
		t.Fatal("blocked before the limit")
	}
	if !th.Fail("k") {
		t.Fatal("the third failure should lock the key")
	}
	ok, retry := th.Check("k")
	if ok || retry <= 9*time.Minute || retry > 10*time.Minute {
		t.Errorf("Check = %v, %v; want locked for about 10 minutes", ok, retry)
	}
	if ok, _ := th.Check("other"); !ok {
		t.Error("an unrelated key was locked")
	}

	now = now.Add(11 * time.Minute)
	if ok, _ := th.Check("k"); !ok {
		t.Error("still locked after the lockout elapsed")
	}
}

func TestThrottle_WindowResetsSlowFailures(t *testing.T) {
	now := time.Now()
	th := NewThrottle(3, time.Minute, time.Hour, 100)
	th.now = func() time.Time { return now }
	th.Fail("k")
	th.Fail("k")
	now = now.Add(2 * time.Minute) // the window passed: earlier failures are forgotten
	if th.Fail("k") {
		t.Error("failures spread over more than the window must not add up to a lock")
	}
}

func TestThrottle_ResetForgetsAndMemoryIsBounded(t *testing.T) {
	th := NewThrottle(2, time.Minute, time.Hour, 50)
	th.Fail("a")
	th.Fail("a")
	th.Reset("a")
	if ok, _ := th.Check("a"); !ok {
		t.Error("Reset should clear the lock")
	}
	for i := 0; i < 5000; i++ { // a flood of distinct usernames
		th.Fail("user-" + string(rune('a'+i%26)) + strings.Repeat("x", i%7) + time.Duration(i).String())
	}
	if th.Len() > 50 {
		t.Errorf("throttle holds %d keys, want at most 50", th.Len())
	}
}

// hashWith builds an argon2id hash with explicit parameters, standing in for a
// hash created by an older version of the code.
func hashWith(t *testing.T, password string, iters, memKiB uint32) string {
	t.Helper()
	salt := []byte("0123456789abcdef")
	key := argon2.IDKey([]byte(password), salt, iters, memKiB, 1, 32)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=1$%s$%s", argon2.Version, memKiB, iters,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}
