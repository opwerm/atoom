package telegram

import (
	"context"
	"strconv"
	"sync"

	"atoom.id/telegram/bot"
)

const (
	// MaxAtOnce is how many presses of listed people, each of another question, are handled at the same time.
	MaxAtOnce = 8
	// maxOfPerson is how many presses of one person wait for one question, behind the one in hand; more are dropped.
	maxOfPerson = 2
	// maxWaiting is how many presses of listed people wait or are handled in all; more are dropped.
	maxWaiting = 200
	// maxOthers is how many presses of everybody else wait, behind the one of them in hand; more are dropped.
	maxOthers = 4
)

// presses hands the presses on. Those of listed people: of one question one after another, in their order, and of different
// questions side by side. Those of everybody else, and of no known question: one after another, in a small queue of their own, so
// that however many there are, they take no place of a listed person. Nothing here ever blocks the poll: what does not fit is
// dropped. add is called by one goroutine, that of the poll.
type presses struct {
	handle  func(context.Context, *bot.CallbackQuery)
	dropped func(context.Context, string)
	slots   chan struct{} // one for each press of a listed person being handled
	others  chan waiting
	wg      sync.WaitGroup

	mu     sync.Mutex
	queues map[string][]*bot.CallbackQuery // a key is there while a worker takes from it
	of     map[string]int                  // how many wait, by question and person
	total  int                             // how many of listed people wait or are handled
}

type waiting struct {
	ready <-chan struct{}
	q     *bot.CallbackQuery
}

func newPresses(ctx context.Context, dropped func(context.Context, string), handle func(context.Context, *bot.CallbackQuery)) *presses {
	p := &presses{handle: handle, dropped: dropped, slots: make(chan struct{}, MaxAtOnce), others: make(chan waiting, maxOthers),
		queues: map[string][]*bot.CallbackQuery{}, of: map[string]int{}}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			select {
			case w := <-p.others:
				if !wait(ctx, w.ready) {
					return
				}
				p.handle(ctx, w.q)
			case <-ctx.Done():
				return
			}
		}
	}()
	return p
}

// wait returns when ready is closed, or false when ctx ends first; a nil ready is not waited for.
func wait(ctx context.Context, ready <-chan struct{}) bool {
	if ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
		}
	}
	return ctx.Err() == nil
}

func ofPerson(key string, q *bot.CallbackQuery) string {
	return key + " " + strconv.FormatInt(q.From.ID, 10)
}

// add queues a press of the question key, by a person on its list or not; ready, when not nil, is closed when the question's message
// is there. A question that is still being sent holds none of the places of those handled.
func (p *presses) add(ctx context.Context, key string, listed bool, ready <-chan struct{}, q *bot.CallbackQuery) {
	if !listed {
		select {
		case p.others <- waiting{ready, q}:
		default:
			p.dropped(ctx, "too many presses of people who are not listed wait")
		}
		return
	}
	of := ofPerson(key, q)
	p.mu.Lock()
	if p.of[of] >= maxOfPerson || p.total >= maxWaiting {
		p.mu.Unlock()
		p.dropped(ctx, "too many presses of one person or in all wait")
		return
	}
	defer p.mu.Unlock()
	p.of[of]++
	p.total++
	_, running := p.queues[key]
	p.queues[key] = append(p.queues[key], q)
	if !running {
		p.wg.Add(1)
		go p.work(ctx, key, ready)
	}
}

func (p *presses) work(ctx context.Context, key string, ready <-chan struct{}) {
	defer p.wg.Done()
	wait(ctx, ready)
	for {
		p.mu.Lock()
		queue := p.queues[key]
		if len(queue) == 0 || ctx.Err() != nil {
			delete(p.queues, key)
			p.mu.Unlock()
			return
		}
		q := queue[0]
		p.queues[key] = queue[1:]
		of := ofPerson(key, q)
		if p.of[of]--; p.of[of] <= 0 {
			delete(p.of, of)
		}
		p.mu.Unlock()
		select {
		case p.slots <- struct{}{}:
			p.handle(ctx, q)
			<-p.slots
		case <-ctx.Done():
		}
		p.mu.Lock()
		p.total--
		p.mu.Unlock()
	}
}
