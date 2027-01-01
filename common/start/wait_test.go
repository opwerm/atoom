package start_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"atoom.id/common/start"
)

// secret stands for the text of the other side, which must not come out.
const secret = "password=hunter2"

type otherSide struct{}

func (*otherSide) Error() string { return secret }

func later(error) string { return "not there yet" }

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

// attempts runs Do against a dependency that is away for the first `away` calls, and returns when each call began.
func attempts(t *testing.T, w start.Wait, away int) ([]time.Duration, error) {
	t.Helper()
	var at []time.Duration
	begun := time.Now()
	err := w.Do(t.Context(), "the database", func(context.Context) error {
		at = append(at, time.Since(begun))
		if len(at) <= away {
			return &otherSide{}
		}
		return nil
	}, later)
	return at, err
}

// pauses checks that each pause is its base with up to a quarter more.
func pauses(t *testing.T, at []time.Duration, base ...time.Duration) {
	t.Helper()
	if len(at) != len(base)+1 {
		t.Fatalf("%d attempts, want %d: %v", len(at), len(base)+1, at)
	}
	for i, b := range base {
		if got := at[i+1] - at[i]; got < b || got > b+b/4 {
			t.Errorf("pause %d: %s, want %s and up to a quarter more", i+1, got, b)
		}
	}
}

func TestWaitPauses(t *testing.T) {
	const s, ms = time.Second, time.Millisecond
	for name, c := range map[string]struct {
		cap  time.Duration
		base []time.Duration
	}{
		"the default cap": {0, []time.Duration{s, 2 * s, 4 * s, 8 * s, 15 * s, 15 * s}},
		"a larger cap":    {20 * s, []time.Duration{s, 2 * s, 4 * s, 8 * s, 16 * s, 20 * s}},
		"a small cap":     {100 * ms, []time.Duration{100 * ms, 100 * ms, 100 * ms}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := start.Wait{Max: time.Hour, Cap: c.cap, Log: quiet()}
				for range 2 { // every Do begins again at the first pause
					at, err := attempts(t, w, len(c.base))
					if err != nil {
						t.Fatal(err)
					}
					pauses(t, at, c.base...)
				}
			})
		})
	}
}

func TestWaitGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		w := start.Wait{Max: 5 * time.Second, Log: slog.New(slog.NewTextHandler(&out, nil))}
		at, err := attempts(t, w, 1000)
		// The last pause is shortened: one attempt at Max and none after it.
		if at[len(at)-1] != 5*time.Second {
			t.Errorf("attempts at %v", at)
		}
		var other *otherSide
		if !errors.As(err, &other) || !errors.Is(err, other) {
			t.Fatalf("the error of try is not found: %v", err)
		}
		want := fmt.Sprintf("the database: not there yet, gave up after 5s and %d attempts", len(at))
		if got := err.Error(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
		if n := strings.Count(out.String(), "\n"); n != len(at)-1 {
			t.Errorf("%d log lines for %d pauses", n, len(at)-1)
		}
		if n := strings.Count(out.String(), "level=WARN "); n != len(at)-1 {
			t.Errorf("%d warnings for %d pauses: %s", n, len(at)-1, out.String())
		}
		for _, want := range []string{`what="the database"`, `reason="not there yet"`, "pause=1"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("the log has no %s: %s", want, out.String())
			}
		}
		t.Log(strings.SplitN(out.String(), "\n", 2)[0])
		if strings.Contains(out.String(), "hunter2") {
			t.Errorf("the log holds the text of the other side: %s", out.String())
		}
	})
}

// In a JSON log the pause is a text too, to a tenth of a second, and a program that keeps only warnings sees each one.
func TestWaitLogLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelWarn}))
		at, err := attempts(t, start.Wait{Max: 2 * time.Minute, Log: log}, 1000)
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != len(at)-1 {
			t.Fatalf("%d lines for %d pauses", len(lines), len(at)-1)
		}
		pause := regexp.MustCompile(`"level":"WARN".*"pause":"(\d+(\.\d)?s|\d00ms|0s)"`)
		for _, line := range lines {
			if !pause.MatchString(line) {
				t.Errorf("%s", line)
			}
		}
		t.Log(lines[1])
		t.Log(err)
	})
}

// slowLog is a log that takes its time for each line.
type slowLog struct {
	slog.Handler
	takes time.Duration
	then  func() // called for each line, after its time
}

func (l slowLog) Enabled(context.Context, slog.Level) bool { return true }

func (l slowLog) Handle(context.Context, slog.Record) error {
	time.Sleep(l.takes)
	if l.then != nil {
		l.then()
	}
	return nil
}

// A stop that comes while a slow line is written is a stop, also when the line passed Max.
func TestWaitStopDuringSlowLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		log := slog.New(slowLog{slog.DiscardHandler, 10 * time.Second, cancel})
		err := start.Wait{Max: 5 * time.Second, Log: log}.Do(ctx, "x",
			func(context.Context) error { return &otherSide{} }, later)
		if err != context.Canceled { //nolint:errorlint // ctx.Err() itself
			t.Errorf("%v", err)
		}
	})
}

// A log that is slow does not move an attempt past Max.
func TestWaitSlowLog(t *testing.T) {
	const s = time.Second
	for name, c := range map[string]struct {
		takes time.Duration
		last  time.Duration
	}{
		"the last pause is shortened": {3 * s / 2, 5 * s},
		"the log passes Max":          {10 * s, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := slog.New(slowLog{Handler: slog.DiscardHandler, takes: c.takes})
				at, err := attempts(t, start.Wait{Max: 5 * s, Log: log}, 1000)
				var other *otherSide
				if at[len(at)-1] != c.last || !errors.As(err, &other) || strings.Contains(err.Error(), secret) {
					t.Errorf("attempts at %v, %v", at, err)
				}
			})
		})
	}
}

func TestWaitOneAttempt(t *testing.T) {
	for _, limit := range []time.Duration{0, -time.Second} {
		synctest.Test(t, func(t *testing.T) {
			at, err := attempts(t, start.Wait{Max: limit, Log: quiet()}, 1000)
			var other *otherSide
			if len(at) != 1 || !errors.As(err, &other) || strings.Contains(err.Error(), secret) {
				t.Errorf("%d attempts, %v", len(at), err)
			}
			if got, want := err.Error(), "the database: not there yet, gave up after 0s and 1 attempt"; got != want {
				t.Errorf("%q, want %q", got, want)
			}
		})
	}
}

// A dependency that refuses, as with a wrong key: one attempt, and its own error at once.
func TestWaitRefused(t *testing.T) {
	refused := errors.New("the key is wrong")
	for name, again := range map[string]func(error) string{"empty": func(error) string { return "" }, "no again": nil} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, begun := 0, time.Now()
				err := start.Wait{Max: time.Minute}.Do(t.Context(), "x",
					func(context.Context) error { calls++; return refused }, again)
				if err != refused || calls != 1 || time.Since(begun) != 0 { //nolint:errorlint // the very error, not wrapped
					t.Errorf("%d calls, %v", calls, err)
				}
			})
		})
	}
}

// Max says when an attempt may begin: one that hangs is ended by the limit that try set, not by Max.
func TestWaitDoesNotCutAnAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begun := time.Now()
		err := start.Wait{Max: time.Second, Log: quiet()}.Do(t.Context(), "x", func(ctx context.Context) error {
			if _, has := ctx.Deadline(); has {
				t.Error("Do set a deadline")
			}
			own, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			<-own.Done()
			return own.Err()
		}, start.Temporary)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(begun) != 10*time.Second {
			t.Errorf("%v after %s", err, time.Since(begun))
		}
	})
}

func TestWaitStop(t *testing.T) {
	t.Run("in a pause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			go func() {
				time.Sleep(500 * time.Millisecond)
				cancel()
			}()
			begun := time.Now()
			err := start.Wait{Max: time.Minute, Log: quiet()}.Do(ctx, "x",
				func(context.Context) error { return &otherSide{} }, later)
			if err != context.Canceled || time.Since(begun) != 500*time.Millisecond { //nolint:errorlint // ctx.Err() itself
				t.Errorf("%v after %s", err, time.Since(begun))
			}
		})
	})
	t.Run("in an attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		err := start.Wait{Max: time.Minute}.Do(ctx, "x",
			func(context.Context) error { cancel(); return &otherSide{} },
			func(error) string { t.Error("again was asked about a stop"); return "x" })
		if err != context.Canceled { //nolint:errorlint // ctx.Err() itself
			t.Errorf("%v", err)
		}
	})
	t.Run("before the first attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := start.Wait{}.Do(ctx, "x", func(context.Context) error { t.Error("tried"); return nil }, later)
		if err != context.Canceled { //nolint:errorlint // ctx.Err() itself
			t.Errorf("%v", err)
		}
	})
}
