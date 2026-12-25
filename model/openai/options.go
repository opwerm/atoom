package openai

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"google.golang.org/protobuf/proto"

	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
)

// DefaultEngineName is the engine's name when the host gives none.
const DefaultEngineName = "openai-compatible"

// The values of [Options.Thinking].
const (
	ThinkingServer = ""    // nothing is said: the server's own setting
	ThinkingOn     = "on"  // chat_template_kwargs.enable_thinking true
	ThinkingOff    = "off" // chat_template_kwargs.enable_thinking false
)

// DefaultLimits are the limits of a driver whose host sets none: one small model on a small machine at home.
func DefaultLimits() *modelv1alpha1.Limits {
	return &modelv1alpha1.Limits{
		TextBytes: 256 << 10, Pictures: 8, PictureBytes: 32 << 20, PicturePixels: 52_000_000, SendPixelsSide: 2048,
		OutputTokens: 8192, AnswerBytes: 1 << 20, WallMs: uint64(5 * time.Minute / time.Millisecond), Concurrency: 1,
	}
}

// Options are the settings of a driver.
type Options struct {
	// Address is the server: "http://host:port", "https://host/prefix" or "unix:/path/of/a.sock". The driver adds
	// /v1/chat/completions, or /chat/completions to an address that ends in /v1. It holds no credential, query or fragment.
	Address string
	// AllowPlainHTTP lets the driver speak http without TLS to an address that is not loopback. The input and the token are then
	// in clear on the network.
	AllowPlainHTTP bool
	// Model is the name the server is asked for; required. ModelVersion is its version or digest, when the host knows one.
	Model, ModelVersion string
	// EngineName is the serving program, such as "llama.cpp"; "" is [DefaultEngineName]. EngineVersion is its version; required,
	// because every answer says which program made it.
	EngineName, EngineVersion string
	// Service says where the model runs, as the host names it, such as "local"; required.
	Service string
	// Reach is how far the input travels; required. REACH_MACHINE is only for a Unix socket or a loopback address.
	Reach modelv1alpha1.Reach
	// Regions are every region where a hosted service may process the input; required with REACH_HOSTED, as the host states them.
	Regions []string
	// TokenFile is the file of the bearer token, read at each call; "" sends none. Token gives it in code instead, such as from a
	// secret source. A token is never a flag value or an environment variable.
	TokenFile string
	Token     func(context.Context) (string, error)
	// Limits are the limits of the port; nil is [DefaultLimits]. context_tokens is what the server is started with, 0 is not stated.
	Limits *modelv1alpha1.Limits
	// TextOnly says that the model takes no pictures.
	TextOnly bool
	// Thinking is one of ThinkingServer, ThinkingOn and ThinkingOff.
	Thinking string
	// Temperature of the sampling, 0 to 2; 0 is the default.
	Temperature float64
	// ServerShrinking says how the server shrinks pictures by itself, in the host's words; the driver cannot see it.
	ServerShrinking string
	// Price is what a token costs; nil is not known.
	Price *modelv1alpha1.Price
	// Logger gets one line for each call that was sent: the outcome, the counts and the time. Never an input, an answer or the
	// token. Nil is slog.Default().
	Logger *slog.Logger
}

// endpoint is where the requests go.
type endpoint struct {
	url         string // of the request
	socket      string // of a Unix socket, or ""
	destination string // as Capabilities shows it
	loopback    bool   // only a loopback address may be dialled
	// roots are the authorities a certificate is checked against; nil is the system's. A test sets it.
	roots *x509.CertPool
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (o Options) endpoint() (endpoint, error) {
	if path, ok := strings.CutPrefix(o.Address, "unix:"); ok {
		if !strings.HasPrefix(path, "/") {
			return endpoint{}, errors.New("openai: a unix address is unix:/absolute/path")
		}
		return endpoint{url: "http://localhost/v1/chat/completions", socket: path, destination: "unix socket"}, nil
	}
	u, err := url.Parse(o.Address)
	// The error of url.Parse quotes the address, which may hold a password: it is not passed on.
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.Opaque != "" {
		return endpoint{}, errors.New("openai: the address is http://..., https://... or unix:/path")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return endpoint{}, errors.New("openai: the address holds no credential, query or fragment")
	}
	local := loopbackHost(u.Hostname())
	if o.Reach == modelv1alpha1.Reach_REACH_MACHINE && !local {
		return endpoint{}, errors.New("openai: reach machine is only for a unix socket or a loopback address")
	}
	if u.Scheme == "http" && !local && !o.AllowPlainHTTP {
		return endpoint{}, errors.New("openai: http to an address that is not loopback needs allow-plain-http")
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	e := endpoint{
		destination: net.JoinHostPort(u.Hostname(), port),
		// A name such as localhost is checked again at the address it resolves to.
		loopback: o.Reach == modelv1alpha1.Reach_REACH_MACHINE || local && u.Scheme == "http" && !o.AllowPlainHTTP,
	}
	base := strings.TrimRight(u.EscapedPath(), "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	e.url = u.Scheme + "://" + u.Host + base + "/chat/completions"
	return e, nil
}

// word holds a setting that is shown to callers to one line of a reasonable length.
func word(name, s string, required bool) error {
	switch {
	case s == "" && required:
		return fmt.Errorf("openai: %s is required", name)
	case len(s) > 256 || strings.ContainsFunc(s, unicode.IsControl):
		return fmt.Errorf("openai: %s is at most 256 bytes and one line", name)
	}
	return nil
}

func (o Options) withDefaults() (Options, error) {
	if o.Limits == nil {
		o.Limits = DefaultLimits()
	}
	o.Limits, o.Price, o.Regions = proto.CloneOf(o.Limits), proto.CloneOf(o.Price), slices.Clone(o.Regions)
	if o.EngineName == "" {
		o.EngineName = DefaultEngineName
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	for _, w := range []struct {
		name, value string
		required    bool
	}{
		{"the model", o.Model, true}, {"the model's version", o.ModelVersion, false}, {"the engine's name", o.EngineName, true},
		{"the engine's version", o.EngineVersion, true}, {"the service", o.Service, true}, {"server_shrinking", o.ServerShrinking, false},
	} {
		if err := word(w.name, w.value, w.required); err != nil {
			return o, err
		}
	}
	for _, r := range o.Regions {
		if err := word("a region", r, true); err != nil {
			return o, err
		}
	}
	switch {
	case o.Reach != modelv1alpha1.Reach_REACH_MACHINE && o.Reach != modelv1alpha1.Reach_REACH_NETWORK && o.Reach != modelv1alpha1.Reach_REACH_HOSTED:
		return o, errors.New("openai: the reach is required: machine, network or hosted")
	case o.Reach == modelv1alpha1.Reach_REACH_HOSTED && len(o.Regions) == 0:
		return o, errors.New("openai: a hosted service needs its regions")
	case o.Thinking != ThinkingServer && o.Thinking != ThinkingOn && o.Thinking != ThinkingOff:
		return o, errors.New(`openai: thinking is "", "on" or "off"`)
	case !(o.Temperature >= 0 && o.Temperature <= 2):
		return o, errors.New("openai: the temperature is 0 to 2")
	case o.Token != nil && o.TokenFile != "":
		return o, errors.New("openai: a token file or a token function, not both")
	case o.Price != nil && (len(o.Price.GetCurrency()) != 3 || strings.Trim(o.Price.GetCurrency(), "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != ""):
		return o, errors.New("openai: a price has a currency of ISO 4217, such as EUR")
	}
	if o.TextOnly {
		l := o.Limits
		l.Pictures, l.PictureBytes, l.PicturePixels, l.SendPixelsSide = 0, 0, 0, 0
	}
	return o, nil
}
