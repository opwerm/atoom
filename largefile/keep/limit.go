package keep

import (
	"context"
	"io"
	"sync"
	"time"

	"atoom.id/blob/copies"
)

// limitedRead is the most bytes of one read of a slowed reader, so that bytes keep moving at a small speed.
const limitedRead = 64 << 10

// Limit gives a store a largest speed in bytes per second, shared by every [copies.Store.Create] and every reading through
// [copies.Source.Open] of the store it returns. It slows the reader and keeps no state. 0 or less is no limit: s itself.
//
// The waits are part of the upload, so a driver's largest time for one (largefile.Limits.UploadMax) must allow for the largest
// file at this speed; and a read of 64 KiB must not take longer than the driver's idle time (30s by default: over 3 KB/s).
func Limit(s copies.Store, bytesPerSecond int64) copies.Store {
	if bytesPerSecond <= 0 {
		return s
	}
	l := limited{Store: s, pace: &pace{rate: float64(bytesPerSecond)}}
	if f, ok := s.(copies.Finder); ok {
		return limitedFinder{l, f}
	}
	return l
}

type limited struct {
	copies.Store
	pace *pace
}

type limitedFinder struct {
	limited
	copies.Finder
}

func (l limited) Create(ctx context.Context, f copies.File, r io.Reader) error {
	return l.Store.Create(ctx, f, &slowed{ctx: ctx, r: r, pace: l.pace})
}

func (l limited) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	r, err := l.Store.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{&slowed{ctx: ctx, r: r, pace: l.pace}, r}, nil
}

// pace gives out the time of the bytes, one after the other: the next ones may go when the time of those before has passed.
type pace struct {
	mu   sync.Mutex
	rate float64
	next time.Time
}

func (p *pace) wait(ctx context.Context, n int) error {
	p.mu.Lock()
	// Time that nothing used is not saved up.
	if now := time.Now(); p.next.Before(now) {
		p.next = now
	}
	p.next = p.next.Add(time.Duration(float64(n) / p.rate * float64(time.Second)))
	until := p.next
	p.mu.Unlock()
	t := time.NewTimer(time.Until(until))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type slowed struct {
	ctx  context.Context
	r    io.Reader
	pace *pace
}

func (s *slowed) Read(p []byte) (int, error) {
	n, err := s.r.Read(p[:min(len(p), limitedRead)])
	if n > 0 {
		if werr := s.pace.wait(s.ctx, n); werr != nil {
			return 0, werr
		}
	}
	return n, err
}
