// Command seal-conformance runs the kit of the seal block.
//
//	seal-conformance --key-socket PATH --store-socket PATH [--installation NAME] [--wraps proven|first-form | --data-keys-under-root]
//	seal-conformance --socket PATH
//	seal-conformance --print-declaration [--data-keys-under-root]
//
// With --key-socket and --store-socket it hosts the block in this process, over the key driver and the store driver that listen on those
// sockets, with the kit's purposes, rules and seal limit, and runs the kit against it through an in-memory transport (socket.InProcess): the block's
// contract is ConnectRPC in-process too. The key driver must be started
// with the declaration that --print-declaration writes, the JSON file that the thin mains take as --purposes. With --socket it runs the
// kit against a block that another host serves on a socket, with the kit's purposes, rules and seal limit (conformance.Purposes,
// conformance.Rules, conformance.SealsPerGeneration and conformance.SealReservation).
//
// With --data-keys-under-root the hosted block keeps its data keys under a root of the key driver (seal.DataKeysUnderRoot), and the
// declaration is seal.KeyPurposesUnderRoot's.
//
// It prints one line for each case and exits 0 when no case failed, 1 when one failed, and 2 on a usage error.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"

	"atoom.id/blocks/seal"
	"atoom.id/blocks/seal/conformance"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/common/call"
	"atoom.id/common/codec"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/purpose"
	"atoom.id/socket"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("seal-conformance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keySocket := fs.String("key-socket", "", "the UNIX socket of the key driver the block is hosted over")
	storeSocket := fs.String("store-socket", "", "the UNIX socket of the store driver the block is hosted over")
	installation := fs.String("installation", "seal-conformance", "the installation the hosted block binds its wraps to")
	blockSocket := fs.String("socket", "", "the UNIX socket of a block that another host serves")
	printDecl := fs.Bool("print-declaration", false, "write the key purposes the key driver must serve, as JSON, and exit")
	wraps := fs.String("wraps", "proven", "the wraps the hosted block writes: proven or first-form (seal.Options.Wraps)")
	underRoot := fs.Bool("data-keys-under-root", false, "the hosted block keeps its data keys under a root (seal.DataKeysUnderRoot)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	decls := seal.KeyPurposes("", conformance.Purposes())
	options := seal.Options{}
	if *underRoot {
		decls = seal.KeyPurposesUnderRoot("", "", conformance.Purposes())
		options.DataKeys = seal.DataKeysUnderRoot
	}
	hosted := *keySocket != "" || *storeSocket != ""
	form := map[string]seal.WrapForm{"proven": seal.WrapsProven, "first-form": seal.WrapsFirstForm}[*wraps]
	switch {
	case form == 0:
		_, _ = fmt.Fprintln(stderr, "seal-conformance: --wraps is proven or first-form")
		return 2
	case fs.NArg() != 0:
		_, _ = fmt.Fprintln(stderr, "seal-conformance: no arguments are taken")
		return 2
	case *printDecl && !hosted && *blockSocket == "":
		set, err := purpose.New(decls)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "seal-conformance:", err)
			return 1
		}
		raw, err := purpose.Marshal(set)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "seal-conformance:", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, string(raw))
		return 0
	case hosted && (*keySocket == "" || *storeSocket == "" || *blockSocket != ""):
		_, _ = fmt.Fprintln(stderr, "seal-conformance: --key-socket and --store-socket go together, and without --socket")
		return 2
	case !hosted && *blockSocket == "":
		_, _ = fmt.Fprintln(stderr, "seal-conformance: --key-socket and --store-socket, or --socket")
		return 2
	}
	var client conformance.Client
	// The client of the block's HTTP, for the case that sends what a Client cannot.
	var web *http.Client
	if hosted {
		options.Keys = keyv1alpha1connect.NewKeyStoreServiceClient(socket.Client(*keySocket), "http://key", call.ClientOptions()...)
		options.Items = storev1alpha1connect.NewItemServiceClient(socket.Client(*storeSocket), "http://store", call.ClientOptions()...)
		options.Purposes, options.Rules, options.Installation = conformance.Purposes(), conformance.Rules(), *installation
		if !*underRoot {
			options.Wraps = form
		}
		// The kit seals past the limit of a generation, so the block it hosts has the kit's small one.
		options.SealsPerGeneration, options.SealReservation = conformance.SealsPerGeneration, conformance.SealReservation
		b, err := seal.New(ctx, options)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "seal-conformance:", err)
			return 1
		}
		defer b.Close()
		hc, stop := socket.InProcess(b.Handler())
		defer stop()
		web = hc
		client = sealv1alpha1connect.NewSealServiceClient(hc, "http://seal", call.ClientOptions()...)
	} else {
		web = socket.Client(*blockSocket)
		client = sealv1alpha1connect.NewSealServiceClient(web, "http://seal", call.ClientOptions()...)
	}
	if err := codec.CheckNoEcho(ctx, web, "http://seal", sealv1alpha1connect.SealServiceSealProcedure); err != nil {
		_, _ = fmt.Fprintln(stderr, "seal-conformance: a_malformed_request_is_not_echoed:", err)
		return 1
	}
	if err := conformance.Run(ctx, client, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, "seal-conformance:", err)
		return 1
	}
	return 0
}
