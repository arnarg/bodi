package rulematch

import (
	"sync"
	"time"
)

// DefaultPerHour is how often a rule may wake the bot when nothing sets
// its limit.
const DefaultPerHour = 20

// Limiter counts how often each rule woke the bot in the last hour. It
// lives in memory: a restart forgets the counts.
type Limiter struct {
	mu     sync.Mutex
	hits   map[string][]time.Time
	warned map[string]time.Time
}

// Allow records a firing of rule key at now if it fired fewer than
// perHour times in the hour before, and reports whether it did. When it
// refuses, report is true at most once an hour per key, for logging.
func (l *Limiter) Allow(key string, perHour int, now time.Time) (ok, report bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits, l.warned = map[string][]time.Time{}, map[string]time.Time{}
	}
	cut := now.Add(-time.Hour)
	hits := l.hits[key]
	i := 0
	for i < len(hits) && !hits[i].After(cut) {
		i++
	}
	hits = hits[i:]
	if len(hits) >= perHour {
		l.hits[key] = hits
		if w, ok := l.warned[key]; !ok || !w.After(cut) {
			l.warned[key] = now
			return false, true
		}
		return false, false
	}
	l.hits[key] = append(hits, now)
	return true, false
}

// Forget drops a rule's counts (it was removed or its limit changed).
func (l *Limiter) Forget(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
	delete(l.warned, key)
}
