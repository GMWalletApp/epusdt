package admin

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLoginRateLimiter_WindowExpirationAndCleanup(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	limiter := newLoginRateLimiter(3, 15*time.Minute, 1*time.Minute, 100, func() time.Time {
		return now
	})

	for i := 0; i < 3; i++ {
		if limiter.IsLimited("203.0.113.10", "Admin") {
			t.Fatalf("attempt %d unexpectedly limited before threshold", i+1)
		}
		limiter.RecordFailure("203.0.113.10", " Admin ")
		now = now.Add(10 * time.Second)
	}

	if !limiter.IsLimited("203.0.113.10", "admin") {
		t.Fatal("expected IP and normalized username to be limited at threshold")
	}
	if !limiter.IsLimited("203.0.113.10", "other") {
		t.Fatal("expected same IP with different username to be limited")
	}
	if !limiter.IsLimited("203.0.113.99", "ADMIN") {
		t.Fatal("expected same username (case-insensitive) from different IP to be limited")
	}
	if limiter.IsLimited("203.0.113.99", "other") {
		t.Fatal("different IP and different username should not be limited")
	}

	// Advance past the 15-minute window and cleanup interval.
	now = now.Add(16 * time.Minute)
	if limiter.IsLimited("203.0.113.10", "admin") {
		t.Fatal("expected rate limit to expire after window")
	}

	limiter.mu.Lock()
	ipEntries := len(limiter.ipFailures)
	userEntries := len(limiter.userFailures)
	limiter.mu.Unlock()
	if ipEntries != 0 || userEntries != 0 {
		t.Fatalf("expected expired entries to be cleaned up, got ip=%d user=%d", ipEntries, userEntries)
	}
}

func TestLoginRateLimiter_MaxEntriesBoundsMemory(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	const maxEntries = 8
	limiter := newLoginRateLimiter(5, 15*time.Minute, 1*time.Hour, maxEntries, func() time.Time {
		return now
	})

	for i := 0; i < 32; i++ {
		now = now.Add(time.Second)
		limiter.RecordFailure(fmt.Sprintf("198.51.100.%d", i), fmt.Sprintf("user-%d", i))
	}

	limiter.mu.Lock()
	ipCount := len(limiter.ipFailures)
	userCount := len(limiter.userFailures)
	limiter.mu.Unlock()

	if ipCount > maxEntries {
		t.Fatalf("ipFailures grew to %d, want <= %d", ipCount, maxEntries)
	}
	if userCount > maxEntries {
		t.Fatalf("userFailures grew to %d, want <= %d", userCount, maxEntries)
	}
}

func TestLoginRateLimiter_ResetClearsMatchingDimensions(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	limiter := newLoginRateLimiter(3, 15*time.Minute, 1*time.Minute, 100, func() time.Time {
		return now
	})

	for i := 0; i < 2; i++ {
		limiter.RecordFailure("192.0.2.1", "admin")
	}
	limiter.RecordFailure("192.0.2.2", "other")

	limiter.Reset("192.0.2.1", " ADMIN ")

	// After reset, 2 more failures should still be below threshold 3.
	for i := 0; i < 2; i++ {
		limiter.RecordFailure("192.0.2.1", "admin")
	}
	if limiter.IsLimited("192.0.2.1", "admin") {
		t.Fatal("expected counters to have been reset after successful login")
	}

	// Unrelated IP/account entry must remain untouched.
	limiter.mu.Lock()
	_, otherIPExists := limiter.ipFailures["192.0.2.2"]
	_, otherUserExists := limiter.userFailures["other"]
	limiter.mu.Unlock()
	if !otherIPExists || !otherUserExists {
		t.Fatal("resetting one IP/account cleared unrelated entries")
	}
}

func TestLoginRateLimiter_ConcurrentAccess(t *testing.T) {
	limiter := newDefaultLoginRateLimiter()
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ip := fmt.Sprintf("198.51.100.%d", id%4)
			user := fmt.Sprintf("user-%d", id%4)
			for i := 0; i < 50; i++ {
				_ = limiter.IsLimited(ip, user)
				limiter.RecordFailure(ip, user)
				if i%10 == 0 {
					limiter.Reset(ip, user)
				}
			}
		}(g)
	}
	wg.Wait()
}
