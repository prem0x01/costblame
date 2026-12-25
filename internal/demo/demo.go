// Package demo is the sample workspace behind the UI's Demo section.
//
// It has its own in-memory database, so sample spend and deploys can never mix
// with, or be mistaken for, what costblame read from a real account: nothing
// here can reach the real database, the JSON API, the audit log or an alert.
package demo

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	sqlitestore "github.com/prem0x01/costblame/internal/store/sqlite"
)

// maxAge is how long a seeded demo is shown before it is rebuilt, which keeps
// "yesterday" in the sample data meaning yesterday.
const maxAge = 12 * time.Hour

// Space is the demo workspace. It is built the first time someone opens the
// demo, so an install where nobody does pays nothing for it.
//
// The embedded store may only be used inside a handler wrapped by Handler, which
// keeps it from being replaced mid-request.
type Space struct {
	*sqlitestore.Store

	mu     sync.RWMutex
	seeded time.Time
	now    func() time.Time
}

// New returns an empty Space; nothing is seeded until it is used.
func New() *Space { return &Space{now: time.Now} }

func (s *Space) fresh() bool {
	return s.Store != nil && s.now().Sub(s.seeded) < maxAge
}

// Reset throws away the demo, including any reviews made in it, and builds a new one.
func (s *Space) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.build()
}

// build seeds a new store and swaps it in. The caller holds the write lock.
func (s *Space) build() error {
	// Not the request's context: a visitor who closes the tab must not leave a
	// half-seeded demo for the next one.
	ctx := context.Background()
	store, err := sqlitestore.New(":memory:")
	if err != nil {
		return fmt.Errorf("opening the demo database: %w", err)
	}
	now := s.now().UTC()
	// The real engine logs what it finds, so say whose spikes these are.
	slog.Info("demo: building sample data; spikes logged until \"demo: ready\" are not real")
	defer slog.Info("demo: ready")
	if err = store.Migrate(ctx); err == nil {
		err = seed(ctx, store, now)
	}
	if err != nil {
		store.Close()
		return fmt.Errorf("seeding the demo: %w", err)
	}
	if s.Store != nil {
		s.Store.Close()
	}
	s.Store, s.seeded = store, now
	return nil
}

// Handler serves next with the demo ready and pinned for the whole request.
func (s *Space) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.acquire(); err != nil {
			slog.Error("demo", "err", err)
			http.Error(w, "the demo could not be started", http.StatusInternalServerError)
			return
		}
		defer s.mu.RUnlock()
		next.ServeHTTP(w, r)
	})
}

// acquire returns holding the read lock on a fresh demo.
func (s *Space) acquire() error {
	for {
		s.mu.RLock()
		if s.fresh() {
			return nil
		}
		s.mu.RUnlock()

		s.mu.Lock()
		if !s.fresh() { // someone else may have built it while we waited
			if err := s.build(); err != nil {
				s.mu.Unlock()
				return err
			}
		}
		s.mu.Unlock()
	}
}
