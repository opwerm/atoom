// Package scanopenai is a driver of the convert port that reads the text of a picture, such as a scan, with a vision model on a
// server with the OpenAI shape (llama.cpp, vLLM) at home (record 0071). A picture is one page and gives at most one piece. The
// text is a model's, so it can hold words that are not in the picture (engine.generated).
//
// atoom.id/model holds the reach of the data, the picture's preparation, the limits and the client (atoom.id/model/openai). The
// picture goes to the server of the settings and nowhere else: no redirect is followed and no proxy is taken from the environment.
// No text of an answer or of the picture is logged or put into an error.
package scanopenai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
)

// rules is the version of what the driver itself does to a question and to an answer. A change that can change an answer changes
// it, and with it the build.
const (
	rules      = "2"
	rulesLoops = "1" // with KeepLoops: as before loops were ended
)

// The built-in instructions and the name of their version. A change of one word of them changes the name.
const (
	builtInVersion = "scan-1"
	scanText       = "Write down all text on this page exactly, keep the reading order and the language, no comments. " +
		"If there is no text, answer with the single word NONE."
)

// noText is the answer of a model for a picture with no text.
const noText = "NONE"

const maxInstructionsBytes = 16 << 10

// The settings of an [Options] that names none, and the most it may name.
const (
	DefaultOutputTokens = 4096
	DefaultTextBytes    = 64 << 10
	MaxTextBytes        = 1 << 20
)

// Options are the settings of the driver.
type Options struct {
	// Client is the model server. Its Limits are those of pictures and time: the driver sets those of text and answers itself.
	// TextOnly is refused. Nil limits are [DefaultLimits].
	Client client.Options
	// InstructionsFile replaces the built-in instructions: its whole text is the words to the model. "" keeps them. It is read at
	// start. A picture with no text is one the model answers with NONE, or with nothing the driver takes as text.
	InstructionsFile string
	// OutputTokens is the most one picture may use, thinking included.
	OutputTokens uint32
	// TextBytes is the text that is kept; more is cut and marked.
	TextBytes uint64
	// KeepLoops takes the answer in one piece and keeps all of it, for a server that cannot answer in pieces. Without it an answer
	// that only repeats itself is ended, its start is kept, and the extent says text_unread.
	KeepLoops bool
}

// DefaultLimits are the limits of a driver whose host sets none. A small model on a processor is slow: a full page takes minutes.
func DefaultLimits() *model.Limits {
	l := client.DefaultLimits()
	l.Pictures, l.WallMs = 1, uint64(10*time.Minute/time.Millisecond)
	return l
}

// Driver serves the convert port.
type Driver struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	client       *client.Client
	model        *model.Gate
	files        *convert.Gate
	instructions string
	version      string
	build        string
	limits       *convertv1alpha1.Limits
	keepLoops    bool
}

var _ convertv1alpha1connect.ConvertServiceHandler = (*Driver)(nil)

func readInstructions(path string) (text, version string, err error) {
	bad := func(why string) (string, string, error) {
		return "", "", errors.New("scan-openai: the instructions file " + why)
	}
	f, err := os.Open(path) //nolint:gosec // the host's own setting
	if err != nil {
		return "", "", fmt.Errorf("scan-openai: the instructions file: %w", err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxInstructionsBytes+1))
	switch {
	case err != nil:
		return "", "", fmt.Errorf("scan-openai: the instructions file: %w", err)
	case len(raw) > maxInstructionsBytes:
		return bad("is over 16 KiB")
	case !utf8.Valid(raw) || strings.TrimSpace(string(raw)) == "":
		return bad("is empty or no text")
	}
	sum := sha256.Sum256(raw)
	return string(raw), "file-sha256:" + hex.EncodeToString(sum[:]), nil
}

// New makes the driver. It opens no connection: the server is first reached by the first picture.
func New(o Options) (*Driver, error) {
	if o.OutputTokens == 0 {
		o.OutputTokens = DefaultOutputTokens
	}
	if o.TextBytes == 0 {
		o.TextBytes = DefaultTextBytes
	}
	if o.TextBytes > MaxTextBytes {
		return nil, fmt.Errorf("scan-openai: text_bytes is at most %d", MaxTextBytes)
	}
	if o.Client.TextOnly {
		return nil, errors.New("scan-openai: a model that takes no pictures cannot read one")
	}
	d := &Driver{instructions: scanText, version: builtInVersion, keepLoops: o.KeepLoops}
	if o.InstructionsFile != "" {
		var err error
		if d.instructions, d.version, err = readInstructions(o.InstructionsFile); err != nil {
			return nil, err
		}
	}
	l := DefaultLimits()
	if o.Client.Limits != nil {
		*l = *o.Client.Limits
	}
	l.Pictures, l.OutputTokens = 1, o.OutputTokens
	l.TextBytes = maxInstructionsBytes
	// The most an answer can be, so that one above text_bytes is cut and marked, not refused.
	l.AnswerBytes = model.MaxAnswerBytes
	o.Client.Limits = l
	var err error
	if d.client, err = client.New(o.Client); err != nil {
		return nil, err
	}
	if d.model, err = model.NewGate(d.client.GateConfig()); err != nil {
		return nil, err
	}
	info := d.client.Info()
	d.limits = &convertv1alpha1.Limits{
		InputBytes: l.PictureBytes, TextBytes: o.TextBytes, WallMs: l.WallMs, Concurrency: l.Concurrency,
	}
	if d.files, err = convert.NewGate(info.PictureTypes, d.limits, convert.WithData(dataFlow(info.Data))); err != nil {
		return nil, err
	}
	rules := rules
	if d.keepLoops {
		rules = rulesLoops
	}
	made, err := json.Marshal([]any{rules, info.Build, d.version})
	if err != nil {
		return nil, fmt.Errorf("scan-openai: the build: %w", err)
	}
	sum := sha256.Sum256(made)
	d.build = "convert-scan-openai-" + rules + "-" + hex.EncodeToString(sum[:8])
	return d, nil
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) { return convert.NewHandler(d, convert.Upload{}) }

// Capabilities says what the driver takes and where a picture goes. It asks the server nothing.
func (d *Driver) Capabilities(context.Context, *connect.Request[convertv1alpha1.CapabilitiesRequest]) (*connect.Response[convertv1alpha1.CapabilitiesResponse], error) {
	info := d.client.Info()
	return connect.NewResponse(&convertv1alpha1.CapabilitiesResponse{
		MediaTypes: info.PictureTypes, Engine: d.engine(info.Engine), Limits: proto.CloneOf(d.limits), Build: d.build,
		Data: dataFlow(info.Data), Price: price(info.Price),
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

// whole gives the buffered picture to the model's gate as one chunk.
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

// Convert asks the model for the text of the picture.
func (j *job) Convert(ctx context.Context) (*convertv1alpha1.ConvertResponse, error) {
	d := j.d
	reach := model.Reach(j.src.GetAllowedReach())
	if reach == 0 {
		// The gate of the files let a source without a reach in: the driver stays on its machine.
		reach = model.ReachMachine
	}
	task := &model.Task{
		Instructions: d.instructions, Version: d.version,
		Inputs:          []model.Input{{Picture: &model.PictureInput{Size: uint64(j.Len()), MediaType: j.src.GetMediaType()}}}, //nolint:gosec // a length
		MaxOutputTokens: d.client.GateConfig().Limits.OutputTokens, EndLoops: !d.keepLoops,
		AllowedReach: reach, AllowedRegions: j.src.GetAllowedRegions(),
	}
	res, err := model.Do(ctx, d.model, task, &whole{data: j.Bytes()}, func(ctx context.Context, q *model.Question) (*model.Result, error) {
		return d.client.Ask(ctx, q)
	})
	if err != nil {
		return d.refused(err)
	}
	text := strings.TrimSpace(res.Text)
	if strings.EqualFold(strings.Trim(text, " .\"'"), noText) {
		text = ""
	}
	return d.response(text, res.Cut, res.Looped, res.Engine, res.Usage), nil
}

// refused is what the job says for a call of the model that gave no result.
func (d *Driver) refused(err error) (*convertv1alpha1.ConvertResponse, error) {
	_, reason := model.Classify(err)
	a, sent := model.AttemptOf(err)
	switch reason {
	case model.ReasonCut:
		// The token limit ended the answer before any text: a page that was read in part, with nothing to keep.
		if sent {
			return d.response("", true, false, a.Engine, a.Usage), nil
		}
		reason = model.ReasonKilled
	case model.ReasonBusy:
		// The model's gate has no place: nothing of the file's, and a job cannot say busy.
		reason = model.ReasonEngine
	case model.ReasonUnfit:
		// The model gave no text and not the word for none. Another try may give it.
		reason = convert.ReasonKilled
	}
	if !sent {
		return nil, convert.Refuse(reason)
	}
	made := &convertv1alpha1.Attempt{Engine: d.engine(a.Engine), Build: d.build, Usage: usage(a.Usage)}
	if a.RetryAfter > 0 {
		ms := uint64(a.RetryAfter.Milliseconds()) //nolint:gosec // above 0
		made.RetryAfterMs = &ms
	}
	return nil, convert.RefuseSent(reason, made)
}

func (d *Driver) response(text string, cut, looped bool, engine model.Engine, u model.Usage) *convertv1alpha1.ConvertResponse {
	var pieces []*convertv1alpha1.Piece
	if text = convert.Clean(text); text != "" {
		pieces = []*convertv1alpha1.Piece{{Text: text, Place: &convertv1alpha1.Piece_Page{Page: 1}}}
	}
	pieces, over := convert.Cut(pieces, d.limits.GetTextBytes())
	return &convertv1alpha1.ConvertResponse{
		Pieces: pieces, Extent: &convertv1alpha1.Extent{PagesTotal: 1, PagesRead: 1, TextCut: cut || over, TextUnread: looped},
		Engine: d.engine(engine), Build: d.build, Usage: usage(u),
	}
}

func (d *Driver) engine(e model.Engine) *convertv1alpha1.Engine {
	return &convertv1alpha1.Engine{
		Name: e.Name, Version: e.Version, Model: e.Model, Service: e.Service, Instructions: d.version, Generated: true,
	}
}

func dataFlow(f model.DataFlow) *convertv1alpha1.DataFlow {
	return &convertv1alpha1.DataFlow{
		Reach: convertv1alpha1.Reach(f.Reach), Destination: f.Destination, Regions: f.Regions, //nolint:gosec // 1 to 3, the same values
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
