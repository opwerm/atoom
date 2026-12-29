package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blocks/seal"
	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/blocks/token"
	tokenv1alpha1 "atoom.id/blocks/token/gen/atoom/token/v1alpha1"
	"atoom.id/blocks/token/gen/atoom/token/v1alpha1/tokenv1alpha1connect"
	"atoom.id/common/call"
	"atoom.id/driver"
	"atoom.id/key/awskms"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/key/software"
	"atoom.id/socket"
	"atoom.id/store/dynamodb"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/memory"
	"atoom.id/store/postgres"
)

// binding is a driver by name, or `socket:PATH`, with its settings.
type binding struct {
	Driver   string          `json:"driver"`
	Settings driver.Settings `json:"settings"`
}

// config is all that differs between two installations.
type config struct {
	Listen string  `json:"listen"` // the address of the HTTP server; not used by a Lambda function
	Store  binding `json:"store"`
	Keys   binding `json:"keys"`
	// AllowLossyStore accepts a store that loses what it holds.
	AllowLossyStore bool `json:"allowLossyStore"`
	// AllowMemoryReadBySameUser is the setting of record 0085, for AWS Lambda.
	AllowMemoryReadBySameUser bool `json:"allowMemoryReadBySameUser"`
}

const (
	installation = "example"
	notes        = "notes"  // the purpose of the notes' data keys
	access       = "access" // the purpose that signs tokens
	ceiling      = 3
)

var (
	tokenPurposes = []token.Purpose{{Name: access, Class: token.ClassWorking, Types: []string{"JWT"}, Algorithm: purpose.ES256}}
	sealPurposes  = []seal.Purpose{
		{Name: notes, Use: seal.UseSeal, Code: 1},
		{Name: access, Use: seal.UseSign, Algorithm: purpose.ES256, Class: seal.ClassWorking},
	}
)

// app is the logic. It knows its ports and no driver, and not where it runs.
type app struct {
	items storev1alpha1connect.ItemServiceClient
	seal  sealv1alpha1connect.SealServiceClient
	token tokenv1alpha1connect.TokenServiceClient
}

// open binds the two drivers and puts the blocks over them.
func open(ctx context.Context, c config) (*app, func(), error) {
	var closers []func()
	closeAll := func() {
		for _, f := range slices.Backward(closers) {
			f()
		}
	}
	fail := func(err error) (*app, func(), error) {
		closeAll()
		return nil, nil, err
	}

	stores := driver.NewRegistry[storev1alpha1connect.ItemServiceClient]()
	keys := driver.NewRegistry[keyv1alpha1connect.KeyStoreServiceClient]()
	if err := errors.Join(stores.Add(memory.Entry()), stores.Add(postgres.Entry()), stores.Add(dynamodb.Entry()),
		stores.Add(driver.Socket("socket", "store", storev1alpha1connect.NewItemServiceClient)),
		keys.Add(software.Entry()), keys.Add(awskms.Entry()),
		keys.Add(driver.Socket("socket", "key", keyv1alpha1connect.NewKeyStoreServiceClient))); err != nil {
		return fail(err)
	}
	durability := driver.DurabilityStrict
	if c.AllowLossyStore {
		durability = driver.DurabilityLossy
	}
	items, stop, err := stores.OpenSpec(ctx, c.Store.Driver, c.Store.Settings, driver.Require{Binding: "store", Durability: durability, Counter: true})
	if err != nil {
		return fail(err)
	}
	closers = append(closers, stop)

	declared := seal.KeyPurposes("", sealPurposes)
	settings := driver.Settings{}
	for k, v := range c.Keys.Settings {
		settings[k] = v
	}
	if c.Keys.Driver == software.EntryName || c.Keys.Driver == awskms.EntryName {
		settings["purposes"] = declared // a driver behind a socket was started with them
	}
	store, stop, err := keys.OpenSpec(ctx, c.Keys.Driver, settings, driver.Require{Binding: "keys", Purposes: []string{seal.DefaultWrappingPurpose, access}})
	if err != nil {
		return fail(err)
	}
	closers = append(closers, stop)

	sealBlock, err := seal.New(ctx, seal.Options{Keys: store, Items: items, Purposes: sealPurposes, Rules: seal.AllowAll(), Installation: installation, Wraps: seal.WrapsProven})
	if err != nil {
		return fail(err)
	}
	closers = append(closers, sealBlock.Close)
	hc, stop := socket.InProcess(sealBlock.Handler())
	closers = append(closers, stop)
	sealClient := sealv1alpha1connect.NewSealServiceClient(hc, "http://seal", call.ClientOptions()...)
	tokenBlock, err := token.New(ctx, token.Options{Seal: sealClient, Purposes: tokenPurposes, Rules: token.AllowAll(), Items: items})
	if err != nil {
		return fail(err)
	}
	hc, stop = socket.InProcess(tokenBlock.Handler())
	closers = append(closers, stop)
	return &app{items, sealClient, tokenv1alpha1connect.NewTokenServiceClient(hc, "http://token", call.ClientOptions()...)}, closeAll, nil
}

// ServeHTTP is the whole program: PUT and GET /notes/ID, POST /tokens, POST /verify, POST /count/NAME.
func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<16))
	if err != nil {
		http.Error(w, "too long", http.StatusRequestEntityTooLarge)
		return
	}
	mux := http.NewServeMux()
	answer := func(pattern string, f func(*http.Request) (string, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			text, err := f(r)
			if err != nil {
				http.Error(w, connect.CodeOf(err).String(), status(err))
				return
			}
			_, _ = io.WriteString(w, text)
		})
	}
	answer("PUT /notes/{id}", func(r *http.Request) (string, error) { return "", a.put(ctx, r.PathValue("id"), body) })
	answer("GET /notes/{id}", func(r *http.Request) (string, error) { return a.get(ctx, r.PathValue("id")) })
	answer("POST /count/{name}", func(r *http.Request) (string, error) {
		res, err := a.items.Add(ctx, connect.NewRequest(&storev1alpha1.AddRequest{Key: []byte("count/" + r.PathValue("name")), Delta: 1, Ceiling: ceiling}))
		if err != nil {
			return "", err
		}
		return fmt.Sprint(res.Msg.GetCounter()), nil
	})
	answer("POST /tokens", func(*http.Request) (string, error) {
		res, err := a.token.Sign(ctx, connect.NewRequest(&tokenv1alpha1.SignRequest{Purpose: access, Typ: "JWT", ClaimsJson: body}))
		if err != nil {
			return "", err
		}
		return res.Msg.GetToken(), nil
	})
	answer("POST /verify", func(*http.Request) (string, error) {
		res, err := a.token.Verify(ctx, connect.NewRequest(&tokenv1alpha1.VerifyRequest{Token: string(body), Purposes: []string{access}}))
		if err != nil {
			return "", err
		}
		return string(res.Msg.GetClaimsJson()), nil
	})
	mux.ServeHTTP(w, r)
}

// put keeps a new note: sealed, bound to its id, and only when there is none.
func (a *app) put(ctx context.Context, id string, text []byte) error {
	sealed, err := a.seal.Seal(ctx, connect.NewRequest(&sealv1alpha1.SealRequest{Purpose: notes, Address: []string{notes, id}, Plaintext: text}))
	if err != nil {
		return err
	}
	key := []byte("note/" + id)
	_, err = a.items.Transact(ctx, connect.NewRequest(&storev1alpha1.TransactRequest{
		Conditions: []*storev1alpha1.Condition{{Key: key, Expect: &storev1alpha1.Condition_Absent{Absent: true}}},
		Puts:       []*storev1alpha1.Put{{Key: key, Value: sealed.Msg.GetEnvelope()}},
	}))
	return err
}

func (a *app) get(ctx context.Context, id string) (string, error) {
	res, err := a.items.Get(ctx, connect.NewRequest(&storev1alpha1.ItemGetRequest{Key: []byte("note/" + id), Linearizable: true}))
	if err != nil {
		return "", err
	}
	opened, err := a.seal.Open(ctx, connect.NewRequest(&sealv1alpha1.OpenRequest{Items: []*sealv1alpha1.OpenItem{
		{Purpose: notes, Address: []string{notes, id}, Envelope: res.Msg.GetItem().GetValue()}}}))
	if err != nil {
		return "", err
	}
	return string(opened.Msg.GetPlaintexts()[0]), nil
}

func status(err error) int {
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return http.StatusNotFound
	case connect.CodeAborted:
		return http.StatusConflict
	case connect.CodeResourceExhausted:
		return http.StatusTooManyRequests
	case connect.CodeInvalidArgument, connect.CodePermissionDenied:
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}
