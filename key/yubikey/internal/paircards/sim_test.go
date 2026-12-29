//go:build linux

// The driver holds the PIN in memory that only Linux locks, so what starts it over a simulated card is for Linux.

package paircards

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/yubikeytest"
)

const (
	serialA, serialB = 33333333, 44444444
	portA, portB     = "7-1", "7-2"
)

func oneCard() []card  { return []card{{serial: serialA, port: portA}} }
func twoCards() []card { return []card{{serial: serialA, port: portA}, {serial: serialB, port: portB}} }

// simulated starts the driver over a simulated card of the serial, and keeps the simulation.
func simulated(t *testing.T, serial uint32, c pivtest.Options, sim **yubikeytest.Sim) starter {
	return func(o yubikey.Options) (*yubikey.Service, error) {
		c.Serial = serial
		s, err := yubikeytest.Start(t, yubikeytest.Options{Service: &o, Card: c})
		if err != nil {
			return nil, err
		}
		*sim = s
		return s.Service(), nil
	}
}

// restarted starts the driver again over a card that an earlier run left.
func restarted(sim *yubikeytest.Sim) starter {
	return func(yubikey.Options) (*yubikey.Service, error) { return sim.Restart(), nil }
}

// never is a driver that must not be started.
func never(t *testing.T) starter {
	return func(yubikey.Options) (*yubikey.Service, error) {
		t.Error("a driver was started")
		return nil, errors.New("not to be started")
	}
}

// stopper runs the body where it must stop, and keeps what it said.
type stopper struct {
	testing.TB
	said     strings.Builder
	cleanups []func()
}

func (s *stopper) Helper()                   {}
func (s *stopper) Cleanup(f func())          { s.cleanups = append(s.cleanups, f) }
func (s *stopper) Log(a ...any)              { _, _ = fmt.Fprintln(&s.said, a...) }
func (s *stopper) Logf(f string, a ...any)   { s.said.WriteString(fmt.Sprintf(f, a...) + "\n") }
func (s *stopper) Fatal(a ...any)            { s.Log(a...); runtime.Goexit() }
func (s *stopper) Fatalf(f string, a ...any) { s.Logf(f, a...); runtime.Goexit() }
func (s *stopper) Errorf(f string, a ...any) { s.Logf(f, a...) }

func stops(t *testing.T, starts []starter, cards []card, why string) {
	t.Helper()
	s := &stopper{TB: t}
	done := make(chan struct{})
	completed := false
	go func() {
		defer close(done)
		defer func() {
			for _, f := range slices.Backward(s.cleanups) {
				f()
			}
		}()
		pairCards(s, starts, cards)
		completed = true
	}()
	<-done
	t.Log(s.said.String())
	if completed {
		t.Fatal("the body did not stop")
	}
	if !strings.Contains(s.said.String(), why) {
		t.Fatalf("not the stop that was meant (%q)", why)
	}
}

// writes is how many commands that change a card, or that prepare a change, reached it.
func writes(s *yubikeytest.Sim) int {
	return s.Received(yubikeytest.GenerateKey) + s.Received(yubikeytest.PutData) + s.Received(yubikeytest.ChangeReference) +
		s.Received(yubikeytest.ResetRetryCounter) + s.Received(yubikeytest.SetManagementKey) + s.Received(yubikeytest.DeleteKey)
}

// untouched says that the card got no write and no management key, and its PIN has the given tries left.
func untouched(t *testing.T, s *yubikeytest.Sim, tries int) {
	t.Helper()
	if n := writes(s) + s.Received(yubikeytest.Authenticate); n != 0 {
		t.Errorf("%d commands that change the card or use a key", n)
	}
	if got := s.State().PIN.TriesLeft; got != tries {
		t.Errorf("%d tries left, not %d", got, tries)
	}
}

// oneKey says that the card got one key and no other write.
func oneKey(t *testing.T, s *yubikeytest.Sim) {
	t.Helper()
	if n := s.Received(yubikeytest.GenerateKey); n != 1 || writes(s) != 1 {
		t.Errorf("%d keys made and %d writes, not one of each", n, writes(s))
	}
}

func TestSimulatedOneCard(t *testing.T) {
	var a *yubikeytest.Sim
	pairCards(t, []starter{simulated(t, serialA, pivtest.Options{}, &a)}, oneCard())
	oneKey(t, a)
}

func TestSimulatedTwoCards(t *testing.T) {
	var a, b *yubikeytest.Sim
	pairCards(t, []starter{simulated(t, serialA, pivtest.Options{}, &a), simulated(t, serialB, pivtest.Options{}, &b)}, twoCards())
	oneKey(t, a)
	oneKey(t, b)
}

// A second run with reuse finds the keys that the first made.
func TestSimulatedSecondRunWithReuse(t *testing.T) {
	var a, b *yubikeytest.Sim
	starts := []starter{simulated(t, serialA, pivtest.Options{}, &a), simulated(t, serialB, pivtest.Options{}, &b)}
	t.Run("first", func(t *testing.T) { pairCards(t, starts, twoCards()) })
	cards := twoCards()
	cards[0].reuse, cards[1].reuse = true, true
	t.Run("second", func(t *testing.T) { pairCards(t, []starter{restarted(a), restarted(b)}, cards) })
	oneKey(t, a)
	oneKey(t, b)
}

// A key in the slot of one card, and no word about reuse: NEITHER card gets a PIN or a write.
func TestATakenSlotStopsBoth(t *testing.T) {
	for i := range 2 {
		t.Run("on "+label(i), func(t *testing.T) {
			var taken, empty *yubikeytest.Sim
			serials := []uint32{serialA, serialB}
			// An earlier run leaves a key on the card that is to be the i-th.
			t.Run("earlier", func(t *testing.T) {
				c := twoCards()[i]
				pairCards(t, []starter{simulated(t, serials[i], pivtest.Options{}, &taken)}, []card{c})
			})
			made, used := writes(taken), taken.Received(yubikeytest.Authenticate)
			starts := make([]starter, 2)
			starts[i] = restarted(taken)
			starts[1-i] = simulated(t, serials[1-i], pivtest.Options{}, &empty)
			stops(t, starts, twoCards(), "card "+label(i)+": slot 9d is taken")
			untouched(t, empty, 3)
			if writes(taken) != made || taken.Received(yubikeytest.Authenticate) != used || taken.State().PIN.TriesLeft != 3 {
				t.Error("the card with the key was written or used")
			}
		})
	}
}

func TestAPINThatIsNotTheFactoryOneOnBStopsBoth(t *testing.T) {
	var a, b *yubikeytest.Sim
	stops(t, []starter{simulated(t, serialA, pivtest.Options{}, &a), simulated(t, serialB, pivtest.Options{PIN: "654321"}, &b)},
		twoCards(), "card B: it says that its PIN or its management key is not the factory one")
	untouched(t, a, 3)
	untouched(t, b, 3)
}

func TestAManagementKeyThatIsNotTheFactoryOneOnBStopsBoth(t *testing.T) {
	var a, b *yubikeytest.Sim
	stops(t, []starter{simulated(t, serialA, pivtest.Options{}, &a), simulated(t, serialB, pivtest.Options{ManagementKey: []byte("123456789012345678901234")}, &b)},
		twoCards(), "card B: it says that its PIN or its management key is not the factory one")
	untouched(t, a, 3)
	untouched(t, b, 3)
}

// spent starts a driver and spends one try of the PIN before the body sees the card.
func spent(t *testing.T, inner starter) starter {
	return func(o yubikey.Options) (*yubikey.Service, error) {
		svc, err := inner(o)
		if err == nil && svc.Unlocker().Unlock(context.Background(), []byte("999999"), yubikey.PINHoldSession) == nil {
			t.Error("the wrong PIN was taken")
		}
		return svc, err
	}
}

func TestACounterThatIsNotFullStopsBeforeAnyWrite(t *testing.T) {
	var a, b *yubikeytest.Sim
	stops(t, []starter{spent(t, simulated(t, serialA, pivtest.Options{}, &a))}, oneCard(), "card A: the PIN counter is not full")
	untouched(t, a, 2)
	stops(t, []starter{simulated(t, serialA, pivtest.Options{}, &a), spent(t, simulated(t, serialB, pivtest.Options{}, &b))},
		twoCards(), "card B: the PIN counter is not full")
	untouched(t, a, 3)
	untouched(t, b, 2)
}

func TestAnotherSerialStops(t *testing.T) {
	var a, b *yubikeytest.Sim
	cards := oneCard()
	cards[0].serial++
	stops(t, []starter{simulated(t, serialA, pivtest.Options{}, &a)}, cards, "no PIN sent, nothing written")
	cards = twoCards()
	cards[1].serial++
	stops(t, []starter{simulated(t, serialA, pivtest.Options{}, &a), simulated(t, serialB, pivtest.Options{}, &b)},
		cards, "card B: the driver refuses it")
	untouched(t, a, 3)
}

func TestTheSameCardTwiceOpensNothing(t *testing.T) {
	for _, cards := range [][]card{
		{{serial: serialA, port: portA}, {serial: serialA, port: portB}},
		{{serial: serialA, port: portA}, {serial: serialB, port: portA}},
		{{serial: serialA}},
		{{port: portA}},
		{},
	} {
		starts := make([]starter, len(cards))
		for i := range starts {
			starts[i] = never(t)
		}
		stops(t, starts, cards, "nothing was opened")
	}
}

func TestTheDriversAreGivenTheSerialAndThePort(t *testing.T) {
	var got []card
	keep := func(o yubikey.Options) (*yubikey.Service, error) {
		got = append(got, card{serial: o.Serial, port: o.PortPath})
		return nil, errors.New("stop here")
	}
	stops(t, []starter{keep, never(t)}, twoCards(), "stop here")
	if !slices.Equal(got, twoCards()[:1]) {
		t.Fatalf("%v", got)
	}
}

func TestTheEnvironment(t *testing.T) {
	names := []string{"ATOOMTEST_SERIAL_A", "ATOOMTEST_PORT_A", "ATOOMTEST_REUSE_A", "ATOOMTEST_SERIAL_B", "ATOOMTEST_PORT_B", "ATOOMTEST_REUSE_B"}
	set := func(v []string) {
		for i, n := range names {
			t.Setenv(n, v[i])
		}
	}
	for _, v := range [][]string{
		{"", "", "", "", "", ""},
		{"", "7-1", "", "", "", ""},
		{"0", "7-1", "", "", "", ""},
		{"x", "7-1", "", "", "", ""},
		{"-1", "7-1", "", "", "", ""},
		{"1", "", "", "", "", ""},
		{"1", "usb7", "", "", "", ""},
		{"1", "7-1:1.0", "", "", "", ""},
		{"1", "../7-1", "", "", "", ""},
		{"1", "7-1", "yes", "", "", ""},
		{"1", "7-1", "0", "", "", ""},
		{"", "", "", "2", "7-2", ""},
		{"1", "7-1", "", "2", "", ""},
		{"1", "7-1", "", "", "7-2", ""},
		{"1", "7-1", "", "", "", "1"},
		{"1", "7-1", "", "1", "7-2", ""},
		{"1", "7-1", "", "2", "7-1", ""},
	} {
		set(v)
		if cards, err := named(); err == nil || cards != nil || !strings.Contains(err.Error(), "nothing was opened") {
			t.Errorf("%q: %v", v, err)
		}
	}
	set([]string{"1", "7-1", "", "", "", ""})
	if cards, err := named(); err != nil || !slices.Equal(cards, []card{{serial: 1, port: "7-1"}}) {
		t.Error(cards, err)
	}
	set([]string{"1", "7-1", "1", "2", "7-2", ""})
	if cards, err := named(); err != nil || !slices.Equal(cards, []card{{serial: 1, port: "7-1", reuse: true}, {serial: 2, port: "7-2"}}) {
		t.Error(cards, err)
	}
}
