package main

import (
	"io"
	"testing"
	"time"

	"atoom.id/common/nodump"
)

// The sweep runs once a day, and as often as an age of less than a day.
func TestHowOftenTheSweepRuns(t *testing.T) {
	for after, want := range map[time.Duration]time.Duration{
		7 * 24 * time.Hour: 24 * time.Hour,
		24 * time.Hour:     24 * time.Hour,
		2 * time.Hour:      2 * time.Hour,
		time.Minute:        time.Minute,
	} {
		if got := every(after); got != want {
			t.Errorf("an age of %s: every %s, want %s", after, got, want)
		}
	}
}

// The flags that bound the files and end the unfinished uploads.
func TestTheSettingsOfUploads(t *testing.T) {
	for name, c := range map[string]struct {
		flags        []string
		file, upload int64
		sweep        time.Duration
		refused      bool
	}{
		"none":             {sweep: 7 * 24 * time.Hour},
		"no sweep":         {flags: []string{"--unfinished-after", "0"}},
		"an age":           {flags: []string{"--unfinished-after", "1h"}, sweep: time.Hour},
		"a bound of files": {flags: []string{"--max-file-bytes", "100"}, file: 100, sweep: 7 * 24 * time.Hour},
		"both bounds":      {flags: []string{"--max-file-bytes", "100", "--max-upload-bytes", "200"}, file: 100, upload: 200, sweep: 7 * 24 * time.Hour},
		"a negative one":   {flags: []string{"--max-upload-bytes", "-1"}, refused: true},
		"a bound of none":  {flags: []string{"--max-file-bytes", "0"}, refused: true},
	} {
		var sweep time.Duration
		var allow bool
		args := append([]string{"--socket", "s", "--root", "r"}, c.flags...)
		o, _, err := settings(args, &nodump.Options{}, &telemetry{}, &allow, &sweep, io.Discard)
		switch {
		case c.refused:
			if err == nil {
				t.Errorf("%s: accepted", name)
			}
		case err != nil:
			t.Errorf("%s: %v", name, err)
		case o.MaxFileBytes != c.file || o.MaxUploadBytes != c.upload || sweep != c.sweep:
			t.Errorf("%s: files %d, uploads %d, sweep %s", name, o.MaxFileBytes, o.MaxUploadBytes, sweep)
		}
	}
}
