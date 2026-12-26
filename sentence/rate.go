package sentence

import (
	"errors"
	"sync"
	"time"
)

// Rate allows Count in any time of Per, as a bucket of Count tokens that refills evenly over Per.
type Rate struct {
	Count int      `json:"count"`
	Per   Duration `json:"per"`
}

// Or is r, or d when r is not set.
func (r Rate) Or(d Rate) Rate {
	if r.Count == 0 && r.Per == 0 {
		return d
	}
	return r
}

// Check refuses a rate that is not set whole: 1 to 100000 in 1 second to 31 days.
func (r Rate) Check() error {
	if r.Count < 1 || r.Count > 100_000 || r.Per < Duration(time.Second) || r.Per > Duration(31*24*time.Hour) {
		return errors.New("a rate is a count of 1 to 100000 per 1s to 744h")
	}
	return nil
}

// maxBuckets is the most buckets a [Limiter] holds.
const maxBuckets = 100_000

type bucket struct {
	tokens float64
	at     time.Time
	rate   Rate
}

func (b *bucket) refill(now time.Time) {
	if d := now.Sub(b.at); d > 0 {
		b.tokens = min(float64(b.rate.Count), b.tokens+float64(b.rate.Count)*float64(d)/float64(b.rate.Per))
		b.at = now
	}
}

func (b *bucket) wait() time.Duration {
	return max(time.Second, time.Duration((1-b.tokens)*float64(b.rate.Per)/float64(b.rate.Count)))
}

// Limiter holds buckets by key, in memory.
type Limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
}

// Limit names one bucket and its rate.
type Limit struct {
	Key  string
	Rate Rate
}

// Take takes one token from every bucket of limits, or from none. When it takes none, wait is how long until all of them have one.
func (l *Limiter) Take(now time.Time, limits ...Limit) (ok bool, wait time.Duration) {
	return l.take(now, true, limits)
}

// Full says, without taking, that one of the buckets has no token, and how long until it has.
func (l *Limiter) Full(now time.Time, limits ...Limit) (full bool, wait time.Duration) {
	ok, wait := l.take(now, false, limits)
	return !ok, wait
}

func (l *Limiter) take(now time.Time, take bool, limits []Limit) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
	}
	found := make([]*bucket, 0, len(limits))
	var wait time.Duration
	for _, lim := range limits {
		b := l.buckets[lim.Key]
		if b == nil {
			if len(l.buckets) >= maxBuckets {
				l.sweep(now)
			}
			if len(l.buckets) >= maxBuckets {
				return false, time.Duration(lim.Rate.Per)
			}
			b = &bucket{tokens: float64(lim.Rate.Count), at: now, rate: lim.Rate}
			l.buckets[lim.Key] = b
		}
		b.refill(now)
		if b.tokens < 1 {
			wait = max(wait, b.wait())
		}
		found = append(found, b)
	}
	if wait > 0 {
		return false, wait
	}
	if take {
		for _, b := range found {
			b.tokens--
		}
	}
	return true, 0
}

// sweep drops the buckets that are full again: they say nothing.
func (l *Limiter) sweep(now time.Time) {
	for k, b := range l.buckets {
		b.refill(now)
		if b.tokens >= float64(b.rate.Count) {
			delete(l.buckets, k)
		}
	}
}
