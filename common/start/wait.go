package start

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"
)

const (
	// firstPause is the pause after the first attempt; each later one is twice the one before, up to the cap.
	firstPause = time.Second
	// defaultCap is the longest pause of a Wait that names none.
	defaultCap = 15 * time.Second
)

// Wait says how long a program waits for something that is not there yet.
type Wait struct {
	Max time.Duration // when an attempt may still begin; 0 or less is one attempt
	Cap time.Duration // the longest pause before its random part, which adds up to a quarter; 0 is 15 s
	Log *slog.Logger
}

// Do calls try until it returns nil. what names what is waited for, in the program's words, as "the database".
//
// After a failure, again says in the program's words why another attempt makes sense; an empty answer, or no again at all, is "do not
// try again", and Do returns the error of try as it is. [Temporary] fits again. The pauses are 1, 2, 4, 8 and then 15 seconds (Cap;
// one below 1 s shortens the first pause too), each with a random part of up to a quarter more, and each is logged as a warning.
//
// Max says when an attempt may begin, counted from the call of Do, and never cuts off one that runs: a try that can hang sets a limit
// of its own. The pause that would pass Max is shortened to what is left, and one last attempt follows. Do then returns one error
// that names what, the last reason, how long it tried and how often. Neither its text nor a log line holds the text of the error of try;
// errors.Is and errors.As find that error.
//
// When ctx has ended, the result is ctx.Err(): it is looked at before the error of try, also during a pause, as a stop of the program
// is no failure of the other side.
func (w Wait) Do(ctx context.Context, what string, try func(context.Context) error, again func(error) string) error {
	longest := w.Cap
	if longest <= 0 {
		longest = defaultCap
	}
	step := min(firstPause, longest)
	begun := time.Now() // carries the monotonic clock
	final := false      // the attempt that follows a shortened pause
	for attempts := 1; ; attempts++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := try(ctx)
		if err == nil {
			return nil
		}
		if ended := ctx.Err(); ended != nil {
			return ended
		}
		var reason string
		if again != nil {
			reason = again(err)
		}
		if reason == "" {
			return err
		}
		tried := time.Since(begun)
		left := w.Max - tried
		if final || left <= 0 {
			return &gaveUp{what: what, reason: reason, tried: tried, attempts: attempts, last: err}
		}
		pause := step + rand.N(step/4+1) //nolint:gosec // spreads the attempts of programs that started together; no secret
		if pause >= left {
			pause, final = left, true
		}
		// A warning: a program that waits serves nobody. The pause goes as text, which a JSON log would else give as nanoseconds.
		logger(w.Log).Warn("waiting to try again", "what", what, "reason", reason,
			"pause", pause.Round(100*time.Millisecond).String())
		// The log took its time too: no attempt begins after Max.
		if left = w.Max - time.Since(begun); left < 0 {
			if ended := ctx.Err(); ended != nil {
				return ended
			}
			return &gaveUp{what: what, reason: reason, tried: time.Since(begun), attempts: attempts, last: err}
		}
		if pause >= left {
			pause, final = left, true
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if step > longest/2 {
			step = longest
		} else {
			step *= 2
		}
	}
}

// gaveUp is the error of a Wait that is over. Its text is made of the program's own words only.
type gaveUp struct {
	what, reason string
	tried        time.Duration
	attempts     int
	last         error
}

func (e *gaveUp) Error() string {
	plural := "s"
	if e.attempts == 1 {
		plural = ""
	}
	return fmt.Sprintf("%s: %s, gave up after %s and %d attempt%s",
		e.what, e.reason, e.tried.Round(time.Millisecond), e.attempts, plural)
}

func (e *gaveUp) Unwrap() error { return e.last }
