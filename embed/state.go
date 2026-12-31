package embed

import (
	"sync"
	"time"

	"atoom.id/common/age"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
)

// spaceState is what the driver knows of whether its server is the model of the space. One mutex holds all of it: its parts mean
// something only together.
type spaceState struct {
	mu    sync.Mutex
	now   func() time.Time
	every time.Duration // how long a pass is good

	failed   bool
	failures uint64 // counts them, so that a check sees one that came while it ran
	// away counts what may have put another server in place of the one that passed.
	away     uint64
	passes   uint64
	passed   bool
	passAway uint64 // away as it was before the reference texts of the last pass were sent
	passAt   time.Time
	said     string // the last line of the log, so that a call does not repeat it
}

// due is how long until the pass is renewed ahead of time, which is at three quarters of the time it is good for; 0 is now, as it
// is with no pass that is good.
func (p *spaceState) due() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failed || !p.passed || p.passAway != p.away {
		return 0
	}
	return max(0, p.every-p.every/4-age.Of(p.now(), p.passAt))
}

// passCount counts the passes, so that a renewal sees one that a call made.
func (p *spaceState) passCount() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.passes
}

// started is the state as a check found it, before anything was sent.
type started struct {
	away, failures uint64
	at             time.Time
}

// lost says that the server may be another one now.
func (p *spaceState) lost() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.away++
}

func (p *spaceState) awayCount() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.away
}

// doubtful says that the vectors of a call that began at since may be of another model.
func (p *spaceState) doubtful(since uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failed || p.away != since
}

// good says that a call may send with no check of its own.
func (p *spaceState) good() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	// The age by package age: a pass gets old also while the process is frozen.
	return !p.failed && p.passed && p.passAway == p.away && age.Of(p.now(), p.passAt) <= p.every
}

// said by Capabilities. An old pass is still "checked": no call failed since.
func (p *spaceState) spaceCheck() embedv1alpha1.SpaceCheck {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.failed:
		return embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED
	case p.passed && p.passAway == p.away:
		return embedv1alpha1.SpaceCheck_SPACE_CHECK_CHECKED
	}
	return embedv1alpha1.SpaceCheck_SPACE_CHECK_UNCHECKED
}

func (p *spaceState) isFailed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failed
}

func (p *spaceState) start() started {
	p.mu.Lock()
	defer p.mu.Unlock()
	return started{away: p.away, failures: p.failures, at: p.now()}
}

// pass keeps the pass of a check. False: another call found the server wrong while the check ran, and that stays. A server that was
// lost meanwhile leaves the space unchecked, since the pass counts from before.
func (p *spaceState) pass(s started) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failures != s.failures {
		return false
	}
	p.failed, p.passed, p.passAway, p.passAt, p.said = false, true, s.away, s.at, ""
	p.passes++
	return true
}

func (p *spaceState) fail() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failed = true
	p.failures++
}

// news says whether line differs from the last one.
func (p *spaceState) news(line string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	was := p.said
	p.said = line
	return was != line
}
