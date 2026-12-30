package sealed

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/socket/sockettest"
)

// clean fails when text holds a secret, a token, a message of the service or a path of the program.
func clean(t *testing.T, text string, f *files, more ...string) {
	t.Helper()
	for _, secret := range append([]string{secretMark, serverMark, "a-token", f.dir}, more...) {
		if strings.Contains(text, secret) {
			t.Errorf("%q is in: %s", secret, text)
		}
	}
}

func TestOneCallOpensAllKeys(t *testing.T) {
	s := startStand(t)
	f := program(t, s)
	clock := newClock()
	p, log := opener(t, f, clock)
	if st := p.State(); st.Open || st.Tries != 0 {
		t.Fatalf("before the start: %+v", st)
	}
	keys, err := p.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.calls() != 1 || len(s.last.GetItems()) != 2 || len(clock.sleeps) != 0 {
		t.Fatalf("%d calls, %d items, slept %v", s.calls(), len(s.last.GetItems()), clock.sleeps)
	}
	it := s.last.GetItems()[0]
	if it.GetPurpose() != "keys" || it.GetScope() != "site-1.root" || strings.Join(it.GetAddress(), "/") != "atoom.key.sealed.v1/site-1/root/ROOT" {
		t.Fatalf("item: %v", it)
	}
	if s.auth[0] != "Bearer a-token" {
		t.Fatalf("authorization %q", s.auth[0])
	}
	if k := keys["root"]; k.KeyID != "id-root" || k.RootVersion != 2 || !strings.Contains(string(k.Octets), secretMark) {
		t.Fatalf("root: %q %d", k.KeyID, k.RootVersion)
	}
	if k := keys["signing"]; k.KeyID != "id-signing" || k.RootVersion != 0 {
		t.Fatalf("signing: %q %d", k.KeyID, k.RootVersion)
	}
	if st := p.State(); !st.Open || st.Tries != 1 || st.Code != "" {
		t.Fatalf("state %+v", st)
	}
	printed := fmt.Sprintf("%v %+v %#v %s", keys, keys["root"], keys["root"], keys["signing"])
	asJSON, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	clean(t, printed+log.String(), f)
	if strings.Contains(string(asJSON), base64.StdEncoding.EncodeToString(keys["root"].Octets)) {
		t.Errorf("the octets are in the JSON form")
	}
	if !strings.Contains(log.String(), "the keys are open") || strings.Count(log.String(), "\n") != 1 {
		t.Errorf("log: %s", log)
	}
	keys.Clear()
	for name, k := range keys {
		if strings.Trim(string(k.Octets), "\x00") != "" {
			t.Errorf("%s is not cleared", name)
		}
	}
}

// Rows 2 and 3 of the table of record 0092, section 4: what the service answers when a later try can succeed.
func TestItWaitsWhileTheServiceAnswersLater(t *testing.T) {
	for _, c := range []struct {
		code   connect.Code
		reason string
	}{
		{connect.CodeUnavailable, "keys"},
		{connect.CodeUnavailable, "store"},
		{connect.CodeUnavailable, "denied"},
		{connect.CodeResourceExhausted, ""},
		{connect.CodeAborted, "version"},
		{connect.CodeInternal, "wrap"},
		{connect.CodeUnknown, ""},
		{connect.CodeUnauthenticated, "token"},
		{connect.CodeDeadlineExceeded, ""},
		{connect.CodeCanceled, ""},
	} {
		t.Run(c.code.String()+" "+c.reason, func(t *testing.T) {
			s := startStand(t)
			f := program(t, s)
			s.next(says(c.code, c.reason), says(c.code, c.reason))
			clock := newClock()
			p, log := opener(t, f, clock)
			var waiting State
			clock.after = func(n int) {
				if n == 2 {
					waiting = p.State()
				}
			}
			if _, err := p.Open(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s.calls() != 3 {
				t.Fatalf("%d calls", s.calls())
			}
			reason := c.reason
			if c.code == connect.CodeDeadlineExceeded {
				reason = "timeout" // the service said first that the time of the call had ended
			}
			if waiting.Open || waiting.Tries != 2 || waiting.Code != c.code.String() || waiting.Reason != reason || waiting.Since.IsZero() {
				t.Fatalf("state while it waited: %+v", waiting)
			}
			// The same answer twice is said once; then the line of the open keys.
			if got := strings.Count(log.String(), "\n"); got != 2 {
				t.Errorf("%d lines: %s", got, log)
			}
			clean(t, log.String(), f)
		})
	}
}

// Rows 4 and 5: the service refuses, and the program stops at the first answer.
func TestItStopsWhenTheServiceRefuses(t *testing.T) {
	for _, c := range []struct {
		code   connect.Code
		reason string
	}{
		{connect.CodePermissionDenied, "open"},
		{connect.CodePermissionDenied, "rule"},
		{connect.CodeInvalidArgument, "purpose"},
		{connect.CodeFailedPrecondition, "compromised"},
		{connect.CodeUnimplemented, ""},
		{connect.CodeNotFound, ""},
		{connect.CodeAlreadyExists, ""},
		{connect.CodeOutOfRange, ""},
		{connect.CodeDataLoss, ""},
		// A reason that is not a word of a list is a message of the other side.
		{connect.CodePermissionDenied, serverMark},
	} {
		t.Run(c.code.String()+" "+c.reason, func(t *testing.T) {
			s := startStand(t)
			f := program(t, s)
			s.next(says(c.code, c.reason))
			clock := newClock()
			p, log := opener(t, f, clock)
			keys, err := p.Open(t.Context())
			if err == nil || keys != nil || errors.Is(err, ErrMaxWait) {
				t.Fatalf("%v", err)
			}
			if s.calls() != 1 || len(clock.sleeps) != 0 {
				t.Fatalf("%d calls, slept %v", s.calls(), clock.sleeps)
			}
			want := c.reason
			if want == serverMark {
				want = ""
			}
			if st := p.State(); st.Open || st.Code != c.code.String() || st.Reason != want {
				t.Errorf("state %+v", st)
			}
			// All the keys that were asked for are named: the refusal does not say which.
			if msg := err.Error(); !strings.Contains(msg, "asked for: root, signing") || !strings.Contains(msg, c.code.String()) {
				t.Errorf("error: %s", msg)
			}
			clean(t, err.Error()+log.String(), f)
		})
	}
}

// Row 6: the value opens and is not the expected key.
func TestItStopsWhenAValueIsNotTheExpectedKey(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		second       []byte // the value of the second key
		drop         bool
	}{
		{"another key", "key_id", value("ES256", "id-old", 0), false},
		{"another algorithm", "form", value("ES384", "id-signing", 0), false},
		{"not a key", "form", []byte("junk " + secretMark), false},
		{"nothing", "form", nil, false},
		{"a version on a key that has none", "root_version", value("ES256", "id-signing", 1), false},
		{"one value too few", "form", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := startStand(t)
			f := program(t, s)
			var sent [][]byte
			s.alter = func(v [][]byte) [][]byte {
				if c.drop {
					return v[:1]
				}
				v[1] = c.second
				return v
			}
			p, log := opener(t, f, newClock())
			p.o.Identify = func(algorithm string, octets []byte) (string, uint32, error) {
				sent = append(sent, octets)
				return identify(algorithm, octets)
			}
			keys, err := p.Open(t.Context())
			if err == nil || keys != nil || s.calls() != 1 {
				t.Fatalf("%v, %d calls", err, s.calls())
			}
			if st := p.State(); st.Open || st.Reason != c.reason || st.Code != "" {
				t.Errorf("state %+v", st)
			}
			clean(t, err.Error()+log.String(), f)
			for _, v := range sent {
				if strings.Trim(string(v), "\x00") != "" {
					t.Error("a value of a refused answer is not cleared")
				}
			}
		})
	}
	t.Run("an older root version", func(t *testing.T) {
		s := startStand(t)
		f := program(t, s)
		f.key("root")["rootVersion"] = 3
		f.write(t)
		p, _ := opener(t, f, newClock())
		_, err := p.Open(t.Context())
		if err == nil || p.State().Reason != "root_version" || !strings.Contains(err.Error(), "is 2, and the settings expect 3") {
			t.Fatalf("%v %+v", err, p.State())
		}
	})
}

// forward hands every connection made to ln to the address, until ln closes.
func forward(ln net.Listener, address string) {
	for {
		in, err := ln.Accept()
		if err != nil {
			return
		}
		out, err := net.Dial("tcp", address)
		if err != nil {
			_ = in.Close()
			continue
		}
		for _, pair := range [][2]net.Conn{{in, out}, {out, in}} {
			go func() {
				_, _ = io.Copy(pair[0], pair[1])
				_ = pair[0].Close()
			}()
		}
	}
}

// Row 1: the service is not reached, TLS fails, the time of the call ends.
func TestItWaitsWhileTheServiceIsNotReached(t *testing.T) {
	for _, c := range []struct {
		name, code, reason string
		set                func(t *testing.T, f *files)
		change             func(*Options)
		repair             func(t *testing.T, s *stand, f *files)
	}{
		{name: "the time of the call ends", code: "deadline_exceeded", reason: "timeout",
			set:    func(*testing.T, *files) {},
			change: func(o *Options) { o.tryTimeout = 200 * time.Millisecond },
		},
		{name: "the CA file has another CA", code: "unavailable", reason: "tls",
			set: func(t *testing.T, f *files) {
				f.service()["caFile"] = "ca.pem"
				sockettest.WriteFile(t, filepath.Join(f.dir, "ca.pem"), sockettest.NewCA(t, "another").PEM)
			},
		},
		{name: "the server's name is another", code: "unavailable", reason: "tls",
			set: func(_ *testing.T, f *files) { f.service()["serverName"] = "seal.example" },
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := startStand(t)
			f := program(t, s)
			c.set(t, f)
			f.write(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			clock := newClock()
			clock.after = func(n int) {
				if n == 3 {
					cancel()
				}
			}
			s.hang = c.name == "the time of the call ends"
			change := c.change
			if change == nil {
				change = func(*Options) {}
			}
			p, log := opener(t, f, clock, change)
			_, err := p.Open(ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%v", err)
			}
			if st := p.State(); st.Tries != 3 || st.Code != c.code || st.Reason != c.reason {
				t.Errorf("state %+v", st)
			}
			clean(t, err.Error()+log.String(), f)
		})
	}
	t.Run("nothing listens, then the service is there", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := ln.Addr().String()
		_ = ln.Close()
		s := startStand(t)
		f := program(t, s)
		f.service()["address"] = address
		f.write(t)
		clock := newClock()
		p, log := opener(t, f, clock)
		clock.after = func(n int) {
			if n != 3 {
				return
			}
			if st := p.State(); st.Code != "unavailable" || st.Reason != "unreachable" {
				t.Errorf("state %+v", st)
			}
			// The service comes up at the address that was silent: its connections go to the stand-in.
			ln, err := net.Listen("tcp", address)
			if err != nil {
				t.Error(err)
				return
			}
			go forward(ln, s.address)
			t.Cleanup(func() { _ = ln.Close() })
		}
		if _, err := p.Open(t.Context()); err != nil {
			t.Fatal(err)
		}
		if s.calls() != 1 || len(clock.sleeps) != 3 {
			t.Fatalf("%d calls after %d sleeps", s.calls(), len(clock.sleeps))
		}
		clean(t, log.String(), f)
	})
}

// Row 3: the token file is missing or empty, or the token lacks the audience. Nothing is sent until the token is right: it is read again
// at each try, as it is after a clock or a mount is put right.
func TestItWaitsForARightToken(t *testing.T) {
	jwt := func(aud any) string {
		claims, err := json.Marshal(map[string]any{"aud": aud})
		if err != nil {
			t.Fatal(err)
		}
		return "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".c2ln"
	}
	for _, c := range []struct {
		name, reason, audience string
		bad                    string // "" removes the file
		good                   string
	}{
		{"missing", "token_file", "", "", "a-token"},
		{"empty", "token_file", "", "\n", "a-token"},
		{"another audience", "token_audience", "seal.example", jwt("other.example"), jwt("seal.example")},
		{"another audience in a list", "token_audience", "seal.example", jwt([]string{"other.example"}), jwt([]string{"x", "seal.example"})},
		{"not a JWT", "token_audience", "seal.example", "a-token", jwt("seal.example")},
		{"no audience", "token_audience", "seal.example", jwt(nil), jwt("seal.example")},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := startStand(t)
			f := program(t, s)
			if c.audience != "" {
				f.service()["audience"] = c.audience
				f.write(t)
			}
			token := filepath.Join(f.dir, "token")
			if c.bad == "" {
				if err := os.Remove(token); err != nil {
					t.Fatal(err)
				}
			} else {
				sockettest.WriteFile(t, token, []byte(c.bad))
			}
			clock := newClock()
			p, log := opener(t, f, clock)
			clock.after = func(n int) {
				if n != 2 {
					return
				}
				if st := p.State(); st.Reason != c.reason {
					t.Errorf("state %+v", st)
				}
				f.token(t, c.good)
			}
			if _, err := p.Open(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s.calls() != 1 || s.auth[0] != "Bearer "+c.good {
				t.Fatalf("%d calls, %q", s.calls(), s.auth)
			}
			clean(t, log.String(), f, c.good)
			if strings.TrimSpace(c.bad) != "" {
				clean(t, log.String(), f, c.bad)
			}
		})
	}
}

func TestTheWaitGrowsToHalfAMinuteAndIsSaidEveryFiveMinutes(t *testing.T) {
	s := startStand(t)
	f := program(t, s)
	var answers []error
	for range 150 {
		answers = append(answers, says(connect.CodeUnavailable, "keys"))
	}
	// The reason changes once, near the end.
	for range 3 {
		answers = append(answers, says(connect.CodeUnavailable, "store"))
	}
	s.next(answers...)
	clock := newClock()
	start := clock.Now()
	p, log := opener(t, f, clock)
	if _, err := p.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i, d := range clock.sleeps {
		most := 30 * time.Second
		if i < len(want) {
			most = want[i] * time.Second
		}
		if d > most || d <= most-most/5 {
			t.Errorf("sleep %d: %v, want at most %v and more than four fifths of it", i, d, most)
		}
	}
	took := clock.Now().Sub(start)
	if took < time.Hour {
		t.Fatalf("the test waited %v only", took)
	}
	waiting := strings.Count(log.String(), "waiting for the key service")
	// The first, one for each five minutes (a line comes at the first try after them, so at most 30 s later), and the change.
	if low, high := int(took/(5*time.Minute+30*time.Second)), int(took/(5*time.Minute))+2; waiting < low || waiting > high {
		t.Errorf("%d lines in %v, want %d to %d", waiting, took, low, high)
	}
	for _, part := range []string{"since=2030-01-01T00:00:00Z", "tries=1 ", "code=unavailable", "reason=keys", "reason=store", "the keys are open"} {
		if !strings.Contains(log.String(), part) {
			t.Errorf("no %q in the log", part)
		}
	}
	clean(t, log.String(), f)
}

func TestAJobStopsAtItsLongestWait(t *testing.T) {
	s := startStand(t)
	f := program(t, s)
	f.settings["maxWait"] = "5m"
	f.write(t)
	var answers []error
	for range 100 {
		answers = append(answers, says(connect.CodeUnavailable, "keys"))
	}
	s.next(answers...)
	clock := newClock()
	start := clock.Now()
	p, log := opener(t, f, clock)
	_, err := p.Open(t.Context())
	if !errors.Is(err, ErrMaxWait) {
		t.Fatalf("%v", err)
	}
	if took := clock.Now().Sub(start); took != 5*time.Minute {
		t.Errorf("it waited %v", took)
	}
	clean(t, err.Error()+log.String(), f)
}

// The caller's context stops a wait, a call that hangs and a handshake that never ends, and nothing stays behind.
func TestTheContextStopsItAndNothingStays(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = silent.Close() })
	held := make(chan net.Conn, 100)
	go func() {
		for {
			c, err := silent.Accept()
			if err != nil {
				return
			}
			held <- c
		}
	}()
	s := startStand(t)
	f := program(t, s)
	before := runtime.NumGoroutine()

	// A long sleep, a silent peer and an open service.
	for _, c := range []struct {
		address string
		answers []error
		opens   bool
	}{
		{s.address, []error{says(connect.CodeUnavailable, "keys"), says(connect.CodeUnavailable, "keys"), says(connect.CodeUnavailable, "keys")}, false},
		{silent.Addr().String(), nil, false},
		{s.address, nil, true},
	} {
		s.next(c.answers...)
		f.service()["address"] = c.address
		f.write(t)
		p, _ := opener(t, f, nil, func(o *Options) { o.clock, o.tryTimeout = nil, 0 })
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		began := time.Now()
		_, err := p.Open(ctx)
		cancel()
		if c.opens != (err == nil) || (!c.opens && !errors.Is(err, context.DeadlineExceeded)) {
			t.Fatalf("%v", err)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Fatalf("it took %v", took)
		}
	}
	for len(held) > 0 {
		_ = (<-held).Close()
	}
	var now int
	for range 200 {
		if now = runtime.NumGoroutine(); now <= before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	stacks := make([]byte, 1<<20)
	t.Fatalf("%d goroutines, %d before:\n%s", now, before, stacks[:runtime.Stack(stacks, true)])
}
