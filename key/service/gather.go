package service

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
)

const (
	// maxItems is the most items of one Open of the contract.
	maxItems = 64
	// maxRequest is the size of one Open request that the driver does not go over when it gathers: a service may read no more.
	maxRequest = 64 << 10
	// maxPending is the most opens that wait to be sent; one more is told "busy".
	maxPending = 1024
)

// openJob is one open that waits for its answer.
type openJob struct {
	ctx  context.Context
	item *sealv1alpha1.OpenItem
	done chan openResult // holds one
	gone bool            // its caller left; guarded by Service.mu
	told bool            // it has its answer; guarded by Service.mu
}

type openResult struct {
	plaintext []byte
	err       error
}

// open opens one item. With a slot free it goes at once, alone. With every slot taken it waits, and goes together with the others that
// wait, in one call.
func (s *Service) open(ctx context.Context, item *sealv1alpha1.OpenItem) ([]byte, error) {
	j := &openJob{ctx: ctx, item: item, done: make(chan openResult, 1)}
	s.mu.Lock()
	// An address that the service named a time for is not waited for past the caller's deadline.
	until := s.backends[s.current].heldUntil()
	left := until.Sub(s.now())
	if deadline, ok := ctx.Deadline(); ok && left > 0 && deadline.Before(until) {
		s.mu.Unlock()
		return nil, busyError(left)
	}
	if len(s.pending) >= maxPending {
		s.mu.Unlock()
		return nil, busyError(0)
	}
	s.pending = append(s.pending, j)
	// There are as many drains as calls may be out at the most; each takes what waits until nothing does.
	if s.drains < cap(s.slots) {
		s.drains++
		go s.drain()
	}
	s.mu.Unlock()
	select {
	case r := <-j.done:
		return r.plaintext, r.err
	case <-ctx.Done():
		s.abandon(j)
		return nil, callerError(ctx.Err())
	}
}

// abandon takes the job of a caller that leaves out of the queue, and wipes an answer that came meanwhile.
func (s *Service) abandon(j *openJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j.gone = true
	if i := slices.Index(s.pending, j); i >= 0 {
		s.pending = slices.Delete(s.pending, i, i+1)
	}
	select {
	case r := <-j.done:
		clear(r.plaintext)
	default:
	}
}

// deliver gives a job its answer, or wipes it when the caller is gone.
func (s *Service) deliver(j *openJob, r openResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.told {
		clear(r.plaintext)
		return
	}
	if j.gone || j.ctx.Err() != nil {
		clear(r.plaintext)
		r = openResult{err: callerError(context.Canceled)}
	}
	j.told = true
	j.done <- r
}

// turnAway answers "busy" at once to the opens whose deadline lies before the time that the service named for the address b: those
// of the gathered call that waits for it, and, when b is the address in use, those of the queue.
func (s *Service) turnAway(b *backend, sent []*openJob) {
	until := b.namedUntil()
	left := until.Sub(s.now())
	if left <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	turn := func(j *openJob) bool {
		deadline, ok := j.ctx.Deadline()
		if !ok || !deadline.Before(until) || j.told || j.gone {
			return false
		}
		j.told = true
		j.done <- openResult{err: busyError(left)}
		return true
	}
	for _, j := range sent {
		turn(j)
	}
	if s.backends[s.current] == b {
		s.pending = slices.DeleteFunc(s.pending, turn)
	}
}

// drain takes a slot and then what waits, and opens it, until nothing waits.
func (s *Service) drain() {
	for {
		s.slots <- struct{}{}
		sl := &slot{s: s, held: true}
		s.mu.Lock()
		batch := s.take()
		if len(batch) == 0 {
			s.drains--
			s.mu.Unlock()
			sl.free()
			return
		}
		s.mu.Unlock()
		// The whole gathered call, whatever parts it is sent in: a named time is told to all of it.
		sl.jobs = batch
		ctx, stop := batchContext(batch)
		s.openBatch(ctx, sl, -1, batch)
		stop()
		sl.free()
	}
}

// take removes from the queue the jobs of one call: at most Options.MaxBatch and maxRequest octets, and always one. A job whose caller
// is gone is dropped. The caller holds Service.mu.
func (s *Service) take() []*openJob {
	var out []*openJob
	size, i := 0, 0
	for ; i < len(s.pending) && len(out) < s.maxBatch; i++ {
		j := s.pending[i]
		if j.ctx.Err() != nil {
			continue
		}
		n := proto.Size(j.item) + 8
		if len(out) > 0 && size+n > maxRequest {
			break
		}
		size += n
		out = append(out, j)
	}
	s.pending = slices.Delete(s.pending, 0, i)
	return out
}

// batchContext is the context of the call of a batch: the caller's own for one job. For more it ends with the latest of their deadlines,
// or when every caller is gone, and carries the values of none, so that no caller's correlation id stands for the others.
func batchContext(batch []*openJob) (context.Context, context.CancelFunc) {
	if len(batch) == 1 {
		return batch[0].ctx, func() {}
	}
	var latest time.Time
	bounded := true
	for _, j := range batch {
		d, ok := j.ctx.Deadline()
		bounded = bounded && ok
		if d.After(latest) {
			latest = d
		}
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if bounded {
		ctx, cancel = context.WithDeadline(context.Background(), latest)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	var left atomic.Int32
	left.Store(int32(len(batch))) //nolint:gosec // at most maxItems
	stops := make([]func() bool, len(batch))
	for i, j := range batch {
		stops[i] = context.AfterFunc(j.ctx, func() {
			if left.Add(-1) == 0 {
				cancel()
			}
		})
	}
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}

// byKey parts the jobs by the data key that opens them, in the order they came. The purpose and the scope name it, and the first six
// octets of an envelope of the contract, its version, purpose code and generation.
func byKey(batch []*openJob) [][]*openJob {
	var out [][]*openJob
	at := map[[3]string]int{}
	for _, j := range batch {
		e := j.item.GetEnvelope()
		key := [3]string{j.item.GetPurpose(), j.item.GetScope(), string(e[:min(len(e), 6)])}
		i, ok := at[key]
		if !ok {
			i, at[key] = len(out), len(out)
			out = append(out, nil)
		}
		out[i] = append(out[i], j)
	}
	return out
}

// openBatch opens the items of the jobs in one call. Open is all or none and an answer does not say which item it is about, so a batch
// with an answer that may be about one item is halved until the answer reaches the callers it belongs to, and one with an answer about
// one key is parted by key. Those parts are asked from the address that gave such an answer; from is that address, or -1 for the one in
// use.
func (s *Service) openBatch(ctx context.Context, sl *slot, from int, batch []*openJob) {
	req := &sealv1alpha1.OpenRequest{Items: make([]*sealv1alpha1.OpenItem, len(batch))}
	for i, j := range batch {
		req.Items[i] = j.item
	}
	res, err := ask(ctx, s, sl, from, func(ctx context.Context, c sealv1alpha1connect.SealServiceClient) (*sealv1alpha1.OpenResponse, error) {
		res, err := c.Open(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	})
	if err == nil && len(res.GetPlaintexts()) != len(batch) {
		for _, p := range res.GetPlaintexts() {
			clear(p)
		}
		err = errAnswer
	}
	var ce *callError
	if errors.As(err, &ce) && len(batch) > 1 && ctx.Err() == nil {
		var parts [][]*openJob
		switch ce.about {
		case reachItem:
			parts = [][]*openJob{batch[:len(batch)/2], batch[len(batch)/2:]}
		case reachKey:
			parts = byKey(batch)
		}
		if len(parts) > 1 {
			for _, part := range parts {
				s.openBatch(ctx, sl, ce.at, part)
			}
			return
		}
	}
	for i, j := range batch {
		r := openResult{err: err}
		if err == nil {
			r.plaintext = res.GetPlaintexts()[i]
		}
		s.deliver(j, r)
	}
}
