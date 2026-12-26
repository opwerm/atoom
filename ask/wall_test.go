package ask_test

import (
	"strings"
	"testing"

	"atoom.id/ask"
)

// The machine slept: the wall clock is past the expiry, the clock of the process is not.
func TestAQuestionExpiresByTheWallClockToo(t *testing.T) {
	r := start(t)
	jump := r.s.JumpWall()
	id := r.ask(me, "")
	other := r.ask(me, "")
	jump(ask.DefaultExpiry)
	want(t, r.press(id, 0), ask.TooLate)
	want(t, r.state(me, id), "expired")
	// What admits a new question ends the expired ones too, and their places are free.
	want(t, r.state(me, other), "expired")
	if got := r.ask(me, ""); len(got) != 22 {
		t.Error(got)
	}
}

// Anybody who can press causes these lines, so there are only so many of them a minute.
func TestTheLinesAboutPressesAreLimited(t *testing.T) {
	r := start(t)
	id := r.ask(me, "")
	for range 100 {
		want(t, r.s.Answer(ask.Press{ID: id, Choice: 0, Person: "7", Reference: "m1"}), ask.NotListed)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := strings.Count(r.log.String(), "a press changed nothing"); n != 20 {
		t.Error(n, "lines")
	}
}
