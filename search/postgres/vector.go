package postgres

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
)

// The vector services (docs/search-port.md, "Vectors"; record 0090) over two tables beside those of the words: vec_space names the
// spaces, and vec holds the vectors, one row for each part of a document. A row of vec goes with its row of doc (on delete cascade), so a
// put or a removal takes a document's vectors with it, whichever program writes. The tables are not part of the build.
//
// The extension vector is the host's to install. Its type and operators are named with its schema, since the driver's connections look
// only in their own.

var (
	_ searchv1alpha1connect.SearchVectorWriteServiceHandler = (*Driver)(nil)
	_ searchv1alpha1connect.SearchVectorReadServiceHandler  = (*Driver)(nil)
)

// indexedDimensions is the longest vector that pgvector indexes.
const indexedDimensions = 2000

// Up to so many admitted documents every vector of theirs is compared, also with an approximate index: for so few it is as fast or faster
// than the index, and it misses nothing and depends on nothing that is hidden.
const exactUpTo = 5000

// An approximate index answers vectors and not documents, so it is asked for so many times the documents of a Nearest.
const overAsk = 4

// extension is what the database has of pgvector.
type extension struct {
	schema    string // quoted; empty when the database does not have the extension
	iterative bool   // 0.8 or newer: an index scan goes on when a filter leaves too few
}

func findVectors(ctx context.Context, p *pgxpool.Pool) (extension, error) {
	var schema, version string
	err := p.QueryRow(ctx, `select n.nspname, e.extversion from pg_extension e join pg_namespace n on n.oid = e.extnamespace where e.extname = 'vector'`).
		Scan(&schema, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return extension{}, nil
	}
	if err != nil {
		return extension{}, err
	}
	part := strings.SplitN(version+".0", ".", 3)
	major, _ := strconv.Atoi(part[0])
	minor, _ := strconv.Atoi(part[1])
	return extension{schema: pgx.Identifier{schema}.Sanitize(), iterative: major > 0 || minor >= 8}, nil
}

// VectorWriteHandler is the write side of the vectors and the path to mount it at.
func (d *Driver) VectorWriteHandler(o ...connect.HandlerOption) (string, http.Handler) {
	return searchv1alpha1connect.NewSearchVectorWriteServiceHandler(d, codec.HandlerOptions(o...)...)
}

// VectorReadHandler is the read side of the vectors and the path to mount it at.
func (d *Driver) VectorReadHandler(o ...connect.HandlerOption) (string, http.Handler) {
	return searchv1alpha1connect.NewSearchVectorReadServiceHandler(d, codec.HandlerOptions(o...)...)
}

// makeVectors makes the tables of the vectors, when the database has the extension, and the approximate indexes that are asked for.
func (d *Driver) makeVectors(ctx context.Context) error {
	x := d.db.vectors
	if x.schema == "" {
		return nil
	}
	err := pgx.BeginFunc(ctx, d.db.writer, func(tx pgx.Tx) error {
		for _, q := range []string{
			`select pg_advisory_xact_lock(7092873391026)`, // as the engine's: two drivers that start at once
			`create table if not exists vec_space(n int generated always as identity primary key, name text collate "C" not null, kind int not null,
				dim int not null, unique (name, kind))`,
			`create table if not exists vec(doc bigint not null references doc(n) on delete cascade, space int not null references vec_space(n) on delete cascade,
				part int not null, name text collate "C" not null, pos bigint not null, v ` + x.schema + `.vector not null, primary key (doc, space, part))`,
			`create index if not exists vec_of_space on vec(space)`,
			// No samples of the contents in the catalogue (docs/erase.md).
			`alter table vec alter column name set statistics 0`,
			`alter table vec alter column pos set statistics 0`,
			`alter table vec alter column v set statistics 0`,
		} {
			if _, err := tx.Exec(ctx, q, pgx.QueryExecModeExec); err != nil {
				return err
			}
		}
		if !d.approximate {
			return nil
		}
		rows, err := tx.Query(ctx, `select n, dim from vec_space where dim <= $1 order by n`, indexedDimensions)
		if err != nil {
			return err
		}
		spaces, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ N, Dim int32 }])
		if err != nil {
			return err
		}
		for _, s := range spaces {
			if err := d.index(ctx, tx, s.N, s.Dim); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("postgres: make the tables of the vectors: %w", err)
	}
	d.db.tables = append(d.db.tables, "vec_space", "vec")
	return nil
}

// index makes the approximate index of one space. The number of the space is in the text: the planner uses a partial index only for a
// condition that it can see.
func (d *Driver) index(ctx context.Context, tx pgx.Tx, space, dimensions int32) error {
	x := d.db.vectors.schema
	for _, q := range []string{
		fmt.Sprintf(`create index if not exists vec_h%d on vec using hnsw ((cast(v as %s.vector(%d))) %s.vector_cosine_ops) where space = %d`, space, x, dimensions, x, space),
		fmt.Sprintf(`alter index vec_h%d alter column 1 set statistics 0`, space),
	} {
		if _, err := tx.Exec(ctx, q, pgx.QueryExecModeExec); err != nil {
			return err
		}
	}
	return nil
}

// noVectors is the refusal of a database without the extension.
func (d *Driver) noVectors() error {
	if d.db.vectors.schema != "" {
		return nil
	}
	return refusal.New(connect.CodeUnimplemented, search.ReasonRule, "")
}

// space finds a space by its name and kind: 0 when there is none. lock holds it against DropSpace until the transaction ends.
func space(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, s *searchv1alpha1.VectorSpace, lock string) (n, dimensions int32, err error) {
	err = q.QueryRow(ctx, `select n, dim from vec_space where name = $1 and kind = $2`+lock, s.GetName(), int32(s.GetKind())).Scan(&n, &dimensions)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	return n, dimensions, err
}

func stamp(n int64) []byte { return binary.BigEndian.AppendUint64(nil, uint64(n)) } //nolint:gosec // a number from 1

// Pending implements the port.
func (d *Driver) Pending(ctx context.Context, r *connect.Request[searchv1alpha1.PendingRequest]) (*connect.Response[searchv1alpha1.PendingResponse], error) {
	if err := d.noVectors(); err != nil {
		return nil, err
	}
	if err := search.CheckPending(r.Msg); err != nil {
		return nil, err
	}
	limit := cmp.Or(min(int(r.Msg.GetLimit()), search.MaxPending), search.DefaultPending)
	out := &searchv1alpha1.PendingResponse{}
	err := func() error {
		n, _, err := space(ctx, d.db.writer, r.Msg.GetSpace(), ``)
		if err != nil {
			return err
		}
		rows, err := d.db.writer.Query(ctx, `select d.id, d.n from doc d where d.scope = $1 and d.id > $2
			and not exists (select 1 from vec v where v.doc = d.n and v.space = $3) order by d.id limit $4`, r.Msg.GetScope(), r.Msg.GetAfterId(), n, limit)
		if err != nil {
			return err
		}
		var id string
		var number int64
		_, err = pgx.ForEachRow(rows, []any{&id, &number}, func() error {
			out.Documents = append(out.Documents, &searchv1alpha1.PendingDocument{Id: id, Stamp: stamp(number)})
			return nil
		})
		return err
	}()
	if err != nil {
		return nil, d.Failed(ctx, "Pending", err)
	}
	return connect.NewResponse(out), nil
}

// literal writes a vector as pgvector reads it.
func literal(v []float32) string {
	b := []byte{'['}
	for i, x := range v {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendFloat(b, float64(x), 'g', -1, 32)
	}
	return string(append(b, ']'))
}

// PutVectors implements the port.
func (d *Driver) PutVectors(ctx context.Context, r *connect.Request[searchv1alpha1.PutVectorsRequest]) (*connect.Response[searchv1alpha1.PutVectorsResponse], error) {
	if err := d.noVectors(); err != nil {
		return nil, err
	}
	if err := search.CheckPutVectors(r.Msg); err != nil {
		return nil, err
	}
	out := &searchv1alpha1.PutVectorsResponse{}
	err := pgx.BeginFunc(ctx, d.db.writer, func(tx pgx.Tx) error {
		n, err := d.spaceFor(ctx, tx, r.Msg)
		if err != nil {
			return err
		}
		// In the order of the ids, so that two writers of the same documents wait for one another and do not lock each other out.
		all := slices.SortedFunc(slices.Values(r.Msg.GetDocuments()), func(a, b *searchv1alpha1.DocumentVectors) int { return cmp.Compare(a.GetId(), b.GetId()) })
		insert := `insert into vec(doc, space, part, name, pos, v) values ($1, $2, $3, $4, $5, cast(cast($6 as text) as ` + d.db.vectors.schema + `.vector))`
		for _, doc := range all {
			// The lock holds an Apply that would put the document again, and another writer of its vectors, until this write ends.
			var number int64
			err := tx.QueryRow(ctx, `select n from doc where scope = $1 and id = $2 for no key update`, r.Msg.GetScope(), doc.GetId()).Scan(&number)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && !slices.Equal(stamp(number), doc.GetStamp()) {
				out.MovedIds = append(out.MovedIds, doc.GetId())
				continue
			}
			if err != nil {
				return err
			}
			b := &pgx.Batch{}
			b.Queue(`delete from vec where doc = $1 and space = $2`, number, n)
			for i, v := range doc.GetVectors() {
				b.Queue(insert, number, n, i, v.GetName(), v.GetPosition(), literal(v.GetValues()))
			}
			if err := tx.SendBatch(ctx, b).Close(); err != nil {
				return err
			}
		}
		return nil
	})
	var refused *connect.Error
	if errors.As(err, &refused) {
		return nil, refused
	}
	if err != nil {
		return nil, d.Failed(ctx, "PutVectors", err)
	}
	return connect.NewResponse(out), nil
}

// spaceFor is the number of the space that a PutVectors writes to, made with the length of the first vector when it is new. It is 0 for
// a request that writes none to a space that is not there.
func (d *Driver) spaceFor(ctx context.Context, tx pgx.Tx, r *searchv1alpha1.PutVectorsRequest) (int32, error) {
	length := 0
	for _, doc := range r.GetDocuments() {
		for _, v := range doc.GetVectors() {
			length = len(v.GetValues())
		}
	}
	n, dimensions, err := space(ctx, tx, r.GetSpace(), ` for share`)
	if err != nil {
		return 0, err
	}
	if n == 0 && length > 0 {
		// One writer at a time makes a space, so that the bound holds and the index is made once.
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('atoom search spaces ' || current_schema(), 0))`); err != nil {
			return 0, err
		}
		if n, dimensions, err = space(ctx, tx, r.GetSpace(), ` for share`); err != nil {
			return 0, err
		}
		if n == 0 {
			var spaces int
			if err := tx.QueryRow(ctx, `select count(*) from vec_space`).Scan(&spaces); err != nil {
				return 0, err
			}
			if spaces >= search.MaxSpaces {
				return 0, search.Refuse("space")
			}
			dimensions = int32(length)
			if err := tx.QueryRow(ctx, `insert into vec_space(name, kind, dim) values ($1, $2, $3) returning n`,
				r.GetSpace().GetName(), int32(r.GetSpace().GetKind()), dimensions).Scan(&n); err != nil {
				return 0, err
			}
			if d.approximate && dimensions <= indexedDimensions {
				if err := d.index(ctx, tx, n, dimensions); err != nil {
					return 0, err
				}
			}
		}
	}
	if length > 0 && int(dimensions) != length {
		return 0, search.Refuse("documents.vectors.values")
	}
	return n, nil
}

// DropSpace implements the port.
func (d *Driver) DropSpace(ctx context.Context, r *connect.Request[searchv1alpha1.DropSpaceRequest]) (*connect.Response[searchv1alpha1.DropSpaceResponse], error) {
	if err := d.noVectors(); err != nil {
		return nil, err
	}
	if err := search.CheckSpace(r.Msg.GetSpace()); err != nil {
		return nil, err
	}
	err := pgx.BeginFunc(ctx, d.db.writer, func(tx pgx.Tx) error {
		n, _, err := space(ctx, tx, r.Msg.GetSpace(), ` for update`)
		if err != nil || n == 0 {
			return err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`drop index if exists vec_h%d`, n), pgx.QueryExecModeExec); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `delete from vec_space where n = $1`, n)
		return err
	})
	if err != nil {
		return nil, d.Failed(ctx, "DropSpace", err)
	}
	return connect.NewResponse(&searchv1alpha1.DropSpaceResponse{}), nil
}

// Nearest implements the port.
func (d *Driver) Nearest(ctx context.Context, r *connect.Request[searchv1alpha1.NearestRequest]) (*connect.Response[searchv1alpha1.NearestResponse], error) {
	if err := d.noVectors(); err != nil {
		return nil, err
	}
	if err := d.schema.CheckNearest(r.Msg); err != nil {
		return nil, err
	}
	limit := cmp.Or(min(int(r.Msg.GetLimit()), search.MaxNearest), search.DefaultNearest)
	n, dimensions, err := space(ctx, d.db.reader, r.Msg.GetSpace(), ``)
	if err != nil {
		return nil, d.Failed(ctx, "Nearest", err)
	}
	out := &searchv1alpha1.NearestResponse{}
	if n == 0 {
		return connect.NewResponse(out), nil
	}
	if int(dimensions) != len(r.Msg.GetVector()) {
		return nil, search.Refuse("vector")
	}
	approximate := d.approximate && !r.Msg.GetExact() && dimensions <= indexedDimensions
	if approximate {
		if approximate, err = d.moreThan(ctx, r.Msg.GetQuery(), d.exactUpTo); err != nil {
			return nil, d.Failed(ctx, "Nearest", err)
		}
	}
	if approximate {
		hits, err := d.near(ctx, r.Msg, n, dimensions, limit)
		if err != nil {
			return nil, d.Failed(ctx, "Nearest", err)
		}
		// Fewer than asked can be all there are, or what the index did not reach before it gave up: only the exact way can tell, and no
		// reader gets fewer documents for what others may see.
		if len(hits) == limit {
			out.Hits, out.Approximate = hits, true
			return connect.NewResponse(out), nil
		}
	}
	if out.Hits, err = d.exact(ctx, r.Msg, n, limit); err != nil {
		return nil, d.Failed(ctx, "Nearest", err)
	}
	return connect.NewResponse(out), nil
}

const nearbyColumns = `d.scope, d.id, d.tenant, d.t, b.name, b.pos, b.dist`

const nearestFirst = ` order by b.dist, d.t desc, d.scope desc, d.id desc`

func nearby(rows pgx.Rows) (out []*searchv1alpha1.Nearby, err error) {
	var scope, id, tenant, name string
	var t, pos int64
	var distance float64
	_, err = pgx.ForEachRow(rows, []any{&scope, &id, &tenant, &t, &name, &pos, &distance}, func() error {
		out = append(out, &searchv1alpha1.Nearby{Scope: scope, Id: id, Tenant: tenant, TimeMs: t,
			Place: &searchv1alpha1.Place{Name: name, Position: pos}, Similarity: 1 - distance})
		return nil
	})
	return out, err
}

// moreThan says whether a query admits more than n documents. It reads no more than that.
func (d *Driver) moreThan(ctx context.Context, q *searchv1alpha1.Query, n int) (more bool, err error) {
	admitted := d.Admitted(q)
	err = d.db.reader.QueryRow(ctx, numbered(`select count(*) > ? from (select 1 from doc d where `+admitted.SQL+` limit ?) a`),
		append(append([]any{n}, admitted.Args...), n+1)...).Scan(&more)
	return more, err
}

// exact compares every vector of every admitted document. The documents are admitted first (offset 0: by the words' condition and
// nothing else), and the vectors of each are reached by its number.
func (d *Driver) exact(ctx context.Context, r *searchv1alpha1.NearestRequest, space int32, limit int) ([]*searchv1alpha1.Nearby, error) {
	x := d.db.vectors.schema
	admitted := d.Admitted(r.GetQuery())
	q := `select ` + nearbyColumns + ` from (select * from doc d where ` + admitted.SQL + ` offset 0) d cross join lateral (
		select v.name, v.pos, v.v operator(` + x + `.<=>) cast(cast(? as text) as ` + x + `.vector) as dist from vec v
		where v.doc = d.n and v.space = ` + strconv.Itoa(int(space)) + ` order by dist, v.part limit 1) b` + nearestFirst + ` limit ?`
	rows, err := d.db.reader.Query(ctx, numbered(q), append(admitted.Args, literal(r.GetVector()), limit)...)
	if err != nil {
		return nil, err
	}
	return nearby(rows)
}

// near asks the approximate index, which gives vectors in the order of their distance. A vector of a document that is not admitted is
// passed over before the limit counts it. Of each document the nearest is kept.
func (d *Driver) near(ctx context.Context, r *searchv1alpha1.NearestRequest, space, dimensions int32, limit int) (out []*searchv1alpha1.Nearby, err error) {
	x := d.db.vectors.schema
	admitted := d.Admitted(r.GetQuery())
	typed := fmt.Sprintf(`%s.vector(%d)`, x, dimensions)
	q := `select ` + nearbyColumns + ` from (select v.doc, v.name, v.pos, v.part, cast(v.v as ` + typed + `) operator(` + x + `.<=>) cast(cast(? as text) as ` + typed + `) as dist
		from vec v where v.space = ` + strconv.Itoa(int(space)) + ` and exists (select 1 from doc d where d.n = v.doc and ` + admitted.SQL + `)
		order by dist limit ?) b join doc d on d.n = b.doc` + nearestFirst + `, b.part`
	asked := limit * overAsk
	err = pgx.BeginFunc(ctx, d.db.reader, func(tx pgx.Tx) error {
		// The settings end with the transaction. Without statistics the planner would read all vectors and sort them.
		for _, set := range []string{`set local hnsw.iterative_scan = strict_order`, `set local hnsw.ef_search = ` + strconv.Itoa(min(max(asked, 100), 1000)),
			`set local enable_seqscan = off`, `set local enable_sort = off`} {
			if _, err := tx.Exec(ctx, set, pgx.QueryExecModeExec); err != nil {
				return err
			}
		}
		args := append(append([]any{literal(r.GetVector())}, admitted.Args...), asked)
		rows, err := tx.Query(ctx, numbered(q), args...)
		if err != nil {
			return err
		}
		all, err := nearby(rows)
		if err != nil {
			return err
		}
		seen := map[search.Key]bool{}
		for _, h := range all {
			if k := (search.Key{Scope: h.GetScope(), ID: h.GetId()}); !seen[k] && len(out) < limit {
				seen[k] = true
				out = append(out, h)
			}
		}
		return nil
	})
	return out, err
}
