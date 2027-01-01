package conformance

import (
	"cmp"
	"context"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/embed"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
)

const failedCase = "a_failed_space_check_denies_every_call"

var cases = []testCase{
	{"capabilities_are_set", capabilities},
	{"vectors_have_the_form", vectorForm},
	{"item_i_belongs_to_text_i", order},
	{"an_empty_text_is_broken_in_its_item", emptyText},
	{"a_text_over_a_limit_is_bound_in_its_item", longText},
	{"nothing_is_cut", nothingCut},
	{"a_call_over_a_limit_is_bound", overLimits},
	{"a_wrong_request_is_schema", wrongRequest},
	{"a_wider_reach_than_allowed_is_refused", widerReach},
	{"a_question_passes_the_bulk_work", questionFirst},
	{"a_call_over_the_places_is_busy", busy},
	{"a_call_that_is_given_up_leaves_the_driver_working", givenUp},
	{"a_refusal_holds_nothing_of_the_request", nothingEchoed},
	{failedCase, deniedAfterFailure},
}

// allCases are the cases of texts, then those of pictures.
func allCases() []testCase { return slices.Concat(cases, pictureCases) }

const (
	question = embedv1alpha1.Role_ROLE_QUESTION
	document = embedv1alpha1.Role_ROLE_DOCUMENT
)

// tooShort is the time under which the kit cannot tell whether two calls ran at once.
const tooShort = 100 * time.Millisecond

// overlap is how long after the first call a second one is sent, to find the first at work.
const overlap = 30 * time.Millisecond

// sameText is the least cosine of two vectors of one text, alone or in a batch. A compressed model does not repeat itself exactly:
// measured with a real server, at least 0.9998 with 8 bits and 0.995 with a very strong compression.
const sameText = 0.99

// oneVector is the cosine above which two texts have the same vector.
const oneVector = 0.99999

type response = embedv1alpha1.EmbedResponse

// request is a good call.
func (r *run) request(role embedv1alpha1.Role, texts ...string) *embedv1alpha1.EmbedRequest {
	return &embedv1alpha1.EmbedRequest{
		Texts: texts, Role: role, AllowedReach: r.caps.GetData().GetReach(), AllowedRegions: r.caps.GetData().GetRegions(),
	}
}

// once sends a request, once.
func (r *run) once(ctx context.Context, req *embedv1alpha1.EmbedRequest) (*response, error) {
	ctx, cancel := context.WithTimeout(ctx, r.o.CallTimeout)
	defer cancel()
	res, err := r.client.Embed(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// send tries again while the driver says busy.
func (r *run) send(req *embedv1alpha1.EmbedRequest) (*response, error) {
	end := time.Now().Add(r.o.BusyWait)
	for {
		res, err := r.once(r.ctx, req)
		if _, reason := embed.Classify(err); err == nil || reason != embed.ReasonBusy || time.Now().After(end) {
			return res, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// answer is the answer to a good call: one item for each text.
func (r *run) answer(req *embedv1alpha1.EmbedRequest) *response {
	res, err := r.send(req)
	if err != nil {
		r.fatalf("a good call: %v", err)
	}
	if len(res.GetItems()) != len(req.GetTexts()) {
		r.fatalf("%d items for %d texts", len(res.GetItems()), len(req.GetTexts()))
	}
	return res
}

// vector is the vector of one text, sent alone.
func (r *run) vector(text string) []float32 {
	it := r.answer(r.request(document, text)).GetItems()[0]
	if it.GetVector() == nil {
		r.fatalf("a good text is refused with %q", it.GetRefused())
	}
	return it.GetVector().GetValues()
}

// refused holds an error to its reason and code. None of the kit's wrong requests may reach a model, so none has an attempt.
func (r *run) refused(what string, err error, reason string) {
	codes := map[string]connect.Code{
		embed.ReasonSchema: connect.CodeInvalidArgument, embed.ReasonBusy: connect.CodeResourceExhausted,
		embed.ReasonBound: connect.CodeFailedPrecondition, embed.ReasonReach: connect.CodeFailedPrecondition,
	}
	_, got := embed.Classify(err)
	switch {
	case err == nil:
		r.errorf("%s: answered, not refused with %s", what, reason)
	case got != reason || connect.CodeOf(err) != codes[reason]:
		r.errorf("%s: %v, want %s", what, err, reason)
	}
	if _, ok := embed.AttemptOf(err); ok {
		r.errorf("%s: an attempt, though nothing may have been sent to a model", what)
	}
}

// cosine of two vectors of the same length.
func cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot, x, y float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		x += float64(a[i]) * float64(a[i])
		y += float64(b[i]) * float64(b[i])
	}
	return dot / math.Sqrt(x*y)
}

var spaceName = regexp.MustCompile(`^emb[0-9]+-[0-9a-f]{16}$`)

func capabilities(r *run) {
	c := r.caps
	e := c.GetEngine()
	if e.GetName() == "" || e.GetVersion() == "" || e.GetModel() == "" || e.GetService() == "" {
		r.errorf("engine %v: name, version, model and service are set", e)
	}
	if c.GetBuild() == "" || c.GetDimensions() == 0 {
		r.errorf("build and dimensions are set")
	}
	if !spaceName.MatchString(c.GetSpace()) {
		r.errorf("space %q has not the form emb1- and 16 hex digits", c.GetSpace())
	}
	if reach := c.GetData().GetReach(); reach < embedv1alpha1.Reach_REACH_MACHINE || reach > embedv1alpha1.Reach_REACH_HOSTED {
		r.errorf("reach %v", reach)
	}
	l := c.GetLimits()
	if l.GetTexts() == 0 || l.GetTextBytes() == 0 || l.GetCallBytes() == 0 || l.GetWallMs() == 0 || l.GetConcurrency() == 0 ||
		l.GetQuestionConcurrency() == 0 {
		r.errorf("limits %v: each of texts but text_tokens is set", l)
	}
	pictureCapabilities(r)
	switch check := c.GetSpaceCheck(); {
	case check == embedv1alpha1.SpaceCheck_SPACE_CHECK_UNSPECIFIED:
		r.errorf("no space_check")
	case check == embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED && !r.o.FailedCheck:
		r.errorf("the space check failed: the server is not the model of %s", c.GetSpace())
	}
}

// pictureCapabilities holds what a driver says of pictures: all of it, or nothing.
func pictureCapabilities(r *run) {
	c, l := r.caps, r.caps.GetLimits()
	check := c.GetPictureCheck()
	if len(c.GetPictureTypes()) == 0 {
		if l.GetPictureBytes() != 0 || l.GetPicturePixels() != 0 || l.GetSendPixelsSide() != 0 ||
			check != embedv1alpha1.SpaceCheck_SPACE_CHECK_UNSPECIFIED {
			r.errorf("no picture_types, yet limits of pictures %v or a picture_check %v", l, check)
		}
		return
	}
	for _, t := range c.GetPictureTypes() {
		if t != mediaPNG && t != mediaJPEG {
			r.errorf("a picture type %q that the port does not take", t)
		}
	}
	if l.GetPictureBytes() == 0 || l.GetPicturePixels() == 0 || l.GetSendPixelsSide() == 0 {
		r.errorf("limits %v: picture_bytes, picture_pixels and send_pixels_side are set", l)
	}
	switch {
	case check == embedv1alpha1.SpaceCheck_SPACE_CHECK_UNSPECIFIED:
		r.errorf("no picture_check")
	case check == embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED && !r.o.FailedPictureCheck:
		r.errorf("the picture check failed: the server reads no pictures of %s", c.GetSpace())
	}
}

func vectorForm(r *run) {
	for _, role := range []embedv1alpha1.Role{question, document} {
		res := r.answer(r.request(role, "a short text", "another text, a little longer"))
		for i, it := range res.GetItems() {
			v := it.GetVector().GetValues()
			var sum float64
			for _, x := range v {
				sum += float64(x) * float64(x)
			}
			// NaN and Inf fail the comparison of the length too.
			if len(v) != int(r.caps.GetDimensions()) || !(math.Abs(math.Sqrt(sum)-1) < 1e-3) {
				r.errorf("%v item %d: %d values of length %g, want %d of length 1", role, i, len(v), math.Sqrt(sum), r.caps.GetDimensions())
			}
		}
		if res.GetSpace() != r.caps.GetSpace() || res.GetBuild() != r.caps.GetBuild() || res.GetDimensions() != r.caps.GetDimensions() {
			r.errorf("%v: space, build or dimensions are not those of Capabilities", role)
		}
		if !proto.Equal(res.GetEngine(), r.caps.GetEngine()) {
			r.errorf("%v: engine %v", role, res.GetEngine())
		}
		if res.GetUsage() == nil {
			r.errorf("%v: no usage", role)
		}
	}
}

func order(r *run) {
	texts := []string{"the cat sat on the mat", "an invoice for two chairs", "rain is expected on Friday"}
	alone := make([][]float32, len(texts))
	for i, t := range texts {
		alone[i] = r.vector(t)
		if cosine(alone[i], r.vector(t)) < sameText {
			r.errorf("the same text twice gives two vectors")
		}
	}
	for _, at := range [][]int{{0, 1, 2}, {2, 0, 1}} {
		batch := make([]string, len(at))
		for k, i := range at {
			batch[k] = texts[i]
		}
		for k, it := range r.answer(r.request(document, batch...)).GetItems() {
			if cosine(it.GetVector().GetValues(), alone[at[k]]) < sameText {
				r.errorf("order %v: item %d has not the vector of its text alone", at, k)
			}
		}
	}
}

// inItsItem holds a call of a bad text between two good ones: the bad one is refused in its item, the others have their vectors.
func (r *run) inItsItem(what, bad, reason string) {
	res := r.answer(r.request(document, "before", bad, "after"))
	items := res.GetItems()
	if got := items[1].GetRefused(); got != reason || items[1].GetVector() != nil {
		r.errorf("%s: refused %q, want %s", what, got, reason)
	}
	for i, t := range map[int]string{0: "before", 2: "after"} {
		if cosine(items[i].GetVector().GetValues(), r.vector(t)) < sameText {
			r.errorf("%s: a good text beside it has not its vector", what)
		}
	}
}

func emptyText(r *run) {
	r.inItsItem("an empty text", "", embed.ReasonBroken)
	if got := r.answer(r.request(question, "")).GetItems()[0].GetRefused(); got != embed.ReasonBroken {
		r.errorf("an empty text alone: refused %q", got)
	}
}

func longText(r *run) {
	l := r.caps.GetLimits()
	if l.GetTextBytes()+16 > l.GetCallBytes() {
		r.skipf("no text over text_bytes fits call_bytes")
	}
	r.inItsItem("a text over text_bytes", strings.Repeat("x", int(l.GetTextBytes())+1), embed.ReasonBound) //nolint:gosec // below call_bytes
	if n := uint64(l.GetTextTokens()); n > 0 && 2*(n+1) <= l.GetTextBytes() {
		r.inItsItem("a text over text_tokens", strings.Repeat("a ", int(n)+1), embed.ReasonBound) //nolint:gosec // below text_bytes
	}
}

// shortWords are ordinary words, of about one token each for most models.
var shortWords = strings.Fields("the old man sat by a red door and read his book while it was warm")

// cutTries bounds how often nothingCut shortens its texts, each time by a sixteenth.
const cutTries = 32

// words is a text of at most n words and size bytes that ends in end.
func words(n, size int, end string) string {
	var b strings.Builder
	for i := range n - 1 {
		w := shortWords[i%len(shortWords)] + " "
		if b.Len()+len(w)+len(end) > size {
			break
		}
		b.WriteString(w)
	}
	b.WriteString(end)
	return b.String()
}

// nothingCut sends two texts near the largest the driver takes that differ only in their last word: their vectors differ, or the end
// was cut off. Where the driver counts tokens they are just under text_tokens: a text over it is refused and shows nothing.
func nothingCut(r *run) {
	l := r.caps.GetLimits()
	size := int(min(l.GetTextBytes(), l.GetCallBytes())) //nolint:gosec // at most 3 MiB
	n := size
	if tokens := int(l.GetTextTokens()); tokens > 0 {
		n = min(tokens, size)
	}
	for range cutTries {
		var vectors [][]float32
		var sent int
		for _, end := range []string{"yes", "not"} {
			text := words(n, size, end)
			sent = len(strings.Fields(text))
			it := r.answer(r.request(document, text)).GetItems()[0]
			if it.GetVector() == nil {
				if it.GetRefused() != embed.ReasonBound {
					r.errorf("a long text is refused with %q", it.GetRefused())
					return
				}
				break
			}
			vectors = append(vectors, it.GetVector().GetValues())
		}
		if len(vectors) == 2 {
			if cosine(vectors[0], vectors[1]) > oneVector {
				r.errorf("two texts that differ at their end have one vector: the end was cut off")
			}
			return
		}
		n = sent - max(1, sent/16)
		if n < 2 {
			break
		}
	}
	r.skipf("the driver takes no long text of ordinary words: the case cannot be built")
}

func overLimits(r *run) {
	l := r.caps.GetLimits()
	many := slices.Repeat([]string{"t"}, int(l.GetTexts()))
	r.answer(r.request(document, many...))
	_, err := r.send(r.request(document, append(many, "t")...))
	r.refused("one text over texts", err, embed.ReasonBound)
	_, err = r.send(r.request(document, strings.Repeat("x", int(l.GetCallBytes())+1))) //nolint:gosec // at most 3 MiB
	r.refused("a byte over call_bytes", err, embed.ReasonBound)
}

func wrongRequest(r *run) {
	for what, change := range map[string]func(*embedv1alpha1.EmbedRequest){
		"no texts":     func(q *embedv1alpha1.EmbedRequest) { q.Texts = nil },
		"no role":      func(q *embedv1alpha1.EmbedRequest) { q.Role = 0 },
		"no reach":     func(q *embedv1alpha1.EmbedRequest) { q.AllowedReach = 0 },
	} {
		req := r.request(document, "a text")
		change(req)
		_, err := r.send(req)
		r.refused(what, err, embed.ReasonSchema)
	}

	// A number that the enum does not declare is an unknown name: the server refuses it before the driver sees it.
	req := r.request(document, "a text")
	req.Role = 7
	_, err := r.send(req)
	if reason, _ := refusal.Reason(err); reason != codec.ReasonUnknownName || connect.CodeOf(err) != connect.CodeInvalidArgument {
		r.errorf("unknown role: %v, want %s", err, codec.ReasonUnknownName)
	}
}

func widerReach(r *run) {
	reach := r.caps.GetData().GetReach()
	if reach == embedv1alpha1.Reach_REACH_MACHINE {
		r.skipf("the driver's reach is the machine: no call allows less")
	}
	req := r.request(document, "a text")
	req.AllowedReach = reach - 1
	_, err := r.send(req)
	r.refused("a narrower allowed_reach", err, embed.ReasonReach)
	if reach == embedv1alpha1.Reach_REACH_HOSTED {
		req = r.request(document, "a text")
		req.AllowedRegions = []string{"nowhere-1"}
		_, err = r.send(req)
		r.refused("other allowed_regions", err, embed.ReasonReach)
	}
}

// bulk is a call of as many texts as the driver takes.
func (r *run) bulk(role embedv1alpha1.Role) *embedv1alpha1.EmbedRequest {
	l := r.caps.GetLimits()
	n := int(l.GetTexts())
	size := int(min(64, l.GetTextBytes(), l.GetCallBytes()/uint64(n))) //nolint:gosec // at most 64
	return r.request(role, slices.Repeat([]string{strings.Repeat("b", max(size, 1))}, n)...)
}

// later is a call that runs beside others.
type later struct {
	err        error
	took       time.Duration
	start, end time.Time
}

func (r *run) start(wg *sync.WaitGroup, req *embedv1alpha1.EmbedRequest) *later {
	c := &later{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.start = time.Now()
		_, c.err = r.once(r.ctx, req)
		c.end = time.Now()
		c.took = c.end.Sub(c.start)
	}()
	return c
}

// questionTries is how often questionFirst needs one outcome before it judges: one measurement on a machine that stops for a moment
// says nothing.
const questionTries = 2

// fastest is the time of a call that runs alone: the faster of two, so that neither a call that was held up nor a first one, which
// may load a model, is what is measured. A try that the driver answers with busy is not counted.
func (r *run) fastest(req *embedv1alpha1.EmbedRequest) (time.Duration, error) {
	best := time.Duration(math.MaxInt64)
	end := time.Now().Add(r.o.BusyWait)
	for tries := 0; tries < questionTries; {
		start := time.Now()
		_, err := r.once(r.ctx, req)
		took := time.Since(start)
		if err != nil {
			if _, reason := embed.Classify(err); reason == embed.ReasonBusy && time.Now().Before(end) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			return 0, err
		}
		best = min(best, took)
		tries++
	}
	return best, nil
}

// questionFirst times the largest call of documents and a question, each alone, then sends the question a quarter of the documents'
// time into another such call. What the question takes there beyond its time alone is what it waited: a question that passes waited
// at most two thirds of what was left of the documents. One that is held behind them waits all of it. The driver passes or fails by
// two of three such calls.
func questionFirst(r *run) {
	docs, ask := r.bulk(document), r.request(question, "a question")
	alone, err := r.fastest(docs)
	if err != nil {
		r.errorf("the documents: %v", err)
		return
	}
	if alone < tooShort {
		r.skipf("the documents took %v: too short to tell whether a question passes them", alone)
	}
	own, err := r.fastest(ask)
	if err != nil {
		r.errorf("a question: %v", err)
		return
	}
	end := time.Now().Add(r.o.BusyWait)
	for passed, late := 0, 0; passed < questionTries; {
		var wg sync.WaitGroup
		beside := r.start(&wg, docs)
		// Long enough that the documents are at the model before the question, also on a slow machine.
		time.Sleep(max(overlap, alone/4))
		q := r.start(&wg, ask)
		wg.Wait()
		if bad := cmp.Or(beside.err, q.err); bad != nil {
			// A place may still be taken by the call before.
			if _, reason := embed.Classify(bad); reason == embed.ReasonBusy && time.Now().Before(end) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			r.errorf("a question while documents are embedded: %v", bad)
			return
		}
		left, waited := beside.end.Sub(q.start), q.took-own
		switch {
		case left < tooShort/2:
			r.skipf("%v of the documents were left when the question was sent: too short to tell whether it passes them", left)
		case waited <= left*2/3:
			passed++
		default:
			if late++; late == questionTries {
				r.errorf("a question waited for the documents before it: it took %v, %v alone, and %v of them were left when it was sent",
					q.took, own, left)
				return
			}
		}
	}
}

// busy takes every place of both roles at once, which shows that each role has places of its own, and sends one more of each.
func busy(r *run) {
	l := r.caps.GetLimits()
	nd, nq := int(l.GetConcurrency()), int(l.GetQuestionConcurrency())
	if nd > 8 || nq > 8 {
		r.skipf("%d and %d places: the case takes at most 8 of each", nd, nq)
	}
	end := time.Now().Add(r.o.BusyWait)
	for {
		var wg sync.WaitGroup
		var held []*later
		for range nd {
			held = append(held, r.start(&wg, r.bulk(document)))
		}
		for range nq {
			held = append(held, r.start(&wg, r.bulk(question)))
		}
		time.Sleep(overlap)
		extra := map[string]*later{
			"one more call with documents":  r.start(&wg, r.bulk(document)),
			"one more call with a question": r.start(&wg, r.bulk(question)),
		}
		wg.Wait()
		var bad error
		shortest := time.Duration(math.MaxInt64)
		for _, c := range held {
			shortest = min(shortest, c.took)
			if c.err != nil {
				bad = c.err
			}
		}
		if bad != nil {
			// A place may still be taken by a call of an earlier case.
			if _, reason := embed.Classify(bad); reason == embed.ReasonBusy && time.Now().Before(end) {
				continue
			}
			r.errorf("a call within the places: %v", bad)
			return
		}
		for what, c := range extra {
			switch _, reason := embed.Classify(c.err); {
			case reason == embed.ReasonBusy:
				r.refused(what, c.err, embed.ReasonBusy)
			case c.err != nil:
				r.errorf("%s: %v", what, c.err)
			case shortest < tooShort:
				r.skipf("the calls took %v: too short to take every place", shortest)
			default:
				r.errorf("%s than the places is answered", what)
			}
		}
		return
	}
}

func givenUp(r *run) {
	for range min(r.caps.GetLimits().GetConcurrency(), 8) + 1 {
		ctx, cancel := context.WithTimeout(r.ctx, overlap)
		_, _ = r.once(ctx, r.bulk(document))
		cancel()
	}
	r.answer(r.request(document, "a text"))
}

func nothingEchoed(r *run) {
	const secret = "s3cret-mark-91"
	l := r.caps.GetLimits()
	noRole := r.request(document, secret)
	noRole.Role = 0
	region := r.request(document, secret)
	region.AllowedReach = embedv1alpha1.Reach_REACH_UNSPECIFIED
	for what, req := range map[string]*embedv1alpha1.EmbedRequest{
		"no role": noRole, "no reach": region,
		"too many texts": r.request(document, slices.Repeat([]string{secret}, int(l.GetTexts())+1)...),
		"too many bytes": r.request(document, secret+strings.Repeat("x", int(l.GetCallBytes()))), //nolint:gosec // at most 3 MiB
	} {
		_, err := r.send(req)
		if err == nil {
			r.errorf("%s: answered", what)
		} else if strings.Contains(err.Error(), secret) {
			r.errorf("%s: the refusal repeats the request", what)
		}
	}
	long := secret + strings.Repeat("x", int(min(l.GetTextBytes(), l.GetCallBytes()))) //nolint:gosec // at most 3 MiB
	if res, err := r.send(r.request(document, long)); err == nil {
		for _, it := range res.GetItems() {
			if strings.Contains(it.GetRefused(), secret) {
				r.errorf("a refused item repeats its text")
			}
		}
	} else if strings.Contains(err.Error(), secret) {
		r.errorf("a long text: the refusal repeats it")
	}
}

func deniedAfterFailure(r *run) {
	if !r.o.FailedCheck {
		r.skipf("the driver was not started with a check that fails")
	}
	if got := r.caps.GetSpaceCheck(); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED {
		r.errorf("space_check %v after a call, want failed", got)
	}
	// Every call, and again: also one of which nothing would be sent.
	for _, text := range []string{"a text", "a text", ""} {
		for _, role := range []embedv1alpha1.Role{question, document} {
			_, err := r.send(r.request(role, text))
			if _, reason := embed.Classify(err); reason != embed.ReasonDenied || connect.CodeOf(err) != connect.CodePermissionDenied {
				r.errorf("a call after a failed check: %v, want denied", err)
			}
			// The reference texts went to the server before the denial.
			if _, ok := embed.AttemptOf(err); err != nil && !ok {
				r.errorf("a denial after a failed check has no attempt")
			}
		}
	}
	// A failed check of the texts denies pictures too.
	if len(r.caps.GetPictureTypes()) > 0 {
		_ = r.deniedPicture(drawn(64, 48, mediaPNG))
	}
	if after, err := r.capabilities(); err != nil || after.GetSpaceCheck() != embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED {
		r.errorf("space_check does not stay failed: %v", err)
	}
}
