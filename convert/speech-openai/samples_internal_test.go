package speechopenai

import "testing"

func TestTheSampleOfMP3IsAnMP3File(t *testing.T) {
	if _, sent, ok := kindOf(silentMP3()); !ok || len(sent) != len(silentMP3()) {
		t.Error("the sample of MP3 is not an MP3 file")
	}
}
