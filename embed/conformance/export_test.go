package conformance

import (
	"context"
	"errors"
	"time"
)

// QuestionCase holds a driver to the case a_question_passes_the_bulk_work alone, so that a test can repeat it.
func QuestionCase(ctx context.Context, c Client) (res Result) {
	r := &run{ctx: ctx, client: c, o: Options{CallTimeout: 30 * time.Second, BusyWait: 5 * time.Second}}
	caps, err := r.capabilities()
	if err != nil {
		return Result{Err: err}
	}
	r.caps = caps
	// As Run does: one call first, so that the space check is done.
	if _, err := r.send(r.request(document, "a first text")); err != nil {
		return Result{Err: errors.Join(errors.New("the first call"), err)}
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ours := p.(stopped); !ours {
				panic(p)
			}
		}
		res = Result{Err: r.err, Skipped: r.skip}
	}()
	questionFirst(r)
	return Result{}
}
