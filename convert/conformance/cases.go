package conformance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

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
}

func reader(b []byte) io.Reader { return bytes.NewReader(b) }

// words are the words of known files; a driver with a page limit below their number gets the first of them.
var words = []string{"amsterdam", "rotterdam", "utrecht"}

func (r *run) words() []string {
	if n := int(r.caps.GetLimits().GetPages()); n > 0 && n < len(words) {
		return words[:n]
	}
	return words
}

// repeated is a text of about n bytes, of words with a character of two bytes.
func repeated(n int) string {
	const unit = "abé "
	return strings.Repeat(unit, n/len(unit)+1)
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
		return convert.Send(ctx, r.c, &convertv1alpha1.Source{Size: size, MediaType: r.files.MediaType()},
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

func textCut(r *run) {
	limit := r.caps.GetLimits().GetTextBytes()
	if limit == 0 || limit > convert.MaxTextBytes {
		r.skip("the driver has no text limit")
	}
	data := r.file(repeated(int(limit) + 1000)).Data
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
	res := r.good("text with control characters", r.file("be\x00fo\x07re\x1b[31m \x7f\u0085af\fter\rwards \u202etxet\u202c \u2066in\u2069 \ufeffline\u2028para\u2029").Data)
	for _, p := range res.GetPieces() {
		for _, c := range p.GetText() {
			if forbidden(c) {
				r.errorf("the text holds the control character %U", c)
				return
			}
		}
	}
}

// forbidden reports whether no piece may hold c.
func forbidden(c rune) bool {
	switch {
	case c == '\n' || c == '\t':
		return false
	case c >= '\u2028' && c <= '\u202e', c >= '\u2066' && c <= '\u2069', c == '\ufeff':
		return true
	}
	return unicode.IsControl(c)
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

// places is how many calls a case keeps open or gives up to fill the driver's places.
func (r *run) places() int { return max(1, int(min(r.caps.GetLimits().GetConcurrency(), maxPlaces))) }

// maxPlaces is the most calls the kit keeps open: a driver with more places is not filled.
const maxPlaces = 64

// open starts a call and sends its source and the first half of data. A timeout that is not 0 is named to the driver by hand, so
// that the client itself goes on waiting: ctx must have no deadline then.
func (r *run) open(ctx context.Context, data []byte, timeout time.Duration) *connect.ClientStreamForClient[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse] {
	stream := r.c.Convert(ctx)
	if timeout != 0 {
		stream.RequestHeader().Set("Connect-Timeout-Ms", strconv.FormatInt(timeout.Milliseconds(), 10))
	}
	if stream.Send(sourceMessage(r.source(len(data)))) == nil {
		_ = stream.Send(chunkMessage(data[:len(data)/2]))
	}
	return stream
}

const (
	// settle is how long the kit waits for what it sent to reach the driver, and for a cancellation to leave.
	settle = 100 * time.Millisecond
	// recovery is how long it waits after it cancelled calls whose engine ran.
	recovery = time.Second
)

func cancelledSending(r *run) {
	data := r.file("given up").Data
	for range r.places() + 1 {
		ctx, cancel := r.callContext()
		r.open(ctx, data, 0)
		time.Sleep(settle)
		cancel() // the request is not closed: the cancellation releases the call
	}
	time.Sleep(settle)
	r.works("after calls cancelled while bytes were sent")
}

// long is a file that takes the driver as long as the kit can make it: as much text as is read, within a few MiB.
func (r *run) long() []byte {
	n := int(min(r.caps.GetLimits().GetInputBytes()/2, 2<<20))
	data := r.file(repeated(n)).Data
	if uint64(len(data)) > r.caps.GetLimits().GetInputBytes() {
		return r.file("short").Data
	}
	return data
}

func cancelledConverting(r *run) {
	data := r.long()
	delays := []time.Duration{0, 2 * time.Millisecond, 10 * time.Millisecond, 30 * time.Millisecond, settle}
	for i := range max(len(delays), r.places()+1) {
		ctx, cancel := r.callContext()
		stream := r.open(ctx, data, 0)
		_ = stream.Send(chunkMessage(data[len(data)/2:]))
		// Whether the answer or the cancellation comes first is the driver's speed: both are right, and the next file must work.
		stop := time.AfterFunc(delays[i%len(delays)], cancel)
		_, _ = stream.CloseAndReceive()
		stop.Stop()
		cancel()
	}
	// A driver may still be at work on the last file when its cancellation arrives: what that does to the driver must show here.
	time.Sleep(recovery)
	r.works("after calls cancelled while the engine ran")
}

const (
	// stallTimeout is the timeout a host that stops sending has named; stallGrace is how soon after it a good file must work.
	stallTimeout = 2 * time.Second
	stallGrace   = 3 * time.Second
)

// stalledUpload holds a driver to freeing the places of hosts that froze: they send half of their files and nothing more, neither
// cancel nor close, and name a timeout.
func stalledUpload(r *run) {
	data := r.file("stalled").Data
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.ctx))
	defer cancel()
	for range r.places() {
		r.open(ctx, data, stallTimeout)
	}
	time.Sleep(stallTimeout)
	wait := r.o.BusyWait
	r.o.BusyWait = stallGrace
	defer func() { r.o.BusyWait = wait }()
	r.works("after the deadline of hosts that stopped sending")
}

func manyCalls(r *run) {
	data := r.file("together").Data
	answered, busy := 0, 0
	var mu sync.Mutex
	// judge holds one outcome to an answer or busy.
	judge := func(res *convertv1alpha1.ConvertResponse, err error) {
		switch {
		case err == nil && strings.Contains(allText(res), "together"):
			mu.Lock()
			answered++
			mu.Unlock()
		case err == nil:
			r.errorf("an answer without the word of the file")
		case isBusy(err) && connect.CodeOf(err) == connect.CodeResourceExhausted:
			mu.Lock()
			busy++
			mu.Unlock()
		default:
			r.errorf("among many calls: %w", err)
		}
	}
	// Uploads that stay open take the places of a driver that takes them at the source; then more calls come.
	ctx, cancel := r.callContext()
	defer cancel()
	var held []*connect.ClientStreamForClient[convertv1alpha1.ConvertRequest, convertv1alpha1.ConvertResponse]
	for range r.places() {
		held = append(held, r.open(ctx, data, 0))
	}
	time.Sleep(settle)
	var wg sync.WaitGroup
	for range max(16, 2*r.places()) {
		wg.Go(func() {
			judge(convert.Send(ctx, r.c, r.source(len(data)), reader(data)))
		})
	}
	wg.Wait()
	// Every place is held, so none of the calls above had one.
	if busy == 0 && uint32(len(held)) == r.caps.GetLimits().GetConcurrency() { //nolint:gosec // at most maxPlaces
		r.errorf("with %d uploads held open, not one of the further calls was told busy", len(held))
	}
	for _, stream := range held {
		_ = stream.Send(chunkMessage(data[len(data)/2:]))
		res, err := stream.CloseAndReceive()
		var msg *convertv1alpha1.ConvertResponse
		if err == nil {
			msg = res.Msg
		}
		judge(msg, err)
	}
	if answered == 0 {
		r.errorf("not one of the calls was answered")
	}
	r.works("after many calls at once")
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
	texts := make([]string, parts)
	for i := range texts {
		// Somewhat more than 4 MiB in all, with no space at an end for an engine to drop.
		texts[i] = strings.Repeat("abé-", (4<<20+16<<10)/parts/5+1)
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
