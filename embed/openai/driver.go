// Package openai is the driver of the embed port for a model server with the OpenAI shape, such as the llama.cpp server, at home
// (record 0078). The port (atoom.id/embed) holds the limits, the places and the check of the space; atoom.id/model/openai holds
// the client. The driver holds the card of the model: what makes its space, and the fixed texts and pictures the server is
// checked with. The inputs go to the server of the settings and nowhere else: no redirect is followed and no proxy is taken from
// the environment. No text, no picture, no vector and no message of the server is logged or put into an error.
//
// A host that sets it takes pictures too, into the same space (record 0088): the llama.cpp server is then asked in its own form.
package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"atoom.id/embed"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	client "atoom.id/model/openai"
)

// rules is the version of what the driver itself does to a text and to a vector. A change that can change a vector changes it,
// and with it the build. It is no part of the space.
const rules = "1"

// pictureRules is the same for a picture: how the driver prepares it and what it asks of the server.
const pictureRules = "1"

// PicturesLlamaCpp is the one value of [Options.Pictures]: the server takes pictures in llama.cpp's own form.
const PicturesLlamaCpp = "llama.cpp"

// Options are the settings of the driver.
type Options struct {
	// Client is the model server. Its Limits, Thinking, ServerShrinking, Temperature and TextOnly are not used.
	Client client.Options
	// Card names a built-in card ([Cards]), "" is [DefaultCard]. CardFile is a file that replaces it. Both are not set.
	Card, CardFile string
	// ServerBatch is the texts of one request to the server, 0 is [client.DefaultBatch].
	ServerBatch int
	// Limits are the limits in force; nil is [embed.DefaultLimits]. With text_tokens 0 the tokens are not counted.
	Limits *embedv1alpha1.Limits
	// CheckEvery is how long a passed check of the space is good; 0 is [embed.DefaultCheckEvery].
	CheckEvery time.Duration
	// Pictures says how the server takes pictures: "" (the driver takes none) or [PicturesLlamaCpp]. The limits of a picture
	// are those of Limits.
	Pictures string
	// PictureTokens is how many tokens the server was started to give a picture (llama.cpp: --image-min-tokens and
	// --image-max-tokens). Required with Pictures, and only then: the driver cannot see it, and it is part of the build.
	PictureTokens uint32
}

// New makes the driver. It opens no connection: the server is first reached by the first call.
func New(o Options) (*embed.Service, error) {
	c, err := loadCard(o.Card, o.CardFile)
	if err != nil {
		return nil, err
	}
	if o.ServerBatch == 0 {
		o.ServerBatch = client.DefaultBatch
	}
	e, err := client.NewEmbedder(o.Client, int(c.model.Dimensions), o.ServerBatch)
	if err != nil {
		return nil, err
	}
	limits := o.Limits
	if limits == nil {
		limits = embed.DefaultLimits()
	}
	var b embed.Backend = backend{e}
	if limits.GetTextTokens() > 0 {
		b = counting{backend{e}}
	}
	info := e.Info()
	// The vectors of a text can differ a little with what stands beside it in a request, so the batch is in the build.
	parts := []any{rules, info.Build, o.ServerBatch}
	config := embed.Config{
		Model: c.model, Engine: info.Engine, Data: info.Data, Price: info.Price, Limits: limits, Reference: c.reference,
		Similarity: c.similarity, CheckEvery: o.CheckEvery, Logger: o.Client.Logger,
	}
	switch {
	case o.Pictures == "" && o.PictureTokens != 0:
		return nil, errors.New("openai: picture_tokens is only for a driver that takes pictures")
	case o.Pictures == "":
	case o.Pictures != PicturesLlamaCpp:
		return nil, fmt.Errorf("openai: pictures is %q or nothing", PicturesLlamaCpp)
	case o.PictureTokens == 0:
		return nil, errors.New("openai: pictures need picture_tokens, the tokens the server gives a picture")
	default:
		p, err := client.NewPictureEmbedder(o.Client, int(c.model.Dimensions))
		if err != nil {
			return nil, err
		}
		limits = proto.CloneOf(limits)
		if limits.GetSendPixelsSide() == 0 {
			limits.SendPixelsSide = embed.DefaultPictureSide
		}
		config.Limits, config.PictureReference, config.PictureSimilarity = limits, c.pictures, c.pictureSimilarity
		// The longest side that is sent changes a vector a little, and so do the tokens of a picture.
		parts = append(parts, o.Pictures, pictureRules, p.Info().Build, o.PictureTokens, limits.GetSendPixelsSide())
		if limits.GetTextTokens() > 0 {
			b = countingSeeing{counting{backend{e}}, seeing{p}}
		} else {
			b = seeingBackend{backend{e}, seeing{p}}
		}
	}
	made, err := json.Marshal(parts)
	if err != nil {
		return nil, fmt.Errorf("openai: the build: %w", err)
	}
	sum := sha256.Sum256(made)
	config.Backend, config.Build = b, "embed-openai-"+rules+"-"+hex.EncodeToString(sum[:8])
	return embed.New(config)
}

// seeing is the client of pictures as the port asks it.
type seeing struct{ p *client.PictureEmbedder }

func (s seeing) EmbedPicture(ctx context.Context, _ string, data []byte) (embed.Output, error) {
	got, err := s.p.Embed(ctx, data)
	if err != nil {
		return embed.Output{}, err
	}
	out := output(got)
	out.Restarted = got.Restarted
	return out, nil
}

// The backends of a driver that takes pictures: the port asks a backend for what it can do by its methods.
type (
	seeingBackend struct {
		backend
		seeing
	}
	countingSeeing struct {
		counting
		seeing
	}
)

// backend is the client as the port asks it.
type backend struct{ e *client.Embedder }

func (b backend) Embed(ctx context.Context, texts []string) (embed.Output, error) {
	got, err := b.e.Embed(ctx, texts)
	if err != nil {
		return embed.Output{}, err
	}
	return output(got), nil
}

// output is what the client got as the port takes it.
func output(got client.Embedded) embed.Output {
	out := embed.Output{Items: make([]embed.Embedding, len(got.Items)), Usage: got.Usage}
	for i, it := range got.Items {
		out.Items[i] = embed.Embedding{Vector: it.Vector, Refused: it.Refused}
	}
	return out
}

// counting is a backend that also counts tokens: the port asks for one only where a limit of tokens is set.
type counting struct{ backend }

func (b counting) Tokens(ctx context.Context, text string) (uint64, error) {
	return b.e.Tokens(ctx, text)
}
