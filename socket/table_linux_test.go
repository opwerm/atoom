package socket

import (
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// entry is one limit of common/testdata/limits.json. The Rust test is socket/src/table_tests.rs.
type entry struct {
	Name      string `json:"name"`
	Default   *int64 `json:"default"`
	DefaultGo *int64 `json:"default_go"`
	Least     *int64 `json:"least"`
	Greatest  *int64 `json:"greatest"`
	Value     *int64 `json:"value"`
	Go        any    `json:"go"` // the name of a setting, or the value of a fixed limit
}

func limitList(t *testing.T) (settings, fixed map[string]entry) {
	t.Helper()
	raw, err := os.ReadFile("../common/testdata/limits.json")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Settings []entry `json:"settings"`
		Fixed    []entry `json:"fixed"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	byName := func(es []entry) map[string]entry {
		m := map[string]entry{}
		for _, e := range es {
			m[e.Name] = e
		}
		return m
	}
	return byName(list.Settings), byName(list.Fixed)
}

func TestTheSettingsAreThoseOfTheList(t *testing.T) {
	list, _ := limitList(t)
	unix, err := newLimits(0, 0, 0, DefaultMaxConcurrentStreams)
	if err != nil {
		t.Fatal(err)
	}
	g := newGate(nil, 0, 0, slog.New(slog.DiscardHandler)).(*gate)
	read, err := readMaxBytes(0)
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[string]int64{
		"streams_network":  DefaultTLSMaxConcurrentStreams,
		"streams_unix":     int64(unix.streams),
		"frame":            int64(unix.frame),
		"answer_time":      unix.answer.Milliseconds(),
		"receive_window":   DefaultReceiveWindow,
		"max_unaccepted":   int64(g.max),
		"accept_time":      g.timeout.Milliseconds(),
		"read_message":     read,
		"default_deadline": Config{}.DefaultDeadline.Milliseconds(),
	}
	if want, got := slices.Sorted(maps.Keys(defaults)), slices.Sorted(maps.Keys(list)); !slices.Equal(want, got) {
		t.Fatalf("the settings of the list are %v, those of the test %v", got, want)
	}
	for name, got := range defaults {
		want := list[name].Default
		if want == nil {
			want = list[name].DefaultGo
		}
		if want == nil || *want != got {
			t.Errorf("%s: the default is %d, the list has %v", name, got, want)
		}
	}

	// The bounds: the least and the greatest are taken, one below and one above are refused.
	bounds := map[string]func(int) error{
		"streams_network": func(v int) error { _, err := newLimits(v, 0, 0, DefaultTLSMaxConcurrentStreams); return err },
		"streams_unix":    func(v int) error { _, err := newLimits(v, 0, 0, DefaultMaxConcurrentStreams); return err },
		"frame":           func(v int) error { _, err := newLimits(0, v, 0, DefaultMaxConcurrentStreams); return err },
	}
	for name, set := range bounds {
		least, greatest := int(*list[name].Least), int(*list[name].Greatest)
		if set(least) != nil || set(greatest) != nil || set(greatest+1) == nil {
			t.Errorf("%s: the code does not take %d to %d", name, least, greatest)
		}
		below := least - 1
		if below == 0 {
			below = -1 // 0 is the default
		}
		if set(below) == nil {
			t.Errorf("%s: %d is taken", name, below)
		}
	}
	window := list["receive_window"]
	for _, c := range []struct {
		window int64
		taken  bool
	}{{*window.Least, true}, {*window.Greatest, true}, {*window.Least - 1, false}, {*window.Greatest + 1, false}} {
		// There is no certificate at these paths, so a configuration whose window is taken fails for that.
		_, err := ListenTLS(TLSConfig{
			Listen: "127.0.0.1:0", CertFile: "none", KeyFile: "none", ReceiveWindow: int(c.window),
			Authenticator: TokenAuthenticator(nil), Allow: AllowCaller(func(Caller, string) string { return "" }),
		})
		if err == nil || strings.Contains(err.Error(), "ReceiveWindow") == c.taken {
			t.Errorf("receive_window %d: %v", c.window, err)
		}
	}
	if off := newGate(nil, -1, -1, slog.New(slog.DiscardHandler)).(*gate); off.max != 0 || off.timeout != 0 {
		t.Errorf("a negative value leaves %d places and %v", off.max, off.timeout)
	}
	if least := int(*list["max_unaccepted"].Least); newGate(nil, least, 0, slog.New(slog.DiscardHandler)).(*gate).max != least {
		t.Errorf("max_unaccepted %d is not taken", least)
	}
}

func TestTheFixedLimitsAreThoseOfTheList(t *testing.T) {
	_, list := limitList(t)
	ms := time.Duration.Milliseconds
	fixed := map[string]any{
		"refused_call_time":         ms(refusalTimeout),
		"idle_time":                 ms(idleTimeout),
		"handshake_and_head_time":   ms(headerTimeout),
		"header_block_network":      int64(maxHeaderBytes),
		"http1_head_network":        int64(maxHeaderBytes),
		"http1_head_unix":           int64(http.DefaultMaxHeaderBytes),
		"answer_piece_http2":        int64(answerPiece),
		"answer_piece_http1":        int64(answerPiece1),
		"unsent_bytes":              int64(unsentLowat),
		"calls_of_one_unaccepted":   int64(callsOfOne),
		"bytes_of_one_unaccepted":   int64(bytesOfOne),
		"checking_allowance":        ms(checkAllowance),
		"place_kept":                ms(placeHold),
		"line_per_place":            int64(waitingPerPlace),
		"line_share_of_files":       int64(lineShareOfFiles),
		"line_at_least":             int64(lineAtLeast),
		"line_without_a_file_limit": int64(lineUnread),
		"listen_queue":              nil,
		"accept_pause_first":        ms(acceptRetryFirst),
		"accept_pause_longest":      ms(acceptRetryMost),
		"log_interval":              ms(gateLogEvery),
		"leave_time":                ms(goAwayGrace),
		"shutdown_grace":            ms(DefaultShutdownGrace),
	}
	if want, got := slices.Sorted(maps.Keys(fixed)), slices.Sorted(maps.Keys(list)); !slices.Equal(want, got) {
		t.Fatalf("the fixed limits of the list are %v, those of the test %v", got, want)
	}
	for name, got := range fixed {
		var want any
		switch e := list[name]; {
		case e.Value != nil:
			want = *e.Value
		case e.Go != nil:
			n, ok := e.Go.(float64)
			if !ok {
				t.Errorf("%s: the value of Go is %v", name, e.Go)
				continue
			}
			want = int64(n)
		}
		if want != got {
			t.Errorf("%s: the code has %v, the list %v", name, got, want)
		}
	}
}
