package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/cleantext"
	"atoom.id/common/refusal"
	"atoom.id/transcribe"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
)

var cases = []testCase{
	{"capabilities_are_set_and_the_same_twice", capabilities},
	{"known_words_are_at_their_times", knownWords},
	{"answers_name_the_engine_and_the_build", engineAndBuild},
	{"a_recording_without_speech_has_no_segment_and_no_language", noSpeech},
	{"never_empty_input", emptyInput},
	{"never_another_kind", anotherKind},
	{"never_a_truncated_file", truncated},
	{"never_random_bytes_after_a_good_start", garbled},
	{"never_over_the_input_limit", overInput},
	{"a_recording_over_the_time_limit_is_input_cut", inputCut},
	{"text_over_the_limit_is_cut", textCut},
	{"request_without_a_source_first", noSource},
	{"request_with_two_sources", twoSources},
	{"request_with_no_media_type", noMediaTypeAtAll},
	{"request_with_fewer_bytes_than_size", fewerBytes},
	{"request_with_more_bytes_than_size", moreBytes},
	{"text_holds_no_control_characters", controls},
	{"no_refusal_holds_a_word_of_the_recording", noEcho},
	{"a_call_cancelled_while_bytes_are_sent", cancelledSending},
	{"a_call_cancelled_while_the_engine_runs", cancelledConverting},
	{"a_stalled_upload_frees_its_place", stalledUpload},
	{"many_calls_at_once_answer_or_say_busy", manyCalls},
	{"a_good_file_works_after_every_bad_file", goodAfterBad},
	{"a_large_answer_arrives_whole", largeAnswer},
	{"a_recording_is_not_sent_further_than_allowed", furtherThanAllowed},
}

func reader(b []byte) io.Reader { return bytes.NewReader(b) }

// words are the words of known recordings.
var words = []string{"amsterdam", "rotterdam", "utrecht"}

// repeated is a text of about n bytes, of words with a character of two bytes.
func repeated(n int) string {
	const unit = "abé "
	return strings.Repeat(unit, n/len(unit)+1)
}

// stretchText is about the most text the kit puts into one stretch of speech of a long recording.
const stretchText = 64 << 10

// stretches is how many stretches of speech the kit may put into a recording without passing the time limit, at most most.
func (r *run) stretches(most int) int {
	if limit := r.caps.GetLimits().GetDurationMs(); limit > 0 {
		most = min(most, int(limit/1000)) //nolint:gosec // bounded by most
	}
	return max(most, 1)
}

// spread is a text of at least n bytes in the stretches of a recording, each of about stretchText bytes; a driver whose time limit
// takes fewer gets larger stretches.
func (r *run) spread(n int) []string {
	parts := r.stretches((n + stretchText - 1) / stretchText)
	texts := make([]string, parts)
	for i := range texts {
		texts[i] = repeated(n / parts)
	}
	return texts
}

func capabilities(r *run) {
	c := r.caps
	if len(r.missing) > 0 {
		r.errorf("the kit makes no files of the declared media types %q", r.missing)
	}
	types := slices.Clone(c.GetMediaTypes())
	slices.Sort(types)
	if len(types) == 0 || slices.Contains(types, "") || len(slices.Compact(slices.Clone(types))) != len(types) {
		r.errorf("media types %q", c.GetMediaTypes())
	}
	if c.GetEngine().GetName() == "" || c.GetEngine().GetVersion() == "" {
		r.errorf("the engine has no name or no version: %v", c.GetEngine())
	}
	l := c.GetLimits()
	if l.GetInputBytes() == 0 || l.GetConcurrency() == 0 {
		r.errorf("input_bytes and concurrency are limits of every driver: %v", l)
	}
	if l.GetTextBytes() == 0 || l.GetTextBytes() > transcribe.MaxTextBytes {
		r.errorf("text_bytes %d, want 1 to %d", l.GetTextBytes(), transcribe.MaxTextBytes)
	}
	if c.GetBuild() == "" {
		r.errorf("no build")
	}
	ctx, cancel := r.callContext()
	defer cancel()
	again, err := r.c.Capabilities(ctx, connect.NewRequest(&transcribev1alpha1.CapabilitiesRequest{}))
	if err != nil {
		r.fatalf("Capabilities: %w", err)
	}
	if !proto.Equal(again.Msg, c) {
		r.errorf("Capabilities answered %v and then %v", c, again.Msg)
	}
}

func knownWords(r *run) {
	f := r.file(words[:r.stretches(len(words))]...)
	res := r.good("a recording of known words", f.Data)
	if len(res.GetSegments()) != len(f.Times) {
		r.fatalf("%d segments for %d stretches of speech", len(res.GetSegments()), len(f.Times))
	}
	for i, s := range res.GetSegments() {
		if !strings.Contains(s.GetText(), words[i]) {
			r.errorf("segment %d does not hold the word of stretch %d", i+1, i+1)
		}
		if !proto.Equal(s.GetTime(), f.Times[i]) {
			r.errorf("segment %d is at %v, want %v", i+1, s.GetTime(), f.Times[i])
		}
		for what, v := range map[string]*float64{"confidence": s.Confidence, "no_speech": s.NoSpeech} {
			if v != nil && !(*v >= 0 && *v <= 1) {
				r.errorf("segment %d: %s is %v", i+1, what, *v)
			}
		}
	}
	if v := res.LanguageConfidence; v != nil && (res.GetLanguage() == "" || !(*v >= 0 && *v <= 1)) {
		r.errorf("language_confidence %v of the language %q", *v, res.GetLanguage())
	}
	e := res.GetExtent()
	if e.GetInputCut() || e.GetTextCut() {
		r.errorf("a small recording is marked as cut: %v", e)
	}
	if last := f.Times[len(f.Times)-1].GetEndMs(); e.GetTotalMs() != 0 && e.GetTotalMs() < last || e.GetReadMs() > e.GetTotalMs() {
		r.errorf("extent %v of a recording that says something until %d ms (0 means not known)", e, last)
	}
	r.checkUnread(e)
}

// checkUnread holds the times of speech with no text, of a driver that reports them, to their order, the recording and their
// number.
func (r *run) checkUnread(e *transcribev1alpha1.Extent) {
	times := e.GetUnread().GetTimes()
	if len(times) > transcribe.MaxUnread {
		r.errorf("%d times of unread speech, at most %d", len(times), transcribe.MaxUnread)
	}
	last := uint64(0)
	for i, t := range times {
		if t.GetStartMs() < last || t.GetEndMs() < t.GetStartMs() || e.GetTotalMs() != 0 && t.GetEndMs() > e.GetTotalMs() {
			r.errorf("unread speech %d at %v: out of order or outside the %d ms of the recording", i+1, t, e.GetTotalMs())
			return
		}
		last = t.GetEndMs()
	}
}

func engineAndBuild(r *run) {
	blank := made[[]byte](r)(r.files.Blank())
	for what, data := range map[string][]byte{"a recording of words": r.file("engine").Data, "a recording with nothing": blank} {
		res := r.good(what, data)
		if !proto.Equal(res.GetEngine(), r.caps.GetEngine()) {
			r.errorf("%s: the engine %v, Capabilities names %v", what, res.GetEngine(), r.caps.GetEngine())
		}
		if res.GetBuild() != r.caps.GetBuild() {
			r.errorf("%s: the build %q, Capabilities names %q", what, res.GetBuild(), r.caps.GetBuild())
		}
	}
}

// noSpeech hears a recording with words first, so that an engine that keeps the language of an earlier recording shows it.
func noSpeech(r *run) {
	r.good("a recording with words", r.file("before").Data)
	blank := made[[]byte](r)(r.files.Blank())
	for range 2 {
		res := r.good("a recording without speech", blank)
		if n := len(res.GetSegments()); n != 0 {
			r.errorf("%d segments", n)
		}
		if res.GetLanguage() != "" || res.LanguageConfidence != nil {
			r.errorf("no segments, so no language: %q, %v", res.GetLanguage(), res.LanguageConfidence)
		}
		if res.GetEngine().GetName() == "" || res.GetBuild() == "" {
			r.errorf("no engine or no build")
		}
		if n := len(res.GetExtent().GetUnread().GetTimes()); n != 0 {
			r.errorf("%d times of unread speech in a recording without speech", n)
		}
	}
}

func emptyInput(r *run) {
	_, err := r.raw(sourceMessage(r.source(0)))
	r.refused("empty input", err, transcribe.ReasonKind)
}

// noKind is a file of no kind a driver takes.
func noKind(marker string) []byte {
	return append([]byte("\x00\x01atoom-no-such-kind\x00"+marker+"\x00"), bytes.Repeat([]byte{0xa5, 0x00, 0x5a}, 100)...)
}

const noMediaType = "application/x-atoom-no-such-kind"

func anotherKind(r *run) {
	_, err := r.send(noKind(marker()))
	r.refused("bytes of another kind", err, transcribe.ReasonKind)
	data := r.file("elsewhere").Data
	s := r.source(len(data))
	s.MediaType = noMediaType
	_, err = r.raw(sourceMessage(s), chunkMessage(data))
	r.refused("a media type that is not declared", err, transcribe.ReasonKind)
}

// A damaged file is broken or kind; killed when the driver has no way to tell it from a sick engine.
func truncated(r *run) {
	_, err := r.send(made[[]byte](r)(r.files.Truncated(marker())))
	r.refused("a truncated file", err, transcribe.ReasonBroken, transcribe.ReasonKind, transcribe.ReasonKilled)
}

func garbled(r *run) {
	_, err := r.send(made[[]byte](r)(r.files.Garbled(marker())))
	r.refused("random bytes after a good start", err, transcribe.ReasonBroken, transcribe.ReasonKind, transcribe.ReasonKilled)
}

// filled reads as n bytes of zeros, without holding them.
type filled struct{ n uint64 }

func (f *filled) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, io.EOF
	}
	n := int(min(uint64(len(p)), f.n)) //nolint:gosec // at most len(p)
	clear(p[:n])
	f.n -= uint64(n)
	return n, nil
}

// tooLarge sends a file of one byte more than the input limit, which starts with head.
func (r *run) tooLarge(head []byte) error {
	size := r.caps.GetLimits().GetInputBytes() + 1
	_, err := r.patiently(func() (*transcribev1alpha1.TranscribeResponse, error) {
		ctx, cancel := r.callContext()
		defer cancel()
		head := head[:min(uint64(len(head)), size)]
		src := r.source(0)
		src.Size = size
		return transcribe.Send(ctx, r.c, src, io.MultiReader(reader(head), &filled{size - uint64(len(head))}))
	})
	return err
}

func overInput(r *run) {
	if r.caps.GetLimits().GetInputBytes() == 0 {
		r.skip("no input limit")
	}
	r.refused("one byte over the input limit", r.tooLarge(r.file("large").Data), transcribe.ReasonBound)
}

// maxStretches is the most stretches of speech the kit puts into one recording to pass a time limit.
const maxStretches = 1 << 13

func inputCut(r *run) {
	limit := r.caps.GetLimits().GetDurationMs()
	if limit == 0 {
		r.skip("the driver has no time limit")
	}
	n := limit/1000 + 2
	if n > maxStretches {
		r.skip("the time limit is too long for a recording of the kit")
	}
	texts := make([]string, n)
	for i := range texts {
		texts[i] = "s"
	}
	texts[0], texts[n-1] = "first", "beyond"
	f := r.file(texts...)
	if f.Times[n-1].GetStartMs() < limit {
		r.skip("the kit's recordings are shorter than the time limit")
	}
	if uint64(len(f.Data)) > r.caps.GetLimits().GetInputBytes() {
		r.skip("a recording over the time limit is over the input limit")
	}
	res := r.good("a recording over the time limit", f.Data)
	e := res.GetExtent()
	if !e.GetInputCut() {
		r.errorf("input_cut is not set")
	}
	if e.GetReadMs() > limit {
		r.errorf("read_ms %d, the limit is %d", e.GetReadMs(), limit)
	}
	text := allText(res)
	if !strings.Contains(text, "first") || strings.Contains(text, "beyond") {
		r.errorf("the start of the recording, and it alone, is kept")
	}
}

// checkSegments holds every segment to UTF-8 text that is not empty, and returns the bytes of text.
func (r *run) checkSegments(res *transcribev1alpha1.TranscribeResponse) (total uint64) {
	for i, s := range res.GetSegments() {
		if s.GetText() == "" || !utf8.ValidString(s.GetText()) {
			r.errorf("segment %d is empty or not UTF-8", i+1)
		}
		total += uint64(len(s.GetText()))
	}
	return total
}

func textCut(r *run) {
	limit := r.caps.GetLimits().GetTextBytes()
	if limit == 0 || limit > transcribe.MaxTextBytes {
		r.skip("the driver has no text limit")
	}
	data := r.file(r.spread(int(limit) + 1000)...).Data
	if uint64(len(data)) > r.caps.GetLimits().GetInputBytes() {
		r.skip("a recording with text over the text limit is over the input limit")
	}
	res := r.good("text over the limit", data)
	if !res.GetExtent().GetTextCut() {
		r.errorf("text_cut is not set")
	}
	if total := r.checkSegments(res); total > limit || total < limit/2 {
		r.errorf("%d bytes of text under a limit of %d", total, limit)
	}
}

func noSource(r *run) {
	data := r.file("headless").Data
	_, err := r.raw(chunkMessage(data))
	r.refused("a chunk first", err, transcribe.ReasonSchema)
	_, err = r.raw(chunkMessage(data), sourceMessage(r.source(len(data))))
	r.refused("the source after a chunk", err, transcribe.ReasonSchema)
	_, err = r.raw()
	r.refused("no message at all", err, transcribe.ReasonSchema)
}

func twoSources(r *run) {
	data := r.file("twice").Data
	s := sourceMessage(r.source(len(data)))
	_, err := r.raw(s, s, chunkMessage(data))
	r.refused("two sources", err, transcribe.ReasonSchema)
	half := len(data) / 2
	_, err = r.raw(s, chunkMessage(data[:half]), s, chunkMessage(data[half:]))
	r.refused("a source between the chunks", err, transcribe.ReasonSchema)
}

func noMediaTypeAtAll(r *run) {
	data := r.file("untyped").Data
	s := r.source(len(data))
	s.MediaType = ""
	_, err := r.raw(sourceMessage(s), chunkMessage(data))
	r.refused("a source with no media type", err, transcribe.ReasonSchema)
}

func fewerBytes(r *run) {
	data := r.file("fewer").Data
	_, err := r.raw(sourceMessage(r.source(len(data)+1)), chunkMessage(data))
	r.refused("one byte fewer than size", err, transcribe.ReasonSchema)
	_, err = r.raw(sourceMessage(r.source(len(data))))
	r.refused("a source and no bytes", err, transcribe.ReasonSchema)
}

func moreBytes(r *run) {
	data := r.file("more").Data
	_, err := r.raw(sourceMessage(r.source(len(data)-1)), chunkMessage(data))
	r.refused("one byte more than size", err, transcribe.ReasonSchema)
	_, err = r.raw(sourceMessage(r.source(len(data))), chunkMessage(data), chunkMessage([]byte("x")))
	r.refused("a chunk after the last byte", err, transcribe.ReasonSchema)
}

func controls(r *run) {
	res := r.good("text with control characters", r.file("be\x00fo\x07re\x1b[31m \x7f\u0085af\fter\rwards \u202etxet\u202c \u2066in\u2069 \ufeffline\u2028para\u2029 wo\u2060rd\u2064 ta\U000e0041\U000e007fg se\U000e0100l fi\u3164ll\uffa0 \u206aold\u206f \U0001d173note\U0001d17a").Data)
	for _, s := range res.GetSegments() {
		for _, c := range s.GetText() {
			if cleantext.Forbidden(c) {
				r.errorf("the text holds the control character %U", c)
				return
			}
		}
	}
}

// holds reports whether anything of the error holds word.
func holds(err error, word string) bool {
	parts := []string{err.Error()}
	if reason, ok := refusal.Reason(err); ok {
		parts = append(parts, reason)
	}
	if path, ok := refusal.FieldPath(err); ok {
		parts = append(parts, path)
	}
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		for k, v := range cerr.Meta() {
			parts = append(parts, k, strings.Join(v, " "))
		}
		for _, d := range cerr.Details() {
			parts = append(parts, string(d.Bytes()))
		}
	}
	return strings.Contains(strings.ToLower(strings.Join(parts, "\n")), word)
}

// badFile is one request a driver must refuse, holding the marker.
type badFile struct {
	what string
	send func() error
}

// badFiles are the requests that a driver must refuse, each with the word m in its content.
func (r *run) badFiles(m string) []badFile {
	file := func(what string, data []byte) badFile {
		return badFile{what, func() error { _, err := r.send(data); return err }}
	}
	raw := func(what string, msgs ...*transcribev1alpha1.TranscribeRequest) badFile {
		return badFile{what, func() error { _, err := r.raw(msgs...); return err }}
	}
	good := r.file(m).Data
	other := r.source(len(good))
	other.MediaType = noMediaType
	out := []badFile{
		file("another kind", noKind(m)),
		file("a truncated file", made[[]byte](r)(r.files.Truncated(m))),
		file("a garbled file", made[[]byte](r)(r.files.Garbled(m))),
		raw("a media type that is not declared", sourceMessage(other), chunkMessage(good)),
		raw("fewer bytes than size", sourceMessage(r.source(len(good)+1)), chunkMessage(good)),
		raw("more bytes than size", sourceMessage(r.source(len(good)-1)), chunkMessage(good)),
		raw("two sources", sourceMessage(r.source(len(good))), chunkMessage(good), sourceMessage(r.source(len(good)))),
		raw("a chunk first", chunkMessage(good)),
	}
	if r.caps.GetLimits().GetInputBytes() > 0 {
		out = append(out, badFile{"a file over the input limit", func() error { return r.tooLarge(good) }})
	}
	return out
}

// noEcho judges the words of a refusal and nothing else: whether the file is refused at all is for the cases above.
func noEcho(r *run) {
	m := marker()
	for _, b := range r.badFiles(m) {
		if err := b.send(); err != nil && holds(err, m) {
			// The error is not repeated here: the kit must not echo what it forbids.
			r.errorf("%s: the refusal holds a word of the file", b.what)
		}
	}
}

func goodAfterBad(r *run) {
	for _, b := range r.badFiles(marker()) {
		_ = b.send()
		r.works("after " + b.what)
	}
}

func largeAnswer(r *run) {
	const floor = 4<<20 + 64<<10
	l := r.caps.GetLimits()
	if l.GetTextBytes() < floor || l.GetTextBytes() > transcribe.MaxTextBytes {
		r.skip(fmt.Sprintf("text_bytes is %d: start the driver with at least %d", l.GetTextBytes(), floor))
	}
	parts := r.stretches(64)
	texts := make([]string, parts)
	for i := range texts {
		// Somewhat more than 4 MiB in all, with no space at an end for an engine to drop.
		texts[i] = strings.Repeat("abé-", (4<<20+16<<10)/parts/5+1)
	}
	data := r.file(texts...).Data
	if uint64(len(data)) > l.GetInputBytes() {
		r.skip("a recording with more than 4 MiB of text is over the input limit")
	}
	res := r.good("more than 4 MiB of text", data)
	if res.GetExtent().GetTextCut() {
		r.errorf("text under the limit is marked as cut")
	}
	if total := r.checkSegments(res); total <= 4<<20 {
		r.errorf("%d bytes of text arrived of more than 4 MiB", total)
	}
}

// furtherThanAllowed holds a driver that leaves its machine to refuse a recording whose source allows less, before its bytes, and a
// driver that names where the recording goes to name a reach.
func furtherThanAllowed(r *run) {
	data := r.caps.GetData()
	if data == nil {
		r.errorf("Capabilities does not say where the recording goes")
		return
	}
	reach := data.GetReach()
	if reach < transcribev1alpha1.Reach_REACH_MACHINE || reach > transcribev1alpha1.Reach_REACH_HOSTED {
		r.errorf("data.reach is %s", reach)
		return
	}
	if reach == transcribev1alpha1.Reach_REACH_MACHINE {
		r.skip("the recording stays on the machine")
		return
	}
	for what, allowed := range map[string]transcribev1alpha1.Reach{"no reach": 0, "a narrower reach": reach - 1} {
		src := r.source(len(r.file("further").Data))
		src.AllowedReach = allowed
		_, err := r.raw(sourceMessage(src))
		r.refused("a source that names "+what, err, transcribe.ReasonReach)
	}
}
