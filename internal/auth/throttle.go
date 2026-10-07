package auth

import (
	"sync"
	"time"
)

// Throttle limits repeated failures per key (for example "user:alice|ip:1.2.3.4"
// or "ip:1.2.3.4"). After maxFailures within window the key is locked for
// lockout. It is safe for concurrent use and its memory is bounded: when it
// holds maxEntries keys, expired entries are dropped, then the oldest.
type Throttle struct {
	mu          sync.Mutex
	entries     map[string]*throttleEntry
	maxFailures int
	window      time.Duration
	lockout     time.Duration
	maxEntries  int
	now         func() time.Time
}

type throttleEntry struct {
	failures    int
	first       time.Time
	lockedUntil time.Time
}

// NewThrottle creates a throttle.
func NewThrottle(maxFailures int, window, lockout time.Duration, maxEntries int) *Throttle {
	return &Throttle{
		entries: make(map[string]*throttleEntry), maxFailures: maxFailures, window: window,
		lockout: lockout, maxEntries: maxEntries, now: time.Now,
	}
}

// Check reports whether key may attempt now, and if not for how much longer it
// is locked.
func (t *Throttle) Check(key string) (ok bool, retryAfter time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[key]
	if e == nil {
		return true, 0
	}
	if now := t.now(); now.Before(e.lockedUntil) {
		return false, e.lockedUntil.Sub(now)
	}
	return true, 0
}

// Fail records a failed attempt and reports whether the key is now locked.
func (t *Throttle) Fail(key string) (locked bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	e := t.entries[key]
	if e == nil {
		t.makeRoom(now)
		e = &throttleEntry{first: now}
		t.entries[key] = e
	}
	if now.Sub(e.first) > t.window && now.After(e.lockedUntil) {
		e.failures, e.first = 0, now // the window passed: start over
	}
	e.failures++
	if e.failures >= t.maxFailures {
		e.lockedUntil = now.Add(t.lockout)
		e.failures = 0
		e.first = now
		return true
	}
	return false
}

// Reset forgets key (after a successful login).
func (t *Throttle) Reset(key string) {
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

// Len is the number of tracked keys.
func (t *Throttle) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

// makeRoom keeps the map bounded, so a flood of distinct usernames or addresses
// cannot grow it without limit. Callers hold t.mu.
func (t *Throttle) makeRoom(now time.Time) {
	if len(t.entries) < t.maxEntries {
		return
	}
	for k, e := range t.entries {
		if now.After(e.lockedUntil) && now.Sub(e.first) > t.window {
			delete(t.entries, k)
		}
	}
	for len(t.entries) >= t.maxEntries { // still full: drop the oldest
		var oldestKey string
		var oldest time.Time
		for k, e := range t.entries {
			if oldestKey == "" || e.first.Before(oldest) {
				oldestKey, oldest = k, e.first
			}
		}
		delete(t.entries, oldestKey)
	}
}
