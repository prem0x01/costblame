package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Argon2 uses tens of MiB per hash, so the number running at once is bounded;
// a caller waiting for a slot gives up with its context instead of piling on.
func TestHashSlotsAreBounded(t *testing.T) {
	s := NewService(nil, Config{MaxHashes: 1})
	s.hashSem <- struct{}{} // the only slot is taken

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := s.hash(ctx, "a long enough password")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context deadline", err)
	}
	if time.Since(start) > time.Second {
		t.Error("waiting for a hash slot did not honour the context")
	}

	<-s.hashSem // free the slot
	if _, err := s.hash(context.Background(), "a long enough password"); err != nil {
		t.Errorf("hashing with a free slot: %v", err)
	}
}
