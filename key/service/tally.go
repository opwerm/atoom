package service

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// tallyWindow is the time whose calls one count holds: the time the limit of a service is usually given for.
const tallyWindow = time.Minute

// operations are the calls that the driver makes, in the order their counts are written.
var operations = [...]string{"seal", "open", "capabilities"}

// count is what was sent of one operation. sent is ok, tooMany and failed together; again is the part of sent that a call sent after
// it had sent before.
type count struct{ sent, ok, tooMany, failed, again int }

// tally counts the requests that are sent to the service and writes them in the log, so that an operator sees how near the service's
// limit of calls the driver is, also in a program that has no metrics. It has no goroutine: a window is written by the first request
// after it, or by Close.
type tally struct {
	logger func() *slog.Logger
	now    func() time.Time

	mu     sync.Mutex
	since  time.Time // when the window's first request was answered; zero when it has none
	counts [len(operations)]count
}

// add counts one request: path is its URL path, whose last part is the method, and res its answer, nil when there is none.
func (t *tally) add(path string, again bool, res *http.Response) {
	name := strings.ToLower(path[strings.LastIndexByte(path, '/')+1:])
	now := t.now()
	t.mu.Lock()
	// The wall clock, which runs while a process is frozen; one that was set back ends the window too. Round(0) takes the monotonic
	// reading off a time.
	var done [len(operations)]count
	var since time.Time
	if age := now.Round(0).Sub(t.since.Round(0)); !t.since.IsZero() && (age < 0 || age >= tallyWindow) {
		done, since = t.counts, t.since
		t.counts, t.since = [len(operations)]count{}, time.Time{}
	}
	for i, operation := range operations {
		if operation != name {
			continue
		}
		if t.since.IsZero() {
			t.since = now
		}
		c := &t.counts[i]
		c.sent++
		switch {
		case res != nil && res.StatusCode == http.StatusOK:
			c.ok++
		case res != nil && res.StatusCode == http.StatusTooManyRequests:
			c.tooMany++
		default:
			c.failed++
		}
		if again {
			c.again++
		}
	}
	t.mu.Unlock()
	t.write(since, done)
}

// flush writes the window that is open.
func (t *tally) flush() {
	t.mu.Lock()
	done, since := t.counts, t.since
	t.counts, t.since = [len(operations)]count{}, time.Time{}
	t.mu.Unlock()
	t.write(since, done)
}

func (t *tally) write(since time.Time, counts [len(operations)]count) {
	for i, c := range counts {
		if c.sent > 0 {
			t.logger().Info("calls to the key service in one minute", "operation", operations[i], "sent", c.sent, "ok", c.ok,
				"too_many", c.tooMany, "failed", c.failed, "again", c.again, "since", since.Round(0))
		}
	}
}
