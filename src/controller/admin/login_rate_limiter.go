package admin

import (
	"strings"
	"sync"
	"time"
)

const (
	// DefaultLoginRateLimitMaxFailures is the maximum number of failed login
	// attempts allowed per IP or per account within DefaultLoginRateLimitWindow
	// before subsequent attempts are rejected with HTTP 429.
	DefaultLoginRateLimitMaxFailures = 10
	// DefaultLoginRateLimitWindow is the sliding window duration for tracking
	// failed admin login attempts.
	DefaultLoginRateLimitWindow = 15 * time.Minute

	defaultLoginRateLimitCleanupInterval = 1 * time.Minute
	defaultLoginRateLimitMaxEntries      = 10000
)

type loginRateLimiter struct {
	mu              sync.Mutex
	maxFailures     int
	window          time.Duration
	cleanupInterval time.Duration
	maxEntries      int
	now             func() time.Time
	lastCleanup     time.Time
	ipFailures      map[string][]time.Time
	userFailures    map[string][]time.Time
}

func newDefaultLoginRateLimiter() *loginRateLimiter {
	return newLoginRateLimiter(
		DefaultLoginRateLimitMaxFailures,
		DefaultLoginRateLimitWindow,
		defaultLoginRateLimitCleanupInterval,
		defaultLoginRateLimitMaxEntries,
		time.Now,
	)
}

func newLoginRateLimiter(
	maxFailures int,
	window time.Duration,
	cleanupInterval time.Duration,
	maxEntries int,
	now func() time.Time,
) *loginRateLimiter {
	if maxFailures <= 0 {
		maxFailures = DefaultLoginRateLimitMaxFailures
	}
	if window <= 0 {
		window = DefaultLoginRateLimitWindow
	}
	if cleanupInterval <= 0 {
		cleanupInterval = defaultLoginRateLimitCleanupInterval
	}
	if maxEntries <= 0 {
		maxEntries = defaultLoginRateLimitMaxEntries
	}
	if now == nil {
		now = time.Now
	}
	return &loginRateLimiter{
		maxFailures:     maxFailures,
		window:          window,
		cleanupInterval: cleanupInterval,
		maxEntries:      maxEntries,
		now:             now,
		ipFailures:      make(map[string][]time.Time),
		userFailures:    make(map[string][]time.Time),
	}
}

func normalizeLoginIP(ip string) string {
	return strings.TrimSpace(ip)
}

func normalizeLoginUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

// IsLimited reports whether either the source IP or normalized username has
// reached the failed-attempt threshold within the active sliding window.
func (l *loginRateLimiter) IsLimited(ip, username string) bool {
	normIP := normalizeLoginIP(ip)
	normUser := normalizeLoginUsername(username)

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.maybeCleanupLocked(now)

	if normIP != "" && l.isKeyLimitedLocked(l.ipFailures, normIP, now) {
		return true
	}
	if normUser != "" && l.isKeyLimitedLocked(l.userFailures, normUser, now) {
		return true
	}
	return false
}

// RecordFailure records a failed login attempt against both the source IP and
// normalized username dimensions.
func (l *loginRateLimiter) RecordFailure(ip, username string) {
	normIP := normalizeLoginIP(ip)
	normUser := normalizeLoginUsername(username)

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.maybeCleanupLocked(now)

	if normIP != "" {
		l.recordKeyFailureLocked(l.ipFailures, normIP, now)
	}
	if normUser != "" {
		l.recordKeyFailureLocked(l.userFailures, normUser, now)
	}
}

// Reset clears failure counters for the given source IP and normalized
// username after a successful login.
func (l *loginRateLimiter) Reset(ip, username string) {
	normIP := normalizeLoginIP(ip)
	normUser := normalizeLoginUsername(username)

	l.mu.Lock()
	defer l.mu.Unlock()

	if normIP != "" {
		delete(l.ipFailures, normIP)
	}
	if normUser != "" {
		delete(l.userFailures, normUser)
	}
}

// ResetAll removes all tracked failure records.
func (l *loginRateLimiter) ResetAll() {
	l.mu.Lock()
	defer l.mu.Unlock()

	clear(l.ipFailures)
	clear(l.userFailures)
	l.lastCleanup = time.Time{}
}

func (l *loginRateLimiter) isKeyLimitedLocked(store map[string][]time.Time, key string, now time.Time) bool {
	entries, ok := store[key]
	if !ok {
		return false
	}
	active := l.pruneExpired(entries, now)
	if len(active) == 0 {
		delete(store, key)
		return false
	}
	store[key] = active
	return len(active) >= l.maxFailures
}

func (l *loginRateLimiter) recordKeyFailureLocked(store map[string][]time.Time, key string, now time.Time) {
	active := l.pruneExpired(store[key], now)
	if _, exists := store[key]; !exists && len(store) >= l.maxEntries {
		l.cleanupStoreLocked(store, now)
		if len(store) >= l.maxEntries {
			l.evictOldestLocked(store)
		}
	}
	active = append(active, now)
	if len(active) > l.maxFailures {
		active = active[len(active)-l.maxFailures:]
	}
	store[key] = active
}

func (l *loginRateLimiter) pruneExpired(entries []time.Time, now time.Time) []time.Time {
	cutoff := now.Add(-l.window)
	firstValid := 0
	for firstValid < len(entries) && !entries[firstValid].After(cutoff) {
		firstValid++
	}
	if firstValid == 0 {
		return entries
	}
	if firstValid >= len(entries) {
		return nil
	}
	remaining := make([]time.Time, len(entries)-firstValid)
	copy(remaining, entries[firstValid:])
	return remaining
}

func (l *loginRateLimiter) maybeCleanupLocked(now time.Time) {
	if l.lastCleanup.IsZero() {
		l.lastCleanup = now
		return
	}
	if now.Sub(l.lastCleanup) < l.cleanupInterval {
		return
	}
	l.cleanupStoreLocked(l.ipFailures, now)
	l.cleanupStoreLocked(l.userFailures, now)
	l.lastCleanup = now
}

func (l *loginRateLimiter) cleanupStoreLocked(store map[string][]time.Time, now time.Time) {
	for key, entries := range store {
		active := l.pruneExpired(entries, now)
		if len(active) == 0 {
			delete(store, key)
			continue
		}
		store[key] = active
	}
}

func (l *loginRateLimiter) evictOldestLocked(store map[string][]time.Time) {
	var (
		oldestKey  string
		oldestTime time.Time
		hasOldest  bool
	)
	for key, entries := range store {
		if len(entries) == 0 {
			delete(store, key)
			return
		}
		lastSeen := entries[len(entries)-1]
		if !hasOldest || lastSeen.Before(oldestTime) {
			oldestKey = key
			oldestTime = lastSeen
			hasOldest = true
		}
	}
	if hasOldest {
		delete(store, oldestKey)
	}
}

// ResetLoginRateLimiterForTest clears the singleton admin login rate limiter
// state so tests remain isolated.
func ResetLoginRateLimiterForTest() {
	Ctrl.getLoginLimiter().ResetAll()
}
