// Package scanblocks is a driver of the convert port that reads the text of a picture, such as a scan, block by block: a layout
// server finds the blocks of the page and their reading order, the driver cuts them out and asks a vision model on a server with
// the OpenAI shape for the text of one at a time (record 0098). A picture is one page and gives at most one piece. The text is a
// model's, so it can hold words that are not in the picture (engine.generated).
//
// atoom.id/model holds the decoding of the picture, the limits and the client of the model (atoom.id/model/openai). The picture
// goes to the layout server of the settings and its pieces to the model server of the settings, and nowhere else: no redirect is
// followed and no proxy is taken from the environment. No text of an answer or of the picture is logged or put into an error.
package scanblocks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	"atoom.id/model"
	client "atoom.id/model/openai"
	"atoom.id/model/picture"
)

// rules is the version of what the driver itself does to a picture, a question and an answer. A change that can change an answer
// changes it, and with it the build.
const rules = "1"

// The built-in words to the model, one for each kind of block, and the name of their version. A change of them changes the name.
const (
	DefaultTextWords    = "OCR:"
	DefaultTableWords   = "Table Recognition:"
	DefaultFormulaWords = "Formula Recognition:"
	builtInVersion      = "blocks-1"
)

const maxWordsBytes = 4 << 10

// The settings of an [Options] that names none, and the most it may name.
const (
	DefaultOutputTokens = 4000
	DefaultTextBytes    = 64 << 10
	MaxTextBytes        = 1 << 20
)

// notRead are the blocks that hold no text to be read.
var notRead = []string{"image", "header_image", "footer_image", "chart", "seal"}

// Options are the settings of the driver.
type Options struct {
	// Client is the model server. Its Limits are those of pictures and time: the driver sets those of text and answers itself.
	// PictureBytes and PicturePixels bound the page as it comes, SendPixelsSide the longer side of a piece that is sent, and WallMs
	// the whole page. TextOnly is refused and Temperature is not used: it is 0. Nil limits are [DefaultLimits].
	Client client.Options
	// Layout is the layout server.
	Layout Layout
	// TextWords, TableWords and FormulaWords are what the model is asked of a block; "" is the built-in word.
	TextWords, TableWords, FormulaWords string
	// OutputTokens is the most one piece may use, thinking included.
	OutputTokens uint32
	// TextBytes is the text that is kept; more is cut and marked.
	TextBytes uint64
}

// DefaultLimits are the limits of a driver whose host sets none. A page is many questions, and a small machine takes minutes for
// it. A piece is sent as it is cut: the model server shrinks by itself what its model cannot take.
func DefaultLimits() *model.Limits {
	l := client.DefaultLimits()
	l.Pictures, l.WallMs, l.SendPixelsSide = 1, uint64(20*time.Minute/time.Millisecond), 8192
	return l
}

// Driver serves the convert port.
type Driver struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	client                *client.Client
	model                 *model.Gate
	layout                *layout
	files                 *convert.Gate
	text, table, formula  string
	version, build        string
	limits                *convertv1alpha1.Limits
	data                  *convertv1alpha1.DataFlow
	inputBytes, maxPixels uint64
}

var _ convertv1alpha1connect.ConvertServiceHandler = (*Driver)(nil)

// New makes the driver. It opens no connection: the servers are first reached by the first picture.
func New(o Options) (*Driver, error) {
	if o.OutputTokens == 0 {
		o.OutputTokens = DefaultOutputTokens
	}
	if o.TextBytes == 0 {
		o.TextBytes = DefaultTextBytes
	}
	if o.TextBytes > MaxTextBytes {
		return nil, fmt.Errorf("scan-blocks: text_bytes is at most %d", MaxTextBytes)
	}
	if o.Client.TextOnly {
		return nil, errors.New("scan-blocks: a model that takes no pictures cannot read one")
	}
	d := &Driver{version: builtInVersion}
	for _, w := range []struct {
		to            *string
		set, builtInW string
	}{{&d.text, o.TextWords, DefaultTextWords}, {&d.table, o.TableWords, DefaultTableWords}, {&d.formula, o.FormulaWords, DefaultFormulaWords}} {
		*w.to = w.set
		if w.set == "" {
			*w.to = w.builtInW
		}
		if len(*w.to) > maxWordsBytes || !utf8.ValidString(*w.to) || strings.TrimSpace(*w.to) == "" {
			return nil, errors.New("scan-blocks: the words to the model are text of at most 4 KiB")
		}
	}
	if d.text != DefaultTextWords || d.table != DefaultTableWords || d.formula != DefaultFormulaWords {
		sum, err := digest([]string{d.text, d.table, d.formula})
		if err != nil {
			return nil, err
		}
		d.version = "words-sha256:" + sum
	}

	l := DefaultLimits()
	if o.Client.Limits != nil {
		*l = *o.Client.Limits
	}
	d.inputBytes, d.maxPixels = l.PictureBytes, l.PicturePixels
	wall, concurrency := l.WallMs, l.Concurrency
	l.Pictures, l.OutputTokens = 1, o.OutputTokens
	l.TextBytes = maxWordsBytes
	// The most an answer can be, so that one above text_bytes is cut and marked, not refused.
	l.AnswerBytes = model.MaxAnswerBytes
	// A piece is bounded by the pixels of its page. Written with no loss it can be larger than the file it came from.
	l.PictureBytes = 4*min(l.PicturePixels, 1<<40) + 1<<20
	o.Client.Limits, o.Client.Temperature = l, 0

	var err error
	if d.client, err = client.New(o.Client); err != nil {
		return nil, err
	}
	if d.model, err = model.NewGate(d.client.GateConfig()); err != nil {
		return nil, err
	}
	if d.layout, err = newLayout(o.Layout, o.Client.Logger); err != nil {
		return nil, err
	}
	info := d.client.Info()
	d.data = dataFlow(info.Data, o.Layout.Reach, d.layout.server.Destination)
	d.limits = &convertv1alpha1.Limits{InputBytes: d.inputBytes, TextBytes: o.TextBytes, WallMs: wall, Concurrency: concurrency}
	if d.files, err = convert.NewGate(info.PictureTypes, d.limits, convert.WithData(d.data)); err != nil {
		return nil, err
	}
	sum, err := digest([]string{rules, info.Build, d.layout.build, d.text, d.table, d.formula})
	if err != nil {
		return nil, err
	}
	d.build = "convert-scan-blocks-" + rules + "-" + sum
	return d, nil
}

func digest(of []string) (string, error) {
	b, err := json.Marshal(of)
	if err != nil {
		return "", fmt.Errorf("scan-blocks: a digest: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8]), nil
}

// dataFlow says where a file goes when it goes to two servers: the wider reach of the two, and both destinations in the one field
// of the contract, the layout server first, as it gets the file first.
func dataFlow(m model.DataFlow, layoutReach model.Reach, layoutDestination string) *convertv1alpha1.DataFlow {
	destination := m.Destination
	if layoutDestination != destination {
		destination = layoutDestination + ", " + destination
	}
	return &convertv1alpha1.DataFlow{
		Reach: convertv1alpha1.Reach(max(m.Reach, layoutReach)), Destination: destination, Regions: m.Regions, //nolint:gosec // 1 to 3
	}
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) { return convert.NewHandler(d, convert.Upload{}) }

// Capabilities says what the driver takes and where a picture goes. It asks no server.
func (d *Driver) Capabilities(context.Context, *connect.Request[convertv1alpha1.CapabilitiesRequest]) (*connect.Response[convertv1alpha1.CapabilitiesResponse], error) {
	info := d.client.Info()
	return connect.NewResponse(&convertv1alpha1.CapabilitiesResponse{
		MediaTypes: info.PictureTypes, Engine: d.engine(info.Engine), Limits: proto.CloneOf(d.limits), Build: d.build,
		Data: proto.CloneOf(d.data), Price: price(info.Price),
	}), nil
}

// Convert takes one picture.
func (d *Driver) Convert(ctx context.Context, stream *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	res, err := d.files.Do(ctx, stream, func(src *convertv1alpha1.Source) (convert.Job, error) {
		return &job{d: d, src: src}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// job is one picture, held in memory until the call ends.
type job struct {
	bytes.Buffer
	d   *Driver
	src *convertv1alpha1.Source
}

// Close drops the picture.
func (j *job) Close() error {
	j.Buffer = bytes.Buffer{}
	return nil
}

// Convert has the page cut into its blocks and the model asked for the text of each.
func (j *job) Convert(ctx context.Context) (*convertv1alpha1.ConvertResponse, error) {
	d := j.d
	// The wall time is that of the whole page.
	page, cancel := context.WithTimeout(ctx, time.Duration(d.limits.GetWallMs())*time.Millisecond) //nolint:gosec // at most a day
	defer cancel()
	late := func() bool { return errors.Is(page.Err(), context.DeadlineExceeded) }

	img, kind, err := picture.Upright(page, j.Bytes(), j.src.GetMediaType(), picture.Rules{Bytes: d.inputBytes, Pixels: d.maxPixels})
	switch {
	case late():
		return nil, convert.Refuse(convert.ReasonSlow)
	case errors.Is(err, picture.ErrKind):
		return nil, convert.Refuse(convert.ReasonKind)
	case errors.Is(err, picture.ErrBroken):
		return nil, convert.Refuse(convert.ReasonBroken)
	case errors.Is(err, picture.ErrBound):
		return nil, convert.Refuse(convert.ReasonBound)
	case err != nil:
		return nil, convert.Refuse(convert.ReasonKilled)
	}
	blocks, failed := d.layout.find(page, j.Bytes(), kind, img.Rect.Dx(), img.Rect.Dy())
	r := &reading{d: d}
	if failed != nil {
		switch {
		case !failed.sent:
			return nil, convert.Refuse(failed.reason)
		case late():
			return nil, r.refuse(convert.ReasonSlow, 0)
		}
		return nil, r.refuse(failed.reason, failed.retryAfter)
	}
	for _, b := range blocks {
		if slices.Contains(notRead, b.Label) {
			continue
		}
		if err := r.read(page, j.src, img, b); err != nil {
			return nil, err
		}
		if late() {
			return nil, r.refuse(convert.ReasonSlow, 0)
		}
		if err := ctx.Err(); err != nil {
			return nil, err // the gate answers for a caller that is gone
		}
	}
	if r.refused > 0 && r.refused == r.spent.questions {
		// The model server took no piece at all: more likely the wrong server than a page with nothing on it.
		return nil, r.refuse(convert.ReasonKilled, 0)
	}
	return r.response(), nil
}

// reading is what has come of the pieces of one page so far.
type reading struct {
	d           *Driver
	texts       []string
	spent       tally
	cut, unread bool
	refused     int // the pieces that the model server answered with 400
}

// read asks for one block. An error is a refusal of the whole page.
func (r *reading) read(ctx context.Context, src *convertv1alpha1.Source, page *image.RGBA, b block) error {
	d := r.d
	words, table := d.text, false
	switch b.Label {
	case "table":
		words, table = d.table, true
	case "display_formula", "inline_formula":
		words = d.formula
	}
	img, ok := cut(page, b, d.maxPixels)
	if !ok {
		return r.refuse(convert.ReasonBound, 0)
	}
	data, err := encode(img)
	if err != nil {
		return r.refuse(convert.ReasonKilled, 0)
	}
	reach := model.Reach(src.GetAllowedReach())
	if reach == 0 {
		// The gate of the files let a source without a reach in: the driver stays on its machine.
		reach = model.ReachMachine
	}
	task := &model.Task{
		Version: d.version,
		Inputs: []model.Input{
			{Picture: &model.PictureInput{Size: uint64(len(data)), MediaType: picture.PNG}},
			{Text: words},
		},
		MaxOutputTokens: d.client.GateConfig().Limits.OutputTokens, EndLoops: true,
		AllowedReach: reach, AllowedRegions: src.GetAllowedRegions(),
	}
	res, err := model.Do(ctx, d.model, task, &whole{data: data}, func(ctx context.Context, q *model.Question) (*model.Result, error) {
		return d.client.Ask(ctx, q)
	})
	if err != nil {
		// The page's time is over or the caller is gone: what the server counted is not known.
		if ctx.Err() != nil {
			r.spent.add(model.Usage{})
			return nil
		}
		return r.failed(err)
	}
	r.spent.add(res.Usage)
	r.cut, r.unread = r.cut || res.Cut, r.unread || res.Looped
	text := strings.TrimSpace(res.Text)
	if table {
		text = tableText(text)
	}
	if text != "" {
		r.texts = append(r.texts, text)
	}
	return nil
}

// failed says what a question that gave no text means for the page: nil when the page goes on without the piece.
func (r *reading) failed(err error) error {
	_, reason := model.Classify(err)
	a, sent := model.AttemptOf(err)
	if sent {
		if a.Status == http.StatusBadRequest {
			// The server does not take this piece. No model ran.
			var none uint64
			r.spent.add(model.Usage{InputTokens: &none, OutputTokens: &none})
			r.unread = true
			r.refused++
			return nil
		}
		r.spent.add(a.Usage)
		switch reason {
		case model.ReasonCut: // the token limit ended the answer before any text
			r.cut = true
			return nil
		case model.ReasonUnfit: // the model answered with nothing
			r.unread = true
			return nil
		}
	}
	switch reason {
	case model.ReasonBusy:
		// The model's gate has no place: nothing of the file's, and a job cannot say busy.
		reason = convert.ReasonEngine
	case model.ReasonCut, model.ReasonUnfit:
		reason = convert.ReasonKilled
	}
	var wait time.Duration
	if sent {
		wait = a.RetryAfter
	}
	return r.refuse(reason, wait)
}

// refuse is the refusal of a page that has left the driver.
func (r *reading) refuse(reason string, retryAfter time.Duration) error {
	d := r.d
	info := d.client.Info()
	made := &convertv1alpha1.Attempt{Engine: d.engine(info.Engine), Build: d.build, Usage: usage(r.spent.usage(info.Price))}
	if retryAfter > 0 {
		ms := uint64(retryAfter.Milliseconds()) //nolint:gosec // above 0
		made.RetryAfterMs = &ms
	}
	return convert.RefuseSent(reason, made)
}

func (r *reading) response() *convertv1alpha1.ConvertResponse {
	d := r.d
	info := d.client.Info()
	var pieces []*convertv1alpha1.Piece
	if text := convert.Clean(strings.Join(r.texts, "\n\n")); text != "" {
		pieces = []*convertv1alpha1.Piece{{Text: text, Place: &convertv1alpha1.Piece_Page{Page: 1}}}
	}
	pieces, over := convert.Cut(pieces, d.limits.GetTextBytes())
	return &convertv1alpha1.ConvertResponse{
		Pieces: pieces, Extent: &convertv1alpha1.Extent{PagesTotal: 1, PagesRead: 1, TextCut: r.cut || over, TextUnread: r.unread},
		Engine: d.engine(info.Engine), Build: d.build, Usage: usage(r.spent.usage(info.Price)),
	}
}

// tally adds up what the model server counted. A count that one question lacks is not known for the page.
type tally struct {
	input, output, reasoning       uint64
	noInput, noOutput, noReasoning bool
	questions                      int
}

func (t *tally) add(u model.Usage) {
	t.questions++
	sum := func(total *uint64, missing *bool, n *uint64) {
		if n == nil {
			*missing = true
			return
		}
		*total += *n
	}
	sum(&t.input, &t.noInput, u.InputTokens)
	sum(&t.output, &t.noOutput, u.OutputTokens)
	sum(&t.reasoning, &t.noReasoning, u.ReasoningTokens)
}

// usage is the sum. A page with no question used no tokens.
func (t tally) usage(p *model.Price) model.Usage {
	var u model.Usage
	if !t.noInput {
		u.InputTokens = &t.input
	}
	if !t.noOutput {
		u.OutputTokens = &t.output
	}
	if !t.noReasoning && t.questions > 0 {
		u.ReasoningTokens = &t.reasoning
	}
	model.SetCost(&u, p)
	return u
}

// whole gives a buffered picture to the model's gate as one chunk.
type whole struct {
	data []byte
	read bool
}

func (w *whole) Receive() bool {
	if w.read {
		return false
	}
	w.read = true
	return true
}
func (w *whole) Chunk() ([]byte, bool) { return w.data, true }
func (w *whole) Err() error            { return nil }

func (d *Driver) engine(e model.Engine) *convertv1alpha1.Engine {
	return &convertv1alpha1.Engine{
		Name: e.Name, Version: e.Version, Model: e.Model, Service: e.Service, Instructions: d.version, Generated: true,
	}
}

func price(p *model.Price) *convertv1alpha1.Price {
	if p == nil {
		return nil
	}
	return &convertv1alpha1.Price{
		Currency: p.Currency, InputPerMillionMicros: p.InputPerMillionMicros, OutputPerMillionMicros: p.OutputPerMillionMicros,
	}
}

func usage(u model.Usage) *convertv1alpha1.Usage {
	return &convertv1alpha1.Usage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, ReasoningTokens: u.ReasoningTokens, CostMicros: u.CostMicros,
		Currency: u.Currency,
	}
}
