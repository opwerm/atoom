package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"atoom.id/store/export"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

// DefaultMaxExportDuration is the longest one Export may take when the host names none.
const DefaultMaxExportDuration = time.Hour

// Export streams the items under the prefixes of the request, or every item, as they all were at one moment: one REPEATABLE READ, READ
// ONLY transaction (store/docs/store-port.md "Export", docs/design.md "Export").
//
// The transaction is on a connection of its own, made as the pool makes its connections and closed at the end, so that a slow caller
// never takes a connection from the writers. One export runs at a time. A second goroutine reads and hands each message over when the
// caller has taken the one before, so that the transaction ends after MaxExportDuration even when the caller reads nothing.
func (s *Service) Export(ctx context.Context, req *connect.Request[storev1alpha1.ExportRequest], stream *connect.ServerStream[storev1alpha1.ExportResponse]) error {
	prefixes, err := export.CheckRequest(req.Msg, storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT)
	if err != nil {
		return s.refused(ctx, "Export", err)
	}
	select {
	case s.exporting <- struct{}{}:
	default:
		return s.refused(ctx, "Export", export.Busy())
	}
	ctx, cancel := context.WithCancel(ctx)
	messages := make(chan *storev1alpha1.ExportResponse, 1)
	var failure error // read only after messages is closed
	go func() {
		defer close(messages)
		end, err := func() (*storev1alpha1.ExportResponse, error) {
			defer func() { <-s.exporting }()
			return s.readSnapshot(ctx, prefixes, messages)
		}()
		if err != nil {
			failure = err
			return
		}
		// The connection is closed and the next export is free before the caller hears of the end.
		select {
		case messages <- end:
		case <-ctx.Done():
			failure = s.failed(ctx, "Export", ctx.Err())
		}
	}()
	defer func() {
		cancel()
		// Until the reader has gone.
		for range messages {
		}
	}()
	for m := range messages {
		if err := stream.Send(m); err != nil {
			return err
		}
	}
	return failure
}

// readSnapshot reads one export and gives every message but the last to out; it returns the last one.
func (s *Service) readSnapshot(ctx context.Context, prefixes [][]byte, out chan<- *storev1alpha1.ExportResponse) (*storev1alpha1.ExportResponse, error) {
	bounded, stop := context.WithTimeout(ctx, s.exportMax)
	defer stop()
	var end *storev1alpha1.ExportResponse
	writer := export.NewWriter(func(m *storev1alpha1.ExportResponse) error {
		if m.GetEnd() != nil {
			end = m
			return nil
		}
		select {
		case out <- m:
			return nil
		case <-bounded.Done():
			return bounded.Err()
		}
	})
	err := s.writeSnapshot(bounded, prefixes, writer)
	switch {
	case err == nil:
		return end, nil
	case ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded):
		return nil, s.refused(ctx, "Export", export.TooLong())
	}
	return nil, s.failed(ctx, "Export", err)
}

func (s *Service) writeSnapshot(ctx context.Context, prefixes [][]byte, writer *export.Writer) error {
	conn, err := s.ownConnection(ctx)
	if err != nil {
		return err
	}
	// Closing the connection ends the transaction. It reads no row that is left, unlike closing the rows.
	defer func() {
		closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = conn.Close(closing)
	}()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	// The server ends the transaction too, should this process stop answering while it holds it.
	most := max(s.exportMax.Milliseconds(), 1)
	for _, set := range []string{"statement_timeout", "idle_in_transaction_session_timeout"} {
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL %s = %d", set, most)); err != nil {
			return err
		}
	}
	// The first statement that reads takes the snapshot.
	now := s.nowMs()
	var standby bool
	if err := tx.QueryRow(ctx, "SELECT pg_is_in_recovery()").Scan(&standby); err != nil {
		return err
	}
	if standby {
		return s.standby(ctx, "Export")
	}
	if err := writer.Start(storev1alpha1.ExportGuarantee_EXPORT_GUARANTEE_SNAPSHOT, timestamppb.New(time.UnixMilli(now))); err != nil {
		return err
	}
	if len(prefixes) == 0 {
		prefixes = [][]byte{nil}
	}
	// One statement for each prefix, in order: each walks the primary key, and the server sorts nothing.
	for _, prefix := range prefixes {
		q := fmt.Sprintf(`SELECT %s, i.logged FROM %s i WHERE (i.expires_at IS NULL OR i.expires_at > $1)`, s.itemColumns("i"), s.t.items)
		args := []any{now}
		if len(prefix) > 0 {
			q += " AND i.key >= $2 AND i.key < $3"
			args = append(args, string(prefix), string(prefixSuccessor(prefix)))
		}
		rows, err := tx.Query(ctx, q+" ORDER BY i.key", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r row
			var logged bool
			if err := rows.Scan(append(r.dest(), &logged)...); err != nil {
				return err
			}
			if err := writer.Add(&storev1alpha1.StoredItem{Item: r.driverItem(), Logged: logged}); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
	}
	return writer.End(s.now())
}

// ownConnection makes a connection outside the pool, with what the pool does before and after a connect of its own.
func (s *Service) ownConnection(ctx context.Context) (*pgx.Conn, error) {
	cfg := s.pool.Config()
	cc := cfg.ConnConfig
	if cfg.BeforeConnect != nil {
		if err := cfg.BeforeConnect(ctx, cc); err != nil {
			return nil, err
		}
	}
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, err
	}
	if cfg.AfterConnect != nil {
		if err := cfg.AfterConnect(ctx, conn); err != nil {
			_ = conn.Close(ctx)
			return nil, err
		}
	}
	return conn, nil
}
