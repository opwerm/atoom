package openai_test

import (
	"slices"
	"strings"
	"testing"

	"atoom.id/transcribe"
	"atoom.id/transcribe/openai"
	"atoom.id/transcribe/openai/internal/speechtest"
)

// extensions are the names the server is given, by the kind of the bytes.
var extensions = map[string]string{
	"audio/ogg": "ogg", "audio/wav": "wav", "audio/mpeg": "mp3", "audio/flac": "flac", "audio/mp4": "m4a", "audio/webm": "webm",
}

// kindLines are the lines of the log about the kind of a recording, without their time and level.
func kindLines(logs *logged) []string {
	var out []string
	for line := range strings.Lines(logs.text()) {
		if i := strings.Index(line, `msg="transcribe-openai:`); i >= 0 {
			out = append(out, strings.TrimSpace(line[i:]))
		}
	}
	return out
}

// Every kind that can be declared, and one that is not taken, against every kind the bytes can have: the recording is sent as
// what it is, and a line of closed words says when that is not what was named.
func TestTheDeclaredKindAndTheSeenKind(t *testing.T) {
	const other = "audio/x-secret"
	for _, declared := range append(openai.MediaTypes(), other) {
		for _, seen := range append(openai.MediaTypes(), "none", "playlist") {
			t.Run(declared+" "+seen, func(t *testing.T) {
				stand, logs := &speechtest.Server{}, &logged{}
				c := serve(t, options(t, stand, logs))
				var data []byte
				size := 0
				switch seen {
				case "none":
					data = []byte("no recording at all")
				case "playlist":
					data = speechtest.File("audio/ogg", "\nffconcat\n")
				case "audio/mpeg":
					// The tag is taken off, whatever was named.
					data = speechtest.File(seen, "a")
					size, data = len(data), append([]byte("ID3\x04\x00\x00\x00\x00\x00\x02\x00\x00"), data...)
				default:
					data = speechtest.File(seen, "a")
					size = len(data)
				}
				_, err := send(t, c, declared, data)
				_, reason := transcribe.Classify(err)
				got, lines := stand.Seen(), kindLines(logs)
				// The gate refuses a type that is not taken, before the bytes, and the driver sees none of them.
				if declared == other {
					if reason != transcribe.ReasonKind || len(got) != 0 || len(lines) != 0 {
						t.Errorf("%v, %d requests, %q", err, len(got), lines)
					}
					return
				}
				if seen == "none" || seen == "playlist" {
					want := []string{`msg="transcribe-openai: a recording is refused for its kind" declared=` + declared + " seen=" + seen}
					if reason != transcribe.ReasonKind || len(got) != 0 || !slices.Equal(lines, want) {
						t.Errorf("%v, %d requests, %q", err, len(got), lines)
					}
					return
				}
				var want []string
				if seen != declared {
					want = []string{`msg="transcribe-openai: a recording is sent as another kind than declared" declared=` + declared + " seen=" + seen}
				}
				if err != nil || len(got) != 1 || got[0].Name != "audio."+extensions[seen] || got[0].Size != size || !slices.Equal(lines, want) {
					t.Errorf("%v, %+v, %q", err, got, lines)
				}
			})
		}
	}
}

// The length and the sample are those of the kind the bytes have.
func TestTheLengthAndTheSampleFollowTheSeenKind(t *testing.T) {
	stand, logs := &speechtest.Server{}, &logged{}
	o := options(t, stand, logs)
	o.DurationMs, o.MaxDurationMs = 1000, 2000
	c := serve(t, o)
	_, err := send(t, c, "audio/ogg", speechtest.File("audio/wav", strings.Repeat("a", 3*32000)))
	if _, reason := transcribe.Classify(err); reason != transcribe.ReasonBound || len(stand.Seen()) != 0 {
		t.Fatalf("%v, %d requests", err, len(stand.Seen()))
	}
	// A recording that is not sent is not said to be sent: here the server is not there.
	o.Client.Address = "http://127.0.0.1:1"
	_, err = send(t, serve(t, o), "audio/ogg", speechtest.File("audio/wav", "a"))
	if _, reason := transcribe.Classify(err); reason != transcribe.ReasonEngine {
		t.Fatal(err)
	}
	if lines := kindLines(logs); len(lines) != 0 {
		t.Errorf("%q", lines)
	}
	_, err = send(t, c, "audio/ogg", speechtest.File("audio/mp4", "!400 x"))
	seen := stand.Seen()
	if _, reason := transcribe.Classify(err); reason != transcribe.ReasonBroken || len(seen) != 2 || seen[1].Name != "audio.m4a" {
		t.Errorf("%v, %+v", err, seen)
	}
}

// The word of a playlist is refused under every declared type, whatever structure it stands in.
func TestAPlaylistWordIsRefusedUnderEveryDeclaredKind(t *testing.T) {
	stand := &speechtest.Server{}
	c := serve(t, options(t, stand, &logged{}))
	for _, word := range []string{"<MPD", "#EXTM3U", "ffconcat", "<CompositionPlaylist", "c=IN IP"} {
		for _, declared := range append(openai.MediaTypes(), "audio/x-other") {
			for _, seen := range openai.MediaTypes() {
				_, err := send(t, c, declared, speechtest.File(seen, "\n"+word+"\n"))
				if _, reason := transcribe.Classify(err); reason != transcribe.ReasonKind || len(stand.Seen()) != 0 {
					t.Errorf("%q in %s as %s: %v", word, seen, declared, err)
				}
			}
		}
	}
}
