package socket

import "time"

// SetReloadEvery sets how often a server reads its certificate again and a client its CA file, and returns the function that puts the
// old value back. For the tests only: a test that calls it does not run in parallel.
func SetReloadEvery(d time.Duration) (restore func()) {
	old := reloadEvery
	reloadEvery = d
	return func() { reloadEvery = old }
}

// SetRefusalTimeout sets the whole time of an answer to a refused call, and returns the function that puts the old value back.
// For the tests only: a test that calls it does not run in parallel, and calls it before the server starts.
func SetRefusalTimeout(d time.Duration) (restore func()) {
	old := refusalTimeout
	refusalTimeout = d
	return func() { refusalTimeout = old }
}

// SetPlaceLimits sets how long a connection keeps its place before it may be closed to make room, and the most that checking adds
// to its time, and returns the function that puts the old values back. For the tests only: a test that calls it does not run in
// parallel, and calls it before the server starts.
func SetPlaceLimits(hold, allowance time.Duration) (restore func()) {
	oldHold, oldAllowance := placeHold, checkAllowance
	placeHold, checkAllowance = hold, allowance
	return func() { placeHold, checkAllowance = oldHold, oldAllowance }
}

// SetIdleTimeout sets how long the network listener keeps an idle connection, and returns the function that puts the old value back.
// For the tests only: a test that calls it does not run in parallel, and calls it before ServeTLS.
func SetIdleTimeout(d time.Duration) (restore func()) {
	old := idleTimeout
	idleTimeout = d
	return func() { idleTimeout = old }
}
