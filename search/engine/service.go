package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
	"atoom.id/search/words"
)

// Options are what a driver opens its service with.
type Options struct {
	Database Database
	Dialect  *Dialect
	// Words is the host's declaration with its words library (OpenWords).
	Words *Words
	// NoErase says that the database cannot erase: Erase is then unimplemented.
	NoErase bool
	// Vectors says that the driver serves the vector services beside this one (Capabilities.vectors).
	Vectors bool
	// Log gets the code of an error of the database, and nothing of a request. Nil is slog.Default.
	Log *slog.Logger
}

// Service is the search port over a database. It implements both services; a host mounts each where it belongs.
type Service struct {
	db      Database
	x       *Dialect
	schema  *search.Schema
	words   *Words
	build   []byte
	noErase bool
	vectors bool
	log     *slog.Logger
	// requestBytes is search.RequestBytes and ranked search.MaxRanked; a test makes them small.
	requestBytes, ranked int
}

var (
	_ searchv1alpha1connect.SearchWriteServiceHandler = (*Service)(nil)
	_ searchv1alpha1connect.SearchReadServiceHandler  = (*Service)(nil)
)

// ErrBuild is the error of Open for data that was written under another declaration, by another words library or by another version of the
// driver. The data is not touched; the way on is a new build beside it (docs/search-port.md).
var ErrBuild = errors.New("search: the data is of another build: another declaration, other words or another version of the tables")

// Open makes the tables if the database has none, and refuses a database of another build.
func Open(ctx context.Context, o Options) (*Service, error) {
	if o.Database == nil || o.Dialect == nil || o.Words == nil {
		return nil, errors.New("search: a database, a dialect and a declaration with its words are needed")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := &Service{db: o.Database, x: o.Dialect, schema: o.Words.schema, words: o.Words, noErase: o.NoErase, vectors: o.Vectors, log: o.Log, requestBytes: search.RequestBytes, ranked: search.MaxRanked}
	d := sha256.Sum256([]byte(s.x.name + " " + s.x.version + "\n" + s.words.words.Build() + "\n" + s.schema.Canonical()))
	s.build = d[:]

	statements := func(sql []string) (out []Statement) {
		for _, q := range append(slices.Clone(s.x.setup), sql...) {
			out = append(out, Statement{SQL: q})
		}
		return out
	}
	if _, err := s.db.Write(ctx, Statements(statements([]string{fmt.Sprintf(`create table if not exists build(one %s primary key, digest %s not null)`, s.x.integer, s.x.bytes)})...)); err != nil {
		return nil, fmt.Errorf("search: make the table of the build: %w", err)
	}
	// The build is written with the tables, so a database that has one has all of its tables.
	have, err := s.readBuild(ctx)
	if err != nil {
		return nil, err
	}
	if have == nil {
		create := append(statements(s.x.schema(s.schema)), Statement{SQL: `insert into build(one, digest) values (1, ?) on conflict do nothing`, Args: []any{s.build}, Must: true})
		if _, err := s.db.Write(ctx, Statements(create...)); err != nil && !errors.Is(err, ErrNoRow) {
			return nil, fmt.Errorf("search: make the tables: %w", err)
		}
		if have, err = s.readBuild(ctx); err != nil {
			return nil, err
		}
	}
	if !bytes.Equal(have, s.build) {
		return nil, ErrBuild
	}
	return s, nil
}

func (s *Service) readBuild(ctx context.Context) ([]byte, error) {
	r, err := s.db.Read(ctx, Statement{SQL: `select digest from build where one = 1`})
	if err != nil {
		return nil, fmt.Errorf("search: read the build: %w", err)
	}
	if len(r) == 0 {
		return nil, nil
	}
	b, _ := r[0][0].([]byte)
	return b, nil
}

// WriteHandler is the write side and the path to mount it at.
func (s *Service) WriteHandler(o ...connect.HandlerOption) (string, http.Handler) {
	return searchv1alpha1connect.NewSearchWriteServiceHandler(s, codec.HandlerOptions(o...)...)
}

// ReadHandler is the read side and the path to mount it at.
func (s *Service) ReadHandler(o ...connect.HandlerOption) (string, http.Handler) {
	return searchv1alpha1connect.NewSearchReadServiceHandler(s, codec.HandlerOptions(o...)...)
}

// Admitted is what a query admits of the documents, for a driver that asks more of the database than the port's words: the condition that
// the grant, the time and the filters put to a row d of the table doc, with its values. It is the condition of Search and Facets, so that
// nothing else can reach a document that they would not. The query is one that the schema has checked; its words are not in it.
func (s *Service) Admitted(of *searchv1alpha1.Query) Statement {
	q := &sql{}
	grant(q, of)
	s.where(q, of, false)
	return q.statement()
}

// Failed is what the port answers when the database failed in a call that a driver serves beside this service: it logs the code of the
// error, and nothing of the request.
func (s *Service) Failed(ctx context.Context, call string, err error) error {
	return s.failed(ctx, call, err)
}

// failed turns an error of the database into the port's. What the database said is not told: it may quote a value.
func (s *Service) failed(ctx context.Context, call string, err error) error {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return connect.NewError(connect.CodeCanceled, context.Canceled)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	}
	s.log.ErrorContext(ctx, "search: the database failed", "call", call, "code", s.db.Code(err))
	return refusal.New(connect.CodeUnavailable, search.ReasonEngine, "")
}

// Capabilities implements the port.
func (s *Service) Capabilities(context.Context, *connect.Request[searchv1alpha1.CapabilitiesRequest]) (*connect.Response[searchv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&searchv1alpha1.CapabilitiesResponse{Engine: s.x.name, Build: s.build, Erase: !s.noErase, Languages: s.schema.Languages(),
		DocumentBesideBytes: uint64(s.words.besideBytes), RequestBytes: uint64(s.requestBytes), //nolint:gosec // bounds of ours
		RankedDocuments: uint64(s.ranked), Vectors: s.vectors}), nil //nolint:gosec // a bound of ours
}

// GetCursor implements the port.
func (s *Service) GetCursor(ctx context.Context, r *connect.Request[searchv1alpha1.GetCursorRequest]) (*connect.Response[searchv1alpha1.GetCursorResponse], error) {
	if err := search.CheckScope(r.Msg.GetScope()); err != nil {
		return nil, err
	}
	rows, err := s.db.Read(ctx, Statement{SQL: `select rev, state from cursor where scope = ?`, Args: []any{r.Msg.GetScope()}})
	if err != nil {
		return nil, s.failed(ctx, "GetCursor", err)
	}
	c := &searchv1alpha1.Cursor{}
	if len(rows) > 0 {
		c.Revision = uint64(number(rows[0][0])) //nolint:gosec // it counts from 1
		c.State, _ = rows[0][1].([]byte)
	}
	return connect.NewResponse(&searchv1alpha1.GetCursorResponse{Cursor: c}), nil
}

// Erase implements the port.
func (s *Service) Erase(ctx context.Context, _ *connect.Request[searchv1alpha1.EraseRequest]) (*connect.Response[searchv1alpha1.EraseResponse], error) {
	if s.noErase {
		return nil, refusal.New(connect.CodeUnimplemented, search.ReasonRule, "")
	}
	s.words.words.Forget()
	if err := s.db.Erase(ctx); err != nil {
		return nil, s.failed(ctx, "Erase", err)
	}
	return connect.NewResponse(&searchv1alpha1.EraseResponse{}), nil
}

// Mark implements the port.
func (s *Service) Mark(_ context.Context, r *connect.Request[searchv1alpha1.MarkRequest]) (*connect.Response[searchv1alpha1.MarkResponse], error) {
	if err := s.schema.CheckMark(r.Msg); err != nil {
		return nil, err
	}
	e, err := s.words.parse(r.Msg.GetQuery(), r.Msg.GetLanguages())
	if err != nil && !errors.Is(err, words.ErrNoWord) {
		return nil, search.Refuse("query")
	}
	return connect.NewResponse(&searchv1alpha1.MarkResponse{Spans: mark(e, s.words.tokens(r.Msg.GetText(), r.Msg.GetLanguage(), r.Msg.GetPart()))}), nil
}

func number(v any) int64 { n, _ := v.(int64); return n }

func str(v any) string { t, _ := v.(string); return t }
