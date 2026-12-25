package transcribe_test

import (
	"strings"
	"testing"

	"atoom.id/transcribe"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
)

func segments(texts ...string) []*transcribev1alpha1.Segment {
	var s []*transcribev1alpha1.Segment
	for _, t := range texts {
		s = append(s, &transcribev1alpha1.Segment{Text: t, Time: &transcribev1alpha1.TimeSpan{}})
	}
	return s
}

// Cut counts the text of a segment and the fixed cost of the segment itself, and cuts between characters.
func TestCut(t *testing.T) {
	kept, cut := transcribe.Cut(segments("abc", "def"), 2*transcribe.SegmentBytes+6)
	if cut || len(kept) != 2 {
		t.Errorf("all fits: %v %v", cut, kept)
	}
	kept, cut = transcribe.Cut(segments("abc", "éé"), 2*transcribe.SegmentBytes+6)
	if !cut || len(kept) != 2 || kept[1].GetText() != "é" {
		t.Errorf("cut between characters: %v %v", cut, kept)
	}
	kept, cut = transcribe.Cut(segments(strings.Repeat("a", 10), "b"), transcribe.SegmentBytes+10)
	if !cut || len(kept) != 1 {
		t.Errorf("no room for the second: %v %v", cut, kept)
	}
}

// A killed recording may be tried again; a file no engine can read may not.
func TestTheClassOfAReason(t *testing.T) {
	for reason, want := range map[string]transcribe.Class{
		transcribe.ReasonKilled: transcribe.Retry, transcribe.ReasonBroken: transcribe.Never, transcribe.ReasonDenied: transcribe.Denied,
	} {
		if class, got := transcribe.Classify(transcribe.Refuse(reason)); class != want || got != reason {
			t.Errorf("%s: class %v, reason %q", reason, class, got)
		}
	}
}
