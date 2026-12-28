package openai

// The vector of a picture, asked of the llama.cpp server in its own form (record 0088), since the OpenAI shape has no picture for
// embeddings: GET /props says whether it reads pictures and which text stands for one, and POST /embeddings takes that text with
// the picture. Both are at the server's root, not under /v1.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"atoom.id/model"
)

// pictureRules is the version of what the client itself does to a request for the vector of a picture and to its answer.
const pictureRules = "1"

// The most that is read of the server's /props, which holds its chat template too, and of the marker it names.
const (
	maxPropsBytes  = 1 << 20
	maxMarkerBytes = 256
)

// PictureEmbedder asks one llama.cpp server for the vectors of pictures. It has the walls of [Client].
type PictureEmbedder struct {
	c          *Client
	props      *Client
	dimensions int

	mu     sync.Mutex
	marker string // the text that stands for a picture, new at each start of the server; "": not known
}

// NewPictureEmbedder makes it from the settings of a client. dimensions is the length of the model's vectors. Limits, Thinking,
// ServerShrinking and Temperature are not used. It opens no connection.
func NewPictureEmbedder(o Options, dimensions int) (*PictureEmbedder, error) {
	if dimensions < 1 || dimensions > MaxDimensions {
		return nil, errors.New("openai: the dimensions are 1 to 16384")
	}
	c, err := newTextClient(o, "/embeddings", "embed-picture-"+pictureRules, pictureRules, dimensions)
	if err != nil {
		return nil, err
	}
	root := strings.TrimSuffix(c.endpoint.url, "/v1/embeddings")
	c.endpoint.url = root + "/embeddings"
	props := *c
	props.endpoint.url = root + "/props"
	return &PictureEmbedder{c: c, props: &props, dimensions: dimensions}, nil
}

// Info says which model is asked and where the pictures go. It asks the server nothing.
func (p *PictureEmbedder) Info() Info { return p.c.info() }

type nativeRequest struct {
	Content any `json:"content"` // a text, or a nativePicture
}

type nativePicture struct {
	Prompt string   `json:"prompt_string"`
	Data   []string `json:"multimodal_data"`
}

// Embed asks for the vector of one picture, a JPEG or PNG, sent as it is. The result has one item. The server is asked first
// whether it reads pictures; one that does not is denied. A request that failed is sent once more only when the server was started
// again meanwhile, which [Embedded.Restarted] then says. A picture that the server cannot take is refused in its item, killed only
// after the server still gave the vector of "a". An error, made with [model.Refuse], is a call that failed as a whole (engine,
// killed, quota, denied, slow). The server counts no tokens. ctx bounds the whole call.
func (p *PictureEmbedder) Embed(ctx context.Context, picture []byte) (Embedded, error) {
	start := time.Now()
	out := Embedded{Items: make([]Embedding, 1)}
	marker := ""
	k := &pieces[Embedding]{
		c: p.c, uncounted: true,
		request: func(at []int) any {
			if at[0] == probe {
				return nativeRequest{Content: "a"}
			}
			return nativeRequest{Content: nativePicture{Prompt: marker, Data: []string{base64.StdEncoding.EncodeToString(picture)}}}
		},
		limit:   func([]int, int) int64 { return int64(32*p.dimensions+1024) + pieceRoom },
		read:    func(raw []byte, _ []int) ([]Embedding, string) { return p.read(ctx, raw) },
		refused: func(reason string) Embedding { return Embedding{Refused: reason} },
	}
	reason := p.ask(ctx, k, &marker, out.Items, &out.Restarted)
	refused := 0
	if out.Items[0].Refused != "" {
		refused = 1
	}
	err := k.end(ctx, "model: an embedding of a picture", reason, 1, refused, start)
	out.Usage, out.Requests = k.spent.usage(p.c.o.Price), k.spent.requests
	if err != nil {
		out.Items = nil
	}
	return out, err
}

// ask sends the picture and fills out. It returns "" or the reason why the call failed. marker is what the request of k holds.
func (p *PictureEmbedder) ask(ctx context.Context, k *pieces[Embedding], marker *string, out []Embedding, restarted *bool) string {
	token, err := p.c.token(ctx)
	if err != nil {
		p.c.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the token cannot be read")
		return p.c.noToken()
	}
	k.token = token
	if *marker = p.known(); *marker == "" {
		m, reason := p.ready(ctx, token)
		if reason != "" {
			return reason
		}
		*marker = m
	}
	got, reason := k.send(ctx, []int{0})
	// A server that was started again has another marker and fails on the old one: the marker is read again after a failure.
	if reason != "" && reason != model.ReasonQuota && ctx.Err() == nil {
		old := *marker
		switch again, why := p.ready(ctx, token); {
		case why == model.ReasonDenied:
			return why
		case why == "" && again != old:
			*marker, *restarted = again, true
			got, reason = k.send(ctx, []int{0})
		}
	}
	switch {
	case reason == "":
		out[0] = got[0]
		return ""
	case attributable(reason):
		return k.blame(ctx, out, 0, reason)
	}
	return k.why(ctx, reason)
}

func (p *PictureEmbedder) known() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.marker
}

func (p *PictureEmbedder) keep(marker string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.marker = marker
}

// ready reads the server's /props: the marker of a server that reads pictures, or the reason why there is none. Nothing of a
// picture leaves the driver with it, so a failure with no known cause is the server's (engine) and never a picture's.
func (p *PictureEmbedder) ready(ctx context.Context, token string) (string, string) {
	marker, reason, cause, status := p.readProps(ctx, token)
	p.keep(marker)
	if reason != "" {
		level := slog.LevelInfo
		if reason == model.ReasonDenied {
			level = slog.LevelError
		}
		p.c.o.Logger.LogAttrs(ctx, level, "model: the server cannot be asked about pictures", slog.String("outcome", reason),
			slog.Int("status", status), slog.String("failed_at", cause))
	}
	return marker, reason
}

func (p *PictureEmbedder) readProps(ctx context.Context, token string) (marker, reason, cause string, status int) {
	d := p.props
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.endpoint.url, http.NoBody)
	if err != nil {
		return "", model.ReasonEngine, "request", 0
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := d.client.Do(req)
	if err != nil {
		return "", model.ReasonEngine, "connection", 0
	}
	answer := res.Body // textStatus puts what it read in its place
	defer func() { _ = answer.Close() }()
	if res.StatusCode != http.StatusOK {
		o := outcome{reason: model.ReasonKilled}
		d.textStatus(&o, res)
		if o.reason == model.ReasonKilled {
			o.reason = model.ReasonEngine
		}
		return "", o.reason, "status", res.StatusCode
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxPropsBytes+1))
	var props struct {
		Modalities struct {
			Vision bool `json:"vision"`
		} `json:"modalities"`
		Marker string `json:"media_marker"`
	}
	switch {
	case err != nil:
		return "", model.ReasonEngine, "read", res.StatusCode
	case len(raw) > maxPropsBytes:
		return "", model.ReasonEngine, "size", res.StatusCode
	case json.Unmarshal(raw, &props) != nil:
		return "", model.ReasonEngine, "body", res.StatusCode
	}
	m := props.Marker
	if !props.Modalities.Vision || m == "" || len(m) > maxMarkerBytes || !utf8.ValidString(m) || strings.ContainsFunc(m, unicode.IsControl) {
		return "", model.ReasonDenied, "no vision", res.StatusCode
	}
	return m, "", "", res.StatusCode
}

// read reads the answer of the server's own form: an array of one entry, whose embedding is an array of one vector (a server
// that pools no tokens would send one for each).
func (p *PictureEmbedder) read(ctx context.Context, raw []byte) ([]Embedding, string) {
	list := atMost[embedEntry]{most: 1}
	if json.Unmarshal(raw, &list) != nil {
		return nil, model.ReasonKilled
	}
	entries, ok := byIndex(list.list, 1, func(e embedEntry) *int { return e.Index })
	if !ok || entries[0].Embedding == nil {
		return nil, model.ReasonKilled
	}
	var vectors []json.RawMessage
	switch err := decodeAtMost(entries[0].Embedding, &vectors, 1); {
	case errors.Is(err, errTooMany):
		p.c.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the server gives more than one vector for a picture: it pools no tokens")
		return nil, model.ReasonDenied
	case err != nil:
		return nil, model.ReasonKilled
	case len(vectors) == 0:
		return []Embedding{{Refused: model.ReasonUnfit}}, ""
	}
	v, values, reason := unit(vectors[0], p.dimensions)
	if reason == model.ReasonDenied {
		p.c.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the vectors have another number of dimensions than the settings",
			slog.Int("dimensions", p.dimensions), slog.Int("values_at_least", values))
		return nil, reason
	}
	return []Embedding{{Vector: v, Refused: reason}}, ""
}
