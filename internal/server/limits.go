package server

import (
	"context"
	"slices"
	"sync"
	"time"
)

const (
	maxFailedLogins = 5
	loginBlockTime  = 5 * time.Minute
	loginStaleAfter = 10 * time.Minute
)

// loginAttempts tracks failed tunnel logins per client IP and blocks after too many.
type loginAttempts struct {
	mu      sync.Mutex
	entries map[string]*loginAttempt
}

type loginAttempt struct {
	count    int
	release  time.Time // zero = not blocked
	lastSeen time.Time
}

func newLoginAttempts() *loginAttempts {
	return &loginAttempts{entries: map[string]*loginAttempt{}}
}

func (l *loginAttempts) blocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[ip]
	return ok && e.release.After(time.Now())
}

func (l *loginAttempts) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	e, ok := l.entries[ip]
	if !ok {
		e = &loginAttempt{}
		l.entries[ip] = e
	}
	e.count++
	e.lastSeen = now
	if e.count > maxFailedLogins {
		e.release = now.Add(loginBlockTime)
	}
}

func (l *loginAttempts) success(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, ip)
}

func (l *loginAttempts) cleanup(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ip, e := range l.entries {
		if e.release.After(now) {
			continue // never remove an active block
		}
		if !e.release.IsZero() || now.Sub(e.lastSeen) > loginStaleAfter {
			delete(l.entries, ip)
		}
	}
}

func (l *loginAttempts) cleanupLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			l.cleanup(now)
		}
	}
}

// connTracker remembers which tunnels each client key has opened.
type connTracker struct {
	mu    sync.Mutex
	byKey map[string][]string
}

func newConnTracker() *connTracker {
	return &connTracker{byKey: map[string][]string{}}
}

// active prunes tunnels that are gone and returns the live ones for key.
func (t *connTracker) active(key string, alive func(id string) bool) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := slices.DeleteFunc(t.byKey[key], func(id string) bool { return !alive(id) })
	if len(ids) == 0 {
		delete(t.byKey, key)
		return nil
	}
	t.byKey[key] = ids
	return slices.Clone(ids)
}

func (t *connTracker) add(key, id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byKey[key] = append(t.byKey[key], id)
}
