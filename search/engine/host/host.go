// Package host is what the thin mains of the search drivers share: the flags of the declaration and of the two guarded sockets, and the
// serving of the two sides. A host that links a driver needs none of it.
package host

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"

	"connectrpc.com/connect"
	"golang.org/x/sync/errgroup"

	"atoom.id/search"
	"atoom.id/search/engine"
	"atoom.id/socket"
)

// maxWrite is the largest request message of the write side: an Apply holds the texts of up to 1,000 documents.
const maxWrite = 64 << 20

// Flags are the flags of a thin main.
type Flags struct {
	Declaration string
	wordLists   string
	write, read string
	guard       socket.Flags
	readUIDs    []string
}

// Register adds the flags to fs.
func (f *Flags) Register(fs *flag.FlagSet) {
	fs.StringVar(&f.Declaration, "declaration", "", "the JSON file of the declaration: the fields and the languages (required)")
	fs.StringVar(&f.wordLists, "word-lists", "", "the directory of the word lists that the declaration names (word_lists)")
	fs.StringVar(&f.write, "socket", "", "the UNIX socket of the write side (required)")
	fs.StringVar(&f.read, "read-socket", "", "the UNIX socket of the read side (required)")
	f.guard.Register(fs)
	fs.Func("read-allow-uid", "a uid that may call the read side (repeatable); without it the callers of the write side may", func(s string) error {
		f.readUIDs = append(f.readUIDs, s)
		var probe socket.Flags
		check := flag.NewFlagSet("", flag.ContinueOnError)
		probe.Register(check)
		return check.Set("allow-uid", s)
	})
}

// sockets are the configurations of the two sockets, or what is wrong with the flags: a usage error.
func (f *Flags) sockets() (write, read socket.Config, err error) {
	if f.Declaration == "" || f.write == "" || f.read == "" {
		return write, read, errors.New("--declaration, --socket and --read-socket are required")
	}
	if f.write == f.read {
		return write, read, errors.New("--socket and --read-socket are two sockets")
	}
	if write, err = f.guard.Config(f.write); err != nil {
		return write, read, err
	}
	write.ReadMaxBytes = maxWrite
	if read, err = f.guard.Config(f.read); err != nil || len(f.readUIDs) == 0 {
		return write, read, err
	}
	var own socket.Flags
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	own.Register(fs)
	for _, u := range f.readUIDs {
		if err := fs.Set("allow-uid", u); err != nil {
			return write, read, err
		}
	}
	c, err := own.Config(f.read)
	read.Allow = c.Allow
	return write, read, err
}

// Host is a declaration, the directory of its word lists and the two sockets, ready to serve a driver.
type Host struct {
	Schema      *search.Schema
	WordLists   string
	write, read socket.Config
}

// New reads the declaration of the flags. Its error is a usage error.
func (f *Flags) New() (*Host, error) {
	h := &Host{WordLists: f.wordLists}
	var err error
	if h.write, h.read, err = f.sockets(); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(f.Declaration)
	if err != nil {
		return nil, fmt.Errorf("read the declaration: %w", err)
	}
	if h.Schema, err = search.ParseDeclaration(b); err != nil {
		return nil, err
	}
	return h, nil
}

// Serve serves the two sides of a driver, each on its socket, until ctx ends or one of them fails.
func (h *Host) Serve(ctx context.Context, s *engine.Service, o ...connect.HandlerOption) error {
	return h.ServeWith(ctx, s, nil, nil, o...)
}

// Side is a service that a driver puts on a socket beside the search's own: the path and the handler, as a Connect package gives them.
type Side struct {
	Path    string
	Handler http.Handler
}

// ServeWith is Serve with more services on the write socket and on the read socket.
func (h *Host) ServeWith(ctx context.Context, s *engine.Service, write, read []Side, o ...connect.HandlerOption) error {
	on := func(path string, handler http.Handler, more []Side) (string, http.Handler) {
		if len(more) == 0 {
			return path, handler
		}
		mux := http.NewServeMux()
		mux.Handle(path, handler)
		for _, x := range more {
			mux.Handle(x.Path, x.Handler)
		}
		return "/", mux
	}
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		path, handler := s.WriteHandler(o...)
		path, handler = on(path, handler, write)
		return socket.Serve(ctx, h.write, path, handler)
	})
	g.Go(func() error {
		path, handler := s.ReadHandler(o...)
		path, handler = on(path, handler, read)
		return socket.Serve(ctx, h.read, path, handler)
	})
	return g.Wait()
}

// Version is the version that was stamped at build time, or the module's.
func Version(stamped string) string {
	if stamped != "" {
		return stamped
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}
