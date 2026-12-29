// Package ratelimit is a per-key sliding-window requests-per-minute limiter.
package ratelimit

import (
	"sync"
	"time"
)

type Limiter struct {
	mu     sync.Mutex
	window time.Duration
	hits   map[string][]time.Time
	now    func() time.Time
}

func New() *Limiter {
	return &Limiter{window: time.Minute, hits: map[string][]time.Time{}, now: time.Now}
}

// Allow records a hit for id if it is within rpm (rpm<=0 means unlimited).
// It returns false and the retry-after duration when limited.
func (l *Limiter) Allow(id string, rpm int) (bool, time.Duration) {
	if rpm <= 0 {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-l.window)
	kept := l.hits[id][:0]
	for _, t := range l.hits[id] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= rpm {
		l.hits[id] = kept
		return false, kept[0].Add(l.window).Sub(now)
	}
	l.hits[id] = append(kept, now)
	return true, 0
}
