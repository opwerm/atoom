package openai

import "testing"

func TestTheSampleOfMP3IsAnMP3File(t *testing.T) {
	if _, sent, ok := kindOf(silentMP3()); !ok || len(sent) != len(silentMP3()) {
		t.Error("the sample of MP3 is not an MP3 file")
	}
}

// Every kind has a sample, which the driver itself takes for that kind, and FLAC's says half a second.
func TestEveryKindHasASample(t *testing.T) {
	for _, mediaType := range MediaTypes() {
		data := silent(mediaType)
		k, sent, ok := kindOf(data)
		if !ok || k.mediaType != mediaType || len(sent) != len(data) {
			t.Errorf("%s: the sample of %d bytes is taken for %q, %v", mediaType, len(data), k.mediaType, ok)
		}
	}
	if ms, ok := duration("audio/flac", silent("audio/flac")); !ok || ms != 500 {
		t.Errorf("the FLAC sample is %d ms, %v", ms, ok)
	}
}
