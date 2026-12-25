package conformance

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/transcribe"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
)

// The cases of this file are about a driver in a certain state: a call whose bytes are on the way, one whose engine runs, one whose
// host froze. From outside, a driver proves one such thing: with its places held it says busy to a further file. The cases go on only
// when it has, so no result depends on how fast a machine is. A sleep alone proves nothing, and here it only spaces two looks.
//
// The proof that a cancelled call is over is made the same way: all other places are held, so a further file is heard only once the
// cancelled call's place is free.

// patience is the least time the kit gives a driver to reach a state or to leave it. A slow machine costs time and no verdict.
const patience = 15 * time.Second

func (r *run) wait() time.Duration { return max(r.o.BusyWait, patience) }

// places is how many calls a case keeps open to fill the driver's places.
func (r *run) places() int { return max(1, int(min(r.caps.GetLimits().GetConcurrency(), maxPlaces))) }

// fillable reports whether the kit can hold all places of the driver, and so see it busy.
func (r *run) fillable() bool { return r.caps.GetLimits().GetConcurrency() <= maxPlaces }

// maxPlaces is the most calls the kit keeps open: a driver with more places is not filled.
const maxPlaces = 64

// settle is how long the kit waits for what it sent to reach a driver that it cannot fill.
const settle = 100 * time.Millisecond

// upload is a call that is open: what of its file is not yet sent, and the timeout named to the driver.
type upload struct {
	stream  *connect.ClientStreamForClient[transcribev1alpha1.TranscribeRequest, transcribev1alpha1.TranscribeResponse]
	rest    []byte
	timeout time.Duration
}

// open starts a call and sends its source and the first sent bytes of data. A timeout that is not 0 is named to the driver by hand,
// so that the client itself goes on waiting: ctx must have no deadline then.
func (r *run) open(ctx context.Context, data []byte, sent int, timeout time.Duration) upload {
	stream := r.c.Transcribe(ctx)
	if timeout != 0 {
		stream.RequestHeader().Set("Connect-Timeout-Ms", strconv.FormatInt(timeout.Milliseconds(), 10))
	}
	if stream.Send(sourceMessage(r.source(len(data)))) == nil && sent > 0 {
		_ = stream.Send(chunkMessage(data[:sent]))
	}
	return upload{stream, data[sent:], timeout}
}

// probe sends one good file, once, and reports whether the driver said busy. Any other failure is a fault.
func (r *run) probe(what string) (busy bool) {
	const word = "probe"
	data := r.file(word).Data
	ctx, cancel := r.callContext()
	defer cancel()
	res, err := transcribe.Send(ctx, r.c, r.source(len(data)), reader(data))
	switch {
	case isBusy(err):
		return true
	case err != nil:
		r.fatalf("a good file %s: %w", what, err)
	case !strings.Contains(allText(res), word):
		r.fatalf("a good file %s: its word is not in the answer", what)
	}
	return false
}

// fill opens n more uploads and returns them once the driver has said busy to a further file: all its places are held then, by them
// and by those held before. Uploads that did not all arrive in time are finished and opened again, with more time.
func (r *run) fill(ctx context.Context, n int, data []byte, sent int, timeout time.Duration) []upload {
	end := time.Now().Add(r.wait())
	for pause := 5 * time.Millisecond; ; pause = min(2*pause, time.Second) {
		held := make([]upload, 0, n)
		for range n {
			held = append(held, r.open(ctx, data, sent, timeout))
		}
		time.Sleep(pause)
		if func() (busy bool) {
			defer func() {
				if !busy {
					r.finish(held)
				}
			}()
			return r.probe("while uploads are held open")
		}() {
			return held
		}
		if time.Now().After(end) {
			r.fatalf("with %d uploads opened to hold every place, the driver never said busy to a further file", n)
		}
		timeout *= 2
	}
}

// finish sends the rest of the held uploads and takes their answers. Each ends in an answer, in busy (it found no place) or, when it
// took longer than the driver gives an upload, in deadline_exceeded with no reason.
func (r *run) finish(held []upload) {
	var wg sync.WaitGroup
	for _, u := range held {
		wg.Go(func() {
			if len(u.rest) > 0 {
				_ = u.stream.Send(chunkMessage(u.rest)) // the answer says why
			}
			_, err := u.stream.CloseAndReceive()
			class, _ := transcribe.Classify(err)
			if err == nil || isBusy(err) || class == transcribe.Unexplained && connect.CodeOf(err) == connect.CodeDeadlineExceeded {
				return
			}
			r.errorf("an upload that was held open: %w", err)
		})
	}
	wg.Wait()
}

// freed waits until the driver hears a good file again.
func (r *run) freed(what string) {
	end := time.Now().Add(r.wait())
	for r.probe(what) {
		if time.Now().After(end) {
			r.fatalf("a good file %s: the driver stays busy", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// allButOne holds every place of the driver but one. The caller finishes what it gets.
func (r *run) allButOne(ctx context.Context, data []byte) []upload {
	if !r.fillable() {
		return nil
	}
	held := r.fill(ctx, r.places(), data, len(data)/2, 0)
	r.finish(held[:1])
	return held[1:]
}

// cancelledSending cancels calls at three points of their upload, twice each. The call is in the driver when it is cancelled, and the
// driver has let it go before the next file is judged.
func cancelledSending(r *run) {
	data := r.file("given up").Data
	points := []int{0, len(data) / 2, len(data)} // the source alone, half of the bytes, all but the end of the request
	for i := range 2 * len(points) {
		r.cancelSending(data, points[i%len(points)])
	}
}

func (r *run) cancelSending(data []byte, sent int) {
	const what = "after a call that was cancelled while its bytes were sent"
	ctx, cancel := r.callContext()
	defer cancel()
	held := r.allButOne(ctx, data)
	defer r.finish(held)
	victim, give := context.WithCancel(ctx)
	defer give()
	if r.fillable() {
		r.fill(victim, 1, data, sent, 0) // busy now: this call holds the last place
	} else {
		r.open(victim, data, sent, 0)
		time.Sleep(settle)
	}
	give() // the request is not closed: the cancellation releases the call
	if !r.fillable() {
		time.Sleep(settle)
	}
	r.freed(what)
	// Once more: what a driver does wrong as it frees the place can show after the first file only.
	r.freed(what)
}

// long is a file that takes the driver as long as the kit can make it: as much text as is heard, within a few MiB.
func (r *run) long() []byte {
	n := int(min(r.caps.GetLimits().GetInputBytes()/2, 2<<20))
	data := r.file(r.spread(n)...).Data
	if uint64(len(data)) > r.caps.GetLimits().GetInputBytes() {
		return r.file("short").Data
	}
	return data
}

// cancelAt is when a closed call is cancelled: a part of the time such a call takes, counted from the close of its request, or
// (held) from the moment the driver has shown that it has the call.
type cancelAt struct {
	held     bool
	num, den time.Duration
}

var cancelPoints = []cancelAt{
	{false, 0, 1}, {false, 1, 4}, {false, 1, 2}, {false, 3, 4}, {false, 9, 10}, {false, 19, 20},
	{true, 0, 1}, {true, 1, 8}, {true, 1, 4}, {true, 1, 2},
}

// cancelledConverting cancels calls whose requests are closed, so that the engine is at work or about to be. No host can see that an
// engine runs, so the cancellations are spread over the whole life of a call, measured on this driver as the case goes.
func cancelledConverting(r *run) {
	data := r.long()
	took, _ := r.converting(data, nil, 0)
	for _, at := range cancelPoints {
		if at.held && !r.fillable() {
			continue
		}
		for range 10 { // again while the call found no place: a look for busy can have come before it
			now, placed := r.converting(data, &at, took)
			if now > 0 {
				took = now
			}
			if placed {
				break
			}
		}
	}
}

// converting makes one call and cancels it at its point, or not at all. It returns how long the call took when it was answered, and
// whether it found a place.
func (r *run) converting(data []byte, at *cancelAt, took time.Duration) (answered time.Duration, placed bool) {
	const what = "after a call that was cancelled while the engine ran"
	ctx, cancel := r.callContext()
	defer cancel()
	held := r.allButOne(ctx, data)
	defer r.finish(held)
	victim, give := context.WithCancel(ctx)
	defer give()
	u := r.open(victim, data, len(data), 0)
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := u.stream.CloseAndReceive()
		done <- err
	}()
	var err error
	var later <-chan time.Time
	if at != nil {
		for at.held && len(done) == 0 && !r.probe("beside a call that runs") {
			time.Sleep(time.Millisecond)
		}
		later = time.After(took * at.num / at.den)
	}
	select {
	case err = <-done:
	case <-later:
		give()
		err = <-done
	}
	switch {
	case err == nil:
		answered = time.Since(start)
	case isBusy(err):
		return 0, false
	case victim.Err() == nil:
		r.fatalf("a call whose request was closed: %w", err)
	}
	if !r.fillable() {
		time.Sleep(settle)
	}
	r.freed(what)
	r.freed(what)
	return answered, true
}

// stallTimeout is the timeout a host that stops sending has named.
const stallTimeout = 2 * time.Second

// stalledUpload holds a driver to freeing the places of hosts that froze: they send half of their files and nothing more, neither
// cancel nor close, and name a timeout.
func stalledUpload(r *run) {
	data := r.file("stalled").Data
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.ctx))
	defer cancel()
	var held []upload
	defer func() { r.finish(held) }()
	if r.fillable() {
		held = r.fill(ctx, r.places(), data, len(data)/2, stallTimeout)
	} else {
		for range r.places() {
			held = append(held, r.open(ctx, data, len(data)/2, stallTimeout))
		}
	}
	time.Sleep(held[0].timeout)
	r.freed("after the deadline of hosts that stopped sending")
}

// manyCalls holds a driver to answering or saying busy, also with every place held.
func manyCalls(r *run) {
	data := r.file("together").Data
	answered := 0
	var mu sync.Mutex
	// judge holds one outcome to an answer or busy.
	judge := func(res *transcribev1alpha1.TranscribeResponse, err error) {
		switch {
		case err == nil && strings.Contains(allText(res), "together"):
			mu.Lock()
			answered++
			mu.Unlock()
		case err == nil:
			r.errorf("an answer without the word of the file")
		case isBusy(err) && connect.CodeOf(err) == connect.CodeResourceExhausted:
		default:
			r.errorf("among many calls: %w", err)
		}
	}
	// Uploads that stay open take the places of a driver that takes them at the source; then more calls come.
	ctx, cancel := r.callContext()
	defer cancel()
	var held []upload
	if r.fillable() {
		held = r.fill(ctx, r.places(), data, len(data)/2, 0)
	} else {
		for range r.places() {
			held = append(held, r.open(ctx, data, len(data)/2, 0))
		}
		time.Sleep(settle)
	}
	var wg sync.WaitGroup
	for range max(16, 2*r.places()) {
		wg.Go(func() {
			judge(transcribe.Send(ctx, r.c, r.source(len(data)), reader(data)))
		})
	}
	wg.Wait()
	for _, u := range held {
		_ = u.stream.Send(chunkMessage(u.rest))
		res, err := u.stream.CloseAndReceive()
		var msg *transcribev1alpha1.TranscribeResponse
		if err == nil {
			msg = res.Msg
		}
		judge(msg, err)
	}
	if answered == 0 {
		r.errorf("not one of the calls was answered")
	}
	r.works("after many calls at once")
}
