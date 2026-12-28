package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/cleantext"
	"atoom.id/common/refusal"
	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

var cases = []testCase{
	{"capabilities_are_set_and_the_same_twice", capabilities},
	{"known_words_are_on_their_places", knownWords},
	{"answers_name_the_engine_and_the_build", engineAndBuild},
	{"a_file_with_nothing_in_it_gives_no_piece", blank},
	{"never_empty_input", emptyInput},
	{"never_another_kind", anotherKind},
	{"never_a_truncated_file", truncated},
	{"never_random_bytes_after_a_good_start", garbled},
	{"never_an_encrypted_file", encrypted},
	{"never_over_the_input_limit", overInput},
	{"one_page_more_than_the_limit_is_input_cut", inputCut},
	{"text_over_the_limit_is_cut", textCut},
	{"a_long_file_is_converted_from_a_page", fromPage},
	{"request_without_a_source_first", noSource},
	{"request_with_two_sources", twoSources},
	{"request_with_no_media_type", noMediaTypeAtAll},
	{"request_with_fewer_bytes_than_size", fewerBytes},
	{"request_with_more_bytes_than_size", moreBytes},
	{"text_holds_no_control_characters", controls},
	{"no_refusal_holds_a_word_of_the_file", noEcho},
	{"a_call_cancelled_while_bytes_are_sent", cancelledSending},
	{"a_call_cancelled_while_the_engine_runs", cancelledConverting},
	{"a_stalled_upload_frees_its_place", stalledUpload},
	{"many_calls_at_once_answer_or_say_busy", manyCalls},
	{"a_good_file_works_after_every_bad_file", goodAfterBad},
	{"a_large_answer_arrives_whole", largeAnswer},
	{"a_file_is_not_sent_further_than_allowed", furtherThanAllowed},
}

func reader(b []byte) io.Reader { return bytes.NewReader(b) }

// words are the words of known files; a driver with a page limit below their number gets the first of them.
var words = []string{"amsterdam", "rotterdam", "utrecht"}

// onePart says that a file of this kind holds one part only.
func (r *run) onePart() bool {
	_, ok := r.files.(OnePart)
	return ok
}

func (r *run) words() []string {
	if r.onePart() {
		return words[:1]
	}
	if n := int(r.caps.GetLimits().GetPages()); n > 0 && n < len(words) {
		return words[:n]
	}
	return words
}

// long is a text of n bytes or a few more, of words with a character of two bytes and sep between them. No two words are the same:
// a driver that asks a model may take text that only repeats itself for a model that got stuck, and leave it out.
func long(n int, sep string) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		if i > 0 {
			b.WriteString(sep)
		}
		fmt.Fprintf(&b, "abé%d", i)
	}
	return b.String()
}

// pageText is about the most text the kit puts on one page of a long file: more than a real page holds, and no more than a driver
// reads with its default limits.
const pageText = 64 << 10

// spread is a text of at least n bytes in the parts of a file, each of about pageText bytes; a driver that reads fewer pages than
// that takes gets larger parts.
func (r *run) spread(n int) []string {
	parts := (n + pageText - 1) / pageText
	if most := int(r.caps.GetLimits().GetPages()); most > 0 && most < parts {
		parts = most
	}
	parts = max(parts, 1)
	if r.onePart() {
		parts = 1
	}
	texts := make([]string, parts)
	for i := range texts {
		texts[i] = long(n/parts+1, " ")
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
	if l.GetTextBytes() == 0 || l.GetTextBytes() > convert.MaxTextBytes {
		r.errorf("text_bytes %d, want 1 to %d", l.GetTextBytes(), convert.MaxTextBytes)
	}
	if c.GetBuild() == "" {
		r.errorf("no build")
	}
	ctx, cancel := r.callContext()
	defer cancel()
	again, err := r.c.Capabilities(ctx, connect.NewRequest(&convertv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		r.fatalf("Capabilities: %w", err)
	}
	if !proto.Equal(again.Msg, c) {
		r.errorf("Capabilities answered %v and then %v", c, again.Msg)
	}
}

// place is a piece without what the engine read.
func place(p *convertv1alpha1.Piece) *convertv1alpha1.Piece {
	return &convertv1alpha1.Piece{Place: p.Place}
}

func knownWords(r *run) {
	texts := r.words()
	f := r.file(texts...)
	res := r.good("a file of known words", f.Data)
	if len(res.GetPieces()) != len(texts) {
		r.fatalf("%d pieces for %d parts of text", len(res.GetPieces()), len(texts))
	}
	for i, p := range res.GetPieces() {
		if !strings.Contains(p.GetText(), texts[i]) {
			r.errorf("piece %d does not hold the word of part %d", i+1, i+1)
		}
		if !proto.Equal(place(p), place(f.Places[i])) {
			r.errorf("piece %d is at %v, want %v", i+1, place(p), place(f.Places[i]))
		}
	}
	e := res.GetExtent()
	if e.GetInputCut() || e.GetTextCut() {
		r.errorf("a small file is marked as cut: %v", e)
	}
	n := uint32(len(texts)) //nolint:gosec // three at most
	if f.Places[0].GetPage() != 0 && (e.GetPagesRead() != 0 && e.GetPagesRead() != n || e.GetPagesTotal() != 0 && e.GetPagesTotal() != n) {
		r.errorf("extent %v of a file of %d pages (0 means not known)", e, n)
	}
}

func engineAndBuild(r *run) {
	blank := made[[]byte](r)(r.files.Blank())
	for what, data := range map[string][]byte{"a file of words": r.file(r.words()...).Data, "a file with nothing": blank} {
		res := r.good(what, data)
		if !proto.Equal(res.GetEngine(), r.caps.GetEngine()) {
			r.errorf("%s: the engine %v, Capabilities names %v", what, res.GetEngine(), r.caps.GetEngine())
		}
		if res.GetBuild() != r.caps.GetBuild() {
			r.errorf("%s: the build %q, Capabilities names %q", what, res.GetBuild(), r.caps.GetBuild())
		}
	}
}

func blank(r *run) {
	res := r.good("a file with nothing in it", made[[]byte](r)(r.files.Blank()))
	if n := len(res.GetPieces()); n != 0 {
		r.errorf("%d pieces", n)
	}
}

func emptyInput(r *run) {
	_, err := r.raw(sourceMessage(r.source(0)))
	r.refused("empty input", err, convert.ReasonKind)
}

// noKind is a file of no kind a driver reads.
func noKind(marker string) []byte {
	return append([]byte("\x00\x01atoom-no-such-kind\x00"+marker+"\x00"), bytes.Repeat([]byte{0xa5, 0x00, 0x5a}, 100)...)
}

const noMediaType = "application/x-atoom-no-such-kind"

func anotherKind(r *run) {
	_, err := r.send(noKind(marker()))
	r.refused("bytes of another kind", err, convert.ReasonKind)
	data := r.file("elsewhere").Data
	s := r.source(len(data))
	s.MediaType = noMediaType
	_, err = r.raw(sourceMessage(s), chunkMessage(data))
	r.refused("a media type that is not declared", err, convert.ReasonKind)
}

func truncated(r *run) {
	_, err := r.send(made[[]byte](r)(r.files.Truncated(marker())))
	r.refused("a truncated file", err, convert.ReasonBroken, convert.ReasonKind)
}

func garbled(r *run) {
	_, err := r.send(made[[]byte](r)(r.files.Garbled(marker())))
	r.refused("random bytes after a good start", err, convert.ReasonBroken, convert.ReasonKind)
}

func encrypted(r *run) {
	data := made[[]byte](r)(r.files.Encrypted(marker()))
	if data == nil {
		r.skip("the kind has no encrypted files")
	}
	_, err := r.send(data)
	r.refused("an encrypted file", err, convert.ReasonEncrypted)
}

// filled reads as n bytes that start with head and go on with zeros, without holding them.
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
	_, err := r.patiently(func() (*convertv1alpha1.ConvertResponse, error) {
		ctx, cancel := r.callContext()
		defer cancel()
		head := head[:min(uint64(len(head)), size)]
		src := r.source(0)
		src.Size = size
		return convert.Send(ctx, r.c, src,
			io.MultiReader(reader(head), &filled{size - uint64(len(head))}))
	})
	return err
}

func overInput(r *run) {
	if r.caps.GetLimits().GetInputBytes() == 0 {
		r.skip("no input limit")
	}
	r.refused("one byte over the input limit", r.tooLarge(r.file("large").Data), convert.ReasonBound)
}

func inputCut(r *run) {
	limit := int(r.caps.GetLimits().GetPages())
	if limit == 0 {
		r.skip("the driver has no page limit")
	}
	if r.onePart() {
		r.skip("a file of this kind has one part")
	}
	texts := make([]string, limit+1)
	for i := range texts {
		texts[i] = "p"
	}
	texts[0], texts[limit] = "first", "beyond"
	data := r.file(texts...).Data
	if uint64(len(data)) > r.caps.GetLimits().GetInputBytes() {
		r.skip("a file of one page more than the limit is over the input limit")
	}
	res := r.good("one page more than the limit", data)
	e := res.GetExtent()
	if !e.GetInputCut() {
		r.errorf("input_cut is not set")
	}
	if n := e.GetPagesRead(); n != 0 && int(n) != limit {
		r.errorf("pages_read %d, the limit is %d", n, limit)
	}
	text := allText(res)
	if !strings.Contains(text, "first") || strings.Contains(text, "beyond") {
		r.errorf("the first pages, and they alone, are read")
	}
}

// checkPieces holds every piece to UTF-8 text that is not empty, and returns the bytes of text.
func (r *run) checkPieces(res *convertv1alpha1.ConvertResponse) (total uint64) {
	for i, p := range res.GetPieces() {
		if p.GetText() == "" || !utf8.ValidString(p.GetText()) {
			r.errorf("piece %d is empty or not UTF-8", i+1)
		}
		total += uint64(len(p.GetText()))
	}
	return total
}

// fromPage holds a driver to the rule of Source.first_page: a driver that knows the field says in extent.first_page, in every
// answer, the page it read from; one that says nothing (0) read from page 1, whatever was asked. A host can so never take one for the
// other. A driver with drawing knows the field.
func fromPage(r *run) {
	n := 4
	if most := int(r.caps.GetLimits().GetPages()); most > 0 && most < n {
		n = most
	}
	if r.onePart() {
		n = 1
	}
	texts := make([]string, n)
	for i := range texts {
		texts[i] = "word" + strconv.Itoa(i+1) + "x"
	}
	data := r.file(texts...).Data
	ask := func(first uint32) (*convertv1alpha1.ConvertResponse, error) {
		src := r.source(len(data))
		src.FirstPage = first
		return r.raw(sourceMessage(src), chunkMessage(data))
	}
	res, err := ask(0)
	if err != nil {
		r.fatalf("first_page 0: %w", err)
	}
	knows := res.GetExtent().GetFirstPage() != 0
	if !knows && r.caps.GetDrawing() != nil {
		r.errorf("a driver with drawing leaves extent.first_page 0")
	}
	firsts := []uint32{0, 1}
	for _, p := range []uint32{2, uint32(n)} {
		if p <= uint32(n) && p > firsts[len(firsts)-1] {
			firsts = append(firsts, p)
		}
	}
	for _, first := range firsts {
		res, err := ask(first)
		if err != nil {
			r.fatalf("first_page %d: %w", first, err)
		}
		from, echo := uint32(1), uint32(0)
		if knows {
			from = max(first, 1)
			echo = from
		}
		if got := res.GetExtent().GetFirstPage(); got != echo {
			r.errorf("first_page %d: extent.first_page %d, want %d", first, got, echo)
		}
		text := allText(res)
		for i, word := range texts {
			if want := uint32(i+1) >= from; strings.Contains(text, word) != want {
				r.errorf("first_page %d: page %d read is %v, want %v", first, i+1, !want, want)
			}
		}
		if p := res.GetPieces(); len(p) > 0 && p[0].GetPage() != 0 && p[0].GetPage() != from {
			r.errorf("first_page %d: the first piece is of page %d, want %d", first, p[0].GetPage(), from)
		}
	}
	if knows {
		_, err = ask(uint32(n + 1))
		r.refused("a first_page beyond the file", err, convert.ReasonSchema)
	}
}

func textCut(r *run) {
	limit := r.caps.GetLimits().GetTextBytes()
	if limit == 0 || limit > convert.MaxTextBytes {
		r.skip("the driver has no text limit")
	}
	data := r.file(r.spread(int(limit) + 1000)...).Data
	if uint64(len(data)) > r.caps.GetLimits().GetInputBytes() {
		r.skip("a file with text over the text limit is over the input limit")
	}
	res := r.good("text over the limit", data)
	if !res.GetExtent().GetTextCut() {
		r.errorf("text_cut is not set")
	}
	if total := r.checkPieces(res); total > limit || total < limit/2 {
		r.errorf("%d bytes of text under a limit of %d", total, limit)
	}
}

func noSource(r *run) {
	data := r.file("headless").Data
	_, err := r.raw(chunkMessage(data))
	r.refused("a chunk first", err, convert.ReasonSchema)
	_, err = r.raw(chunkMessage(data), sourceMessage(r.source(len(data))))
	r.refused("the source after a chunk", err, convert.ReasonSchema)
	_, err = r.raw()
	r.refused("no message at all", err, convert.ReasonSchema)
}

func twoSources(r *run) {
	data := r.file("twice").Data
	s := sourceMessage(r.source(len(data)))
	_, err := r.raw(s, s, chunkMessage(data))
	r.refused("two sources", err, convert.ReasonSchema)
	half := len(data) / 2
	_, err = r.raw(s, chunkMessage(data[:half]), s, chunkMessage(data[half:]))
	r.refused("a source between the chunks", err, convert.ReasonSchema)
}

func noMediaTypeAtAll(r *run) {
	data := r.file("untyped").Data
	s := r.source(len(data))
	s.MediaType = ""
	_, err := r.raw(sourceMessage(s), chunkMessage(data))
	r.refused("a source with no media type", err, convert.ReasonSchema)
}

func fewerBytes(r *run) {
	data := r.file("fewer").Data
	_, err := r.raw(sourceMessage(r.source(len(data)+1)), chunkMessage(data))
	r.refused("one byte fewer than size", err, convert.ReasonSchema)
	_, err = r.raw(sourceMessage(r.source(len(data))))
	r.refused("a source and no bytes", err, convert.ReasonSchema)
}

func moreBytes(r *run) {
	data := r.file("more").Data
	_, err := r.raw(sourceMessage(r.source(len(data)-1)), chunkMessage(data))
	r.refused("one byte more than size", err, convert.ReasonSchema)
	_, err = r.raw(sourceMessage(r.source(len(data))), chunkMessage(data), chunkMessage([]byte("x")))
	r.refused("a chunk after the last byte", err, convert.ReasonSchema)
}

func controls(r *run) {
	res := r.good("text with control characters", r.file("be\x00fo\x07re\x1b[31m \x7f\u0085af\fter\rwards \u202etxet\u202c \u2066in\u2069 \ufeffline\u2028para\u2029 wo\u2060rd\u2064 ta\U000e0041\U000e007fg se\U000e0100l fi\u3164ll\uffa0 \u206aold\u206f \U0001d173note\U0001d17a").Data)
	for _, p := range res.GetPieces() {
		for _, c := range p.GetText() {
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
	raw := func(what string, msgs ...*convertv1alpha1.ConvertRequest) badFile {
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
	if data := made[[]byte](r)(r.files.Encrypted(m)); data != nil {
		out = append(out, file("an encrypted file", data))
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
	if l.GetTextBytes() < floor || l.GetTextBytes() > convert.MaxTextBytes {
		r.skip(fmt.Sprintf("text_bytes is %d: start the driver with at least %d", l.GetTextBytes(), floor))
	}
	parts := 64
	if n := int(l.GetPages()); n > 0 && n < parts {
		parts = n
	}
	if r.onePart() {
		parts = 1
	}
	texts := make([]string, parts)
	for i := range texts {
		// Somewhat more than 4 MiB in all, with no space at an end for an engine to drop.
		texts[i] = long((4<<20+16<<10)/parts+1, "-")
	}
	data := r.file(texts...).Data
	if uint64(len(data)) > l.GetInputBytes() {
		r.skip("a file with more than 4 MiB of text is over the input limit")
	}
	res := r.good("more than 4 MiB of text", data)
	if res.GetExtent().GetTextCut() {
		r.errorf("text under the limit is marked as cut")
	}
	if total := r.checkPieces(res); total <= 4<<20 {
		r.errorf("%d bytes of text arrived of more than 4 MiB", total)
	}
}

// furtherThanAllowed holds a driver that leaves its machine to refuse a file whose source allows less, before its bytes, and a
// driver that names where the file goes to name a reach.
func furtherThanAllowed(r *run) {
	data := r.caps.GetData()
	if data == nil {
		r.skip("the driver does not say where the file goes")
		return
	}
	reach := data.GetReach()
	if reach < convertv1alpha1.Reach_REACH_MACHINE || reach > convertv1alpha1.Reach_REACH_HOSTED {
		r.errorf("data.reach is %s", reach)
		return
	}
	if reach == convertv1alpha1.Reach_REACH_MACHINE {
		r.skip("the file stays on the machine")
		return
	}
	for what, allowed := range map[string]convertv1alpha1.Reach{"no reach": 0, "a narrower reach": reach - 1} {
		src := r.source(len(r.file("further").Data))
		src.AllowedReach = allowed
		_, err := r.raw(sourceMessage(src))
		r.refused("a source that names "+what, err, convert.ReasonReach)
	}
}
