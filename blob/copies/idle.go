package copies

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// defaultIdle is how long the work on one file may go on with no byte moving, so that a call that never returns holds up a line and
// not a store.
const defaultIdle = 5 * time.Minute

var errIdle = fmt.Errorf("copies: no byte moved for the idle time: %w", context.DeadlineExceeded)

// watch ends the work on one file in one store when no byte has moved for [Options.Idle]. A file of any size takes the time it
// takes; what is bounded is silence. The last step of a store, after it has read the last byte, has one idle time too.
type watch struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   time.Duration
	timer  *time.Timer
}

func (c *Copier) watch(ctx context.Context) *watch {
	ctx, cancel := context.WithCancelCause(ctx)
	w := &watch{ctx: ctx, cancel: cancel, idle: c.o.Idle}
	w.timer = time.AfterFunc(w.idle, func() { cancel(errIdle) })
	return w
}

func (w *watch) stop() {
	w.timer.Stop()
	w.cancel(nil)
}

// reader tells the watch of each byte that comes out of r.
func (w *watch) reader(r io.Reader) io.Reader { return &watched{r: r, w: w} }

// why adds to err that the watch ended the call, when it did.
func (w *watch) why(err error) error {
	if err != nil && errors.Is(context.Cause(w.ctx), errIdle) && !errors.Is(err, errIdle) {
		return errors.Join(errIdle, err)
	}
	return err
}

type watched struct {
	r io.Reader
	w *watch
}

func (r *watched) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.w.timer.Reset(r.w.idle)
	}
	return n, err
}
