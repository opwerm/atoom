package openai_test

import (
	"strings"
	"testing"

	"atoom.id/transcribe"
	"atoom.id/transcribe/openai/internal/speechtest"
)

// An ID3v2 tag in front of Ogg or FLAC is taken off as one of MP3 is, and what is behind it is judged and sent.
func TestATagInFrontOfOggAndFLAC(t *testing.T) {
	const tag = "ID3\x04\x00\x00\x00\x00\x00\x02\x00\x00"
	for mediaType, name := range map[string]string{"audio/ogg": "audio.ogg", "audio/flac": "audio.flac"} {
		file := string(speechtest.File(mediaType, "a"))
		for what, c := range map[string]struct {
			data string
			sent bool
		}{
			"a tag":                  {tag + file, true},
			"two padded tags":        {tag + "\x00\x00" + tag + file, true},
			"a playlist word":        {tag + string(speechtest.File(mediaType, "\nffconcat\n")), false},
			"a playlist":             {tag + "#EXTM3U\n", false},
			"nothing known":          {tag + "no recording", false},
			"too much padding":       {tag + strings.Repeat("\x00", 64<<10+1) + file, false},
			"a tag past the end":     {"ID3\x04\x00\x00\x7f\x7f\x7f\x7f" + file, false},
			"a tag of a bad version": {"ID3\xff\x00\x00\x00\x00\x00\x00" + file, false},
		} {
			t.Run(mediaType+" "+what, func(t *testing.T) {
				stand := &speechtest.Server{}
				_, err := send(t, serve(t, options(t, stand, &logged{})), mediaType, []byte(c.data))
				got := stand.Seen()
				if !c.sent {
					if _, reason := transcribe.Classify(err); reason != transcribe.ReasonKind || len(got) != 0 {
						t.Errorf("%v, %d requests", err, len(got))
					}
					return
				}
				if err != nil || len(got) != 1 || got[0].Name != name || got[0].Size != len(file) || got[0].Text != "a" {
					t.Errorf("%v, %+v", err, got)
				}
			})
		}
	}
}

// The length and the sample are those of what is behind the tag.
func TestTheLengthAndTheSampleBehindATag(t *testing.T) {
	const tag = "ID3\x04\x00\x00\x00\x00\x00\x00"
	stand := &speechtest.Server{}
	o := options(t, stand, &logged{})
	o.DurationMs, o.MaxDurationMs = 1000, 2000
	c := serve(t, o)
	// STREAMINFO of 16 kHz and 48000 samples: three seconds.
	long := []byte(tag + string(speechtest.File("audio/flac", "a")))
	copy(long[len(tag)+18:], "\x03\xe8\x00\xf0\x00\x00\xbb\x80")
	_, err := send(t, c, "audio/flac", long)
	if _, reason := transcribe.Classify(err); reason != transcribe.ReasonBound || len(stand.Seen()) != 0 {
		t.Fatalf("%v, %d requests", err, len(stand.Seen()))
	}
	_, err = send(t, c, "audio/mpeg", []byte(tag+string(speechtest.File("audio/flac", "!400 x"))))
	seen := stand.Seen()
	if _, reason := transcribe.Classify(err); reason != transcribe.ReasonBroken || len(seen) != 2 || seen[1].Name != "audio.flac" {
		t.Errorf("%v, %+v", err, seen)
	}
}
