package telegram

import "time"

// Shorten makes the driver of these options give up and pause sooner.
func Shorten(o *Options, answer, poll, slack, pause time.Duration) {
	o.tune = func(d *Driver) { d.answerTimeout, d.pollWait, d.pollSlack, d.maxPause = answer, poll, slack, pause }
}
